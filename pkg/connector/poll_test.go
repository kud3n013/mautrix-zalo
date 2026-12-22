// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

type pollerFunc func(context.Context) ([]RemoteMessage, error)

func (f pollerFunc) Poll(ctx context.Context) ([]RemoteMessage, error) {
	return f(ctx)
}

func TestPollBaselineWaitsForSuccessfulPoll(t *testing.T) {
	client := &ZaloClient{seenMessages: make(map[string]struct{})}
	message := RemoteMessage{ChatID: "chat", ID: "message", Text: "hello", TimestampUnixMillis: 1700000000000}
	calls := 0
	poller := pollerFunc(func(context.Context) ([]RemoteMessage, error) {
		calls++
		if calls == 1 {
			return []RemoteMessage{message}, errors.New("temporary failure")
		}
		return []RemoteMessage{message}, nil
	})

	client.pollOnce(context.Background(), poller)
	if client.baselineReady {
		t.Fatal("baseline was marked ready after a failed poll")
	}
	client.pollOnce(context.Background(), poller)
	if !client.baselineReady {
		t.Fatal("baseline was not marked ready after a successful poll")
	}
}

func TestRemoteMessageWithoutSenderIsDropped(t *testing.T) {
	client := &ZaloClient{remoteUserID: "1001"}
	if _, err := client.remoteMessageEvent(RemoteMessage{ChatID: "2002", ID: "m1", Text: "x"}); err == nil {
		t.Fatal("a message without a sender was attributed to the logged-in user")
	}
}

// liveCrossChatData is the same get-last-msgs answer for every request, the
// way the real server answers: account-wide, ignoring the requested threads.
func liveCrossChatData() map[string]any {
	return map[string]any{
		"msgs": []any{
			map[string]any{"msgId": "100", "cliMsgId": "c100", "uidFrom": "2002", "idTo": "0", "dName": "Bea", "msgType": "webchat", "content": "hello", "ts": int64(1700000000000)},
			map[string]any{"msgId": "101", "uidFrom": "0", "idTo": "3003", "msgType": "chat.photo", "content": map[string]any{"href": "https://photo.zdn.vn/p.jpg", "thumb": "https://photo.zdn.vn/t.jpg"}, "ts": int64(1700000001000)},
			map[string]any{"msgId": "102", "uidFrom": "4004", "idTo": "5005", "msgType": "webchat", "content": "not ours", "ts": int64(1700000002000)},
		},
		"groupMsgs": []any{
			map[string]any{"msgId": "200", "cliMsgId": "c200", "uidFrom": "8008", "idTo": "7007", "dName": "Eve", "msgType": "webchat", "content": "group hello", "ts": int64(1700000003000)},
			map[string]any{"msgId": "201", "uidFrom": "0", "idTo": "7007", "msgType": "chat.voice", "content": map[string]any{"href": "https://voice.zdn.vn/v.m4a"}, "ts": int64(1700000004000)},
		},
	}
}

func liveCrossChatSession(t *testing.T, calls *int) *liveSession {
	t.Helper()
	return &liveSession{
		do: func(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
			switch {
			case strings.Contains(req.URL, "/api/preloadconvers/get-last-msgs"):
				*calls++
				return jsonResponse(map[string]any{"error_code": 0, "data": liveCrossChatData()}), nil
			case strings.Contains(req.URL, "/api/social/friend/getfriends"):
				return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"friends": []any{
					map[string]any{"userId": "2002", "displayName": "Bea"},
					map[string]any{"userId": "3003", "displayName": "Cid"},
					map[string]any{"userId": "6006", "displayName": "Dee"},
				}}}), nil
			case strings.Contains(req.URL, "/api/social/friend/getprofiles/v2"):
				return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{}}), nil
			default:
				t.Fatalf("unexpected URL: %s", stripQuery(req.URL))
				return netpolicy.Response{}, nil
			}
		},
		cookies: map[string]string{SessionCookieName: "sek"},
		secret:  bytes.Repeat([]byte{0x44}, 32),
		meta: SessionMetadata{
			IMEI:       "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee-0123456789abcdef0123456789abcdef",
			ServiceMap: ServiceMap{Conversation: []string{"https://tt-convers-wpa.chat.zalo.me"}, Friend: []string{"https://tt-profile-wpa.chat.zalo.me"}},
		},
		account: RemoteAccount{UserID: "1001"},
		users:   make(map[string]RemoteUser),
	}
}

