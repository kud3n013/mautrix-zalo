// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

const (
	defaultReactionHost = "https://reaction.chat.zalo.me"
	// Both values are what the web client sends for a text message. Clients send
	// 5 for a sticker, but the bridge doesn't store the kind of older messages.
	// Zalo matches the target by its two ids.
	reactionSource  = 6
	reactionMsgType = 1
	// reactionBusy is the only error code the web client retries.
	reactionBusy = 112
	// reactionTargetWait is how long a reaction waits for its message to reach
	// Matrix. An older one points at a message that was never bridged.
	reactionTargetWait = 10 * time.Minute
	reactionBaseline   = zalolib.ReactionIDPrefix + "baseline"
	maxSentReactions   = 512
)

var (
	errReactionUnsupported = bridgev2.WrapErrorInStatus(fmt.Errorf("Zalo only supports these reactions: %s", strings.Join(zalolib.SupportedReactions(), " "))).
				WithIsCertain(true).WithErrorAsMessage().WithErrorReason(event.MessageStatusUnsupported)
	errReactionNoTarget = bridgev2.WrapErrorInStatus(errors.New("this message has no Zalo client ID, so it can't be reacted to")).
				WithIsCertain(true).WithErrorAsMessage().WithErrorReason(event.MessageStatusUnsupported)

	reactionRetryDelay = time.Second
)

// outgoingReaction is one react_list entry.
type outgoingReaction struct {
	Icon     string
	Type     int64
	ClientID string
}

type reactionSender interface {
	sendReactions(ctx context.Context, chatID string, target zalolib.ReactionTarget, reactions []outgoingReaction) error
}

func (c *ZaloClient) PreHandleMatrixReaction(_ context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	if c == nil || c.remoteUserID == "" {
		return bridgev2.MatrixReactionPreResponse{}, ErrNotImplemented
	}
	reaction, ok := zalolib.ReactionForEmoji(msg.Content.RelatesTo.Key)
	if !ok {
		return bridgev2.MatrixReactionPreResponse{}, errReactionUnsupported
	}
	// Both sides allow several different reactions per person, so each one is
	// stored under its own id.
	return bridgev2.MatrixReactionPreResponse{SenderID: c.remoteUserID, EmojiID: networkid.EmojiID(reaction.Icon), Emoji: reaction.Emoji}, nil
}

func (c *ZaloClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	reaction, ok := zalolib.ReactionForEmoji(msg.PreHandleResp.Emoji)
	if !ok {
		return nil, errReactionUnsupported
	}
	return &database.Reaction{}, c.sendReactions(ctx, msg.Portal, msg.TargetMessage.ID, []outgoingReaction{{Icon: reaction.Icon, Type: reaction.Type}})
}

// HandleMatrixReactionRemove removes one reaction. Zalo can only clear all of
// a person's reactions, so the others are added back in the same request.
func (c *ZaloClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	if c == nil || c.login == nil || c.login.Bridge == nil {
		return ErrNotImplemented
	}
	old := msg.TargetReaction
	all, err := c.login.Bridge.DB.Reaction.GetAllToMessageBySender(ctx, old.Room.Receiver, old.MessageID, old.SenderID)
	if err != nil {
		return err
	}
	return c.sendReactions(ctx, msg.Portal, old.MessageID, removeReaction(all, old.EmojiID))
}

func removeReaction(all []*database.Reaction, removed networkid.EmojiID) []outgoingReaction {
	list := []outgoingReaction{{Type: zalolib.ReactionRemove}}
	// The query returns the newest first.
	for _, other := range slices.Backward(all) {
		if other.EmojiID == removed {
			continue
		}
		if reaction, ok := zalolib.ReactionForIcon(string(other.EmojiID)); ok {
			list = append(list, outgoingReaction{Icon: reaction.Icon, Type: reaction.Type})
		}
	}
	return list
}

// upgradeReactions gives reactions stored by the one-per-person version their
// own ids, so they aren't added a second time.
func upgradeReactions(ctx context.Context, db *dbutil.Database) error {
	for _, emoji := range zalolib.SupportedReactions() {
		reaction, _ := zalolib.ReactionForEmoji(emoji)
		if _, err := db.Exec(ctx, "UPDATE reaction SET emoji_id=$1, emoji='' WHERE emoji_id='' AND emoji=$2", reaction.Icon, emoji); err != nil {
			return err
		}
	}
	return nil
}

