package zalolib

import (
	"context"
	"encoding/json"
)

// StickerDetailRequest is the exact identity pair used by sticker_detail.
type StickerDetailRequest struct {
	CatID string `json:"catId"`
	ID    string `json:"id"`
}

// StickerDetail contains the fields needed by a caller to locate the sticker
// image. Unknown fields are intentionally not discarded by the raw response
// returned from GetStickerDetail.
type StickerDetail struct {
	CatID      string          `json:"catId,omitempty"`
	ID         string          `json:"id,omitempty"`
	StickerURL string          `json:"stickerUrl,omitempty"`
	WebP       json.RawMessage `json:"webp,omitempty"`
}

// GetStickerDetail calls /api/message/sticker/sticker_detail with catId and id.
func (c *APIClient) GetStickerDetail(ctx context.Context, req StickerDetailRequest) (StickerDetail, error) {
	if req.CatID == "" || req.ID == "" {
		return StickerDetail{}, invalidf("sticker detail requires catId and id")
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
func (c *APIClient) StickerDetail(ctx context.Context, catID, id string) (StickerDetail, error) {
	return c.GetStickerDetail(ctx, StickerDetailRequest{CatID: catID, ID: id})
}
