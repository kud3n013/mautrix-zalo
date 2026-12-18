package connector

import (
	"context"
	"mime"
	"strings"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

const liveStickerLabel = "🧩 Sticker"

// convertLiveSticker turns a parsed chat.sticker into a Matrix m.sticker.
// The image comes from the static URL the reference client draws from the
// sticker ids (stickerImageURL); sticker_detail, renewlink and cloud download
// are never called. A sticker without a usable identity, or one whose image
// cannot be fetched or uploaded, becomes a notice that carries no URL.
func convertLiveSticker(ctx context.Context, up mediaUploader, roomID id.RoomID, msg zalolib.LiveMessage, fetch mediaFetcher) *bridgev2.ConvertedMessagePart {
	var imageURL string
	if msg.Sticker != nil {
		imageURL, _ = stickerImageURL(msg.Sticker.CatID, msg.Sticker.ID)
	}
	if imageURL == "" || !trustedZaloHTTPS(imageURL) {
		reason := msg.Unsupported
		if reason == "" {
			reason = zalolib.WireTypeSticker + " without a sticker id"
		}
		return noticePart("Unsupported Zalo message: " + reason)
	}
	if up == nil || fetch == nil {
		return noticePart(liveStickerLabel + " was not bridged: media upload is unavailable")
	}
	data, contentType, err := fetch(ctx, imageURL)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Str("error", stripQuery(err.Error())).Msg("Failed to download Zalo sticker")
		return noticePart(liveStickerLabel + " was not bridged: download from Zalo failed")
	}
	mimeType := liveStickerMIME(contentType, data)
	if mimeType == "" {
		zerolog.Ctx(ctx).Warn().Msg("Zalo sticker image is not an image")
		return noticePart(liveStickerLabel + " was not bridged: Zalo did not return an image")
	}
	fileName := liveMediaFileName(msg, mimeType)
	mxc, file, err := up.UploadMedia(ctx, roomID, data, fileName, mimeType)
	if err != nil || (mxc == "" && file == nil) {
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to upload Zalo sticker to Matrix")
		}
		return noticePart(liveStickerLabel + " was not bridged: Matrix upload failed")
	}
	content := &event.MessageEventContent{
		Body: "Sticker",
		Info: &event.FileInfo{MimeType: mimeType, Size: len(data)},
	}
	if file != nil {
		file.URL = mxc
		content.File = file
	} else {
		content.URL = mxc
	}
	return &bridgev2.ConvertedMessagePart{Type: event.EventSticker, Content: content}
}

// liveStickerMIME keeps the server's image content type, otherwise sniffs
// the bytes. It returns "" when the body is not a known image.
func liveStickerMIME(contentType string, data []byte) string {
	if mediaType, _, err := mime.ParseMediaType(contentType); err == nil && strings.HasPrefix(mediaType, "image/") {
		return mediaType
	}
	if sniffed := sniffImageMIME(data); strings.HasPrefix(sniffed, "image/") {
		return sniffed
	}
	return ""
}
