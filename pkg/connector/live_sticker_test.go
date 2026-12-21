package connector

import (
	"context"
	"errors"
	"strings"
	"testing"

	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

func liveSticker(catID, stickerID int64) zalolib.LiveMessage {
	return zalolib.LiveMessage{MsgID: "s1", Kind: zalolib.LiveKindSticker, WireType: zalolib.WireTypeSticker,
		Sticker: &zalolib.LiveSticker{CatID: catID, ID: stickerID}}
}

var webpBytes = []byte("RIFF\x00\x00\x00\x00WEBPVP8 ")

// A valid live sticker is fetched from its static image URL (no RPC) and
// uploaded as a Matrix m.sticker.
func TestLiveStickerBecomesMatrixSticker(t *testing.T) {
	cases := map[string]struct {
		msg         zalolib.LiveMessage
		contentType string
		body        []byte
		url         string
		mimeType    string
	}{
		"custom set webpc": {liveSticker(10293, 46512), "", webpBytes,
			"https://api.zaloapp.com/api/emoticon/sticker/webpc?eid=46512&size=130", "image/webp"},
		"built-in thumb": {liveSticker(0, 7), "image/png; charset=binary", []byte("\x89PNG\r\n\x1a\nxx"),
			"https://stc-chat.zdn.vn/images/stickers/default/thumb/7.png", "image/png"},
		"octet-stream sniffed": {liveSticker(0, 31), "application/octet-stream", webpBytes,
			"https://api.zaloapp.com/api/emoticon/sticker/webpc?eid=31&size=130", "image/webp"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			up := &fakeUploader{}
			var fetched string
			part := convertLivePart(context.Background(), up, "!r:example.org", tc.msg, fakeFetch(tc.body, tc.contentType, nil, &fetched))
			if fetched != tc.url {
				t.Fatalf("fetched %q, want %q", fetched, tc.url)
			}
			if up.calls != 1 || string(up.data) != string(tc.body) || up.mimeType != tc.mimeType {
				t.Fatalf("upload = %d %q %q", up.calls, up.data, up.mimeType)
			}
			if part.Type != event.EventSticker {
				t.Fatalf("type = %v, want m.sticker", part.Type)
			}
			c := part.Content
			if c.URL != "mxc://example.org/media" || c.Info == nil || c.Info.MimeType != tc.mimeType || c.Info.Size != len(tc.body) {
				t.Fatalf("content = %+v info = %+v", c, c.Info)
			}
			if c.Body == "" || strings.Contains(c.Body, "http") {
				t.Fatalf("body = %q", c.Body)
			}
			if !strings.HasPrefix(up.name, "sticker-s1") {
				t.Fatalf("file name = %q", up.name)
			}
		})
	}
}

// Malformed stickers and failed transfers stay notices that never show a
// URL and never fall back to a guessed request.
func TestLiveStickerFailuresAreNotices(t *testing.T) {
	malformed := zalolib.LiveMessage{MsgID: "s2", Kind: zalolib.LiveKindSticker, WireType: zalolib.WireTypeSticker,
		Unsupported: "chat.sticker without a sticker id"}
	cases := map[string]struct {
		up      mediaUploader
		msg     zalolib.LiveMessage
		fetch   mediaFetcher
		body    string
		fetches bool
	}{
		"malformed ids": {&fakeUploader{}, malformed, fakeFetch(webpBytes, "image/webp", nil, nil),
			"Unsupported Zalo message: chat.sticker without a sticker id", false},
		"nil sticker no reason": {&fakeUploader{}, zalolib.LiveMessage{Kind: zalolib.LiveKindSticker, WireType: zalolib.WireTypeSticker}, fakeFetch(webpBytes, "image/webp", nil, nil),
			"Unsupported Zalo message: chat.sticker without a sticker id", false},
		"invalid identity": {&fakeUploader{}, liveSticker(0, 0), fakeFetch(webpBytes, "image/webp", nil, nil),
			"Unsupported Zalo message: chat.sticker without a sticker id", false},
		"no uploader": {nil, liveSticker(1, 46512), fakeFetch(webpBytes, "image/webp", nil, nil),
			"🧩 Sticker was not bridged: media upload is unavailable", false},
		"download failed": {&fakeUploader{}, liveSticker(1, 46512), fakeFetch(nil, "", errors.New("boom https://api.zaloapp.com/x?eid=1"), nil),
			"🧩 Sticker was not bridged: download from Zalo failed", true},
		"not an image": {&fakeUploader{}, liveSticker(1, 46512), fakeFetch([]byte("<html>"), "text/html", nil, nil),
			"🧩 Sticker was not bridged: Zalo did not return an image", true},
		"upload failed": {&fakeUploader{err: errors.New("boom")}, liveSticker(1, 46512), fakeFetch(webpBytes, "image/webp", nil, nil),
			"🧩 Sticker was not bridged: Matrix upload failed", true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fetched := false
			fetch := func(ctx context.Context, rawURL string) ([]byte, string, error) {
				fetched = true
				return tc.fetch(ctx, rawURL)
			}
			part := convertLivePart(context.Background(), tc.up, "!r:example.org", tc.msg, fetch)
			if part.Type != event.EventMessage || part.Content.MsgType != event.MsgNotice || part.Content.Body != tc.body {
				t.Fatalf("part = %v %q %q, want notice %q", part.Type, part.Content.MsgType, part.Content.Body, tc.body)
			}
			if part.Content.URL != "" || strings.Contains(part.Content.Body, "http") {
				t.Fatalf("notice leaked a URL: %+v", part.Content)
			}
			if fetched != tc.fetches {
				t.Fatalf("fetched = %v, want %v", fetched, tc.fetches)
			}
		})
	}
}

