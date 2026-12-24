// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// zalo_inbox.hold keeps a chat in order. While it is above zero, nothing later
// in the same chat is sent. It is 1 from the moment a message is queued, and
// goes up with every failure that counts. A message that failed too often gets
// givenUp: it is still retried, but the chat no longer waits for it.
// Reactions, recalls and poll activity wait for others but never hold them.
const givenUp = -1

const (
	// waitUnsure is how long the inbox waits after a failure that says nothing
	// about the message, such as a lost connection.
	waitUnsure  = 30
	waitGivenUp = 300
	// transferTime covers one attempt, which can include a slow download.
	transferTime = 300
)

// waitCounted holds the seconds before the second, third, ... attempt.
var waitCounted = [...]int64{5, 15, 30, 60}

// earlierHold is true if a message before row i in the same chat holds it.
const earlierHold = `EXISTS(SELECT 1 FROM zalo_inbox h WHERE h.login_id=i.login_id AND h.chat=i.chat AND h.hold>0 AND h.payload<>''
 AND (h.ts,length(h.mid),h.mid)<(i.ts,length(i.mid),i.mid))`

// inboxTurn belongs to one queued copy of a stored message. The lease tells
// this copy from others that were queued before or after it.
type inboxTurn struct {
	lease int64
	wake  func()
}

// hold makes the messages after m wait for it.
func (s *deliveryStore) hold(ctx context.Context, login string, m zalolib.LiveMessage) error {
	_, err := s.db.Exec(ctx, "UPDATE zalo_inbox SET hold=1 WHERE login_id=$1 AND chat=$2 AND mid=$3 AND hold=0 AND payload<>''", login, m.ConversationID, m.ID())
	return err
}

// claim runs when the portal reaches a queued message. By then an earlier one
// may have failed, or this copy may be out of date.
func (s *deliveryStore) claim(ctx context.Context, login string, m zalolib.LiveMessage, lease int64) (bool, error) {
	res, err := s.db.Exec(ctx, "UPDATE zalo_inbox AS i SET retry=$5 WHERE login_id=$1 AND chat=$2 AND mid=$3 AND retry=$4 AND payload<>'' AND NOT "+earlierHold,
		login, m.ConversationID, m.ID(), lease, time.Now().Unix()+transferTime)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return n > 0, err
	}
	// Go back in line. The message in front wakes the inbox when it is done.
	_, err = s.db.Exec(ctx, "UPDATE zalo_inbox SET retry=0,hold=CASE WHEN hold>0 THEN 0 ELSE hold END WHERE login_id=$1 AND chat=$2 AND mid=$3 AND retry=$4 AND payload<>''",
		login, m.ConversationID, m.ID(), lease)
	return false, err
}

// setBack stores a failed attempt. A limit of zero means that the failure does
// not count. A media transfer has already set the time of its next attempt. It
// reports whether the chat just stopped waiting for the message.
func (s *deliveryStore) setBack(ctx context.Context, login string, m zalolib.LiveMessage, limit int64, media bool) (bool, error) {
	var hold int64
	if err := s.db.QueryRow(ctx, "SELECT hold FROM zalo_inbox WHERE login_id=$1 AND chat=$2 AND mid=$3", login, m.ConversationID, m.ID()).Scan(&hold); err != nil {
		return false, err
	}
	wait, released := int64(waitUnsure), false
	if hold > 0 && limit > 0 {
		wait = waitCounted[min(hold, int64(len(waitCounted)))-1]
		if hold++; hold > limit {
			hold, released = givenUp, true
		}
	}
	if hold == givenUp {
		wait = waitGivenUp
	}
	_, err := s.db.Exec(ctx, "UPDATE zalo_inbox SET hold=$4,retry=CASE WHEN $6 THEN retry ELSE $5 END WHERE login_id=$1 AND chat=$2 AND mid=$3 AND payload<>''",
		login, m.ConversationID, m.ID(), hold, time.Now().Unix()+wait, media)
	return released && err == nil, err
}

// releaseLeases makes everything due that an earlier run left unfinished.
func (s *deliveryStore) releaseLeases(ctx context.Context, login string) error {
	_, err := s.db.Exec(ctx, "UPDATE zalo_inbox SET retry=0 WHERE login_id=$1 AND payload<>'' AND retry>0", login)
	return err
}

