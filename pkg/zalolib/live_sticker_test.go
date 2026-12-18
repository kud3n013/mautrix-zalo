package zalolib

import (
	"encoding/json"
	"testing"
)

// A live chat.sticker carries its identity as catId/id (zca-js, desktop);
// cateId and stickerId are accepted as aliases. No RPC is involved.
func TestLiveStickerParsesIdentity(t *testing.T) {
	cases := map[string]struct {
		content any
		catID   int64
		id      int64
	}{
		"catId/id numbers":       {map[string]any{"catId": 10293, "id": 46512, "type": 7}, 10293, 46512},
		"cateId/stickerId alias": {map[string]any{"cateId": 10293, "stickerId": 46512}, 10293, 46512},
		"built-in set":           {map[string]any{"catId": 0, "id": 3}, 0, 3},
		"numeric strings":        {map[string]any{"catId": "10293", "id": "46512"}, 10293, 46512},
		"primary wins":           {map[string]any{"catId": 1, "cateId": 2, "id": 5, "stickerId": 6}, 1, 5},
		"content as JSON string": {`{"catId":10293,"id":46512}`, 10293, 46512},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			msg := liveItem(t, WireTypeSticker, tc.content)
			if msg.Kind != LiveKindSticker || msg.Unsupported != "" {
				t.Fatalf("kind = %q unsupported = %q", msg.Kind, msg.Unsupported)
			}
			if msg.Sticker == nil || msg.Sticker.CatID != tc.catID || msg.Sticker.ID != tc.id {
				t.Fatalf("sticker = %+v, want %d/%d", msg.Sticker, tc.catID, tc.id)
			}
			if msg.Media != nil || msg.Text != "" {
				t.Fatalf("sticker leaked into media/text: %+v %q", msg.Media, msg.Text)
			}
		})
	}
}

// A sticker whose ids are missing or invalid keeps its kind and carries an
// explicit reason, never a guessed identity.
func TestLiveStickerMissingIDsIsExplicit(t *testing.T) {
	cases := map[string]struct {
		content any
		reason  string
	}{
		"no content object": {"hello", "chat.sticker without a content object"},
		"no id":             {map[string]any{"catId": 10293}, "chat.sticker without a sticker id"},
		"zero id":           {map[string]any{"catId": 0, "id": 0}, "chat.sticker without a sticker id"},
		"negative id":       {map[string]any{"catId": 1, "id": -4}, "chat.sticker without a sticker id"},
		"non-numeric id":    {map[string]any{"catId": 1, "id": "abc"}, "chat.sticker without a sticker id"},
		"fractional id":     {map[string]any{"catId": 1, "id": 4.5}, "chat.sticker without a sticker id"},
		"no category":       {map[string]any{"id": 46512}, "chat.sticker without a sticker category"},
		"negative category": {map[string]any{"catId": -1, "id": 46512}, "chat.sticker without a sticker category"},
		"null category":     {json.RawMessage(`{"catId":null,"id":46512}`), "chat.sticker without a sticker category"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			msg := liveItem(t, WireTypeSticker, tc.content)
			if msg.Kind != LiveKindSticker || msg.Sticker != nil || msg.Unsupported != tc.reason {
				t.Fatalf("kind = %q sticker = %+v unsupported = %q, want %q", msg.Kind, msg.Sticker, msg.Unsupported, tc.reason)
			}
		})
	}
}

func TestLiveStickerIsNotDownloadableMedia(t *testing.T) {
	if LiveKindSticker.IsMedia() {
		t.Fatal("sticker must not use the href media path")
	}
}
