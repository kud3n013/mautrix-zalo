package zalolib

import (
	"bytes"
	"encoding/json"
	"strings"
)

// SeenItem describes one message in a seenv2 request, as sendSeen in the web
// client builds it. The names are the wire names. TS, ST, AT and CMD are the
// values Zalo sent with the message, or -1.
type SeenItem struct {
	CliMsgID string          `json:"cmi"`
	MsgID    string          `json:"gmi"`
	From     string          `json:"si"`
	To       string          `json:"di"`
	MsgType  string          `json:"mt"`
	ST       json.RawMessage `json:"st"`
	AT       json.RawMessage `json:"at"`
	CMD      json.RawMessage `json:"cmd"`
	TS       json.RawMessage `json:"ts"`
}

// parseSeenItem returns nil when the message can't be named exactly.
func parseSeenItem(msg LiveMessage, item map[string]json.RawMessage) *SeenItem {
	if msg.FromSelf || msg.MsgID == "" || msg.CliMsgID == "" || msg.WireType == "" {
		return nil
	}
	to := msg.ToUID
	if !msg.IsGroup {
		to = SelfUID
	}
	return &SeenItem{
		CliMsgID: msg.CliMsgID, MsgID: msg.MsgID, From: msg.FromUID, To: strings.TrimPrefix(to, GroupIDPrefix), MsgType: msg.WireType,
		ST: seenScalar(item["st"]), AT: seenScalar(item["at"]), CMD: seenScalar(item["cmd"]), TS: seenScalar(item["ts"]),
	}
}

// seenScalar copies a number or a non-empty string unchanged.
func seenScalar(raw json.RawMessage) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && (raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9') || (raw[0] == '"' && len(raw) > 2)) {
		return bytes.Clone(raw)
	}
	return json.RawMessage("-1")
}