func TestStickerPreservesIdentityAndDimensions(t *testing.T) {
	for _, tc := range []struct {
		header string
		w, h   int
	}{
		{"VP8X\x0a\x00\x00\x00\x00\x00\x00\x00\x81\x00\x00\x3f\x00\x00", 130, 64},
		{"VP8L\x05\x00\x00\x00\x2f\x01\x80\x00\x00", 2, 3},
		{"VP8 \x0a\x00\x00\x00\x00\x00\x00\x9d\x01\x2a\x20\x00\x60\x00", 32, 96},
	} {
		data := []byte("RIFF\x16\x00\x00\x00WEBP" + tc.header)
		part := convertLiveSticker(context.Background(), &fakeUploader{}, "!r:example.org", liveSticker(7, 432), fakeFetch(data, "image/png", nil, nil))
		info := part.Content.Info
		if info == nil || info.Width != tc.w || info.Height != tc.h || info.MimeType != "image/webp" || info.BridgedSticker == nil || info.BridgedSticker.Network != "zalo" || info.BridgedSticker.ID != "7:432" {
			t.Fatalf("bad info %+v", info)
		}
	}
	for _, bad := range [][]byte{nil, []byte("<html>error</html>")} {
		up := &fakeUploader{}
		p := convertLiveSticker(context.Background(), up, "!r:example.org", liveSticker(0, 7), fakeFetch(bad, "image/webp", nil, nil))
		if up.calls != 0 || p.Content.MsgType != event.MsgNotice {
			t.Fatal("uploaded invalid sticker")
		}
	}
}

func TestLiveEncryptedRoomUpload(t *testing.T) {
	// ASIntent.doUploadReq puts the MXC inside file and clears the plain URL.
	for _, tc := range []struct {
		kind zalolib.LiveKind
		mime string
		want event.MessageType
	}{
		{zalolib.LiveKindSticker, "image/webp", ""},
		{zalolib.LiveKindPhoto, "image/jpeg", event.MsgImage},
		{zalolib.LiveKindFile, "text/plain", event.MsgFile},
		{zalolib.LiveKindVideo, "video/mp4", event.MsgVideo},
		{zalolib.LiveKindVoice, "audio/mp4", event.MsgAudio},
	} {
		msg := zalolib.LiveMessage{Kind: tc.kind, Media: &zalolib.LiveMedia{URL: "https://cdn.zdn.vn/test"}}
		if tc.kind == zalolib.LiveKindSticker {
			msg = liveSticker(0, 7)
		}
		part := convertLivePart(t.Context(), &historyUploadBot{}, "!r:test", msg, fakeFetch(webpBytes, tc.mime, nil, nil))
		if part.Content.MsgType != tc.want || part.Content.URL != "" || part.Content.File == nil || part.Content.File.URL != "mxc://example.org/encrypted" || (tc.kind == zalolib.LiveKindSticker) != (part.Type == event.EventSticker) {
			t.Fatalf("incorrect encrypted attachment for %s: %v %v", tc.kind, part.Type, part.Content.MsgType)
		}
	}
}
