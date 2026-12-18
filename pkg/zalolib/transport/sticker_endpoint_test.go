package transport

import "testing"

// sticker_detail is GET {sid} on the sticker service with command id 11279
// (desktop bundle / zca-js). The bridge does not call it for live stickers.
func TestStickerDetailEndpointCommandID(t *testing.T) {
	if CmdStickerDetail != 11279 {
		t.Fatalf("CmdStickerDetail = %d, want 11279", CmdStickerDetail)
	}
	got, ok := EndpointByName("sticker_detail")
	if !ok || got.Domain != "sticker" || got.Path != "/api/message/sticker/sticker_detail" || got.CommandID != 11279 {
		t.Fatalf("sticker_detail = %+v", got)
	}
}
