// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Matrix owns the temporary file. The sender consumes it before the download
// callback returns, including encrypted attachments decrypted by bridgev2.
type matrixMediaSender interface {
	sendMedia(context.Context, zalolib.SendRequest, io.ReaderAt, int64, mediaPublishHook) (RemoteMessage, error)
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
		sent, err = c.sendQueuedMessage(ctx, msg)
	case event.MsgImage, event.MsgFile, event.MsgAudio, event.MsgVideo, event.CapMsgSticker:
		if _, ok := c.session.(matrixMediaSender); !ok {
			return nil, ErrNotImplemented
		}
		if _, err = matrixMediaRequest(msg.Content, string(msg.Portal.ID)); err == nil {
			sent, err = c.sendQueuedMessage(ctx, msg)
		}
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
			Metadata:  &MessageMetadata{RemoteID: sent.ID, Preview: matrixQuotePreview(msg.Content)},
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
	request.Group = zalolib.IsGroupConversationID(conversationID)
	if content.File != nil {
		request.MediaURL = string(content.File.URL)
	}
	if _, err := id.ContentURIString(request.MediaURL).Parse(); err != nil || request.MediaURL == "" {
		return zalolib.SendRequest{}, fmt.Errorf("zalo: attachment requires a Matrix media URL")
	}
	if content.Info != nil {
		request.MIMEType = content.Info.MimeType
		if content.Info.Size > maxLiveMediaBytes {
			return zalolib.SendRequest{}, bridgev2.ErrMediaTooLarge
		}
	}
	request.Text = content.GetCaption()
	switch content.GetCapMsgType() {
	case event.MsgImage:
		request.Kind = zalolib.SendPhoto
	case event.CapMsgSticker:
		request.Kind = zalolib.SendSticker
		request.Text = ""
		request.FileName = "sticker"
		if content.Info != nil && content.Info.BridgedSticker != nil && content.Info.BridgedSticker.Network == "zalo" {
			request.StickerCatID, request.StickerID, _ = strings.Cut(content.Info.BridgedSticker.ID, ":")
		}
	case event.CapMsgVoice:
		request.Kind = zalolib.SendVoice
	case event.MsgVideo:
		request.Kind = zalolib.SendVideo
	case event.MsgFile, event.MsgAudio, event.CapMsgGIF:
		request.Kind = zalolib.SendFile
	default:
		return zalolib.SendRequest{}, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, content.MsgType)
	}
	if request.Text != "" && request.Kind != zalolib.SendPhoto {
		return zalolib.SendRequest{}, bridgev2.ErrCaptionsNotAllowed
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

func (c *ZaloClient) sendAttachment(ctx context.Context, content *event.MessageEventContent, chat, clientID string, publish mediaPublishHook) (sent RemoteMessage, err error) {
	media, ok := c.session.(matrixMediaSender)
	if !ok || c.connector == nil || c.connector.Bridge == nil || c.connector.Bridge.Bot == nil {
		return RemoteMessage{}, ErrNotImplemented
	}
	request, err := matrixMediaRequest(content, chat)
	if err != nil {
		return RemoteMessage{}, err
	}
	request.ClientID = clientID
	err = c.connector.Bridge.Bot.DownloadMediaToFile(ctx, id.ContentURIString(request.MediaURL), content.File, false, func(file *os.File) error {
		stat, statErr := file.Stat()
		if statErr != nil {
			return statErr
		}
		var sendErr error
		sent, sendErr = media.sendMedia(ctx, request, file, stat.Size(), publish)
		return sendErr
	})
	return
}