func messageEvents(t *testing.T, events []bridgev2.RemoteEvent) map[networkid.MessageID]*simplevent.Message[*zalolib.LiveMessage] {
	t.Helper()
	out := make(map[networkid.MessageID]*simplevent.Message[*zalolib.LiveMessage])
	for _, evt := range events {
		msg, ok := evt.(*simplevent.Message[*zalolib.LiveMessage])
		if !ok {
			t.Fatalf("unexpected event %T", evt)
		}
		out[msg.ID] = msg
	}
	return out
}

func TestLivePollRoutesGroupMsgsAndNeverTheRequestedThread(t *testing.T) {
	calls := 0
	session := liveCrossChatSession(t, &calls)
	client := &ZaloClient{remoteUserID: "1001", session: session}
	var poller liveEventPoller = session
	batch, err := poller.PollLive(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("get-last-msgs calls = %d, want one batched request", calls)
	}
	events := messageEvents(t, client.collectLiveEvents(context.Background(), batch, false))
	want := map[networkid.MessageID]struct {
		portal networkid.PortalID
		sender networkid.UserID
		fromMe bool
	}{
		"2002/100":  {"2002", "2002", false},
		"3003/101":  {"3003", "1001", true},
		"g7007/200": {"g7007", "8008", false},
		"g7007/201": {"g7007", "1001", true},
	}
	if len(events) != len(want) {
		t.Fatalf("events = %v", events)
	}
	for msgID, w := range want {
		evt, ok := events[msgID]
		if !ok {
			t.Fatalf("missing %s in %v", msgID, events)
		}
		if evt.PortalKey.ID != w.portal || evt.Sender.Sender != w.sender || evt.Sender.IsFromMe != w.fromMe || !evt.CreatePortal {
			t.Fatalf("%s = portal %s sender %+v create %v", msgID, evt.PortalKey.ID, evt.Sender, evt.CreatePortal)
		}
		if !w.fromMe && evt.Sender.SenderLogin != "" {
			t.Fatalf("%s: contact got a SenderLogin %q", msgID, evt.Sender.SenderLogin)
		}
	}
	// The requested friend threads (2002, 3003, 6006) must not receive the
	// group messages or the unrelated 4004->5005 message.
	for msgID, evt := range events {
		if evt.Data.IsGroup && !strings.HasPrefix(string(evt.PortalKey.ID), "g") {
			t.Fatalf("%s: group message filed under DM %s", msgID, evt.PortalKey.ID)
		}
	}
	if client.knownName("8008") != "Eve" {
		t.Fatalf("group sender name not remembered")
	}
	// A second identical answer is deduplicated.
	if again := client.collectLiveEvents(context.Background(), batch, false); len(again) != 0 {
		t.Fatalf("duplicate events = %d", len(again))
	}
}

type livePollerFunc func(context.Context) (zalolib.LastMsgsBatch, error)

func (f livePollerFunc) PollLive(ctx context.Context) (zalolib.LastMsgsBatch, error) { return f(ctx) }

func TestLivePollBaselineWaitsForSuccessfulPoll(t *testing.T) {
	client := &ZaloClient{remoteUserID: "1001"}
	old := zalolib.LiveMessage{ConversationID: "2002", MsgID: "1", SenderUID: "2002", FromUID: "2002", Kind: zalolib.LiveKindText, Text: "old"}
	calls := 0
	poller := livePollerFunc(func(context.Context) (zalolib.LastMsgsBatch, error) {
		calls++
		if calls == 1 {
			return zalolib.LastMsgsBatch{}, errors.New("temporary failure")
		}
		return zalolib.LastMsgsBatch{Messages: []zalolib.LiveMessage{old}}, nil
	})
	client.pollLiveOnce(context.Background(), poller, nil, 0)
	if client.baselineReady {
		t.Fatal("baseline marked ready after a failed poll")
	}
	client.pollLiveOnce(context.Background(), poller, nil, 0)
	if !client.baselineReady {
		t.Fatal("baseline not ready after a successful poll")
	}
	fresh := old
	fresh.MsgID, fresh.Text = "2", "new"
	events := client.collectLiveEvents(context.Background(), zalolib.LastMsgsBatch{Messages: []zalolib.LiveMessage{old, fresh}}, false)
	if len(events) != 1 {
		t.Fatalf("events after baseline = %d, want only the new message", len(events))
	}
}

