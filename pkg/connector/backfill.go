// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"fmt"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

func (c *ZaloClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	if c == nil || c.session == nil {
		return nil, ErrNotImplemented
	}
	if params.Portal == nil || params.Portal.Portal == nil || params.Portal.ID == "" {
		return nil, fmt.Errorf("zalo: backfill is missing a portal id")
	}
	limit := params.Count
	if limit <= 0 {
		limit = 20
	}
	messages, err := c.session.ListMessages(ctx, string(params.Portal.ID), limit)
	if err != nil {
		return nil, err
	}
	converted := make([]*bridgev2.BackfillMessage, 0, len(messages))
	for _, msg := range messages {
		backfill, err := c.backfillMessage(params.Portal.ID, msg)
		if err != nil {
			return nil, err
		}
		converted = append(converted, backfill)
	}
	return &bridgev2.FetchMessagesResponse{
		Messages: converted,
		HasMore:  false,
		Forward:  params.Forward,
	}, nil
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
