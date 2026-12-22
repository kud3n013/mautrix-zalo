package zalolib

import (
	"encoding/json"
	"testing"
)

// crossChatPayload is shaped like a real get-last-msgs data object: the server
// ignores the requested threads and returns DMs, group messages, and page
// messages for the whole account in one response.
const crossChatPayload = `{
  "msgs": [
    {"msgId": "100", "cliMsgId": "c100", "uidFrom": "2002", "idTo": "0", "dName": "Bea", "msgType": "webchat", "content": "hello", "ts": 1700000000000},
    {"msgId": "101", "cliMsgId": "c101", "uidFrom": "0", "idTo": "3003", "msgType": "webchat", "content": "reply", "ts": "1700000001000"},
    {"msgId": "102", "uidFrom": "1001", "idTo": "2002", "msgType": "webchat", "content": "real uin", "ts": 1700000002},
    {"msgId": "103", "uidFrom": "0", "idTo": "0", "msgType": "webchat", "content": "note to self", "ts": 1700000003000},
    {"msgId": "104", "uidFrom": "4004", "idTo": "5005", "msgType": "webchat", "content": "not ours", "ts": 1700000004000},
    {"uidFrom": "2002", "idTo": "0", "msgType": "webchat", "content": "no id"}
  ],
  "groupMsgs": [
    {"msgId": "200", "cliMsgId": "c200", "uidFrom": "2002", "idTo": "7007", "dName": "Bea", "msgType": "webchat", "content": "group hi", "ts": 1700000005000},
    {"msgId": "201", "uidFrom": "0", "idTo": "7007", "msgType": "webchat", "content": "my group msg", "ts": 1700000006000},
    {"msgId": "202", "uidFrom": "2002", "idTo": "0", "msgType": "webchat", "content": "group without id"}
  ],
  "pageMsgs": [{"msgId": "300", "uidFrom": "9009", "idTo": "0", "content": "ad"}],
  "more": 0,
  "lastActionId": "55"
}`

func TestParseLastMsgsRoutesEachItemByItsOwnFields(t *testing.T) {
	batch, err := ParseLastMsgs(json.RawMessage(crossChatPayload), "1001")
	if err != nil {
		t.Fatal(err)
	}
	type route struct {
		conv, sender string
		group, self  bool
	}
	want := map[string]route{
		"100": {"2002", "2002", false, false},
		"101": {"3003", "1001", false, true},
		"102": {"2002", "1001", false, true},
		"103": {"1001", "1001", false, true},
		"200": {"g7007", "2002", true, false},
		"201": {"g7007", "1001", true, true},
	}
	if len(batch.Messages) != len(want) {
		t.Fatalf("messages = %+v", batch.Messages)
	}
	for _, msg := range batch.Messages {
		w, ok := want[msg.ID()]
		if !ok {
			t.Fatalf("unexpected message %s", msg.ID())
		}
		if msg.ConversationID != w.conv || msg.SenderUID != w.sender || msg.IsGroup != w.group || msg.FromSelf != w.self {
			t.Fatalf("message %s = conv %q sender %q group %v self %v, want %+v", msg.ID(), msg.ConversationID, msg.SenderUID, msg.IsGroup, msg.FromSelf, w)
		}
		if msg.Kind != LiveKindText || msg.Text == "" {
			t.Fatalf("message %s kind %s text %q", msg.ID(), msg.Kind, msg.Text)
		}
	}
	// 104 (no self participant), the id-less DM, and the group item whose
	// idTo is self are dropped, not copied into a requested thread.
	if batch.Dropped != 3 || batch.PageMsgs != 1 {
		t.Fatalf("dropped = %d pageMsgs = %d", batch.Dropped, batch.PageMsgs)
	}
	for _, msg := range batch.Messages {
		if msg.ID() == "102" && msg.TimestampMillis != 1700000002000 {
			t.Fatalf("seconds timestamp not scaled: %d", msg.TimestampMillis)
		}
		if msg.ID() == "101" && (msg.TimestampMillis != 1700000001000 || msg.FromUID != "0") {
			t.Fatalf("message 101 = %+v", msg)
		}
	}
}

