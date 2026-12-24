// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// maxQuotePreview bounds the copy of a message that a reply carries.
const maxQuotePreview = 500

// quoteUnknown is the preview of a message whose content is not stored.
const quoteUnknown = "[Tin nhắn]"

// outgoingQuote identifies the message that a Beeper reply refers to. Zalo
// accepts a wrong id without an error and then shows an ordinary message.
type outgoingQuote struct {
	Owner     string `json:"owner"`
	MsgID     string `json:"msg_id"`
	CliMsgID  string `json:"cli_msg_id"`
	Timestamp int64  `json:"ts"`
	Text      string `json:"text"`
}

// apply follows sendQuoteMessage and sendGroupQuoteMessage in the web client
// (commands 11771 and 11197). Every quote is sent as type 1, a text preview:
// phones find the original by its ids.
func (q *outgoingQuote) apply(payload map[string]any, group bool) string {
	payload["qmsgOwner"] = q.Owner
	payload["qmsgId"] = json.Number(q.MsgID)
	payload["qmsgCliId"] = json.Number(q.CliMsgID)
	payload["qmsgType"] = 1
	payload["qmsgTs"] = q.Timestamp
	payload["qmsg"] = q.Text
	payload["ttl"] = 0
	if group {
		payload["language"] = "vi"
		return "/api/group/quote"
	}
	return "/api/message/quote"
}

type richTextSender interface {
	sendRichTextID(context.Context, string, string, string, *outgoingQuote, []zalolib.Mention) (RemoteMessage, error)
}

func sendJobText(ctx context.Context, sender identifiedTextSender, j *outgoingJob) (RemoteMessage, error) {
	if rich, ok := sender.(richTextSender); ok && (j.quote != "" || j.mentions != "") {
		var quote *outgoingQuote
		if j.quote != "" && json.Unmarshal([]byte(j.quote), &quote) != nil {
			quote = nil
		}
		return rich.sendRichTextID(ctx, j.chat, j.body, j.clientID, quote, decodeMentions(j.mentions))
	}
	return sender.sendTextID(ctx, j.chat, j.body, j.clientID)
}

// encodeOutgoingQuote returns the quote to store with a reply. The text still
// matters when the original can't be quoted, so it is then sent without one.
func (c *ZaloClient) encodeOutgoingQuote(ctx context.Context, msg *bridgev2.MatrixMessage) string {
	log := zerolog.Ctx(ctx)
	if msg.Content.MsgType != event.MsgText {
		log.Debug().Msg("Zalo can only quote with text, sending the attachment without the reply")
		return ""
	}
	quote, err := c.outgoingQuote(ctx, msg)
	if err == nil {
		var raw []byte
		if raw, err = json.Marshal(quote); err == nil {
			return string(raw)
		}
	}
	log.Warn().Err(err).Msg("Can't quote this message on Zalo, sending the text without the reply")
	return ""
}

func (c *ZaloClient) outgoingQuote(ctx context.Context, msg *bridgev2.MatrixMessage) (*outgoingQuote, error) {
	chat, remoteID, err := ParseMessageID(msg.ReplyTo.ID)
	if err != nil {
		return nil, err
	}
	if chat != msg.Portal.ID {
		return nil, errors.New("zalo: quoted message is in another chat")
	}
	target, err := c.connector.delivery.reactionTarget(ctx, c.loginID(), string(chat), remoteID)
	if errors.Is(err, errReactionNoTarget) {
		target = zalolib.ReactionTarget{MsgID: remoteID, CliMsgID: remoteID}
	} else if err != nil {
		return nil, err
	}
	if n, err := strconv.ParseUint(target.MsgID, 10, 64); err != nil || n == 0 {
		return nil, errors.New("zalo: quoted message has no server id")
	}
	owner := string(msg.ReplyTo.SenderID)
	if owner == "" || owner == zalolib.SelfUID {
		return nil, errors.New("zalo: quoted message has no sender")
	}
	text, err := c.history().quotePreview(ctx, c.loginID(), string(chat), remoteID)
	if err != nil {
		return nil, err
	}
	if meta, ok := msg.ReplyTo.Metadata.(*MessageMetadata); ok && text == "" && meta != nil {
		text = meta.Preview
	}
	if text == "" {
		text = quoteUnknown
	}
	return &outgoingQuote{Owner: owner, MsgID: target.MsgID, CliMsgID: target.CliMsgID, Timestamp: msg.ReplyTo.Timestamp.UnixMilli(), Text: text}, nil
}

func (h *historyStore) quotePreview(ctx context.Context, login, chat, msgID string) (string, error) {
	if h == nil {
		return "", nil
	}
	var kind, text, file string
	err := h.db.QueryRow(ctx, "SELECT kind,text,file_name FROM zalo_phone_history WHERE login_id=$1 AND chat_id=$2 AND msg_id=$3", login, chat, msgID).Scan(&kind, &text, &file)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return quotePreview(zalolib.LiveKind(kind), text, file), nil
}

