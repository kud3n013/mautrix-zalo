// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

var _ bridgev2.BackfillingNetworkAPIWithLimits = (*ZaloClient)(nil)

// GetBackfillMaxBatchCount lets backfill_queue.max_batches_override.dm
// control how much phone history the queue sends. All portals are DMs.
func (c *ZaloClient) GetBackfillMaxBatchCount(ctx context.Context, portal *bridgev2.Portal, task *database.BackfillTask) int {
	if c == nil || c.login == nil || c.login.Bridge == nil {
		return 0
	}
	return c.login.Bridge.Config.Backfill.Queue.GetOverride("dm")
}

// FetchMessages serves history from two sources: messages imported from the
// phone (stored locally, paginated in both directions) and, for forward
// requests, the recent messages the server still returns.
func (c *ZaloClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	if c == nil || c.session == nil {
		return nil, ErrNotImplemented
	}
	if params.Portal == nil || params.Portal.Portal == nil || params.Portal.ID == "" {
		return nil, fmt.Errorf("zalo: backfill is missing a portal id")
	}
	if params.ThreadRoot != "" {
		return &bridgev2.FetchMessagesResponse{Forward: params.Forward}, nil
	}
	limit := params.Count
	if limit <= 0 {
		limit = 20
	}
	chatID := string(params.Portal.ID)
	store := c.history()
	loginID := c.loginID()
	if !params.Forward {
		return c.fetchOlder(ctx, store, loginID, chatID, params, limit)
	}

	var anchorTS int64
	if params.AnchorMessage != nil {
		anchorTS = params.AnchorMessage.Timestamp.UnixMilli()
	}
	byID := make(map[string]*bridgev2.BackfillMessage)
	if store != nil {
		rows, err := store.Newer(ctx, loginID, chatID, anchorTS, limit)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			msg, err := c.historyBackfillMessage(rows[i])
			if err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).Str("message_id", rows[i].MsgID).Msg("Skipping malformed phone history message")
				continue
			}
			byID[string(msg.ID)] = msg
		}
	}
	recent, err := c.session.ListMessages(ctx, chatID, limit)
	if err != nil {
		if len(byID) == 0 {
			return nil, err
		}
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to fetch recent Zalo messages; using phone history only")
	}
	for _, msg := range recent {
		if msg.TimestampUnixMillis <= anchorTS {
			continue
		}
		backfill, err := c.backfillMessage(params.Portal.ID, msg)
		if err != nil {
			return nil, err
		}
		if _, ok := byID[string(backfill.ID)]; !ok {
			byID[string(backfill.ID)] = backfill
		}
	}
	converted := sortedBackfill(byID)
	if len(converted) > limit {
		converted = converted[len(converted)-limit:]
	}
	resp := &bridgev2.FetchMessagesResponse{
		Messages: converted,
		Forward:  true,
		// Seed the backward queue from the oldest phone message returned.
		UpdateBackfillTask: params.AnchorMessage == nil,
	}
	if params.AnchorMessage == nil && store != nil && len(converted) > 0 {
		first := converted[0]
		firstID := ""
		if _, id, err := ParseMessageID(first.ID); err == nil {
			firstID = id
		}
		resp.Cursor = networkid.PaginationCursor(historyCursor(first.Timestamp.UnixMilli(), firstID))
		resp.HasMore = store.HasOlder(ctx, loginID, chatID, first.Timestamp.UnixMilli(), firstID)
	}
	return resp, nil
}

func (c *ZaloClient) fetchOlder(ctx context.Context, store *historyStore, loginID, chatID string, params bridgev2.FetchMessagesParams, limit int) (*bridgev2.FetchMessagesResponse, error) {
	if store == nil {
		return &bridgev2.FetchMessagesResponse{Forward: false}, nil
	}
	beforeTS, beforeID, ok := parseHistoryCursor(string(params.Cursor))
	if !ok {
		if params.AnchorMessage == nil {
			// No bridged messages yet: forward backfill seeds the room first.
			return &bridgev2.FetchMessagesResponse{Forward: false}, nil
		}
		beforeTS = params.AnchorMessage.Timestamp.UnixMilli()
		beforeID = ""
		if _, id, err := ParseMessageID(params.AnchorMessage.ID); err == nil {
			beforeID = id
		}
	}
	rows, more, err := store.Older(ctx, loginID, chatID, beforeTS, beforeID, limit)
	if err != nil {
		return nil, err
	}
	converted := make([]*bridgev2.BackfillMessage, 0, len(rows))
	for _, row := range rows {
		msg, err := c.historyBackfillMessage(row)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Str("message_id", row.MsgID).Msg("Skipping malformed phone history message")
			continue
		}
		converted = append(converted, msg)
	}
	resp := &bridgev2.FetchMessagesResponse{Messages: converted, HasMore: more, Forward: false}
	if len(rows) > 0 {
		resp.Cursor = networkid.PaginationCursor(historyCursor(rows[0].Timestamp, rows[0].MsgID))
	}
	return resp, nil
}

