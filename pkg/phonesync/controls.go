// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"encoding/json"
	"strconv"
	"strings"
)

// ControlKind is the decoded meaning of one phone-sync control item. The
// mapping follows ctdozlite's extract_sync_control_events_v2 (chat.rs), which
// mirrors Zalo PC's handling of act_type transfer_sync2 / transfer_msg /
// syncmsgmb control actions.
type ControlKind int

const (
	CtrlUnknown ControlKind = iota
	// CtrlTransferAfterLogin carries the temp_key issued right after a QR login.
	CtrlTransferAfterLogin
	// CtrlWaitingConfirm means the phone shows the confirmation prompt (status 3).
	CtrlWaitingConfirm
	// CtrlMobileActive means the phone resumed uploading (status 1).
	CtrlMobileActive
	// CtrlMobileIdle means the phone app went to the background (status 2).
	CtrlMobileIdle
	// CtrlConfirmed means the user approved on the phone (status 4/5 or user_action 1/3).
	CtrlConfirmed
	// CtrlRejected means the user declined on the phone (status 6 or user_action 0).
	CtrlRejected
	// CtrlCancelled means the user cancelled an in-progress sync on the phone (status 7).
	CtrlCancelled
	// CtrlMobileBusy means the phone is busy with another backup/restore (status 8).
	CtrlMobileBusy
	// CtrlMobileLowStorage is status 9.
	CtrlMobileLowStorage
	// CtrlMobileLogout is status 10.
	CtrlMobileLogout
	// CtrlBatch is an upload_batch with a download URL.
	CtrlBatch
	// CtrlEmptyDone is an upload_batch with isLast and no URL.
	CtrlEmptyDone
	// CtrlError is transfer_error or an upload_batch with err != 0.
	CtrlError
)

func (k ControlKind) String() string {
	switch k {
	case CtrlTransferAfterLogin:
		return "transfer_after_login"
	case CtrlWaitingConfirm:
		return "waiting_confirm"
	case CtrlMobileActive:
		return "mobile_active"
	case CtrlMobileIdle:
		return "mobile_idle"
	case CtrlConfirmed:
		return "confirmed"
	case CtrlRejected:
		return "rejected"
	case CtrlCancelled:
		return "cancelled"
	case CtrlMobileBusy:
		return "mobile_busy"
	case CtrlMobileLowStorage:
		return "mobile_low_storage"
	case CtrlMobileLogout:
		return "mobile_logout"
	case CtrlBatch:
		return "batch"
	case CtrlEmptyDone:
		return "empty_done"
	case CtrlError:
		return "error"
	default:
		return "unknown"
	}
}

const (
	BatchTypeMessage  = 1
	BatchTypeMetadata = 2
)

// ControlEvent is one typed phone-sync control action.
type ControlEvent struct {
	Kind ControlKind
	// SyncID is empty when the control did not name a session.
	SyncID    string
	TempKey   string
	Bypass    bool
	URL       string
	BatchType int
	Idx       int
	HasIdx    bool
	IsLast    bool
	Err       int64
	Message   string
	// V2 is true for act_type transfer_sync2. V1 controls (transfer_msg,
	// syncmsgmb) without a sync id are not routed to V2 sessions.
	V2 bool
}

