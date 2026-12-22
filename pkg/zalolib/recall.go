package zalolib

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// RecallIDPrefix keeps recall event ids apart from message ids. The item has
// its own msgId, which is not the id of the message it removes.
const RecallIDPrefix = "recall:"

// LiveRecall names the message that was removed. SenderUID wrote that message,
// which in a chat.delete is not always the person who removed it.
type LiveRecall struct {
	MsgID     string
	CliMsgID  string
	SenderUID string
	// OnlyForMe marks a message that this account deleted for itself. It is
	// not a recall: everyone else still has the message.
	OnlyForMe bool `json:",omitempty"`
}

// chat.delete values from the web client. Without actionType 1 the message is
// removed only for this account. Types 2 and 4 clear a whole conversation.
const (
	deleteForEveryone  = "1"
	deleteOneMessage   = "1"
	deleteGroupMessage = "3"
)

// recallTargetID accepts only an assigned numeric id. Anything else could
// match a provisional or foreign key, so it counts as missing.
func recallTargetID(raw json.RawMessage) string {
	id := wireID(raw)
	if n, err := strconv.ParseUint(id, 10, 64); err != nil || n == 0 || strconv.FormatUint(n, 10) != id {
		return ""
	}
	return id
}

// parseRecalls reads the targets of a routed chat.undo or chat.delete item.
// An item without a usable target still returns one message with a nil Recall,
// so that it is recorded as handled instead of shown as unsupported.
func parseRecalls(item LiveMessage, raw json.RawMessage, selfUID string) []LiveMessage {
	item.MsgID = RecallIDPrefix + item.ID()
	var wire struct {
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(raw, &wire)
	if item.WireType == WireTypeUndo {
		obj := contentObject(wire.Content)
		// Only the author can undo a message, so the item's sender is the author.
		target := LiveRecall{MsgID: recallTargetID(obj["globalMsgId"]), CliMsgID: recallTargetID(obj["cliMsgId"]), SenderUID: item.SenderUID}
		if target.MsgID == "" && target.CliMsgID == "" {
			item.Unsupported = "recall without a target message"
			return []LiveMessage{item}
		}
		item.ConversationID = recallConversation(item.ConversationID, obj["destId"], item.IsGroup, selfUID)
		item.Recall = &target
		return []LiveMessage{item}
	}
	content := bytes.TrimSpace(wire.Content)
	if text, ok := jsonStringValue(content); ok {
		content = []byte(text)
	}
	entries, _ := rawArray(content)
	var out []LiveMessage
	for i, entry := range entries {
		msg, ok := parseDeleteEntry(item, contentObject(entry), selfUID)
		if !ok {
			continue
		}
		msg.MsgID += ":" + strconv.Itoa(i)
		out = append(out, msg)
	}
	if len(out) == 0 {
		// The codes go to the log, because no real chat.delete was seen yet.
		item.Unsupported = "deletion without a message to remove"
		if len(entries) > 0 {
			obj := contentObject(entries[0])
			item.Unsupported += fmt.Sprintf(" (type %q, actionType %q)", recallTargetID(obj["type"]), recallTargetID(obj["actionType"]))
		}
		return []LiveMessage{item}
	}
	return out
}

func parseDeleteEntry(item LiveMessage, obj map[string]json.RawMessage, selfUID string) (LiveMessage, bool) {
	kind := wireID(obj["type"])
	if kind != deleteOneMessage && kind != deleteGroupMessage {
		return LiveMessage{}, false
	}
	// What someone else deleted only for themselves is still in this account.
	onlyForMe := wireID(obj["actionType"]) != deleteForEveryone
	if onlyForMe && !item.FromSelf {
		return LiveMessage{}, false
	}
	isSelf := func(id string) bool { return id == SelfUID || (selfUID != "" && id == selfUID) }
	from, to := wireID(obj["uidFrom"]), wireID(obj["uidTo"])
	target := LiveRecall{MsgID: recallTargetID(obj["globalDelMsgId"]), CliMsgID: recallTargetID(obj["clientDelMsgId"]), SenderUID: from, OnlyForMe: onlyForMe}
	if isSelf(from) {
		target.SenderUID = selfUID
	}
	if target.MsgID == "" && (target.CliMsgID == "" || target.SenderUID == "") {
		return LiveMessage{}, false
	}
	// The entry carries its own route, which can differ from the item's.
	peer := to
	if !item.IsGroup && isSelf(to) {
		peer = from
	}
	item.ConversationID = recallConversation(item.ConversationID, json.RawMessage(strconv.Quote(peer)), item.IsGroup, selfUID)
	item.ConversationID = recallConversation(item.ConversationID, obj["destId"], item.IsGroup, selfUID)
	item.Recall = &target
	return item, true
}

// recallConversation applies an explicit destination. The web client lets it
// replace the conversation. A destination that names this account says nothing
// about the peer, so the current conversation stays.
func recallConversation(current string, dest json.RawMessage, group bool, selfUID string) string {
	id := recallTargetID(json.RawMessage(strings.TrimSpace(string(dest))))
	if id == "" || id == selfUID {
		return current
	}
	if group {
		return GroupConversationID(id)
	}
	return id
}
