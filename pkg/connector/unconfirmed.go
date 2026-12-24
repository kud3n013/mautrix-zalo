// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"os"
	"sync"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// An 'uncertain' row is a message that Zalo may or may not have. The bridge
// never sends it again by itself. It does tell the user, but the answer to an
// interrupted send can be lost together with the bridge or its connection.
// told is 1 once Beeper has shown that the message is unconfirmed.

const (
	// echoWait is how long Zalo gets to repeat a message that did arrive,
	// counted from when the bridge has caught up again.
	echoWait = 2 * time.Minute
	// echoWaitAlone applies while only the snapshot works. It holds just the
	// newest messages, so the realtime connection gets more time.
	echoWaitAlone = 10 * time.Minute
)

// echoWindow ends when a missing echo means something. It starts again
// whenever a send is cut off, and needs Zalo to answer first.
type echoWindow struct {
	mu   sync.Mutex
	ends time.Time
}

func (w *echoWindow) restart() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ends = time.Time{}
}

func (w *echoWindow) caughtUp(wait time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ends := time.Now().Add(wait); w.ends.IsZero() || ends.Before(w.ends) {
		w.ends = ends
	}
}

func (w *echoWindow) over() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.ends.IsZero() && time.Now().After(w.ends)
}

func chatStreamEnabled() bool { return os.Getenv("ZALO_CHAT_STREAM") == "1" }

func (s *deliveryStore) wasTold(ctx context.Context, j *outgoingJob) (told bool, err error) {
	err = s.db.QueryRow(ctx, "SELECT told<>0 FROM zalo_outbox WHERE login_id=$1 AND mxid=$2", j.login, j.mxid).Scan(&told)
	return
}

func (s *deliveryStore) markTold(ctx context.Context, j *outgoingJob) error {
	_, err := s.db.Exec(ctx, "UPDATE zalo_outbox SET told=1 WHERE login_id=$1 AND mxid=$2", j.login, j.mxid)
	return err
}

// reported runs when Beeper is being told right now, by a caller that can't
// see whether that works. If it probably doesn't, tellUnconfirmed does it
// later. The caller holds the chat's lock.
func (c *ZaloClient) reported(ctx context.Context, j *outgoingJob) {
	stopping := ctx.Err() != nil || (c.login.Bridge != nil && c.login.Bridge.IsStopping())
	if stopping || !beeperReachable(ctx, c.bridgeBot()) {
		c.echoes.restart()
		return
	}
	if err := c.connector.delivery.markTold(ctx, j); err != nil {
		c.login.Log.Err(err).Msg("Failed to record an unconfirmed Zalo message")
	}
}

// tellUnconfirmed reports messages whose send was cut off, once for each.
func (c *ZaloClient) tellUnconfirmed(ctx context.Context) error {
	if !c.echoes.over() {
		return nil
	}
	jobs, err := c.connector.delivery.untold(ctx, c.loginID())
	if err != nil || len(jobs) == 0 || !beeperReachable(ctx, c.bridgeBot()) {
		return err
	}
	for i := range jobs {
		if err = c.tellJob(ctx, &jobs[i]); err != nil {
			return err
		}
	}
	return nil
}

func (s *deliveryStore) untold(ctx context.Context, login string) ([]outgoingJob, error) {
	rows, err := s.db.Query(ctx, "SELECT "+sendColumns+" FROM zalo_outbox WHERE login_id=$1 AND state='uncertain' AND told=0 ORDER BY client_id", login)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []outgoingJob
	for rows.Next() {
		var j outgoingJob
		if err = j.scan(rows); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func (c *ZaloClient) tellJob(ctx context.Context, j *outgoingJob) error {
	s := c.connector.delivery
	lock := c.outgoingLock(j.chat)
	if !lock.TryLock() {
		return nil // This may be the send itself, still running.
	}
	defer lock.Unlock()
	// The row can have changed since it was listed. Its echo can also be on
	// disk already, behind a message that holds the chat.
	var untold, echo bool
	err := s.db.QueryRow(ctx, `SELECT state='uncertain' AND told=0, EXISTS(SELECT 1 FROM zalo_inbox WHERE login_id=$1 AND chat=$3 AND payload<>'' AND payload LIKE $4)
 FROM zalo_outbox WHERE login_id=$1 AND mxid=$2`, j.login, j.mxid, j.chat, `%"CliMsgID":"`+j.clientID+`"%`).Scan(&untold, &echo)
	if err != nil || !untold || echo {
		return err
	}
	key, err := c.portalKey(j.chat)
	if err != nil {
		return err
	}
	portal, err := c.login.Bridge.GetExistingPortalByKey(ctx, key)
	if err != nil {
		return err
	}
	if portal != nil && portal.MXID == id.RoomID(j.room) {
		if !j.isCaption() {
			c.sendJobStatus(ctx, j, errSendUnknown)
		} else if !c.captionNotice(ctx, j, captionUnconfirmed) {
			return nil
		}
		c.login.Log.Info().Str("event_type", string(event.MessageType(j.kind))).Msg("Told Beeper about an unconfirmed Zalo message")
	}
	return s.markTold(ctx, j)
}
