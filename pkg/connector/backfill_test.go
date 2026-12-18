// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"testing"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// The static sticker image URLs come from the maintained reference client
// (ctdozlite chat.rs sticker_image_url): the default set (catId 0, ids
// 1..30) is a stc-chat thumbnail; every other sticker id is webpc.
func TestStickerImageURLUsesReferenceClientStaticURLs(t *testing.T) {
	cases := []struct {
		catID, id int64
		want      string
	}{
		{0, 7, "https://stc-chat.zdn.vn/images/stickers/default/thumb/7.png"},
		{0, 30, "https://stc-chat.zdn.vn/images/stickers/default/thumb/30.png"},
		{0, 31, "https://api.zaloapp.com/api/emoticon/sticker/webpc?eid=31&size=130"},
		{10293, 46512, "https://api.zaloapp.com/api/emoticon/sticker/webpc?eid=46512&size=130"},
	}
	for _, tc := range cases {
		got, ok := stickerImageURL(tc.catID, tc.id)
		if !ok || got != tc.want {
			t.Errorf("stickerImageURL(%d, %d) = %q, %v; want %q", tc.catID, tc.id, got, ok, tc.want)
		}
	}
	for _, bad := range [][2]int64{{0, 0}, {5, 0}, {5, -1}, {-1, 7}} {
		if got, ok := stickerImageURL(bad[0], bad[1]); ok || got != "" {
			t.Errorf("stickerImageURL(%d, %d) = %q, %v; want unresolved", bad[0], bad[1], got, ok)
		}
	}
}

// Phone history keeps media rows without an href. Only known URL fields are
// used: the stored href, a photo thumbnail, or the static sticker image.
// Anything else is an explicit notice, never the bare word "Sticker".
func TestConvertHistoryRowMediaFallbacks(t *testing.T) {
	const missing = " was not bridged: Zalo sent no download link"
	cases := []struct {
		name string
		row  historyRow
		typ  event.MessageType
		body string
	}{
		{"sticker ids", historyRow{Kind: "sticker", MediaMissing: true, StickerCatID: 10293, StickerID: 46512}, event.MsgText,
			"Sticker\nhttps://api.zaloapp.com/api/emoticon/sticker/webpc?eid=46512&size=130"},
		{"default sticker", historyRow{Kind: "sticker", MediaMissing: true, StickerCatID: 0, StickerID: 3}, event.MsgText,
			"Sticker\nhttps://stc-chat.zdn.vn/images/stickers/default/thumb/3.png"},
		{"sticker no ids", historyRow{Kind: "sticker", MediaMissing: true}, event.MsgNotice, "Sticker was not bridged: Zalo sent no sticker id"},
		{"photo thumb", historyRow{Kind: "photo", Text: "cat", MediaMissing: true, ThumbURL: "https://f.zdn.vn/t.jpg"}, event.MsgText, "📷 Photo: cat\nhttps://f.zdn.vn/t.jpg"},
		{"photo http thumb", historyRow{Kind: "photo", MediaMissing: true, ThumbURL: "http://f.zdn.vn/t.jpg"}, event.MsgNotice, "📷 Photo" + missing},
		{"photo foreign thumb", historyRow{Kind: "photo", MediaMissing: true, ThumbURL: "https://evil.example/t.jpg"}, event.MsgNotice, "📷 Photo" + missing},
		{"photo lookalike thumb", historyRow{Kind: "photo", MediaMissing: true, ThumbURL: "https://zdn.vn.evil.example/t.jpg"}, event.MsgNotice, "📷 Photo" + missing},
		{"video thumb is not the video", historyRow{Kind: "video", MediaMissing: true, ThumbURL: "https://f.zdn.vn/t.jpg"}, event.MsgNotice, "🎬 Video" + missing},
		{"file", historyRow{Kind: "file", FileName: "a.pdf", MediaMissing: true}, event.MsgNotice, "📎 File: a.pdf" + missing},
		{"voice old row", historyRow{Kind: "voice"}, event.MsgNotice, "🎤 Voice message" + missing},
		{"photo href wins", historyRow{Kind: "photo", MediaURL: "https://f.zdn.vn/a.jpg", ThumbURL: "https://f.zdn.vn/t.jpg"}, event.MsgText, "📷 Photo\nhttps://f.zdn.vn/a.jpg"},
	}
	for _, tc := range cases {
		part := convertHistoryRow(tc.row)
		if part.Content.MsgType != tc.typ || part.Content.Body != tc.body {
			t.Errorf("%s: got %s %q, want %s %q", tc.name, part.Content.MsgType, part.Content.Body, tc.typ, tc.body)
		}
	}
}