func (c *ZaloClient) sendReactions(ctx context.Context, portal *bridgev2.Portal, message networkid.MessageID, list []outgoingReaction) error {
	if c == nil || c.login == nil || c.connector == nil || c.connector.delivery == nil {
		return ErrNotImplemented
	}
	sender, ok := c.session.(reactionSender)
	if !ok {
		return ErrNotImplemented
	}
	chat, remoteID, err := ParseMessageID(message)
	if err != nil {
		return err
	}
	if portal == nil || portal.Portal == nil || portal.ID != chat {
		return errors.New("zalo: reaction target is in another chat")
	}
	target, err := c.connector.delivery.reactionTarget(ctx, string(c.login.ID), string(chat), remoteID)
	if err != nil {
		return err
	}
	// Register before sending: the echo can arrive before the response.
	for i := range list {
		list[i].ClientID = nextClientID()
		c.sentReactions.add(list[i].ClientID)
	}
	if err = sender.sendReactions(ctx, string(chat), target, list); err != nil {
		for _, r := range list {
			c.sentReactions.remove(r.ClientID)
		}
	}
	return err
}

// reactionTarget finds both ids Zalo needs. Other devices match a reaction by
// them, so a missing client id is an error rather than a guess.
func (s *deliveryStore) reactionTarget(ctx context.Context, login, chat, remoteID string) (zalolib.ReactionTarget, error) {
	var client, server string
	err := s.db.QueryRow(ctx, `SELECT client_id,server_id FROM zalo_message_alias
 WHERE login_id=$1 AND chat=$2 AND (canonical=$3 OR server_id=$3) ORDER BY server_id='' LIMIT 1`, login, chat, remoteID).Scan(&client, &server)
	if errors.Is(err, sql.ErrNoRows) {
		// A message just sent from Matrix has no alias until its echo arrives.
		server = remoteID
		err = s.db.QueryRow(ctx, "SELECT CAST(client_id AS TEXT) FROM zalo_outbox WHERE login_id=$1 AND chat=$2 AND remote_id=$3", login, chat, remoteID).Scan(&client)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return zalolib.ReactionTarget{}, errReactionNoTarget
	} else if err != nil {
		return zalolib.ReactionTarget{}, err
	}
	if n, err := strconv.ParseUint(client, 10, 63); err != nil || n == 0 {
		return zalolib.ReactionTarget{}, errReactionNoTarget
	}
	return zalolib.ReactionTarget{MsgID: server, CliMsgID: client}, nil
}

// sendReactions follows sendReactionMessage in the web client (commands 12410
// and 12411). Repeating a request with the same client ids is safe.
func (s *liveSession) sendReactions(ctx context.Context, chatID string, target zalolib.ReactionTarget, reactions []outgoingReaction) error {
	type wireTarget struct {
		MsgID    string      `json:"gMsgID"`
		CliMsgID json.Number `json:"cMsgID"`
		MsgType  int         `json:"msgType"`
	}
	list := make([]map[string]any, 0, len(reactions))
	for _, r := range reactions {
		message, err := json.Marshal(map[string]any{
			"rMsg":  []wireTarget{{target.MsgID, json.Number(target.CliMsgID), reactionMsgType}},
			"rIcon": r.Icon, "rType": r.Type, "source": reactionSource,
		})
		if err != nil {
			return err
		}
		list = append(list, map[string]any{"message": string(message), "clientId": json.Number(r.ClientID)})
	}
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.Reaction, defaultReactionHost)
	imei := s.meta.IMEI
	s.mu.RUnlock()
	path := "/api/message/reaction"
	payload := map[string]any{"react_list": list}
	if zalolib.IsGroupConversationID(chatID) {
		path = "/api/group/reaction"
		payload["grid"] = strings.TrimPrefix(chatID, zalolib.GroupIDPrefix)
		payload["imei"] = imei
	} else {
		payload["toid"] = chatID
	}
	for attempt := 0; ; attempt++ {
		response, err := s.encryptedRequest(ctx, "POST", host, path, payload)
		var timeout net.Error
		retry := errors.As(err, &timeout) && timeout.Timeout()
		if err == nil {
			code := responseCode(response)
			if code == 0 {
				return nil
			}
			retry = code == reactionBusy
			err = fmt.Errorf("zalo: reaction error %d: %s", code, responseMessage(response))
		}
		if !retry || attempt > 0 || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(reactionRetryDelay):
		}
	}
}

