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
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
)

func (c *ZaloClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	if msg == nil || msg.Content == nil || msg.Content.MsgType != event.MsgText {
		msgType := event.MessageType("")
		if msg != nil && msg.Content != nil {
			msgType = msg.Content.MsgType
		}
		return nil, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, msgType)
	}
	if c == nil || c.session == nil {
		return nil, ErrNotImplemented
	}
	if msg.Portal == nil || msg.Portal.Portal == nil || msg.Portal.ID == "" {
		return nil, fmt.Errorf("zalo: outbound message is missing a portal id")
	}
	sent, err := c.session.SendText(ctx, string(msg.Portal.ID), msg.Content.Body)
	if err != nil {
		return nil, err
	}
	if sent.ID == "" || sent.TimestampUnixMillis == 0 {
		return nil, fmt.Errorf("zalo: send returned no remote id or timestamp")
	}
	messageID, err := MakeMessageID(msg.Portal.ID, sent.ID)
	if err != nil {
		return nil, err
	}
	senderID := c.remoteUserID
	if sent.SenderID != "" {
		parsed, err := MakeUserID(sent.SenderID)
		if err != nil {
			return nil, fmt.Errorf("zalo: send sender: %w", err)
		}
		senderID = parsed
	}
	if senderID == "" {
		return nil, fmt.Errorf("zalo: send returned no sender and the login has no remote user id")
	}
	sentAt := unixMillis(sent.TimestampUnixMillis)
	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        messageID,
			SenderID:  senderID,
			Timestamp: sentAt,
			Metadata:  &MessageMetadata{RemoteID: sent.ID},
		},
		StreamOrder: sentAt.UnixMilli(),
	}, nil
}

func (c *ZaloClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	if c == nil || c.session == nil {
		return ErrNotImplemented
	}
	if msg == nil || msg.Portal == nil || msg.Portal.Portal == nil || msg.Portal.ID == "" {
		return fmt.Errorf("zalo: read receipt is missing a portal id")
	}
	var messageID string
	if msg.ExactMessage != nil && msg.ExactMessage.ID != "" {
		_, parsed, err := ParseMessageID(msg.ExactMessage.ID)
		if err != nil {
			return err
		}
		messageID = parsed
	}
	return c.session.MarkRead(ctx, string(msg.Portal.ID), messageID)
}
