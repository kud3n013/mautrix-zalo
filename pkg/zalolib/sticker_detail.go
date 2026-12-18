package zalolib

import (
	"context"
)

// StickerDetailRequest is the sticker_detail GET param object. zca-js
// getStickersDetail and the desktop bundle send only {sid}.
type StickerDetailRequest struct {
	SID int64 `json:"sid"`
}

// StickerDetail holds the image fields of a sticker_detail response (zca-js
// StickerDetail model). stickerWebpUrl may be null on the wire. The bridge
// does not call this RPC for inbound stickers; it draws the static URL from
// StickerImageURL instead.
type StickerDetail struct {
	ID             int64  `json:"id"`
	CateID         int64  `json:"cateId"`
	Type           int64  `json:"type"`
	StickerURL     string `json:"stickerUrl"`
	StickerWebpURL string `json:"stickerWebpUrl"`
	StickerGifURL  string `json:"stickerGifUrl"`
}

// GetStickerDetail calls /api/message/sticker/sticker_detail with {sid}.
func (c *APIClient) GetStickerDetail(ctx context.Context, req StickerDetailRequest) (StickerDetail, error) {
	if req.SID <= 0 {
		return StickerDetail{}, invalidf("sticker detail requires a sticker id")
	}
	response, err := c.call(ctx, "sticker_detail", "GET", req)
	if err != nil {
		return StickerDetail{}, err
	}
	var detail StickerDetail
	if err := decodeAPIData(response.Body, &detail); err != nil {
		return StickerDetail{}, err
	}
	return detail, nil
}

// StickerDetail is a short alias for callers that use operation names.
func (c *APIClient) StickerDetail(ctx context.Context, sid int64) (StickerDetail, error) {
	return c.GetStickerDetail(ctx, StickerDetailRequest{SID: sid})
}