// quotePreview describes a message in one string. The labels are the ones
// Zalo's Vietnamese clients use, because the other person sees them.
func quotePreview(kind zalolib.LiveKind, text, file string) string {
	switch kind {
	case zalolib.LiveKindPhoto, zalolib.LiveKindDoodle:
		return "[Hình ảnh]"
	case zalolib.LiveKindGIF:
		return "[GIF]"
	case zalolib.LiveKindVideo:
		return "[Video]"
	case zalolib.LiveKindVoice:
		return "[Tin nhắn thoại]"
	case zalolib.LiveKindSticker:
		return "[Sticker]"
	case zalolib.LiveKindLocation:
		return clipPreview(strings.TrimSpace("[Vị trí] " + text))
	case zalolib.LiveKindFile:
		return clipPreview(strings.TrimSpace("[Tập tin] " + file))
	}
	if text = strings.TrimSpace(text); text == "" {
		return quoteUnknown
	}
	return clipPreview(text)
}

func clipPreview(text string) string {
	if runes := []rune(text); len(runes) > maxQuotePreview {
		return string(runes[:maxQuotePreview]) + "…"
	}
	return text
}

func liveQuotePreview(msg zalolib.LiveMessage) string {
	file := ""
	if msg.Media != nil {
		file = msg.Media.Title
	}
	if msg.Location != nil {
		return quotePreview(msg.Kind, msg.Location.Description, "")
	}
	return quotePreview(msg.Kind, msg.Text, file)
}

func matrixQuotePreview(content *event.MessageEventContent) string {
	kind := zalolib.LiveKindText
	switch content.GetCapMsgType() {
	case event.MsgImage:
		kind = zalolib.LiveKindPhoto
	case event.CapMsgSticker:
		kind = zalolib.LiveKindSticker
	case event.CapMsgVoice:
		kind = zalolib.LiveKindVoice
	case event.MsgVideo:
		kind = zalolib.LiveKindVideo
	case event.MsgFile, event.MsgAudio, event.CapMsgGIF:
		kind = zalolib.LiveKindFile
	}
	return quotePreview(kind, content.Body, content.GetFileName())
}

// linkLiveQuote runs in the portal's own event loop, after the messages that
// were queued earlier, so a quote in a quick exchange finds its target.
func (c *ZaloClient) linkLiveQuote(ctx context.Context, portal *bridgev2.Portal, msg zalolib.LiveMessage, converted *bridgev2.ConvertedMessage) {
	if converted == nil || len(converted.Parts) == 0 {
		return
	}
	if converted.Parts[0].DBMetadata == nil {
		converted.Parts[0].DBMetadata = &MessageMetadata{Preview: liveQuotePreview(msg)}
	}
	if meta, ok := converted.Parts[0].DBMetadata.(*MessageMetadata); ok && msg.Seen != nil && c.keepsSeen(ctx, msg.ConversationID) {
		meta.Seen = msg.Seen
	}
	if msg.Quote == nil {
		return
	}
	if c != nil && c.connector != nil && c.connector.delivery != nil && c.canQueue() && portal != nil && portal.Portal != nil {
		id, err := c.bridgedReactionTarget(ctx, portal.PortalKey, zalolib.ReactionTarget{MsgID: msg.Quote.MsgID, CliMsgID: msg.Quote.CliMsgID})
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to look up a quoted Zalo message")
		} else if id != "" {
			converted.ReplyTo = &networkid.MessageOptionalPartID{MessageID: id}
			return
		}
	}
	showQuoteText(converted, msg.Quote.Text)
}

// linkHistoryQuote links an imported reply. Older pages arrive later, so the
// quoted message may not be in Beeper yet. Its event id is known in advance.
func (c *ZaloClient) linkHistoryQuote(ctx context.Context, row historyRow, converted *bridgev2.ConvertedMessage) error {
	if row.ReplyTo == "" {
		showQuoteText(converted, row.ReplyText)
		return nil
	}
	var id, sender string
	var self bool
	err := c.history().db.QueryRow(ctx, `SELECT msg_id,sender_id,from_self FROM zalo_phone_history h
		WHERE login_id=$1 AND chat_id=$2 AND (msg_id=$3 OR msg_id IN (
			SELECT canonical FROM zalo_message_alias WHERE login_id=$1 AND chat=$2 AND server_id=$3)) LIMIT 1`,
		c.loginID(), row.ChatID, row.ReplyTo).Scan(&id, &sender, &self)
	if errors.Is(err, sql.ErrNoRows) {
		showQuoteText(converted, row.ReplyText)
		return nil
	} else if err != nil {
		return err
	}
	target, err := MakeMessageID(networkid.PortalID(row.ChatID), id)
	if err != nil {
		return err
	}
	converted.ReplyTo = &networkid.MessageOptionalPartID{MessageID: target}
	converted.ReplyToUser = networkid.UserID(sender)
	if self {
		converted.ReplyToUser, converted.ReplyToLogin = c.remoteUserID, c.login.ID
	}
	return nil
}

// showQuoteText keeps the context of a reply whose original is not in Beeper.
func showQuoteText(converted *bridgev2.ConvertedMessage, quoted string) {
	quoted = strings.TrimSpace(quoted)
	if quoted == "" || len(converted.Parts) == 0 {
		return
	}
	content := converted.Parts[0].Content
	if content == nil || content.MsgType != event.MsgText {
		return
	}
	quoted = clipPreview(quoted)
	content.Body = "> " + strings.ReplaceAll(quoted, "\n", "\n> ") + "\n\n" + content.Body
	if content.FormattedBody != "" {
		content.FormattedBody = "<blockquote>" + event.TextToHTML(quoted) + "</blockquote>" + content.FormattedBody
	}
}