// saveReactions adds reactions to the durable inbox. The first call records
// when reactions were enabled. Anything older is marked as handled, so turning
// the feature on doesn't replay reactions from past conversations.
func (c *ZaloClient) saveReactions(ctx context.Context, msgs []zalolib.LiveMessage) error {
	db, login := c.connector.delivery.db, string(c.login.ID)
	const insert = "INSERT INTO zalo_inbox(login_id,chat,mid,ts,payload) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING"
	return db.DoTxn(ctx, nil, func(ctx context.Context) error {
		if _, err := db.Exec(ctx, insert, login, "", reactionBaseline, time.Now().UnixMilli(), ""); err != nil {
			return err
		}
		var since int64
		if err := db.QueryRow(ctx, "SELECT ts FROM zalo_inbox WHERE login_id=$1 AND chat='' AND mid=$2", login, reactionBaseline).Scan(&since); err != nil {
			return err
		}
		for _, m := range msgs {
			if !validOpaqueID(m.ConversationID) || !validOpaqueID(m.ID()) || (!m.FromSelf && !validOpaqueID(m.SenderUID)) {
				continue
			}
			payload := ""
			if m.TimestampMillis == 0 || m.TimestampMillis >= since {
				raw, err := json.Marshal(m)
				if err != nil {
					return err
				}
				payload = string(raw)
			}
			if _, err := db.Exec(ctx, insert, login, m.ConversationID, m.ID(), m.TimestampMillis, payload); err != nil {
				return err
			}
		}
		return nil
	})
}

var errReactionTargetPending = errors.New("zalo: reaction target is not on Matrix yet")

// dispatchReaction queues one stored reaction. An error keeps it in the inbox.
func (c *ZaloClient) dispatchReaction(ctx context.Context, m zalolib.LiveMessage) error {
	if m.Reaction == nil || (m.FromSelf && c.sentReactions.has(m.CliMsgID)) {
		return nil
	}
	key, err := c.portalKey(m.ConversationID)
	if err != nil {
		return err
	}
	var events []bridgev2.RemoteEvent
	for _, target := range m.Reaction.Targets {
		id, err := c.bridgedReactionTarget(ctx, key, target)
		if err != nil {
			return err
		}
		if id == "" {
			if time.Since(unixMillis(m.TimestampMillis)) < reactionTargetWait {
				return errReactionTargetPending
			}
			// The inbox may have been holding the message for longer than that.
			if waiting, err := c.reactionTargetWaiting(ctx, key, target); err != nil {
				return err
			} else if waiting {
				return errReactionTargetPending
			}
			continue
		}
		evt, err := c.reactionEvent(m, id)
		if err != nil {
			return err
		}
		events = append(events, evt)
	}
	for _, evt := range events {
		if r := c.login.QueueRemoteEvent(evt); !r.Success || r.Ignored {
			return errors.New("reaction rejected")
		}
	}
	return nil
}

// reactionCandidates lists the ids that the message a reaction points at can
// have. A message may be stored under an earlier provisional identity.
func (c *ZaloClient) reactionCandidates(ctx context.Context, key networkid.PortalKey, target zalolib.ReactionTarget) ([]string, error) {
	candidates := []string{target.MsgID}
	rows, err := c.connector.delivery.db.Query(ctx, `SELECT canonical FROM zalo_message_alias
 WHERE login_id=$1 AND chat=$2 AND (($3<>'' AND server_id=$3) OR ($3='' AND client_id=$4))`, string(c.login.ID), string(key.ID), target.MsgID, target.CliMsgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	aliases := 0
	for rows.Next() {
		var canonical string
		if err = rows.Scan(&canonical); err != nil {
			return nil, err
		}
		candidates = append(candidates, canonical)
		aliases++
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	// Client ids are per device. Two senders can share one, so don't guess.
	if target.MsgID == "" && aliases != 1 {
		return nil, nil
	}
	return candidates, nil
}

func (c *ZaloClient) reactionTargetWaiting(ctx context.Context, key networkid.PortalKey, target zalolib.ReactionTarget) (bool, error) {
	candidates, err := c.reactionCandidates(ctx, key, target)
	for _, candidate := range candidates {
		if waiting, err := c.connector.delivery.waitingInInbox(ctx, c.loginID(), string(key.ID), candidate); err != nil || waiting {
			return waiting, err
		}
	}
	return false, err
}

// bridgedReactionTarget returns the bridged message a reaction points at, or
// an empty id.
func (c *ZaloClient) bridgedReactionTarget(ctx context.Context, key networkid.PortalKey, target zalolib.ReactionTarget) (networkid.MessageID, error) {
	candidates, err := c.reactionCandidates(ctx, key, target)
	if err != nil {
		return "", err
	}
	for _, candidate := range candidates {
		id, err := MakeMessageID(key.ID, candidate)
		if err != nil {
			continue
		}
		part, err := c.login.Bridge.DB.Message.GetFirstPartByID(ctx, key.Receiver, id)
		if err != nil {
			return "", err
		}
		if part != nil && part.MXID != "" && !part.HasFakeMXID() && part.Room == key {
			return id, nil
		}
	}
	return "", nil
}
