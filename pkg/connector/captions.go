// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// Zalo's file request has no caption, so the caption follows as a text with an
// outbox row of its own. Both rows are written together. The caption is 'held'
// until Zalo has accepted the file. A held row does not block the chat.
const captionSuffix = "#caption"

const (
	captionUnconfirmed = "Your attachment is on Zalo, but Zalo didn't confirm its caption. Check the chat in Zalo before you send the text again."
	captionConfirmed   = "Zalo has now confirmed the caption of your attachment. You don't need to send it again."
	captionNotRecalled = "You deleted an attachment in Beeper. It was recalled, but its caption may still be on Zalo. Check the chat in Zalo."
)

func (j *outgoingJob) isCaption() bool { return strings.HasSuffix(j.mxid, captionSuffix) }

// separateCaption returns the caption that kind can't carry itself.
func separateCaption(content *event.MessageEventContent, kind zalolib.SendKind) string {
	if kind == zalolib.SendPhoto || kind == zalolib.SendSticker {
		return ""
	}
	caption := content.GetCaption()
	if strings.TrimSpace(caption) == "" {
		return ""
	}
	return caption
}

func (c *ZaloClient) captionJob(ctx context.Context, msg *bridgev2.MatrixMessage) *outgoingJob {
	request, err := matrixMediaRequest(msg.Content, string(msg.Portal.ID))
	if err != nil {
		return nil
	}
	text := separateCaption(msg.Content, request.Kind)
	if text == "" {
		return nil
	}
	asText := *msg
	asText.Content = &event.MessageEventContent{MsgType: event.MsgText, Body: text, Format: msg.Content.Format, FormattedBody: msg.Content.FormattedBody, Mentions: msg.Content.Mentions}
	body, mentions := c.outgoingMentions(ctx, &asText)
	return &outgoingJob{
		login: string(c.login.ID), mxid: string(msg.Event.ID) + captionSuffix, chat: string(msg.Portal.ID), room: string(msg.Event.RoomID),
		sender: string(msg.Event.Sender), kind: string(event.MsgText), body: body, mentions: encodeMentions(mentions),
	}
}

func (s *deliveryStore) holdCaption(ctx context.Context, j *outgoingJob) error {
	_, err := s.db.Exec(ctx, `INSERT INTO zalo_outbox(login_id,mxid,chat,room,sender,txn,client_id,kind,body,state,mentions)
 VALUES ($1,$2,$3,$4,$5,'',$6,$7,$8,'held',$9)`, j.login, j.mxid, j.chat, j.room, j.sender, nextClientID(), j.kind, j.body, j.mentions)
	return err
}

func (s *deliveryStore) releaseCaption(ctx context.Context, login, mxid string) error {
	_, err := s.db.Exec(ctx, "UPDATE zalo_outbox SET state='queued' WHERE login_id=$1 AND mxid=$2 AND state='held'", login, mxid+captionSuffix)
	return err
}

// dropCaption cancels a caption that was certainly not sent.
func (s *deliveryStore) dropCaption(ctx context.Context, login, mxid string) (bool, error) {
	res, err := s.db.Exec(ctx, "UPDATE zalo_outbox SET state='rejected',body='',mentions='' WHERE login_id=$1 AND mxid=$2 AND state IN ('held','queued')", login, mxid+captionSuffix)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *deliveryStore) captionRow(ctx context.Context, login, mxid string) (*outgoingJob, error) {
	var j outgoingJob
	err := j.scan(s.db.QueryRow(ctx, "SELECT "+sendColumns+" FROM zalo_outbox WHERE login_id=$1 AND mxid=$2", login, mxid))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &j, err
}

// submitCaption sends the caption right after its file. The caller holds the
// chat's lock. Whatever fails here stays in the outbox for the worker.
func (c *ZaloClient) submitCaption(ctx context.Context, sender identifiedTextSender, mxid string) {
	j, err := c.connector.delivery.captionRow(ctx, c.loginID(), mxid)
	if err != nil || j == nil {
		if err != nil {
			c.login.Log.Err(err).Msg("Failed to read a queued Zalo caption")
		}
		return
	}
	if j.state == "queued" {
		if _, err = c.submit(ctx, sender, j); errors.Is(err, errSendUnknown) {
			c.captionUnknown(ctx, j)
		} else {
			c.tellRefused(ctx, j, err)
		}
	}
	if j.state == "accepted" && c.login.Bridge != nil {
		if err = c.finishSend(ctx, j); err != nil {
			c.login.Log.Warn().Err(err).Msg("Failed to close a sent Zalo caption, trying again later")
		}
	}
}

// captionUnknown tells the user, or leaves that to tellUnconfirmed.
func (c *ZaloClient) captionUnknown(ctx context.Context, j *outgoingJob) {
	if !c.captionNotice(ctx, j, captionUnconfirmed) {
		c.echoes.restart()
	} else if err := c.connector.delivery.markTold(context.WithoutCancel(ctx), j); err != nil {
		c.login.Log.Err(err).Msg("Failed to record an unconfirmed Zalo caption")
	}
}

// captionNotice reports whether Beeper has the notice. Sending the same one
// again repeats its transaction ID.
func (c *ZaloClient) captionNotice(ctx context.Context, j *outgoingJob, text string) bool {
	if c.login.Bridge == nil || c.login.Bridge.Bot == nil {
		return false
	}
	content := &event.Content{Parsed: &event.MessageEventContent{MsgType: event.MsgNotice, Body: text}}
	extra := &bridgev2.MatrixSendExtra{TransactionID: steadyTxnID("notice", j.room, j.login, j.mxid, text)}
	if _, err := c.login.Bridge.Bot.SendMessage(context.WithoutCancel(ctx), id.RoomID(j.room), event.EventMessage, content, extra); err != nil {
		c.login.Log.Warn().Err(err).Msg("Failed to send caption notice")
		return false
	}
	return true
}

// recallCaption removes the caption of an attachment that was just recalled.
// Beeper shows both as one message.
func (c *ZaloClient) recallCaption(ctx context.Context, target *database.Message) {
	if target == nil || target.MXID == "" {
		return
	}
	s, login := c.connector.delivery, c.loginID()
	lock := c.outgoingLock(string(target.Room.ID))
	lock.Lock()
	defer lock.Unlock()
	dropped, err := s.dropCaption(ctx, login, string(target.MXID))
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to cancel a Zalo caption")
	} else if dropped {
		return
	}
	j, err := s.captionRow(ctx, login, string(target.MXID)+captionSuffix)
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to read a sent Zalo caption")
		return
	}
	if j == nil || j.state == "rejected" || networkid.PortalID(j.chat) != target.Room.ID {
		return
	}
	sender, ok := c.session.(recallSender)
	if !ok || j.remote == "" {
		c.captionNotice(ctx, j, captionNotRecalled)
		return
	}
	recall := zalolib.LiveRecall{MsgID: j.remote, CliMsgID: j.clientID, SenderUID: string(c.remoteUserID)}
	if err = sender.recallMessage(ctx, j.chat, recall, nextClientID()); err != nil {
		c.login.Log.Warn().Err(err).Msg("Failed to recall a Zalo caption")
		c.captionNotice(ctx, j, captionNotRecalled)
		return
	}
	ctx = context.WithoutCancel(ctx)
	if err = s.db.DoTxn(ctx, nil, func(ctx context.Context) error { return saveRecall(ctx, s.db, login, j.chat, recall, true) }); err != nil {
		c.login.Log.Err(err).Msg("Failed to record a recalled Zalo caption")
	}
}
