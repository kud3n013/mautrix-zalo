// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

// zalo_recall remembers every recalled message, so that a late copy from the
// inbox or the phone history isn't bridged. applied is set once nothing is
// left to remove from Matrix. only_me marks a message that the user deleted
// for themselves: it is kept out in the same way, but it was not recalled.
const recallSchema = `CREATE TABLE IF NOT EXISTS zalo_recall (
 login_id TEXT NOT NULL, chat TEXT NOT NULL, server_id TEXT NOT NULL,
 sender TEXT NOT NULL, client_id TEXT NOT NULL, seen BIGINT NOT NULL,
 applied BOOLEAN NOT NULL DEFAULT false, only_me BOOLEAN NOT NULL DEFAULT false,
 PRIMARY KEY(login_id,chat,server_id,sender,client_id))`

const (
	// recallTargetWait is how long a recall waits for a message that is not on
	// Matrix. A copy can still be on its way there in a history page or an
	// attachment transfer.
	recallTargetWait = 30 * time.Minute
	// recallUnsupportedByPeer is the only recall error the web client names.
	recallUnsupportedByPeer = 211
)

func recallError(text string, certain bool) error {
	return bridgev2.WrapErrorInStatus(errors.New(text)).WithStatus(event.MessageStatusFail).
		WithIsCertain(certain).WithErrorAsMessage().WithErrorReason(event.MessageStatusNetworkError)
}

var (
	errRecallNotOwn   = bridgev2.WrapErrorInStatus(errors.New("Zalo only lets you recall your own messages")).WithStatus(event.MessageStatusFail).WithIsCertain(true).WithErrorAsMessage().WithErrorReason(event.MessageStatusUnsupported)
	errRecallNoTarget = bridgev2.WrapErrorInStatus(errors.New("the bridge doesn't have the Zalo IDs needed to recall this message")).WithStatus(event.MessageStatusFail).WithIsCertain(true).WithErrorAsMessage().WithErrorReason(event.MessageStatusUnsupported)
	errRecallOldPeer  = recallError("Zalo refused the recall because the recipient's Zalo version doesn't support it", true)
	errRecallNotSent  = recallError("the recall could not be sent to Zalo", true)
	errRecallUnknown  = recallError("Zalo didn't confirm the recall, so it may or may not have worked", false)
)

func recallRefused(code int64) error {
	return recallError(fmt.Sprintf("Zalo refused the recall (error %d). The time limit for recalling this message may have passed", code), true)
}

// recallIdentity is what is known about a message that may have been recalled.
// serverID may be empty or, as in the phone history, a copy of the client id.
type recallIdentity struct {
	chat, sender, clientID, serverID string
}

func liveIdentity(m zalolib.LiveMessage) recallIdentity {
	return recallIdentity{m.ConversationID, m.SenderUID, m.CliMsgID, m.MsgID}
}

// saveRecall runs inside the caller's transaction. The stored phone copy goes
// too: backfill imports every stored row that has no Matrix message.
func saveRecall(ctx context.Context, db *dbutil.Database, login, chat string, r zalolib.LiveRecall, applied bool) error {
	if _, err := db.Exec(ctx, `INSERT INTO zalo_recall(login_id,chat,server_id,sender,client_id,seen,applied,only_me)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(login_id,chat,server_id,sender,client_id)
 DO UPDATE SET applied=zalo_recall.applied OR excluded.applied, only_me=zalo_recall.only_me AND excluded.only_me`,
		login, chat, r.MsgID, r.SenderUID, r.CliMsgID, time.Now().UnixMilli(), applied, r.OnlyForMe); err != nil {
		return err
	}
	ids, err := recallCandidates(ctx, db, login, chat, r)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err = db.Exec(ctx, "DELETE FROM zalo_phone_history WHERE login_id=$1 AND chat_id=$2 AND msg_id=$3", login, chat, id); err != nil {
			return err
		}
	}
	return nil
}