func TestParseLastMsgsSelfWithoutKnownUIN(t *testing.T) {
	batch, err := ParseLastMsgs(json.RawMessage(`{"msgs":[{"msgId":"1","uidFrom":"0","idTo":"0","content":"x"}]}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Messages) != 0 || batch.Dropped != 1 {
		t.Fatalf("send-to-self without a known uin must be dropped: %+v", batch)
	}
}

func TestGroupConversationID(t *testing.T) {
	if GroupConversationID("7007") != "g7007" || GroupConversationID("g7007") != "g7007" {
		t.Fatal("group prefix")
	}
	if !IsGroupConversationID("g7007") || IsGroupConversationID("7007") || IsGroupConversationID("g") {
		t.Fatal("group detection")
	}
}

func liveItem(t *testing.T, msgType string, content any) LiveMessage {
	t.Helper()
	item := map[string]any{"msgId": "900", "cliMsgId": "c900", "uidFrom": "2002", "idTo": "0", "msgType": msgType, "content": content, "ts": 1700000000000}
	raw, _ := json.Marshal(map[string]any{"msgs": []any{item}})
	batch, err := ParseLastMsgs(raw, "1001")
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Messages) != 1 {
		t.Fatalf("batch = %+v", batch)
	}
	return batch.Messages[0]
}

func TestLiveMediaUsesWireURLFields(t *testing.T) {
	cases := []struct {
		wire, kind string
		content    map[string]any
		url, thumb string
	}{
		{WireTypePhoto, "photo", map[string]any{"href": "https://a.zdn.vn/href.jpg", "normalUrl": "https://a.zdn.vn/n.jpg", "hdUrl": "https://a.zdn.vn/hd.jpg", "thumb": "https://a.zdn.vn/t.jpg"}, "https://a.zdn.vn/hd.jpg", "https://a.zdn.vn/t.jpg"},
		{WireTypePhoto, "photo", map[string]any{"href": "https://a.zdn.vn/href.jpg", "oriUrl": "https://a.zdn.vn/ori.jpg"}, "https://a.zdn.vn/ori.jpg", ""},
		{WireTypeDoodle, "doodle", map[string]any{"href": "https://a.zdn.vn/d.png"}, "https://a.zdn.vn/d.png", ""},
		{WireTypeGIF, "gif", map[string]any{"href": "https://a.zdn.vn/g.gif", "normalUrl": "https://a.zdn.vn/n.gif"}, "https://a.zdn.vn/g.gif", ""},
		{WireTypeVideo, "video", map[string]any{"href": "https://a.zdn.vn/v.mp4", "thumb": "https://a.zdn.vn/v.jpg"}, "https://a.zdn.vn/v.mp4", "https://a.zdn.vn/v.jpg"},
		{WireTypeVoice, "voice", map[string]any{"href": "https://a.zdn.vn/v.m4a"}, "https://a.zdn.vn/v.m4a", ""},
		{WireTypeFile, "file", map[string]any{"href": "https://a.zdn.vn/f", "title": "report.pdf", "params": `{"fileExt":"pdf"}`}, "https://a.zdn.vn/f", ""},
	}
	for _, tc := range cases {
		msg := liveItem(t, tc.wire, tc.content)
		if string(msg.Kind) != tc.kind || !msg.Kind.IsMedia() || msg.Media == nil {
			t.Fatalf("%s kind = %s media = %+v", tc.wire, msg.Kind, msg.Media)
		}
		if msg.Media.URL != tc.url || msg.Media.ThumbURL != tc.thumb || msg.Unsupported != "" {
			t.Fatalf("%s media = %+v unsupported = %q", tc.wire, msg.Media, msg.Unsupported)
		}
		if msg.Text != "" {
			t.Fatalf("%s rendered as text %q", tc.wire, msg.Text)
		}
	}
	file := liveItem(t, WireTypeFile, map[string]any{"href": "https://a.zdn.vn/f", "title": "report.pdf", "params": `{"fileExt":"pdf"}`})
	if file.Media.Title != "report.pdf" || file.Media.FileExt != "pdf" {
		t.Fatalf("file media = %+v", file.Media)
	}
}

func TestLiveMediaWithoutURLKeepsKind(t *testing.T) {
	msg := liveItem(t, WireTypeVoice, map[string]any{"href": "", "title": ""})
	if msg.Kind != LiveKindVoice || msg.Unsupported == "" || msg.Media == nil || msg.Media.URL != "" {
		t.Fatalf("voice without href = %+v", msg)
	}
	insecure := liveItem(t, WireTypePhoto, map[string]any{"href": "http://a.zdn.vn/p.jpg"})
	if insecure.Media.URL != "" || insecure.Unsupported == "" {
		t.Fatalf("http URL accepted: %+v", insecure.Media)
	}
	sticker := liveItem(t, WireTypeSticker, map[string]any{"catId": 1, "id": 2})
	if sticker.Kind != LiveKindSticker || sticker.Media != nil || sticker.Sticker == nil {
		t.Fatalf("sticker = %+v", sticker)
	}
}

func TestLiveReactionTokensAndTargets(t *testing.T) {
	want := map[string]string{":>": "😆", ":-h": "😠", ":-((": "😢", "/-strong": "👍", ":o": "😮", "/-heart": "❤️"}
	types := map[string]int64{":>": 0, ":-h": 20, ":-((": 2, "/-strong": 3, ":o": 32, "/-heart": 5}
	if len(reactionEmoji) != 6 || len(reactionIcons) != 6 {
		t.Fatalf("reaction set must be exactly the six desktop defaults")
	}
	for icon, emoji := range want {
		content, _ := json.Marshal(map[string]any{"rIcon": icon, "rType": types[icon], "rMsg": []any{map[string]any{"gMsgID": "555", "cMsgID": "c555", "msgType": 1}}})
		msg := liveItem(t, WireTypeReaction, string(content))
		if msg.Kind != LiveKindReaction || msg.Reaction == nil || msg.Reaction.Emoji != emoji || msg.Reaction.Remove {
			t.Fatalf("%s = %+v / %+v", icon, msg, msg.Reaction)
		}
		target := msg.Reaction.Targets[0]
		if target.MsgID != "555" || target.CliMsgID != "c555" || target.MsgType != "1" {
			t.Fatalf("target = %+v", target)
		}
		if got, ok := ReactionEmoji("", types[icon]); !ok || got != emoji {
			t.Fatalf("rType %d = %q", types[icon], got)
		}
	}
	// gMsgID "0" means empty; the cliMsgId stays as the fallback key.
	msg := liveItem(t, WireTypeReaction, map[string]any{"rIcon": "", "rType": -1, "rMsg": []any{map[string]any{"gMsgID": "0", "cMsgID": "c777"}}})
	if msg.Reaction == nil || !msg.Reaction.Remove || msg.Reaction.Targets[0].MsgID != "" || msg.Reaction.Targets[0].CliMsgID != "c777" {
		t.Fatalf("remove = %+v", msg.Reaction)
	}
	for _, bad := range []map[string]any{
		{"rIcon": ":D", "rType": 99, "rMsg": []any{map[string]any{"gMsgID": "1"}}},
		{"rIcon": ":>", "rType": "0", "rMsg": []any{map[string]any{"gMsgID": "1"}}},
		{"rIcon": ":>", "rType": 0, "rMsg": []any{}},
	} {
		msg := liveItem(t, WireTypeReaction, bad)
		if msg.Reaction != nil || msg.Unsupported == "" {
			t.Fatalf("invalid reaction accepted: %+v", bad)
		}
	}
}

func TestLiveRecommendedNotices(t *testing.T) {
	req := liveItem(t, WireTypeRecommended, map[string]any{"action": "recommened.user", "params": "8008", "title": "Cid"})
	if req.Kind != LiveKindFriendRequest || req.Notice == nil || req.Notice.Params != "8008" || req.Notice.Title != "Cid" {
		t.Fatalf("friend request = %+v", req)
	}
	for _, action := range []string{"recommened.calltime", "recommened.misscall", "recommened.calling", "recommened.receivecall"} {
		call := liveItem(t, WireTypeRecommended, map[string]any{"action": action, "duration": 65, "params": `{"duration":3}`})
		if call.Kind != LiveKindCall || call.Notice == nil || call.Notice.Action != action || call.Notice.DurationSeconds == nil || *call.Notice.DurationSeconds != 65 {
			t.Fatalf("%s = %+v", action, call.Notice)
		}
	}
	fallback := liveItem(t, WireTypeRecommended, map[string]any{"action": "recommened.calltime", "params": `{"duration":42}`})
	if fallback.Notice.DurationSeconds == nil || *fallback.Notice.DurationSeconds != 42 {
		t.Fatalf("params duration fallback = %+v", fallback.Notice)
	}
	noDuration := liveItem(t, WireTypeRecommended, map[string]any{"action": "recommened.misscall"})
	if noDuration.Notice.DurationSeconds != nil {
		t.Fatalf("missing duration invented: %+v", noDuration.Notice)
	}
	// "recommended.user" (two m) is not the client's action string.
	other := liveItem(t, WireTypeRecommended, map[string]any{"action": "recommended.user", "params": "8008"})
	if other.Kind != LiveKindUnsupported {
		t.Fatalf("misspelled action accepted: %+v", other)
	}
	link := liveItem(t, WireTypeRecommended, map[string]any{"action": "recommened.link", "href": "https://example.org/a", "title": "A"})
	if link.Kind != LiveKindLink || link.Text != "A\nhttps://example.org/a" {
		t.Fatalf("link = %+v", link)
	}
}

func TestMessageStatusNumbers(t *testing.T) {
	if StatusSent != 1 || StatusDelivered != 2 || StatusSeen != 3 || StatusRead != 4 || StatusOther != -1 {
		t.Fatal("bubble status numbers changed")
	}
}

func TestParseLastSeenReducesDeliveredsAndGroupSeens(t *testing.T) {
	raw := json.RawMessage(`{
	  "delivereds": [
	    {"msgId": "10", "cliMsgId": "c10", "seen": 1, "seenUids": [], "deliveredUids": ["2002"], "threadId": "2002"},
	    {"msgId": "11", "cliMsgId": "c11", "seen": 0, "seenUids": [], "deliveredUids": ["3003"]},
	    {"msgId": "12", "seen": 0, "seenUids": ["4004"], "deliveredUids": ["4004", "5005"], "groupId": "7007"},
	    {"msgId": "13", "seen": 0}
	  ],
	  "groupSeens": [
	    {"msgId": "20", "cliMsgId": "c20", "seen": 0, "seenUids": ["2002"], "deliveredUids": ["2002", "3003"], "groupId": "7007"},
	    {"msgId": "21", "seenUids": ["2002"]}
	  ]
	}`)
	entries, err := ParseLastSeen(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("entries = %+v", entries)
	}
	dm := entries[0]
	if dm.ConversationID != "2002" || dm.IsGroup || !dm.Seen || dm.Status("2002") != StatusSeen {
		t.Fatalf("dm seen = %+v", dm)
	}
	if r := dm.Readers(); len(r) != 1 || r[0] != "2002" || len(dm.DeliveredOnly()) != 0 {
		t.Fatalf("dm readers = %v delivered = %v", r, dm.DeliveredOnly())
	}
	delivered := entries[1]
	if delivered.ConversationID != "3003" || delivered.Seen || delivered.Status("3003") != StatusDelivered || len(delivered.Readers()) != 0 {
		t.Fatalf("delivered = %+v", delivered)
	}
	group := entries[2]
	if group.ConversationID != "g7007" || !group.IsGroup || group.Status("4004") != StatusSeen || group.Status("5005") != StatusDelivered || group.Status("6006") != StatusSent {
		t.Fatalf("group = %+v", group)
	}
	if d := group.DeliveredOnly(); len(d) != 1 || d[0] != "5005" {
		t.Fatalf("group delivered only = %v", d)
	}
	forced := entries[3]
	if forced.ConversationID != "g7007" || !forced.Seen || forced.MsgID != "20" {
		t.Fatalf("groupSeens must force seen: %+v", forced)
	}
}

func TestParseLastMsgsCarriesInlineReceipts(t *testing.T) {
	batch, err := ParseLastMsgs(json.RawMessage(`{"msgs":[],"delivereds":[{"msgId":"10","seen":1,"threadId":"2002"}]}`), "1001")
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Receipts) != 1 || batch.Receipts[0].ConversationID != "2002" {
		t.Fatalf("receipts = %+v", batch.Receipts)
	}
	if _, err := ParseLastMsgs(json.RawMessage(`[]`), "1001"); err == nil {
		t.Fatal("array data accepted")
	}
}

func TestLivePlaceholderIDs(t *testing.T) {
	for _, id := range []string{`"0"`, `0`, `"-1"`, `-1`} {
		batch, err := ParseLastMsgs([]byte(`{"msgs":[{"uidFrom":"2","idTo":"0","msgId":`+id+`,"cliMsgId":"123","content":"x"}]}`), "1")
		if err != nil || len(batch.Messages) != 1 || batch.Messages[0].ID() != "123" {
			t.Errorf("placeholder %s did not fall back to client ID", id)
		}
	}
}

func TestReactionForEmojiNeverSubstitutes(t *testing.T) {
	for emoji, want := range map[string]string{"👍": "/-strong", "👍🏽": "/-strong", "❤️": "/-heart", "❤": "/-heart", "😆": ":>", "😮": ":o", "😢": ":-((", "😠": ":-h"} {
		got, ok := ReactionForEmoji(emoji)
		if !ok || got.Icon != want {
			t.Fatalf("%q = %+v, want %s", emoji, got, want)
		}
		// The stored emoji must match what the echo parses to.
		if echo, ok := ReactionEmoji(got.Icon, got.Type); !ok || echo != got.Emoji {
			t.Fatalf("%q echoes as %q, stored as %q", emoji, echo, got.Emoji)
		}
	}
	for _, emoji := range []string{"", "\ufe0f", "🎉", "👎", "mxc://example.test/custom"} {
		if got, ok := ReactionForEmoji(emoji); ok {
			t.Fatalf("%q was replaced with %+v", emoji, got)
		}
	}
	if n := len(SupportedReactions()); n != len(reactionIcons) {
		t.Fatalf("%d advertised reactions", n)
	}
}

func TestParseReactionQueues(t *testing.T) {
	batch, err := ParseReactions(json.RawMessage(`{"reacts":[
 {"msgId":"7","cliMsgId":"70","uidFrom":"22","idTo":"0","msgType":"chat.reaction","ts":"1770000000000","content":"{\"rIcon\":\"/-heart\",\"rType\":5,\"rMsg\":[{\"gMsgID\":\"555\",\"cMsgID\":44,\"msgType\":1}]}"},
 {"msgId":"8","uidFrom":"22","idTo":"0","msgType":"chat.reaction","content":{"rIcon":"/-rose","rType":120,"rMsg":[{"gMsgID":"555"}]}}],
 "reactGroups":[{"msgId":"7","uidFrom":"0","idTo":"52","msgType":"chat.reaction","content":{"rIcon":"","rType":-1,"rMsg":[{"gMsgID":"0","cMsgID":"45"}]}}]}`), "35")
	if err != nil || len(batch.Messages) != 2 || batch.Dropped != 1 {
		t.Fatalf("%+v %v", batch, err)
	}
	dm, group := batch.Messages[0], batch.Messages[1]
	// The same number can also be a message id in that chat.
	if dm.ID() != "reaction:7" || dm.CliMsgID != "70" || dm.ConversationID != "22" || dm.Reaction.Emoji != "❤️" || dm.Reaction.Targets[0].CliMsgID != "44" {
		t.Fatalf("%+v %+v", dm, dm.Reaction)
	}
	if group.ConversationID != "g52" || !group.FromSelf || !group.Reaction.Remove {
		t.Fatalf("%+v %+v", group, group.Reaction)
	}
}