// ExtractControlEvents decodes the phone-sync actions from a decrypted
// control payload's data node. It accepts {controls:[...]}, a bare array, or a
// single control object, and both object and stringified-JSON data fields.
func ExtractControlEvents(dataNode any) []ControlEvent {
	var candidates []any
	switch node := dataNode.(type) {
	case map[string]any:
		if arr, ok := node["controls"].([]any); ok {
			candidates = arr
		} else {
			candidates = []any{node}
		}
	case []any:
		for _, item := range node {
			if m, ok := item.(map[string]any); ok {
				if sub, ok := m["controls"].([]any); ok {
					candidates = append(candidates, sub...)
					continue
				}
			}
			candidates = append(candidates, item)
		}
	default:
		return nil
	}
	var out []ControlEvent
	for _, raw := range candidates {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		c := item
		if content, ok := item["content"].(map[string]any); ok {
			c = content
		}
		actType, _ := c["act_type"].(string)
		if actType != "transfer_msg" && actType != "syncmsgmb" && actType != "transfer_sync2" {
			continue
		}
		act, _ := c["act"].(string)
		var data map[string]any
		switch d := c["data"].(type) {
		case string:
			_ = decodeJSON([]byte(d), &data)
		case map[string]any:
			data = d
		}
		if data == nil {
			data = map[string]any{}
		}
		v2 := actType == "transfer_sync2"
		syncID := strings.TrimSpace(str(data["syncId"]))
		switch act {
		case "transfer_after_login":
			if tk := strings.TrimSpace(str(data["temp_key"])); tk != "" {
				out = append(out, ControlEvent{Kind: CtrlTransferAfterLogin, TempKey: tk, V2: v2})
			}
		case "user_confirm":
			ua, ok := i64(data["user_action"])
			if !ok {
				continue
			}
			ev := ControlEvent{SyncID: syncID, V2: v2}
			switch ua {
			case 1, 3:
				ev.Kind, ev.Bypass = CtrlConfirmed, ua == 3
			case 2:
				ev.Kind = CtrlMobileBusy
			case 0:
				ev.Kind = CtrlRejected
			default:
				continue
			}
			out = append(out, ev)
		case "transfer_status":
			st, ok := i64(data["status"])
			if !ok {
				continue
			}
			ev := ControlEvent{SyncID: syncID, V2: v2}
			switch st {
			case 1:
				ev.Kind = CtrlMobileActive
			case 2:
				ev.Kind = CtrlMobileIdle
			case 3:
				ev.Kind = CtrlWaitingConfirm
			case 4:
				ev.Kind = CtrlConfirmed
			case 5:
				ev.Kind, ev.Bypass = CtrlConfirmed, true
			case 6:
				ev.Kind = CtrlRejected
			case 7:
				ev.Kind = CtrlCancelled
			case 8:
				ev.Kind = CtrlMobileBusy
			case 9:
				ev.Kind = CtrlMobileLowStorage
			case 10:
				ev.Kind = CtrlMobileLogout
			default:
				continue
			}
			out = append(out, ev)
		case "upload_batch":
			errCode, _ := i64(first(data, "err", "errorCode"))
			bt, _ := i64(data["batchType"])
			ev := ControlEvent{SyncID: syncID, BatchType: int(bt), V2: v2}
			if idx, ok := i64(data["idx"]); ok && idx >= 0 {
				ev.Idx, ev.HasIdx = int(idx), true
			}
			ev.IsLast = flag(data["isLast"])
			if errCode != 0 {
				ev.Kind = CtrlError
				ev.Err = errCode
				ev.Message = str(first(data, "errorMessage", "message"))
				ev.IsLast = ev.IsLast || bt == BatchTypeMetadata
				out = append(out, ev)
				continue
			}
			ev.URL = str(first(data, "msgUrl", "url"))
			switch {
			case ev.URL != "":
				ev.Kind = CtrlBatch
			case ev.IsLast && v2:
				ev.Kind = CtrlEmptyDone
			default:
				ev.Kind = CtrlMobileBusy
			}
			out = append(out, ev)
		case "transfer_error":
			if !v2 {
				// V1 status reports are keyed by pc_name/public_key and are
				// not part of the V2 flow.
				continue
			}
			errCode, ok := i64(first(data, "errorCode", "err"))
			if !ok {
				errCode = -1
			}
			bt, _ := i64(data["batchType"])
			ev := ControlEvent{Kind: CtrlError, SyncID: syncID, Err: errCode, V2: true}
			if idx, ok := i64(data["idx"]); ok && idx >= 0 {
				ev.Idx, ev.HasIdx = int(idx), true
			}
			ev.IsLast = flag(data["isLast"]) || bt == BatchTypeMetadata
			ev.Message = str(first(data, "errorMessage", "message"))
			out = append(out, ev)
		}
	}
	return out
}

func first(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func str(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return ""
	}
}

func i64(v any) (int64, bool) {
	switch v := v.(type) {
	case float64:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	default:
		return 0, false
	}
}

func flag(v any) bool {
	n, ok := i64(v)
	return ok && n == 1
}
