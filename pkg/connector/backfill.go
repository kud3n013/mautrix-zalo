// mautrix-zalo - A Matrix-Zalo puppeting bridge.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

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
