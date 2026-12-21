// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"fmt"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// Request a catalog rendition only for a known sticker. Never trust a sprite
// sheet as a standalone image. The static rendition works without a session.
func (c *ZaloClient) mediaFetch(cat, sid int64) mediaFetcher {
	fallback := liveMediaFetch
	session, ok := c.session.(*liveSession)
	if !ok || sid <= 0 || cat < 0 {
		return fallback
	}
	static, ok := stickerImageURL(cat, sid)
	if !ok {
		return fallback
	}
	return func(ctx context.Context, raw string) ([]byte, string, error) {
		if raw != static {
			return fallback(ctx, raw)
		}
		detailCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if cat == 0 && sid <= 30 {
			link := fmt.Sprintf("https://stc-chat.zdn.vn/images/stickers/default/%d.gif", sid)
			if data, _, err := fallback(detailCtx, link); err == nil && sniffImageMIME(data) == "image/gif" {
				return data, "image/gif", nil
			}
			return fallback(ctx, raw)
		}
		d := session.stickerCatalog(detailCtx, cat, sid)
		frames := number(d["totalFrames"])
		if frames > 1 || number(d["ext"]) == 2 {
			if link := spriteURL(d); link != "" && link != raw {
				if data, _, err := fallback(detailCtx, link); err == nil {
					if animated := animatedSticker(detailCtx, data, frames, number(d["duration"])); animated != nil {
						return animated, sniffImageMIME(animated), nil
					}
				}
			}
		}
		for _, field := range []string{"stickerGifUrl", "stickerWebpUrl", "stickerUrl"} {
			link := firstString(d, field)
			if !trustedZaloHTTPS(link) || link == firstString(d, "stickerSpriteUrl") || link == raw || detailCtx.Err() != nil {
				continue
			}
			data, _, err := fallback(detailCtx, link)
			if err == nil && sniffImageMIME(data) != "application/octet-stream" {
				return data, sniffImageMIME(data), nil
			}
		}
		return fallback(ctx, raw)
	}
}

func (s *liveSession) stickerCatalog(ctx context.Context, cat, sid int64) map[string]any {
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.Sticker, "")
	s.mu.RUnlock()
	if !validMediaService(host) {
		return nil
	}
	r, err := s.encryptedRequest(ctx, "GET", host, "/api/message/sticker/sticker_detail", zalolib.StickerDetailRequest{SID: sid})
	if err != nil || fmt.Sprint(r["error_code"]) != "0" {
		return nil
	}
	d := responseData(r)
	if fmt.Sprint(d["cateId"]) != fmt.Sprint(cat) || number(d["id"]) != sid {
		return nil
	}
	return d
}
