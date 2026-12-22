// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"strings"
)

// CallStage is what a voip control means for someone watching the call.
type CallStage int

const (
	// CallOther changes nothing for a ringing call.
	CallOther CallStage = iota
	// CallRinging is an incoming call that has just started to ring.
	CallRinging
	// CallOver means the call was cancelled, ended, or handled on a device.
	CallOver
)

// CallOutcome is how a group call ended for this account. It is empty if the
// signal does not tell.
type CallOutcome string

const (
	CallAnswered CallOutcome = "answered"
	CallDeclined CallOutcome = "declined"
	CallMissed   CallOutcome = "missed"
)

const (
	CallTypeVoice = "voice"
	CallTypeVideo = "video"

	// callStatusDelivered is the answer status that a phone reports when it
	// starts to ring. It does not mean that anyone answered.
	callStatusDelivered = "5"
	callStatusAccepted  = "0"
	callStatusRejected  = "3"

	// These are the reasons in the group_end_call that this account's other
	// sessions get when its phone answers or declines. Both come from real
	// calls.
	groupEndAnswered = "1"
	groupEndDeclined = "2"
)

// CallSignal is one voip control from the control queue. It only describes the
// call: the relay addresses and session keys in the control are not kept.
type CallSignal struct {
	Act    string
	Stage  CallStage
	Group  bool
	CallID string // Empty if missing or invalid.
	ChatID string // Conversation id: the caller, or "g" + group id.
	// CallerUID is the caller's user id. In a group call it is a guess from an
	// undocumented field, so check that it is a known person.
	CallerUID string
	// CallerName is the caller's name, or the host's name in a group call.
	CallerName string
	// Own is set when this account started the call.
	Own bool
	// CallType is empty if the control does not state it.
	CallType        string
	Status          string
	Outcome         CallOutcome // Group calls that are over only.
	TimestampMillis int64
	// HasDetails tells a full call offer from a stub that only has an id.
	HasDetails bool
	// OverKeys link the controls of one call. A CallOver signal has one key,
	// and a CallRinging signal lists every key that ends it for this account.
	OverKeys []string
}

// ParseCallSignal reads a control item, and reports false for controls that
// are not about a call. selfUID is the account's user id. selfMediaUID is its
// 32-bit id, which calls use for the same person, and may be empty.
func ParseCallSignal(ctrl map[string]any, selfUID, selfMediaUID string) (CallSignal, bool) {
	content, _ := ctrl["content"].(map[string]any)
	if kind, _ := content["act_type"].(string); kind != "voip" {
		return CallSignal{}, false
	}
	raw, err := json.Marshal(content)
	if err != nil {
		return CallSignal{}, false
	}
	obj := contentObject(raw)
	data := contentObject(obj["data"])
	params := contentObject(data["params"])
	sig := CallSignal{Act: wireString(obj, "act"), TimestampMillis: wireTimestamp(data["ts"])}
	sig.Group = strings.HasPrefix(sig.Act, "group_")
	sig.HasDetails = wireString(params, "extendData") != "" || contentObject(params["extendData"]) != nil || contentObject(data["callSetting"]) != nil
	sig.Status = wireID(data["status"])
	if sig.Group {
		sig.CallID = positiveID(data["id"])
		if sig.CallID == "" {
			sig.CallID = positiveID(data["callId"])
		}
		sig.readGroup(data, selfMediaUID)
		return sig, true
	}
	sig.CallID = positiveID(data["callId"])
	if sig.CallID == "" {
		sig.CallID = positiveID(data["id"])
	}
	if sig.Status == "" {
		sig.Status = wireID(params["status"])
	}
	switch sig.Act {
	case "request":
		sig.Stage = CallRinging
		sig.CallerUID = positiveID(data["uidN"])
		sig.ChatID = sig.CallerUID
		sig.CallerName = strings.TrimSpace(wireString(params, "Dname"))
		sig.CallType = callType(contentObject(params["extendData"])["callType"])
		from := positiveID(data["uidFrom"])
		sig.Own = sig.CallerUID != "" && sig.CallerUID == selfUID || from != "" && from == selfMediaUID
	case "cancel", "end_call", "reject", "busy":
		sig.Stage = CallOver
	case "answer":
		if sig.Status != callStatusDelivered {
			sig.Stage = CallOver
		}
	}
	if sig.Stage != CallOther && sig.CallID != "" {
		sig.OverKeys = []string{"d/" + sig.CallID}
	}
	return sig, true
}