func TestLiveReactionsAddRemoveAndCliFallback(t *testing.T) {
	client := &ZaloClient{remoteUserID: "1001"}
	// Baseline knows message 555 with cliMsgId c555.
	client.collectLiveEvents(context.Background(), zalolib.LastMsgsBatch{Messages: []zalolib.LiveMessage{
		{ConversationID: "2002", MsgID: "555", CliMsgID: "c555", FromUID: "2002", SenderUID: "2002", Kind: zalolib.LiveKindText, Text: "hi"},
	}}, true)
	batch, err := zalolib.ParseLastMsgs([]byte(`{"msgs":[
	  {"msgId":"r1","uidFrom":"2002","idTo":"0","msgType":"chat.reaction","content":"{\"rIcon\":\"/-heart\",\"rType\":5,\"rMsg\":[{\"gMsgID\":\"0\",\"cMsgID\":\"c555\",\"msgType\":1}]}","ts":1700000000000},
	  {"msgId":"r2","uidFrom":"0","idTo":"2002","msgType":"chat.reaction","content":{"rIcon":"/-strong","rType":3,"rMsg":[{"gMsgID":"555","cMsgID":"c555"}]},"ts":1700000001000},
	  {"msgId":"r3","uidFrom":"2002","idTo":"0","msgType":"chat.reaction","content":{"rIcon":"","rType":-1,"rMsg":[{"gMsgID":"555","cMsgID":"c555"}]},"ts":1700000002000}
	],"groupMsgs":[
	  {"msgId":"r4","uidFrom":"8008","idTo":"7007","msgType":"chat.reaction","content":{"rIcon":":o","rType":32,"rMsg":[{"gMsgID":"900"}]},"ts":1700000003000}
	]}`), "1001")
	if err != nil {
		t.Fatal(err)
	}
	events := client.collectLiveEvents(context.Background(), batch, false)
	if len(events) != 4 {
		t.Fatalf("events = %d", len(events))
	}
	type want struct {
		typ    bridgev2.RemoteEventType
		portal networkid.PortalID
		target networkid.MessageID
		emoji  string
		sender networkid.UserID
		fromMe bool
	}
	wants := []want{
		{bridgev2.RemoteEventReaction, "2002", "2002/555", "❤️", "2002", false},
		{bridgev2.RemoteEventReaction, "2002", "2002/555", "👍", "1001", true},
		{bridgev2.RemoteEventReactionSync, "2002", "2002/555", "", "2002", false},
		{bridgev2.RemoteEventReaction, "g7007", "g7007/900", "😮", "8008", false},
	}
	for i, evt := range events {
		w := wants[i]
		if clear, ok := evt.(*simplevent.ReactionSync); ok {
			user := clear.Reactions.Users[w.sender]
			if clear.Type != w.typ || clear.TargetMessage != w.target || clear.Reactions.HasAllUsers || len(clear.Reactions.Users) != 1 || user == nil || !user.HasAllReactions || len(user.Reactions) != 0 {
				t.Fatalf("clear = %+v", clear)
			}
			continue
		}
		r, ok := evt.(*simplevent.Reaction)
		if !ok {
			t.Fatalf("event %d is %T", i, evt)
		}
		if r.Type != w.typ || r.PortalKey.ID != w.portal || r.TargetMessage != w.target || r.Emoji != w.emoji || r.Sender.Sender != w.sender || r.Sender.IsFromMe != w.fromMe {
			t.Fatalf("reaction %d = %+v target %s emoji %q, want %+v", i, r.EventMeta.Type, r.TargetMessage, r.Emoji, w)
		}
		if got, ok := zalolib.ReactionForIcon(string(r.EmojiID)); !ok || got.Emoji != w.emoji {
			t.Fatalf("reaction %d emoji id %q: a person can add several", i, r.EmojiID)
		}
		if r.CreatePortal {
			t.Fatalf("reaction %d creates a portal", i)
		}
	}
}

