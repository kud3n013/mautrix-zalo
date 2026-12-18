package zalolib

import (
	"encoding/json"
	"strconv"
)

// Unsupported reasons for a chat.sticker whose identity cannot be read.
const (
	stickerNoContent  = WireTypeSticker + " without a content object"
	stickerNoID       = WireTypeSticker + " without a sticker id"
	stickerNoCategory = WireTypeSticker + " without a sticker category"
)

// classifyLiveSticker reads the sticker identity from a chat.sticker content
// object. catId/id are the wire names (zca-js, desktop); cateId/stickerId are
// accepted when the primary key is absent. The sticker id must be positive
// and the category non-negative (0 is the built-in set). Anything else keeps
// LiveKindSticker with an explicit Unsupported reason and no identity.
func classifyLiveSticker(msg *LiveMessage, obj map[string]json.RawMessage) {
	msg.Kind = LiveKindSticker
	if obj == nil {
		msg.Unsupported = stickerNoContent
		return
	}
	id, ok := stickerField(obj, "id", "stickerId")
	if !ok || id <= 0 {
		msg.Unsupported = stickerNoID
		return
	}
	catID, ok := stickerField(obj, "catId", "cateId")
	if !ok || catID < 0 {
		msg.Unsupported = stickerNoCategory
		return
	}
	msg.Sticker = &LiveSticker{CatID: catID, ID: id}
}

// stickerField returns the first present key as an integer. A JSON integer
// or a canonical base-10 string is accepted.
func stickerField(obj map[string]json.RawMessage, keys ...string) (int64, bool) {
	for _, key := range keys {
		raw := obj[key]
		if !rawPresent(raw) {
			continue
		}
		if s, isString := jsonStringValue(raw); isString {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil || strconv.FormatInt(n, 10) != s {
				return 0, false
			}
			return n, true
		}
		return jsonInteger(raw)
	}
	return 0, false
}