func (sig *CallSignal) readGroup(data map[string]json.RawMessage, selfMediaUID string) {
	key := func(what, uid string) string {
		if uid == "" {
			uid = "0"
		}
		return "g/" + sig.CallID + "/" + what + "/" + uid
	}
	from := positiveID(data["fromId"])
	if from == "" {
		from = positiveID(data["userId"])
	}
	bySelf := from != "" && (from == selfMediaUID || from == positiveID(data["receiverId"]))
	switch sig.Act {
	case "group_request":
		sig.Stage = CallRinging
		// Like uidN and uidFrom in a direct call, groupNoiseId is the id that
		// messages use and groupId is a 32-bit one.
		for _, name := range []string{"groupNoiseId", "groupId"} {
			group := strings.TrimPrefix(strings.TrimPrefix(wireID(data[name]), "group_"), "g")
			if positiveDigits(group) {
				sig.ChatID = "g" + group
				break
			}
		}
		sig.CallType = callType(data["callType"])
		host, self := positiveID(data["hostCall"]), positiveID(data["receiverId"])
		sig.Own = host != "" && (host == self || host == selfMediaUID)
		sig.CallerName = groupCallHost(data["partnerInfo"], host)
		sig.CallerUID = noiseUID(data["mapNoiseId"], host)
		if sig.CallID == "" {
			return
		}
		// The room ends for everyone if the host or the server (0) ends it.
		// Any other member only leaves it.
		sig.OverKeys = []string{key("end", ""), key("answer", "")}
		if host != "" {
			sig.OverKeys = append(sig.OverKeys, key("end", host))
		}
		for _, uid := range []string{self, selfMediaUID} {
			if uid != "" {
				sig.OverKeys = append(sig.OverKeys, key("end", uid), key("answer", uid))
			}
		}
	case "group_cancel", "group_end_call":
		sig.Stage = CallOver
		if !bySelf {
			sig.Outcome = CallMissed
		} else if reason := wireID(data["reason"]); reason == groupEndAnswered {
			sig.Outcome = CallAnswered
		} else if reason == groupEndDeclined {
			sig.Outcome = CallDeclined
		}
		if sig.CallID != "" {
			sig.OverKeys = []string{key("end", from)}
		}
	case "group_answer":
		if status := wireID(contentObject(data["extraData"])["status"]); status != "" {
			sig.Status = status
		}
		if sig.Status == callStatusDelivered {
			return
		}
		sig.Stage = CallOver
		if bySelf && sig.Status == callStatusAccepted {
			sig.Outcome = CallAnswered
		} else if bySelf && sig.Status == callStatusRejected {
			sig.Outcome = CallDeclined
		}
		if sig.CallID != "" {
			sig.OverKeys = []string{key("answer", from)}
		}
	}
}

func groupCallHost(raw json.RawMessage, host string) string {
	if s, ok := jsonStringValue(raw); ok {
		raw = json.RawMessage(s)
	}
	items, err := rawArray(raw)
	if err != nil || host == "" {
		return ""
	}
	for _, item := range items {
		if member := contentObject(item); positiveID(member["userId"]) == host {
			return strings.TrimSpace(wireString(member, "name"))
		}
	}
	return ""
}

// noiseUID looks up the user id that messages use for a 32-bit call id. No
// client reads mapNoiseId. "Noise id" is Zalo's name for the long ids, as in
// groupNoiseId, but the direction of the map is not known, so accept both.
func noiseUID(raw json.RawMessage, callUID string) string {
	ids := contentObject(raw)
	if callUID == "" || ids == nil {
		return ""
	}
	if uid := positiveID(ids[callUID]); uid != "" {
		return uid
	}
	for uid, value := range ids {
		if positiveDigits(uid) && positiveID(value) == callUID {
			return uid
		}
	}
	return ""
}

func callType(raw json.RawMessage) string {
	switch wireID(raw) {
	case "0":
		return CallTypeVoice
	case "1":
		return CallTypeVideo
	}
	return ""
}

// positiveID returns a decimal id, or an empty string for zero, a negative
// number, or anything that is not a number.
func positiveID(raw json.RawMessage) string {
	if s := wireID(raw); positiveDigits(s) {
		return s
	}
	return ""
}

func positiveDigits(s string) bool {
	return len(s) <= 20 && strings.Trim(s, "0") != "" && strings.Trim(s, "0123456789") == ""
}

// callReasonDeclined is params.reason when the called person declined.
const callReasonDeclined = "3"

// readCall reads the params of a call's log entry.
func (n *LiveNotice) readCall(params map[string]json.RawMessage) {
	n.CallType = callType(params["calltype"])
	caller := params["isCaller"]
	n.CallOutgoing = wireID(caller) == "1" || string(caller) == "true"
	n.CallDeclined = n.Action == ActionMissCall && caller != nil && !n.CallOutgoing && wireID(params["reason"]) == callReasonDeclined
}