func TestLiveReceiptsSetReadAndDeliveredMarkers(t *testing.T) {
	client := &ZaloClient{remoteUserID: "1001"}
	entries := []zalolib.ReceiptEntry{
		{ConversationID: "2002", MsgID: "10", Seen: true, DeliveredUIDs: []string{"2002"}},
		{ConversationID: "3003", MsgID: "11", DeliveredUIDs: []string{"3003"}},
		{ConversationID: "g7007", IsGroup: true, MsgID: "12", SeenUIDs: []string{"8008", "0"}, DeliveredUIDs: []string{"8008", "9009"}},
	}
	if got := client.collectLiveEvents(context.Background(), zalolib.LastMsgsBatch{Receipts: entries}, true); len(got) != 0 {
		t.Fatalf("baseline queued %d receipts", len(got))
	}
	client2 := &ZaloClient{remoteUserID: "1001"}
	events := client2.collectLiveEvents(context.Background(), zalolib.LastMsgsBatch{Receipts: entries}, false)
	type want struct {
		typ    bridgev2.RemoteEventType
		portal networkid.PortalID
		target networkid.MessageID
		sender networkid.UserID
		fromMe bool
	}
	wants := []want{
		{bridgev2.RemoteEventReadReceipt, "2002", "2002/10", "2002", false},
		{bridgev2.RemoteEventDeliveryReceipt, "3003", "3003/11", "3003", false},
		{bridgev2.RemoteEventReadReceipt, "g7007", "g7007/12", "8008", false},
		{bridgev2.RemoteEventReadReceipt, "g7007", "g7007/12", "1001", true},
		{bridgev2.RemoteEventDeliveryReceipt, "g7007", "g7007/12", "9009", false},
	}
	if len(events) != len(wants) {
		t.Fatalf("receipts = %d, want %d", len(events), len(wants))
	}
	for i, evt := range events {
		r := evt.(*simplevent.Receipt)
		w := wants[i]
		target := r.LastTarget
		if r.Type == bridgev2.RemoteEventDeliveryReceipt {
			if len(r.Targets) != 1 {
				t.Fatalf("delivery receipt %d targets = %v", i, r.Targets)
			}
			target = r.Targets[0]
		}
		if r.Type != w.typ || r.PortalKey.ID != w.portal || target != w.target || r.Sender.Sender != w.sender || r.Sender.IsFromMe != w.fromMe {
			t.Fatalf("receipt %d = type %v portal %s target %s sender %+v, want %+v", i, r.Type, r.PortalKey.ID, target, r.Sender, w)
		}
	}
	if again := client2.collectLiveEvents(context.Background(), zalolib.LastMsgsBatch{Receipts: entries}, false); len(again) != 0 {
		t.Fatalf("receipts were re-sent: %d", len(again))
	}
}

// TestLiveSessionProvidesReceiptPayload fails until the outbound session's
// get-last-seen client (cmd 12009, /api/preloadconvers/get-last-seen) is
// wired into liveSession. That client must return the reduced rows from
// delivereds[] and groupSeens[]: msgId, cliMsgId, seen, seenUids,
// deliveredUids, and groupId or threadId (zalolib.ParseLastSeen does the
// reduction). Until then the poller can only apply receipts that arrive
// inline in the get-last-msgs data object.
func TestLiveSessionProvidesReceiptPayload(t *testing.T) {
	var session Session = &liveSession{}
	if _, ok := session.(receiptSource); !ok {
		t.Fatal("liveSession has no GetLastSeen(ctx) ([]zalolib.ReceiptEntry, error): " +
			"wire the outbound get-last-seen client (delivereds[], groupSeens[] with msgId, cliMsgId, seen, seenUids, deliveredUids, groupId|threadId)")
	}
}

type fakeUploader struct {
	calls    int
	data     []byte
	name     string
	mimeType string
	err      error
}

func (f *fakeUploader) UploadMedia(_ context.Context, _ id.RoomID, data []byte, fileName, mimeType string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	f.calls++
	f.data, f.name, f.mimeType = data, fileName, mimeType
	if f.err != nil {
		return "", nil, f.err
	}
	return "mxc://example.org/media", nil, nil
}

func fakeFetch(body []byte, contentType string, err error, seen *string) mediaFetcher {
	return func(_ context.Context, rawURL string) ([]byte, string, error) {
		if seen != nil {
			*seen = rawURL
		}
		return body, contentType, err
	}
}

