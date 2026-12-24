// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"strings"
)

// GroupMember is a person named by a group control.
type GroupMember struct {
	UID  string
	Name string
}

// GroupMemberSignal is a group control that says who is in the group.
type GroupMemberSignal struct {
	Act    string
	ChatID string // "g" + group id.
	// Known is set for the acts whose meaning is certain. Joined then tells
	// whether Members are in the group or out of it.
	Known   bool
	Joined  bool
	Members []GroupMember
	// Hidden is set if Zalo's apps don't mention the change in the chat.
	Hidden          bool
	TimestampMillis int64
}

// ParseGroupMemberSignal reads a control item, and reports false for controls
// that do not concern the members of a group.
//
// block_member is not Known: the web client changes the member list only when
// a separate remove_member arrives.
func ParseGroupMemberSignal(ctrl map[string]any) (GroupMemberSignal, bool) {
	content, _ := ctrl["content"].(map[string]any)
	if kind, _ := content["act_type"].(string); kind != "group" {
		return GroupMemberSignal{}, false
	}
	raw, err := json.Marshal(content)
	if err != nil {
		return GroupMemberSignal{}, false
	}
	obj := contentObject(raw)
	sig := GroupMemberSignal{Act: wireString(obj, "act")}
	switch sig.Act {
	case "join":
		sig.Known, sig.Joined = true, true
	case "leave", "remove_member":
		sig.Known = true
	case "block_member":
	default:
		return GroupMemberSignal{}, false
	}
	data := contentObject(obj["data"])
	for _, name := range []string{"groupId", "group_id"} {
		if id := positiveID(data[name]); id != "" {
			sig.ChatID = GroupConversationID(id)
			break
		}
	}
	if sig.TimestampMillis = wireTimestamp(data["time"]); sig.TimestampMillis == 0 {
		sig.TimestampMillis = wireTimestamp(obj["ts"])
	}
	sig.Hidden = wireBool(data["hideGroupInfo"])
	members := data["updateMembers"]
	if s, ok := jsonStringValue(members); ok {
		members = json.RawMessage(s)
	}
	items, err := rawArray(members)
	if err != nil {
		items = nil
	}
	for _, item := range items {
		member := contentObject(item)
		if uid := positiveID(member["id"]); uid != "" {
			sig.Members = append(sig.Members, GroupMember{UID: uid, Name: strings.TrimSpace(wireString(member, "dName"))})
		}
	}
	if sig.ChatID == "" || len(sig.Members) == 0 {
		sig.Known = false
	}
	return sig, true
}