type thumbUploader struct{ calls int }

func (u *thumbUploader) UploadMedia(context.Context, id.RoomID, []byte, string, string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	u.calls++
	return "mxc://example.org/thumb", nil, nil
}

func thumbFetch(contentType string, fetched *[]string) mediaFetcher {
	return func(_ context.Context, rawURL string) ([]byte, string, error) {
		*fetched = append(*fetched, rawURL)
		return []byte("img"), contentType, nil
	}
}

// A live photo without a full-size URL falls back to its own thumbnail, but
// only from a trusted https host and only when Zalo returns an image.
func TestLivePhotoFallsBackToTrustedThumbnail(t *testing.T) {
	const missing = " was not bridged: Zalo sent no download link"
	photo := func(kind zalolib.LiveKind, thumb string) zalolib.LiveMessage {
		return zalolib.LiveMessage{MsgID: "m1", Kind: kind, WireType: "chat.photo", Media: &zalolib.LiveMedia{ThumbURL: thumb}}
	}
	t.Run("thumbnail uploaded", func(t *testing.T) {
		var fetched []string
		up := &thumbUploader{}
		part := convertLivePart(context.Background(), up, "!r:example.org", photo(zalolib.LiveKindPhoto, "https://f.zdn.vn/t.jpg?sig=1"), thumbFetch("image/jpeg", &fetched))
		if part.Content.MsgType != event.MsgImage || part.Content.URL != "mxc://example.org/thumb" || up.calls != 1 {
			t.Fatalf("part = %s %q url %q uploads %d", part.Content.MsgType, part.Content.Body, part.Content.URL, up.calls)
		}
		if len(fetched) != 1 || fetched[0] != "https://f.zdn.vn/t.jpg?sig=1" {
			t.Fatalf("fetched = %v", fetched)
		}
		if part.Content.Info == nil || part.Content.Info.MimeType != "image/jpeg" {
			t.Fatalf("info = %+v", part.Content.Info)
		}
	})
	for name, tc := range map[string]struct {
		msg         zalolib.LiveMessage
		contentType string
		body        string
		fetches     int
	}{
		"non-image thumbnail": {photo(zalolib.LiveKindPhoto, "https://f.zdn.vn/t.jpg"), "text/html", "📷 Photo" + missing, 1},
		"untrusted thumbnail": {photo(zalolib.LiveKindPhoto, "https://evil.example/t.jpg"), "image/jpeg", "📷 Photo" + missing, 0},
		"video thumbnail":     {photo(zalolib.LiveKindVideo, "https://f.zdn.vn/t.jpg"), "image/jpeg", "🎬 Video" + missing, 0},
		"live sticker stays explicit": {zalolib.LiveMessage{MsgID: "s1", Kind: zalolib.LiveKindUnsupported, WireType: "chat.sticker", Unsupported: "message type chat.sticker"},
			"image/png", "Unsupported Zalo message: message type chat.sticker", 0},
	} {
		t.Run(name, func(t *testing.T) {
			var fetched []string
			up := &thumbUploader{}
			part := convertLivePart(context.Background(), up, "!r:example.org", tc.msg, thumbFetch(tc.contentType, &fetched))
			if part.Content.MsgType != event.MsgNotice || part.Content.Body != tc.body || up.calls != 0 || len(fetched) != tc.fetches {
				t.Fatalf("part = %s %q uploads %d fetched %d", part.Content.MsgType, part.Content.Body, up.calls, len(fetched))
			}
		})
	}
}