func TestLiveMediaBecomesMatrixMedia(t *testing.T) {
	cases := []struct {
		kind        zalolib.LiveKind
		media       zalolib.LiveMedia
		contentType string
		msgType     event.MessageType
		mimeType    string
		name        string
	}{
		{zalolib.LiveKindPhoto, zalolib.LiveMedia{URL: "https://photo.zdn.vn/a.jpg"}, "image/jpeg", event.MsgImage, "image/jpeg", "photo-900.jpg"},
		{zalolib.LiveKindDoodle, zalolib.LiveMedia{URL: "https://photo.zdn.vn/d"}, "", event.MsgImage, "image/png", "doodle-900.png"},
		{zalolib.LiveKindGIF, zalolib.LiveMedia{URL: "https://photo.zdn.vn/g.mp4"}, "video/mp4", event.MsgVideo, "video/mp4", "gif-900.mp4"},
		{zalolib.LiveKindVideo, zalolib.LiveMedia{URL: "https://video.zdn.vn/v"}, "video/mp4; charset=binary", event.MsgVideo, "video/mp4", "video-900.mp4"},
		{zalolib.LiveKindVoice, zalolib.LiveMedia{URL: "https://voice.zdn.vn/v.m4a"}, "application/octet-stream", event.MsgAudio, "audio/mp4", "voice-900.m4a"},
		{zalolib.LiveKindFile, zalolib.LiveMedia{URL: "https://file.zdn.vn/f", Title: "report.pdf", FileExt: "pdf"}, "", event.MsgFile, "application/pdf", "report.pdf"},
	}
	for _, tc := range cases {
		up := &fakeUploader{}
		var fetched string
		media := tc.media
		msg := zalolib.LiveMessage{ConversationID: "2002", MsgID: "900", Kind: tc.kind, WireType: "wire", Media: &media}
		part := convertLivePart(context.Background(), up, "!room:example.org", msg, fakeFetch([]byte("bytes"), tc.contentType, nil, &fetched))
		c := part.Content
		if fetched != tc.media.URL || up.calls != 1 || string(up.data) != "bytes" {
			t.Fatalf("%s: fetched %q uploads %d", tc.kind, fetched, up.calls)
		}
		if c.MsgType != tc.msgType || c.URL != "mxc://example.org/media" || c.Info == nil || c.Info.MimeType != tc.mimeType || up.mimeType != tc.mimeType {
			t.Fatalf("%s: content = %+v info = %+v upload mime %q", tc.kind, c, c.Info, up.mimeType)
		}
		if up.name != tc.name || c.FileName != tc.name || c.Info.Size != 5 {
			t.Fatalf("%s: file name %q / %q size %d", tc.kind, up.name, c.FileName, c.Info.Size)
		}
		if strings.Contains(c.Body, "://") {
			t.Fatalf("%s: URL printed into body %q", tc.kind, c.Body)
		}
		if (tc.kind == zalolib.LiveKindVoice) != (c.MSC3245Voice != nil) {
			t.Fatalf("%s: voice flag = %v", tc.kind, c.MSC3245Voice != nil)
		}
	}
}

func TestLiveMediaFailuresAreNoticesWithoutURL(t *testing.T) {
	msg := zalolib.LiveMessage{ConversationID: "2002", MsgID: "900", Kind: zalolib.LiveKindPhoto, Media: &zalolib.LiveMedia{URL: "https://photo.zdn.vn/secret?sig=abc"}}
	for name, part := range map[string]*bridgev2.ConvertedMessagePart{
		"download": convertLivePart(context.Background(), &fakeUploader{}, "", msg, fakeFetch(nil, "", errors.New("boom"), nil)),
		"upload":   convertLivePart(context.Background(), &fakeUploader{err: errors.New("boom")}, "", msg, fakeFetch([]byte("x"), "image/jpeg", nil, nil)),
		"no-url":   convertLivePart(context.Background(), &fakeUploader{}, "", zalolib.LiveMessage{Kind: zalolib.LiveKindVoice, Media: &zalolib.LiveMedia{}, Unsupported: "chat.voice without an https download URL"}, fakeFetch(nil, "", nil, nil)),
	} {
		if part.Content.MsgType != event.MsgNotice || strings.Contains(part.Content.Body, "://") || strings.Contains(part.Content.Body, "sig=") {
			t.Fatalf("%s: %+v", name, part.Content)
		}
	}
}

