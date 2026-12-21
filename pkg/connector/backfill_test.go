// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"strings"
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
	for _, tc := range []struct {
		name  string
		row   historyRow
		typ   event.MessageType
		mime  string
		fetch string
	}{
		{"sticker ids", historyRow{Kind: "sticker", MediaMissing: true, StickerCatID: 10293, StickerID: 46512}, "", "image/webp", "https://api.zaloapp.com/api/emoticon/sticker/webpc?eid=46512&size=130"},
		{"default sticker", historyRow{Kind: "sticker", MediaMissing: true, StickerID: 3}, "", "image/png", "https://stc-chat.zdn.vn/images/stickers/default/thumb/3.png"},
		{"sticker no ids", historyRow{Kind: "sticker", MediaMissing: true}, event.MsgNotice, "", ""},
		{"photo thumb", historyRow{Kind: "photo", Text: "cat", MediaMissing: true, ThumbURL: "https://f.zdn.vn/t.jpg"}, event.MsgImage, "image/jpeg", "https://f.zdn.vn/t.jpg"},
		{"photo http thumb", historyRow{Kind: "photo", ThumbURL: "http://f.zdn.vn/t.jpg"}, event.MsgNotice, "", ""},
		{"photo foreign thumb", historyRow{Kind: "photo", ThumbURL: "https://evil.example/t.jpg"}, event.MsgNotice, "", ""},
		{"photo lookalike", historyRow{Kind: "photo", MediaURL: "https://zdn.vn.evil.example/t.jpg"}, event.MsgNotice, "", ""},
		{"video thumb is not the video", historyRow{Kind: "video", ThumbURL: "https://f.zdn.vn/t.jpg"}, event.MsgNotice, "", ""},
		{"file", historyRow{Kind: "file", FileName: "a.pdf", MediaURL: "https://f.zdn.vn/f?sig=abc"}, event.MsgFile, "application/pdf", "https://f.zdn.vn/f?sig=abc"},
		{"file CDN", historyRow{Kind: "file", FileName: "notes.txt", MediaURL: "https://cdn.dlfl.vn/document"}, event.MsgFile, "text/plain", "https://cdn.dlfl.vn/document"},
		{"file CDN lookalike", historyRow{Kind: "file", MediaURL: "https://files.dlfl.vn.example/file"}, event.MsgNotice, "", ""},
		{"voice old row", historyRow{Kind: "voice"}, event.MsgNotice, "", ""},
		{"voice", historyRow{Kind: "voice", MediaURL: "https://f.zdn.vn/v"}, event.MsgAudio, "audio/mp4", "https://f.zdn.vn/v"},
		{"audio file", historyRow{Kind: "file", FileName: "song.mp3", MediaURL: "https://f.zdn.vn/song"}, event.MsgAudio, "audio/mpeg", "https://f.zdn.vn/song"},
		{"video", historyRow{Kind: "video", MediaURL: "https://f.zdn.vn/movie"}, event.MsgVideo, "video/mp4", "https://f.zdn.vn/movie"},
		{"photo href wins", historyRow{Kind: "photo", MediaURL: "https://f.zdn.vn/a.jpg", ThumbURL: "https://f.zdn.vn/t.jpg"}, event.MsgImage, "image/jpeg", "https://f.zdn.vn/a.jpg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &fakeUploader{}
			var fetched string
			body := []byte("file")
			if tc.row.Kind == "sticker" {
				body = webpBytes
			}
			part := convertHistoryRow(context.Background(), up, "!r:example.org", tc.row, fakeFetch(body, tc.mime, nil, &fetched))
			c := part.Content
			if c.MsgType != tc.typ || strings.Contains(c.Body, "https:") || fetched != tc.fetch {
				t.Fatalf("got %s %q fetched %q", c.MsgType, c.Body, fetched)
			}
			if tc.typ == event.MsgNotice {
				if up.calls != 0 {
					t.Fatal("uploaded missing media")
				}
				return
			}
			if up.calls != 1 || c.URL != "mxc://example.org/media" || (c.MSC3245Voice != nil) != (tc.row.Kind == "voice") ||
				(part.Type == event.EventSticker) != (tc.row.Kind == "sticker") {
				t.Fatalf("unexpected media: %+v", c)
			}
			if tc.row.Text != "" && c.Body != tc.row.Text {
				t.Fatalf("lost caption %q", tc.row.Text)
			}
		})
	}
}

func TestExpiredPhotoUsesOnlyItsTrustedThumbnail(t *testing.T) {
	row := historyRow{Kind: "photo", MediaURL: "https://f.zdn.vn/full?sig=expired", ThumbURL: "https://f.zdn.vn/preview"}
	up := &fakeUploader{}
	var fetched []string
	fetch := func(ctx context.Context, u string) ([]byte, string, error) {
		fetched = append(fetched, u)
		if u == row.MediaURL {
			return nil, "", errors.New("expired")
		}
		return []byte("img"), "image/jpeg", nil
	}
	part := convertHistoryRow(context.Background(), up, "!r:example.org", row, fetch)
	if len(fetched) != 2 || fetched[0] != row.MediaURL || fetched[1] != row.ThumbURL || up.calls != 1 || part.Content.MsgType != event.MsgImage {
		t.Fatalf("unexpected result %+v %v", part, fetched)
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

func TestAttachmentMetadata(t *testing.T) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 9, 13)), nil); err != nil {
		t.Fatal(err)
	}
	row := historyRow{Kind: "photo", MediaURL: "https://photo.zdn.vn/photo"}
	for _, mime := range []string{"image/jpg", "application/octet-stream", "image/png"} {
		c := convertHistoryRow(t.Context(), &historyUploadBot{}, "!r:test", row, fakeFetch(buf.Bytes(), mime, nil, nil)).Content
		if c.File == nil || c.Info == nil || c.Info.MimeType != "image/jpeg" || c.Info.Width != 9 || c.Info.Height != 13 || !strings.HasSuffix(c.FileName, ".jpg") {
			t.Fatalf("photo metadata %+v", c.Info)
		}
	}
	msg := zalolib.LiveMessage{Kind: zalolib.LiveKindFile, Media: &zalolib.LiveMedia{Title: "Report.PDF", URL: "https://files.zdn.vn/download.bin"}}
	c := convertLivePart(t.Context(), &fakeUploader{}, "!r:test", msg, fakeFetch([]byte("%PDF-1.7"), "application/octet-stream", nil, nil)).Content
	if c.MsgType != event.MsgFile || c.FileName != "Report.PDF" || c.Info.MimeType != "application/pdf" {
		t.Fatalf("file metadata %+v", c.Info)
	}
}
