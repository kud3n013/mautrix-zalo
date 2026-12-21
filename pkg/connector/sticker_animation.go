// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/png"
	"net/url"
)

// Catalog sprites are either a horizontal strip of square PNG frames or
// a single animated WebP. Never upload the entire strip as a sticker.
func animatedSticker(ctx context.Context, data []byte, frames, duration int64) []byte {
	if len(data) > 8<<20 || ctx.Err() != nil {
		return nil
	}
	switch sniffImageMIME(data) {
	case "image/gif":
		return data
	case "image/webp":
		if animatedWebP(data) {
			return data
		}
		return nil
	case "image/png":
	default:
		return nil
	}
	if frames < 2 || frames > 150 {
		return nil
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Height <= 0 || cfg.Height > 512 || cfg.Width != cfg.Height*int(frames) || cfg.Width*cfg.Height > 4<<20 {
		return nil
	}
	strip, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	if duration <= 0 || duration > 655350 {
		duration = 250
	}
	delay := max(2, int((duration+5)/10))
	bounds := image.Rect(0, 0, cfg.Height, cfg.Height)
	anim := &gif.GIF{LoopCount: 0}
	// Index zero is transparent, including the canvas cleared between frames.
	colors := append(color.Palette{color.Transparent}, palette.Plan9[:255]...)
	colors[255] = color.White
	anim.Config = image.Config{Width: cfg.Height, Height: cfg.Height, ColorModel: colors}
	for n := 0; n < int(frames); n++ {
		if ctx.Err() != nil {
			return nil
		}
		frame := image.NewPaletted(bounds, colors)
		draw.FloydSteinberg.Draw(frame, bounds, strip, image.Pt(n*cfg.Height, 0))
		anim.Image = append(anim.Image, frame)
		anim.Delay = append(anim.Delay, delay)
		anim.Disposal = append(anim.Disposal, gif.DisposalBackground)
	}
	var buf bytes.Buffer
	if gif.EncodeAll(&buf, anim) != nil {
		return nil
	}
	return buf.Bytes()
}

// Inspect RIFF chunk boundaries instead of searching compressed pixels.
func animatedWebP(data []byte) bool {
	if len(data) < 12 || sniffImageMIME(data) != "image/webp" || uint64(binary.LittleEndian.Uint32(data[4:]))+8 != uint64(len(data)) {
		return false
	}
	animation, frames := false, 0
	for b := data[12:]; len(b) > 0; {
		if len(b) < 8 {
			return false
		}
		size := uint64(binary.LittleEndian.Uint32(b[4:]))
		next := 8 + size + size%2
		if next > uint64(len(b)) {
			return false
		}
		switch string(b[:4]) {
		case "ANIM":
			animation = size == 6
		case "ANMF":
			if animation && size >= 16 {
				frames++
			}
		}
		b = b[next:]
	}
	return frames >= 2
}

func spriteURL(detail map[string]any) string {
	raw := firstString(detail, "stickerSpriteUrl")
	if !trustedZaloHTTPS(raw) {
		return ""
	}
	if checksum := firstString(detail, "checksum"); checksum != "" {
		u, _ := url.Parse(raw)
		q := u.Query()
		if !q.Has("checksum") {
			q.Set("checksum", checksum)
			u.RawQuery = q.Encode()
		}
		return u.String()
	}
	return raw
}