func sortedBackfill(byID map[string]*bridgev2.BackfillMessage) []*bridgev2.BackfillMessage {
	out := make([]*bridgev2.BackfillMessage, 0, len(byID))
	for _, msg := range byID {
		out = append(out, msg)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Timestamp.Equal(out[j].Timestamp) {
			return out[i].Timestamp.Before(out[j].Timestamp)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (c *ZaloClient) backfillMessage(chatID networkid.PortalID, msg RemoteMessage) (*bridgev2.BackfillMessage, error) {
	if msg.ID == "" || msg.TimestampUnixMillis == 0 {
		return nil, fmt.Errorf("zalo: history message is missing an id or timestamp")
	}
	messageID, err := MakeMessageID(chatID, msg.ID)
	if err != nil {
		return nil, err
	}
	sender, err := c.eventSender(msg.SenderID)
	if err != nil {
		return nil, err
	}
	part, err := convertRemoteMessage(msg)
	if err != nil {
		return nil, err
	}
	sentAt := unixMillis(msg.TimestampUnixMillis)
	return &bridgev2.BackfillMessage{
		ConvertedMessage: &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{part}},
		Sender:           sender,
		ID:               messageID,
		Timestamp:        sentAt,
		StreamOrder:      sentAt.UnixMilli(),
	}, nil
}

func (c *ZaloClient) historyBackfillMessage(row historyRow) (*bridgev2.BackfillMessage, error) {
	if row.MsgID == "" || row.Timestamp <= 0 {
		return nil, fmt.Errorf("zalo: phone history message is missing an id or timestamp")
	}
	messageID, err := MakeMessageID(networkid.PortalID(row.ChatID), row.MsgID)
	if err != nil {
		return nil, err
	}
	senderID := row.SenderID
	if row.FromSelf && c.remoteUserID != "" {
		senderID = string(c.remoteUserID)
	}
	sender, err := c.eventSender(senderID)
	if err != nil {
		return nil, err
	}
	sentAt := unixMillis(row.Timestamp)
	return &bridgev2.BackfillMessage{
		ConvertedMessage: &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{convertHistoryRow(row)}},
		Sender:           sender,
		ID:               messageID,
		Timestamp:        sentAt,
		StreamOrder:      sentAt.UnixMilli(),
	}, nil
}

// convertHistoryRow renders a phone history message. Media is linked rather
// than re-uploaded: Zalo CDN URLs are public and history can hold thousands
// of attachments.
func convertHistoryRow(row historyRow) *bridgev2.ConvertedMessagePart {
	content := &event.MessageEventContent{MsgType: event.MsgText}
	text := strings.TrimSpace(row.Text)
	link := strings.TrimSpace(row.MediaURL)
	label := ""
	switch row.Kind {
	case "text":
		content.Body = row.Text
	case "photo":
		label = "📷 Photo"
	case "gif":
		label = "🎞️ GIF"
	case "video":
		label = "🎬 Video"
	case "voice":
		label = "🎤 Voice message"
	case "file":
		label = "📎 File"
		if name := strings.TrimSpace(row.FileName); name != "" {
			label += ": " + name
		}
	case "sticker":
		label = "Sticker"
		content.MsgType = event.MsgNotice
	case "link":
		label = "🔗"
	case "location":
		label = "📍 Location"
	case "poll":
		label = "📊 Poll"
	case "call", "system":
		content.MsgType = event.MsgNotice
		content.Body = text
	default:
		content.MsgType = event.MsgNotice
		content.Body = "Unsupported Zalo message: " + text
	}
	if content.Body == "" {
		var parts []string
		if label != "" {
			parts = append(parts, label)
		}
		if text != "" && text != label {
			parts = append(parts, text)
		}
		head := strings.Join(parts, ": ")
		if link != "" {
			if head != "" {
				head += "\n"
			}
			head += link
		}
		if head == "" {
			head = "Empty Zalo message"
			content.MsgType = event.MsgNotice
		}
		content.Body = head
	}
	return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: content}
}

func convertRemoteMessage(msg RemoteMessage) (*bridgev2.ConvertedMessagePart, error) {
	if msg.UnsupportedReason != "" {
		return &bridgev2.ConvertedMessagePart{
			Type: event.EventMessage,
			Content: &event.MessageEventContent{
				MsgType: event.MsgNotice,
				Body:    "Unsupported Zalo message: " + msg.UnsupportedReason,
			},
		}, nil
	}
	if msg.Text == "" {
		return nil, fmt.Errorf("zalo: history message %s has no text and no unsupported reason", msg.ID)
	}
	return &bridgev2.ConvertedMessagePart{
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    msg.Text,
		},
	}, nil
}
