// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"fmt"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
)

// matrixMediaSender is optional so the Matrix adapter can expose the concrete
// outbound protocol operation without changing the receive/session interface.
// A live transport implements this in its own branch.
type matrixMediaSender interface {
	SendMedia(context.Context, string, zalolib.SendRequest) (RemoteMessage, error)
}

func (c *ZaloClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	if msg == nil || msg.Content == nil {
		return nil, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, event.MessageType(""))
	}
	if c == nil || c.session == nil {
		return nil, ErrNotImplemented
	}
	if msg.Portal == nil || msg.Portal.Portal == nil || msg.Portal.ID == "" {
		return nil, fmt.Errorf("zalo: outbound message is missing a portal id")
	}

	var sent RemoteMessage
	var err error
	switch msg.Content.MsgType {
	case event.MsgText:
		sent, err = c.session.SendText(ctx, string(msg.Portal.ID), msg.Content.Body)
	case event.MsgImage, event.MsgFile, event.MsgAudio, event.MsgVideo, event.MessageType("m.sticker"):
		request, requestErr := matrixMediaRequest(msg.Content, string(msg.Portal.ID))
		if requestErr != nil {
			return nil, requestErr
		}
		media, ok := c.session.(matrixMediaSender)
		if !ok {
			return nil, ErrNotImplemented
		}
		sent, err = media.SendMedia(ctx, string(msg.Portal.ID), request)
	default:
		return nil, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, msg.Content.MsgType)
	}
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

func matrixMediaRequest(content *event.MessageEventContent, conversationID string) (zalolib.SendRequest, error) {
	request := zalolib.SendRequest{
		ConversationID: conversationID,
		MediaURL:       string(content.URL),
		FileName:       content.GetFileName(),
	}
	switch content.MsgType {
	case event.MsgImage:
		request.Kind = zalolib.SendPhoto
	case event.MsgFile:
		request.Kind = zalolib.SendFile
	case event.MsgAudio:
		request.Kind = zalolib.SendVoice
	case event.MessageType("m.sticker"):
		request.Kind = zalolib.SendSticker
	case event.MsgVideo:
		return zalolib.SendRequest{}, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, content.MsgType)
	default:
		return zalolib.SendRequest{}, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, content.MsgType)
	}
	if err := request.Validate(); err != nil {
		return zalolib.SendRequest{}, err
	}
	return request, nil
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
