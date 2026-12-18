package zalolib

import (
	"context"
	"errors"
	"testing"
)

// sticker_detail takes GET params {sid} (zca-js getStickersDetail and the
// desktop bundle); catId is not part of the request.
func TestGetStickerDetailSendsOnlySID(t *testing.T) {
	var got APIRequest
	client := &APIClient{Do: func(_ context.Context, request APIRequest) (APIResponse, error) {
		got = request
		return APIResponse{StatusCode: 200, Body: []byte(`{"error_code":0,"data":{"id":46512,"cateId":10293,"type":7,"stickerUrl":"https://zalo-api.zadn.vn/s.png","stickerWebpUrl":null,"stickerGifUrl":"https://zalo-api.zadn.vn/s.gif"}}`)}, nil
	}}
	detail, err := client.GetStickerDetail(context.Background(), StickerDetailRequest{SID: 46512})
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != "GET" || got.Endpoint.Path != "/api/message/sticker/sticker_detail" || string(got.Payload) != `{"sid":46512}` {
		t.Fatalf("request = %s %s %s", got.Method, got.Endpoint.Path, got.Payload)
	}
	if detail.ID != 46512 || detail.CateID != 10293 || detail.StickerURL != "https://zalo-api.zadn.vn/s.png" || detail.StickerWebpURL != "" || detail.StickerGifURL != "https://zalo-api.zadn.vn/s.gif" {
		t.Fatalf("detail = %+v", detail)
	}
	if _, err := client.GetStickerDetail(context.Background(), StickerDetailRequest{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty sid error = %v, want ErrInvalid", err)
	}
}
