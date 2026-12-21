package connector

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"strings"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

const liveStickerLabel = "🧩 Sticker"

// convertLiveSticker turns a parsed chat.sticker into a Matrix m.sticker.
// The fetcher may resolve a catalog image before using the static URL.
// A sticker without a usable identity, or one whose image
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
	data, _, err := fetch(ctx, imageURL)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Str("error", stripQuery(err.Error())).Msg("Failed to download Zalo sticker")
		return noticePart(liveStickerLabel + " was not bridged: download from Zalo failed")
	}
	// Inspect the bytes before UploadMedia, which encrypts them in place in
	// encrypted rooms. A CDN error page can have a successful status.
	mimeType := sniffImageMIME(data)
	if !strings.HasPrefix(mimeType, "image/") {
		zerolog.Ctx(ctx).Warn().Msg("Zalo sticker image is not an image")
		return noticePart(liveStickerLabel + " was not bridged: Zalo did not return an image")
	}
	w, h := stickerDimensions(data)
	fileName := liveMediaFileName(msg, mimeType)
	mxc, file, err := up.UploadMedia(ctx, roomID, data, fileName, mimeType)
	if err != nil || mxc == "" {
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to upload Zalo sticker to Matrix")
		}
		return noticePart(liveStickerLabel + " was not bridged: Matrix upload failed")
	}
	content := &event.MessageEventContent{
		Body: "Sticker",
		Info: &event.FileInfo{MimeType: mimeType, Size: len(data), Width: w, Height: h,
			BridgedSticker: &event.BridgedSticker{Network: "zalo", ID: fmt.Sprintf("%d:%d", msg.Sticker.CatID, msg.Sticker.ID)},
		},
	}
	if file != nil {
		file.URL = mxc
		content.File = file
	} else {
		content.URL = mxc
	}
	return &bridgev2.ConvertedMessagePart{Type: event.EventSticker, Content: content}
}

// Read only the size, without decompressing potentially large sticker images.
// WebP uses VP8 frames, lossless VP8L frames or an extended VP8X canvas.
func stickerDimensions(data []byte) (int, int) {
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		return cfg.Width, cfg.Height
	}
	if len(data) < 25 || sniffImageMIME(data) != "image/webp" {
		return 0, 0
	}
	d := data[20:]
	switch string(data[12:16]) {
	case "VP8X":
		if len(d) >= 10 {
			return int(d[4]) + int(d[5])<<8 + int(d[6])<<16 + 1, int(d[7]) + int(d[8])<<8 + int(d[9])<<16 + 1
		}
	case "VP8L":
		if d[0] == 0x2f {
			size := binary.LittleEndian.Uint32(d[1:])
			return int(size&0x3fff) + 1, int((size>>14)&0x3fff) + 1
		}
	case "VP8 ":
		if len(d) >= 10 && string(d[3:6]) == "\x9d\x01\x2a" {
			return int(binary.LittleEndian.Uint16(d[6:]) & 0x3fff), int(binary.LittleEndian.Uint16(d[8:]) & 0x3fff)
		}
	}
	return 0, 0
}