func TestLiveNotices(t *testing.T) {
	d := 125.0
	cases := map[string]zalolib.LiveMessage{
		"👤 Friend request from Cid (Zalo user 8008)": {Kind: zalolib.LiveKindFriendRequest, Notice: &zalolib.LiveNotice{Action: zalolib.ActionFriendRequest, Params: "8008", Title: "Cid"}},
		"📞 Call (2:05)":                                       {Kind: zalolib.LiveKindCall, Notice: &zalolib.LiveNotice{Action: zalolib.ActionCallTime, DurationSeconds: &d}},
		"📞 Missed call":                                       {Kind: zalolib.LiveKindCall, Notice: &zalolib.LiveNotice{Action: zalolib.ActionMissCall}},
		"📞 Outgoing call (2:05)":                              {Kind: zalolib.LiveKindCall, Notice: &zalolib.LiveNotice{Action: zalolib.ActionCalling, DurationSeconds: &d}},
		"📞 Incoming call":                                     {Kind: zalolib.LiveKindCall, Notice: &zalolib.LiveNotice{Action: zalolib.ActionReceiveCall}},
		"📞 Video call (2:05)":                                 {Kind: zalolib.LiveKindCall, Notice: &zalolib.LiveNotice{Action: zalolib.ActionCallTime, DurationSeconds: &d, CallType: zalolib.CallTypeVideo}},
		"📞 Missed voice call":                                 {Kind: zalolib.LiveKindCall, Notice: &zalolib.LiveNotice{Action: zalolib.ActionMissCall, DurationSeconds: new(float64), CallType: zalolib.CallTypeVoice}},
		"📞 Declined video call":                               {Kind: zalolib.LiveKindCall, Notice: &zalolib.LiveNotice{Action: zalolib.ActionMissCall, CallType: zalolib.CallTypeVideo, CallDeclined: true}},
		"📞 Outgoing voice call, not answered":                 {Kind: zalolib.LiveKindCall, Notice: &zalolib.LiveNotice{Action: zalolib.ActionMissCall, CallType: zalolib.CallTypeVoice, CallOutgoing: true}},
		"Unsupported Zalo message: message type chat.sticker": {Kind: zalolib.LiveKindUnsupported, WireType: "chat.sticker", Unsupported: "message type chat.sticker"},
	}
	for want, msg := range cases {
		part := convertLivePart(context.Background(), nil, "", msg, nil)
		if part.Content.MsgType != event.MsgNotice || part.Content.Body != want {
			t.Fatalf("got %q (%s), want %q", part.Content.Body, part.Content.MsgType, want)
		}
	}
	text := convertLivePart(context.Background(), nil, "", zalolib.LiveMessage{Kind: zalolib.LiveKindText, Text: "hi"}, nil)
	if text.Content.MsgType != event.MsgText || text.Content.Body != "hi" {
		t.Fatalf("text = %+v", text.Content)
	}
}

func TestGroupPortalGetsGroupChatInfo(t *testing.T) {
	calls := 0
	session := liveCrossChatSession(t, &calls)
	client := &ZaloClient{remoteUserID: "1001", session: session}
	client.rememberName("8008", "Eve")
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "g7007"}}}
	info, err := client.GetChatInfo(context.Background(), portal)
	if err != nil {
		t.Fatal(err)
	}
	if info.Type == nil || *info.Type != database.RoomTypeDefault || info.Members == nil || info.Members.IsFull || info.Members.OtherUserID != "" {
		t.Fatalf("group info = %+v members = %+v", info, info.Members)
	}
	self, ok := info.Members.MemberMap["1001"]
	if !ok || !self.IsFromMe || self.Membership != event.MembershipJoin {
		t.Fatalf("self member = %+v", info.Members.MemberMap)
	}
	// A DM with someone outside the friend list still gets a DM room.
	stranger := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "8008"}}}
	dm, err := client.GetChatInfo(context.Background(), stranger)
	if err != nil {
		t.Fatal(err)
	}
	if dm.Type == nil || *dm.Type != database.RoomTypeDM || dm.Members.OtherUserID != "8008" {
		t.Fatalf("stranger DM = %+v", dm.Members)
	}
	ghost := &bridgev2.Ghost{Ghost: &database.Ghost{ID: "8008"}}
	user, err := client.GetUserInfo(context.Background(), ghost)
	if err != nil || user.Name == nil || !strings.Contains(*user.Name, "Eve") {
		t.Fatalf("group sender info = %+v err = %v", user, err)
	}
}
