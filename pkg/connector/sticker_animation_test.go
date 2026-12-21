// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"testing"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"maunium.net/go/mautrix/event"
)

func testStickerStrip(t *testing.T) []byte {
	t.Helper()
	strip := image.NewNRGBA(image.Rect(0, 0, 4, 2))
	strip.Set(0, 0, color.NRGBA{R: 255, A: 255})
	strip.Set(3, 1, color.NRGBA{B: 255, A: 255})
	var b bytes.Buffer
	if err := png.Encode(&b, strip); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestCatalogStickerAnimation(t *testing.T) {
	old := liveMediaFetch
	defer func() { liveMediaFetch = old }()
	static, _ := stickerImageURL(10362, 22469)
	const sprite = "https://zalo-api.zadn.vn/strip.png?v=1"
	s := outboundSession()
	c := &ZaloClient{session: s}
	s.meta.ServiceMap.Sticker = []string{"https://tt-sticker-wpa.chat.zalo.me"}
	detail := map[string]any{"id": 22469, "cateId": 10362, "stickerSpriteUrl": sprite, "totalFrames": 2, "duration": 300, "checksum": "abc"}
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		return jsonResponse(map[string]any{"error_code": 0, "data": detail}), nil
	}
	strip := testStickerStrip(t)
	liveMediaFetch = func(_ context.Context, raw string) ([]byte, string, error) {
		switch raw {
		case sprite + "&checksum=abc", "https://zalo-api.zadn.vn/strip.png?checksum=abc&v=1":
			return strip, "image/png", nil
		case static:
			return webpBytes, "image/webp", nil
		default:
			t.Fatalf("unexpected fetch %s", raw)
			return nil, "", nil
		}
	}
	up := &fakeUploader{}
	part := convertLiveSticker(t.Context(), up, "!r:example.org", liveSticker(10362, 22469), c.mediaFetch(10362, 22469))
	info := part.Content.Info
	if part.Type != event.EventSticker || up.mimeType != "image/gif" || info == nil || info.MimeType != "image/gif" || info.Width != 2 || info.Height != 2 {
		t.Fatalf("unexpected sticker metadata %+v", info)
	}
	g, err := gif.DecodeAll(bytes.NewReader(up.data))
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Image) != 2 || g.LoopCount != 0 {
		t.Fatal("expected looping two-frame GIF")
	}
	for i, f := range g.Image {
		if g.Delay[i] != 30 || g.Disposal[i] != gif.DisposalBackground || f.ColorIndexAt(1-i, 1-i) != 0 {
			t.Fatalf("bad timing or transparency on frame %d", i)
		}
		r, _, b, a := f.At(i, i).RGBA()
		if a == 0 || (i == 0 && r <= b) || (i == 1 && b <= r) {
			t.Fatalf("wrong color on frame %d", i)
		}
	}
	detail["totalFrames"] = 3
	for _, link := range []string{sprite, "https://evil.example/strip"} {
		detail["stickerSpriteUrl"] = link
		data, _, err := c.mediaFetch(10362, 22469)(t.Context(), static)
		if err != nil || !bytes.Equal(data, webpBytes) {
			t.Fatal("expected static fallback", err)
		}
	}
	liveMediaFetch = func(_ context.Context, raw string) ([]byte, string, error) {
		if raw != "https://stc-chat.zdn.vn/images/stickers/default/1.gif" {
			t.Fatal(raw)
		}
		return up.data, "", nil
	}
	builtin, _ := stickerImageURL(0, 1)
	data, mime, err := c.mediaFetch(0, 1)(t.Context(), builtin)
	if err != nil || mime != "image/gif" || !bytes.Equal(data, up.data) {
		t.Fatal("builtin GIF unavailable", err)
	}
}

func TestStickerStripLimits(t *testing.T) {
	strip := testStickerStrip(t)
	for _, n := range []int64{0, 1, 3, 151} {
		if animatedSticker(t.Context(), strip, n, 0) != nil {
			t.Fatal("accepted invalid frame count", n)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if animatedSticker(ctx, strip, 2, 0) != nil {
		t.Fatal("ignored cancellation")
	}
	g, err := gif.DecodeAll(bytes.NewReader(animatedSticker(t.Context(), strip, 2, 0)))
	if err != nil || g.Delay[0] != 25 {
		t.Fatal("default delay", err)
	}
}

func TestAnimatedWebPChunks(t *testing.T) {
	b := []byte("RIFF____WEBPANIM\x06\x00\x00\x00......")
	for i := 1; i <= 2; i++ {
		b = append(b, []byte("ANMF\x10\x00\x00\x00................")...)
		binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
		if animatedWebP(b) != (i == 2) {
			t.Fatal("frame count", i)
		}
	}
	if !bytes.Equal(animatedSticker(t.Context(), b, 0, 0), b) {
		t.Fatal("lost WebP animation")
	}
	b[30] = 255
	if animatedWebP(b) {
		t.Fatal("accepted truncated chunk")
	}
}