// recallCandidates lists the ids the recalled message may be stored under. The
// server id decides. A client id is unique only per sender, and counts only
// while the recall or the stored message has no server id to compare.
func recallCandidates(ctx context.Context, db *dbutil.Database, login, chat string, r zalolib.LiveRecall) ([]string, error) {
	var ids []string
	if r.MsgID != "" {
		ids = append(ids, r.MsgID)
	}
	rows, err := db.Query(ctx, `SELECT canonical FROM zalo_message_alias WHERE login_id=$1 AND chat=$2 AND
 (($3<>'' AND server_id=$3) OR ($4<>'' AND $5<>'' AND sender=$4 AND client_id=$5 AND ($3='' OR server_id='')))`, login, chat, r.MsgID, r.SenderUID, r.CliMsgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != r.MsgID {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

type recallState struct {
	// found covers both kinds of removal, everyone only a recall.
	found, applied, everyone bool
	seen                     time.Time
}

// recalled reports whether a message was removed, using the same matching
// rules as recallCandidates. A copy without a server id may have been stored
// with one before.
func recalled(ctx context.Context, db *dbutil.Database, login string, m recallIdentity) (recallState, error) {
	server := m.serverID
	if server == m.clientID {
		server = ""
	}
	var count, applied, everyone, seen int64
	err := db.QueryRow(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN applied THEN 1 ELSE 0 END),0),
 COALESCE(SUM(CASE WHEN only_me THEN 0 ELSE 1 END),0),COALESCE(MIN(seen),0)
 FROM zalo_recall WHERE login_id=$1 AND chat=$2 AND
 (($3<>'' AND server_id=$3) OR ($4<>'' AND $5<>'' AND sender=$4 AND client_id=$5 AND ($3='' OR server_id=''))
 OR ($3='' AND server_id<>'' AND server_id=(SELECT a.server_id FROM zalo_message_alias a
  WHERE a.login_id=$1 AND a.chat=$2 AND a.sender=$4 AND a.client_id=$5)))`,
		login, m.chat, server, m.sender, m.clientID).Scan(&count, &applied, &everyone, &seen)
	return recallState{count > 0, applied > 0, everyone > 0, time.UnixMilli(seen)}, err
}

// bridgedRecallTarget returns the Matrix copy of a recalled message, or nil.
func (c *ZaloClient) bridgedRecallTarget(ctx context.Context, key networkid.PortalKey, r zalolib.LiveRecall) (*database.Message, error) {
	ids, err := recallCandidates(ctx, c.connector.delivery.db, string(c.login.ID), string(key.ID), r)
	if err != nil {
		return nil, err
	}
	for _, raw := range ids {
		id, err := MakeMessageID(key.ID, raw)
		if err != nil {
			continue
		}
		part, err := c.login.Bridge.DB.Message.GetFirstPartByID(ctx, key.Receiver, id)
		if err != nil {
			return nil, err
		}
		if part != nil && part.Room == key {
			return part, nil
		}
	}
	return nil, nil
}

// dispatchRecall removes one recalled message from Matrix. It returns without
// an error while the message may still arrive; the inbox lease brings it back.
func (c *ZaloClient) dispatchRecall(ctx context.Context, m zalolib.LiveMessage) error {
	s, login := c.connector.delivery, string(c.login.ID)
	if m.Recall == nil {
		return s.complete(ctx, login, m)
	}
	key, err := c.portalKey(m.ConversationID)
	if err != nil {
		return err
	}
	target, err := c.bridgedRecallTarget(ctx, key, *m.Recall)
	if err != nil {
		return err
	}
	if target == nil {
		state, err := recalled(ctx, s.db, login, recallIdentity{m.ConversationID, m.Recall.SenderUID, m.Recall.CliMsgID, m.Recall.MsgID})
		if err != nil {
			return err
		}
		since := state.seen
		if since.Before(s.opened) {
			// Work that was interrupted by a restart gets the same time again.
			since = s.opened
		}
		if !state.applied && time.Since(since) < recallTargetWait {
			return nil
		}
		c.login.Log.Info().Str("recall_id", m.ID()).Bool("already_applied", state.applied).Msg("Zalo recall has nothing left to remove")
		return s.finishRecall(ctx, login, m)
	}
	evt := recallEvent(m, key, target.ID)
	evt.PostHandleFunc = func(ctx context.Context, _ *bridgev2.Portal) {
		// A failed redaction keeps the mapping and is retried from the inbox.
		if left, err := c.bridgedRecallTarget(ctx, key, *m.Recall); err == nil && left == nil {
			_ = s.finishRecall(ctx, login, m)
		}
	}
	if r := c.login.QueueRemoteEvent(evt); !r.Success {
		return errors.New("recall rejected")
	}
	return nil
}

// recallEvent has no sender on purpose: bridgev2 then redacts as whoever sent
// the message, which also covers a message removed by a group admin. A recall
// leaves the client's deleted marker. A message that the user deleted only for
// themselves is redacted by the bot without one, because Zalo shows none and
// the author did not take the message back.
func recallEvent(m zalolib.LiveMessage, key networkid.PortalKey, target networkid.MessageID) *simplevent.MessageRemove {
	return &simplevent.MessageRemove{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventMessageRemove,
			PortalKey: key,
			Timestamp: liveTime(m.TimestampMillis),
			LogContext: func(log zerolog.Context) zerolog.Context {
				return log.Str("chat_id", m.ConversationID).Str("recall_id", m.ID()).Str("target_id", string(target)).Bool("only_for_me", m.Recall.OnlyForMe)
			},
		},
		TargetMessage:   target,
		OnlyForMe:       m.Recall.OnlyForMe,
		HidePlaceholder: m.Recall.OnlyForMe,
	}
}

func (s *deliveryStore) finishRecall(ctx context.Context, login string, m zalolib.LiveMessage) error {
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		if err := saveRecall(ctx, s.db, login, m.ConversationID, *m.Recall, true); err != nil {
			return err
		}
		return s.complete(ctx, login, m)
	})
}

var _ bridgev2.RedactionHandlingNetworkAPI = (*ZaloClient)(nil)

type recallSender interface {
	recallMessage(ctx context.Context, chatID string, target zalolib.LiveRecall, clientID string) error
}

// HandleMatrixMessageRemove recalls the user's own message on Zalo. Beeper has
// already hidden the message by now, so a failure is also written in the chat.
func (c *ZaloClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	if c == nil || c.login == nil || c.connector == nil || c.connector.delivery == nil || c.remoteUserID == "" {
		return ErrNotImplemented
	}
	err := c.recallOwnMessage(ctx, msg)
	if err != nil {
		c.explainFailedRecall(ctx, msg.Portal, err)
		return err
	}
	c.recallCaption(ctx, msg.TargetMessage)
	return nil
}

func (c *ZaloClient) recallOwnMessage(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	sender, ok := c.session.(recallSender)
	if !ok {
		return ErrNotImplemented
	}
	target := msg.TargetMessage
	if target == nil || msg.Portal == nil || msg.Portal.Portal == nil {
		return errRecallNoTarget
	}
	chat, remoteID, err := ParseMessageID(target.ID)
	if err != nil || chat != msg.Portal.ID || target.Room != msg.Portal.PortalKey {
		return errRecallNoTarget
	}
	if target.SenderID != c.remoteUserID {
		return errRecallNotOwn
	}
	s, login, self := c.connector.delivery, string(c.login.ID), string(c.remoteUserID)
	recall, err := s.ownRecallTarget(ctx, login, string(chat), self, remoteID)
	if err != nil {
		return err
	}
	// The message is already gone on Zalo when its recall came in first. One
	// that was only deleted for this account is still there for the others.
	if state, err := recalled(ctx, s.db, login, recallIdentity{string(chat), self, recall.CliMsgID, recall.MsgID}); err != nil {
		return err
	} else if state.everyone {
		return nil
	}
	if err = sender.recallMessage(ctx, string(chat), recall, nextClientID()); err != nil {
		return err
	}
	// Zalo accepted, so a local error must not be reported as a failed recall.
	ctx = context.WithoutCancel(ctx)
	err = s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		return saveRecall(ctx, s.db, login, string(chat), recall, true)
	})
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to record a recall sent to Zalo")
	}
	return nil
}

// ownRecallTarget finds both ids of a message this account sent. The web
// client always sends both, so a missing one is an error rather than a guess.
func (s *deliveryStore) ownRecallTarget(ctx context.Context, login, chat, self, remoteID string) (zalolib.LiveRecall, error) {
	var client, server string
	err := s.db.QueryRow(ctx, `SELECT client_id,server_id FROM zalo_message_alias
 WHERE login_id=$1 AND chat=$2 AND sender=$3 AND (canonical=$4 OR server_id=$4) ORDER BY server_id='' LIMIT 1`, login, chat, self, remoteID).Scan(&client, &server)
	if errors.Is(err, sql.ErrNoRows) {
		// A message just sent from Matrix has no alias until its echo arrives.
		server = remoteID
		err = s.db.QueryRow(ctx, "SELECT CAST(client_id AS TEXT) FROM zalo_outbox WHERE login_id=$1 AND chat=$2 AND remote_id=$3", login, chat, remoteID).Scan(&client)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return zalolib.LiveRecall{}, errRecallNoTarget
	} else if err != nil {
		return zalolib.LiveRecall{}, err
	}
	for _, id := range []string{client, server} {
		if n, err := strconv.ParseUint(id, 10, 63); err != nil || n == 0 {
			return zalolib.LiveRecall{}, errRecallNoTarget
		}
	}
	return zalolib.LiveRecall{MsgID: server, CliMsgID: client, SenderUID: self}, nil
}

func (c *ZaloClient) explainFailedRecall(ctx context.Context, portal *bridgev2.Portal, cause error) {
	if c.login.Bridge == nil || c.login.Bridge.Bot == nil || portal == nil || portal.Portal == nil || portal.MXID == "" {
		return
	}
	reason := "the bridge hit an internal error"
	var status bridgev2.MessageStatus
	if errors.As(cause, &status) && status.InternalError != nil {
		reason = status.InternalError.Error()
	}
	text := "You deleted a message in Beeper, but it is still on Zalo: " + reason + "."
	if errors.Is(cause, errRecallUnknown) {
		text = "You deleted a message in Beeper, but " + reason + ". Check the chat in Zalo."
	}
	content := &event.Content{Parsed: &event.MessageEventContent{MsgType: event.MsgNotice, Body: text}}
	if _, err := c.login.Bridge.Bot.SendMessage(ctx, portal.MXID, event.EventMessage, content, nil); err != nil {
		c.login.Log.Warn().Err(err).Msg("Failed to send recall notice")
	}
}

// recallMessage follows undoMessage in the web client: command 11281 for a
// direct chat and 11192 for a group. It makes one attempt, because a repeat of
// a recall that did work would come back as a refusal. A refusal is final:
// /api/message/delete and /api/group/deletemsg are other actions, and with
// onlyMe 1 they would hide the message here while the recipient keeps it.
func (s *liveSession) recallMessage(ctx context.Context, chatID string, target zalolib.LiveRecall, clientID string) error {
	payload := map[string]any{"msgId": target.MsgID, "cliMsgIdUndo": target.CliMsgID, "clientId": json.Number(clientID)}
	s.mu.RLock()
	host, path := firstOr(s.meta.ServiceMap.Chat, transport.SMSStaleHost), "/api/message/undo"
	if zalolib.IsGroupConversationID(chatID) {
		host, path = firstOr(s.meta.ServiceMap.Group, ""), "/api/group/undomsg"
		payload["grid"] = strings.TrimPrefix(chatID, zalolib.GroupIDPrefix)
		payload["visibility"] = 0
		payload["imei"] = s.meta.IMEI
	} else {
		payload["toid"] = chatID
	}
	s.mu.RUnlock()
	if host == "" {
		return errRecallNotSent
	}
	response, err := s.encryptedRequest(ctx, "POST", host, path, payload)
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" {
		return errRecallNotSent
	} else if err != nil {
		zerolog.Ctx(ctx).Warn().Str("error", stripQuery(err.Error())).Msg("Zalo recall request failed")
		return errRecallUnknown
	}
	code := responseCode(response)
	if code == 0 {
		code = min(0, number(responseData(response)["status"]))
	}
	switch code {
	case 0:
		return nil
	case recallUnsupportedByPeer:
		return errRecallOldPeer
	default:
		return recallRefused(code)
	}
}

// liveRecallEvents serves a session without the durable inbox. It has no
// record of older messages, so it acts only on an exact server id.
func (c *ZaloClient) liveRecallEvents(m zalolib.LiveMessage) ([]bridgev2.RemoteEvent, error) {
	if m.Recall == nil || m.Recall.MsgID == "" {
		return nil, nil
	}
	key, err := c.portalKey(m.ConversationID)
	if err != nil {
		return nil, err
	}
	id, err := MakeMessageID(key.ID, m.Recall.MsgID)
	if err != nil {
		return nil, err
	}
	return []bridgev2.RemoteEvent{recallEvent(m, key, id)}, nil
}
