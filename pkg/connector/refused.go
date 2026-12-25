// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

// sendRefused is Zalo's own answer that it did not take a text. Without any
// answer, the text may have arrived.
type sendRefused struct{ code int64 }

func (e sendRefused) Error() string { return fmt.Sprintf("zalo: send error %d", e.code) }

// refusedReasons has the codes that the web client explains.
var refusedReasons = map[int64]string{
	119: "This person isn't accepting messages right now.",
	120: "Zalo doesn't let you write to strangers right now.",
	121: "Zalo doesn't allow this text in a message to a stranger.",
	122: "This person blocks messages from strangers.",
	123: "Zalo doesn't allow this text.",
	124: "This person hasn't accepted your friend request.",
	125: "This person isn't accepting messages right now.",
	126: "This person's account has been deactivated.",
	127: "This person can't receive messages from you.",
	128: "Zalo doesn't allow this text.",
	129: "Zalo doesn't allow this text.",
	130: "Zalo doesn't allow this text.",
	161: "This group doesn't exist anymore.",
	164: "You are no longer in this group.",
	166: "You aren't allowed to write here.",
	243: "Zalo doesn't let you send links to strangers.",
}

func (e sendRefused) text() string {
	reason := refusedReasons[e.code]
	if reason == "" {
		reason = "Zalo refused this message."
	}
	if e.code == 0 {
		return reason + " It was not sent."
	}
	return fmt.Sprintf("%s It was not sent (Zalo error %d).", reason, e.code)
}

func (e sendRefused) status() bridgev2.MessageStatus {
	return bridgev2.WrapErrorInStatus(e).WithStatus(event.MessageStatusFail).WithIsCertain(true).WithMessage(e.text())
}

// tellRefused reports a text that the worker sent, or the caption of a file.
// Beeper sees no event for a caption, so that needs a notice.
func (c *ZaloClient) tellRefused(ctx context.Context, j *outgoingJob, err error) bool {
	var refused sendRefused
	if !errors.As(err, &refused) {
		return false
	}
	if j.isCaption() {
		c.login.Log.Warn().Int64("code", refused.code).Msg("Zalo refused a caption")
		c.captionNotice(ctx, j, "Your attachment is on Zalo, but not its caption. "+refused.text())
	} else {
		c.login.Log.Warn().Int64("code", refused.code).Msg("Zalo refused a queued message")
		c.sendJobStatus(ctx, j, refused.status())
	}
	return true
}

// reject closes a job that Zalo certainly does not have, so that the next one
// can go out, and forgets its content.
func (s *deliveryStore) reject(ctx context.Context, j *outgoingJob) error {
	err := s.db.DoTxn(context.WithoutCancel(ctx), nil, func(ctx context.Context) error {
		res, err := s.db.Exec(ctx, "UPDATE zalo_outbox SET state='rejected',body='',quote='',mentions='' WHERE login_id=$1 AND mxid=$2 AND state=$3", j.login, j.mxid, j.state)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errSendUnknown
		}
		_, err = s.dropCaption(ctx, j.login, j.mxid)
		return err
	})
	if err == nil {
		j.state, j.body, j.quote, j.mentions = "rejected", "", "", ""
	}
	return err
}