// waitingInInbox reports whether a message still has to be sent to Beeper.
func (s *deliveryStore) waitingInInbox(ctx context.Context, login, chat, mid string) (waiting bool, err error) {
	err = s.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM zalo_inbox WHERE login_id=$1 AND chat=$2 AND mid=$3 AND payload<>'')", login, chat, mid).Scan(&waiting)
	return
}

const (
	// A refusal comes back at once, and trying again rarely changes it.
	limitRefused = 4
	// Each attempt of a transfer can take minutes.
	limitTransfer = 3
	// The cause is unknown while Beeper itself works: about twelve minutes.
	limitUnclear = 15
)

var errNotHandled = errors.New("zalo: the portal did not send the message")

// failureLimit decides how many failures like err a chat waits for. An outage
// affects every message, so it never counts against one of them.
func (c *ZaloClient) failureLimit(ctx context.Context, err error) int64 {
	var download *mediaDownloadError
	var answer mautrix.HTTPError
	switch {
	case ctx.Err() != nil:
		return 0
	case errors.As(err, &download):
		if zaloReachable(ctx) {
			return limitTransfer
		}
		return 0
	case errors.As(err, &answer) && answer.Response != nil:
		// 401, 408 and 429 are not about the message.
		code := answer.Response.StatusCode
		if code >= 400 && code < 500 && code != 401 && code != 408 && code != 429 {
			return limitRefused
		}
	}
	if beeperReachable(ctx, c.bridgeBot()) {
		return limitUnclear
	}
	return 0
}

// beeperReachable asks Beeper's server something harmless.
var beeperReachable = func(ctx context.Context, bot bridgev2.MatrixAPI) bool {
	as, ok := bot.(*matrix.ASIntent)
	if !ok {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := as.Matrix().Whoami(ctx)
	return err == nil
}

// remoteSend is what the portal needs to know to send one stored message.
type remoteSend struct {
	id     networkid.MessageID
	sender bridgev2.EventSender
	at     time.Time
}

type convertFunc[T any] func(context.Context, *bridgev2.Portal, bridgev2.MatrixAPI, T) (*bridgev2.ConvertedMessage, error)

// inTurn replaces the framework's own send. The framework doesn't tell the
// connector whether a send worked before it handles the next message, which
// must not go first if this one failed. The portal calls both functions from
// its event loop.
func inTurn[T any](c *ZaloClient, m zalolib.LiveMessage, turn inboxTurn, send remoteSend, convert convertFunc[T]) (convertFunc[T], func(context.Context, *bridgev2.Portal)) {
	s, login := c.connector.delivery, c.loginID()
	reached := false
	failed := func(ctx context.Context, err error) {
		limit := c.failureLimit(ctx, err)
		if ctx.Err() != nil {
			return // The next start releases the lease.
		}
		released, dbErr := s.setBack(ctx, login, m, limit, errors.Is(err, errMediaDeferred))
		if dbErr != nil {
			c.login.Log.Err(dbErr).Msg("Failed to store a failed Beeper send")
		} else if released {
			c.login.Log.Warn().Str("wire_type", m.WireType).Msg("Zalo message keeps failing, letting later ones in the chat pass")
			turn.wake()
		}
	}
	return func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data T) (*bridgev2.ConvertedMessage, error) {
			reached = true
			if ok, err := s.claim(ctx, login, m, turn.lease); err != nil {
				c.login.Log.Err(err).Msg("Failed to claim a stored Zalo message")
				return nil, bridgev2.ErrIgnoringRemoteEvent
			} else if !ok {
				return nil, bridgev2.ErrIgnoringRemoteEvent
			}
			converted, err := convert(ctx, portal, intent, data)
			if err == nil {
				_, res := portal.Internal().SendConvertedMessage(ctx, c.login, send.id, intent, send.sender.Sender, converted, send.at, send.at.UnixMilli(), nil, true)
				if res.Success {
					// Nothing is left for the framework to send.
					return &bridgev2.ConvertedMessage{}, nil
				}
				if err = res.Error; err == nil {
					err = errNotHandled
				}
			}
			failed(ctx, err)
			return nil, bridgev2.ErrIgnoringRemoteEvent
		}, func(ctx context.Context, _ *bridgev2.Portal) {
			if part, err := c.bridgedPart(ctx, m.ConversationID, m.ID()); err != nil {
				return
			} else if part != nil {
				if s.complete(ctx, login, m) == nil {
					turn.wake()
				}
			} else if !reached {
				failed(ctx, errNotHandled)
			}
		}
}
