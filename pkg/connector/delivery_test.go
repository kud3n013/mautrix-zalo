// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func testDelivery(t *testing.T, path string) *deliveryStore {
	t.Helper()
	db, err := dbutil.NewWithDialect(path, "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	s, err := newDeliveryStore(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestInboxResumesBurstAfterRestart(t *testing.T) {
	ctx := t.Context()
	file := t.TempDir() + "/test.db"
	s := testDelivery(t, file)
	m := zalolib.LiveMessage{ConversationID: "g1", SenderUID: "2", MsgID: "old", Kind: zalolib.LiveKindText, Text: "same"}
	if base, err := s.save(ctx, "a", []zalolib.LiveMessage{m}, nil, 0); err != nil || !base {
		t.Fatal(base, err)
	}
	var msgs []zalolib.LiveMessage
	for i := 1; i <= 200; i++ {
		m.MsgID = strconv.Itoa(i)
		m.TimestampMillis = int64(i / 3)
		m.FromSelf = i%2 == 0
		msgs = append(msgs, m)
	}
	cursor := "page1"
	if _, err := s.save(ctx, "a", msgs[:55], &cursor, 0); err != nil {
		t.Fatal(err)
	}
	invalid := "page2"
	if _, err := s.save(ctx, "a", []zalolib.LiveMessage{msgs[55], {}}, &invalid, 0); err == nil {
		t.Fatal("committed incomplete page")
	}
	if pending, err := s.due(ctx, "a", 0); err != nil || len(pending) != 55 {
		t.Fatal(len(pending), err)
	}
	if err := s.complete(ctx, "a", msgs[0]); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s = testDelivery(t, file)
	if got, ready, err := s.resume(ctx, "a"); err != nil || !ready || got != cursor {
		t.Fatal(got, ready, err)
	}
	if base, err := s.save(ctx, "a", msgs[195:], nil, 0); err != nil || base {
		t.Fatal(base, err)
	}
	if _, err := s.save(ctx, "a", msgs, &invalid, 0); err != nil {
		t.Fatal(err)
	}
	got, err := s.due(ctx, "a", 0)
	if err != nil || len(got) != 199 {
		t.Fatal(len(got), err)
	}
	for i, m := range got {
		if !reflect.DeepEqual(m, msgs[i+1]) {
			t.Fatalf("incorrect message %d: %+v", i, m)
		}
	}
	if other, err := s.due(ctx, "b", 0); err != nil || len(other) > 0 {
		t.Fatal("login isolation", err)
	}
}

type burstSession struct {
	fakeSession
	calls []string
	fail  error
}

func (s *burstSession) sendTextID(_ context.Context, chat, text, client string) (RemoteMessage, error) {
	s.calls = append(s.calls, client)
	if s.fail != nil {
		return RemoteMessage{}, s.fail
	}
	return RemoteMessage{ChatID: chat, Text: text, ID: "m" + client, TimestampUnixMillis: 10}, nil
}

func queuedText(i int) *bridgev2.MatrixMessage {
	return &bridgev2.MatrixMessage{MatrixEventBase: bridgev2.MatrixEventBase[*event.MessageEventContent]{
		Event:   &event.Event{ID: id.EventID(fmt.Sprintf("$%d", i)), RoomID: "!room:test", Sender: "@u:test"},
		Content: &event.MessageEventContent{MsgType: event.MsgText, Body: "same"},
		Portal:  &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "2002", Receiver: "9999"}, MXID: "!room:test"}},
	}}
}

func TestTextOutboxRestartAndLostConfirmation(t *testing.T) {
	ctx := t.Context()
	file := t.TempDir() + "/outbox.db"
	c, _, _ := newTestHistoryClient(t)
	c.connector.delivery = testDelivery(t, file)
	s := &burstSession{fail: &net.OpError{Op: "dial", Err: errors.New("offline")}}
	c.session = s
	send := func(i int, expected error) RemoteMessage {
		t.Helper()
		got, err := c.sendQueuedMessage(ctx, queuedText(i))
		if !errors.Is(err, expected) {
			t.Fatalf("send %d got %v, want %v", i, err, expected)
		}
		return got
	}
	send(1, errSendPending)
	send(2, errSendPending)
	if len(s.calls) != 1 {
		t.Fatalf("second text sent before first: %v", s.calls)
	}
	_ = c.connector.delivery.db.Close()
	c.connector.delivery = testDelivery(t, file)
	s.fail = nil
	first := send(1, nil)
	if s.calls[0] != s.calls[1] || send(1, nil).ID != first.ID || len(s.calls) != 2 {
		t.Fatal("replayed committed POST")
	}
	for i := 2; i <= 100; i++ {
		send(i, nil)
	}
	if len(s.calls) != 101 {
		t.Fatalf("got %d calls", len(s.calls))
	}
	for i := 2; i < len(s.calls); i++ {
		if s.calls[i] <= s.calls[i-1] {
			t.Fatal("non-monotonic client IDs")
		}
	}
	s.fail = context.DeadlineExceeded
	send(101, errSendUnknown)
	_ = c.connector.delivery.db.Close()
	c.connector.delivery = testDelivery(t, file)
	send(101, errSendUnknown)
	if len(s.calls) != 102 {
		t.Fatal("ambiguous request was retried")
	}
	m := zalolib.LiveMessage{FromSelf: true, Kind: zalolib.LiveKindText, MsgID: "remote", CliMsgID: s.calls[101], ConversationID: "different", Text: "same"}
	if matched, err := c.reconcileEcho(ctx, m); err != nil || matched {
		t.Fatal("incorrectly matched other chat")
	}
	m.ConversationID = "2002"
	m.Text = "unrelated"
	if matched, err := c.reconcileEcho(ctx, m); err != nil || matched {
		t.Fatal("incorrectly matched other device")
	}
}

func TestLiveSnapshotUsesCachedSeedAndGroupSend(t *testing.T) {
	ctx := t.Context()
	count := 0
	s := liveCrossChatSession(t, &count)
	if _, err := s.ListChats(ctx); err != nil {
		t.Fatal(err)
	}
	old := s.do
	s.meta.ServiceMap.Group = []string{"https://tt-group-wpa.chat.zalo.me"}
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		if strings.Contains(r.URL, "/get-last-msgs") {
			return old(ctx, r)
		}
		if !strings.Contains(r.URL, "/api/group/sendmsg?") {
			t.Fatal("unexpected contact lookup or DM send")
		}
		form, err := url.ParseQuery(string(r.Body))
		if err != nil {
			t.Fatal(err)
		}
		plain, err := zalolib.DecodeAES(s.secret, form.Get("params"))
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if json.Unmarshal([]byte(plain), &body) != nil || body["grid"] != "77" || body["toid"] != nil || body["clientId"] != float64(42) || body["visibility"] != float64(0) {
			t.Fatalf("wrong group request %#v", body)
		}
		return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"msgId": "3"}}), nil
	}
	if b, err := s.PollLive(ctx); err != nil || len(b.Messages) != 4 || count != 1 {
		t.Fatal(count, err)
	}
	if _, err := s.sendTextID(ctx, "g77", "hello", "42"); err != nil {
		t.Fatal(err)
	}
}

func TestDeliveryAliasesAcrossStreams(t *testing.T) {
	ctx := t.Context()
	s := testDelivery(t, ":memory:")
	for _, tc := range []struct{ chat, sender, mid, want string }{
		{"1", "2", "cli", "client:1:2:cli"}, {"1", "2", "server", "client:1:2:cli"}, {"1", "2", "different", "different"},
		{"1", "3", "server2", "server2"}, {"1", "3", "cli", "server2"}, {"3", "2", "server3", "server3"},
	} {
		got, err := canonicalMessageID(ctx, s.db, "login", tc.chat, tc.sender, "cli", tc.mid)
		if err != nil || got != tc.want {
			t.Fatal(got, tc.want, err)
		}
	}
}

func TestCatalogStickerPrefersAnimationAndSkipsSprites(t *testing.T) {
	old := liveMediaFetch
	defer func() { liveMediaFetch = old }()
	static, _ := stickerImageURL(23, 2345)
	const gif = "https://stc-chat.zdn.vn/animated.gif"
	s := outboundSession()
	c := &ZaloClient{session: s}
	s.meta.ServiceMap.Sticker = []string{"https://tt-sticker-wpa.chat.zalo.me"}
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"id": 2345, "cateId": 23, "stickerGifUrl": gif, "stickerUrl": "https://evil.example/x", "stickerWebpUrl": "https://stc-chat.zdn.vn/sprite.webp", "stickerSpriteUrl": "https://stc-chat.zdn.vn/sprite.webp"}}), nil
	}
	for _, broken := range []bool{false, true} {
		liveMediaFetch = func(_ context.Context, raw string) ([]byte, string, error) {
			switch raw {
			case gif:
				if broken {
					return []byte("html"), "", nil
				}
				return []byte("GIF89a"), "", nil
			case static:
				return webpBytes, "image/webp", nil
			default:
				t.Fatal("unexpected candidate")
				return nil, "", nil
			}
		}
		_, mime, err := c.mediaFetch(23, 2345)(t.Context(), static)
		if err != nil || (!broken && mime != "image/gif") || (broken && mime != "image/webp") {
			t.Fatal(mime, err)
		}
	}
}

func TestLiveGroupDirectory(t *testing.T) {
	s := outboundSession()
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		if r.Method == "GET" && strings.Contains(r.URL, "/api/group/getlg/v4?") && !strings.Contains(r.URL, "params=") {
			return outboundReply(t, s, `{"error_code":0,"data":{"gridVerMap":{"2002":3,"5":2,"99":4,"oops":9}}}`), nil
		}
		path, p := outboundParams(t, s, r)
		if r.Method != "POST" || path != "/api/group/getmg-v2" || p["gridVerMap"] != `{"2002":0,"5":0,"99":0}` {
			t.Fatal("wrong request")
		}
		return outboundReply(t, s, `{"error_code":0,"data":{"gridInfoMap":{"2002":{"name":"restored"},"99":{"groupName":"inactive"},"8":{"name":"foreign"}},"removedsGroup":["5"]}}`), nil
	}
	groups, err := s.ListGroups(t.Context())
	if err != nil || len(groups) != 2 {
		t.Fatal(groups, err)
	}
	chats := mergeGroups([]RemoteChat{{ID: "2002", Kind: ChatKindDM}, {ID: "2002", Kind: ChatKindGroup}}, groups)
	if len(chats) != 3 || chats[0].ID != "2002" || chats[1].ID != "g2002" || chats[1].Title != "restored" || chats[2].ID != "g99" {
		t.Fatal(chats)
	}
}

type receiptCheck struct {
	fakeSession
	check func()
}

func (s *receiptCheck) GetLastSeen(context.Context) ([]zalolib.ReceiptEntry, error) {
	s.check()
	return nil, nil
}

func TestSnapshotStoredBeforeReceiptLookup(t *testing.T) {
	c, _, _ := newTestHistoryClient(t)
	s := testDelivery(t, ":memory:")
	c.connector.delivery = s
	n, lookups := 0, 0
	c.session = &receiptCheck{check: func() {
		lookups++
		rows, err := s.due(t.Context(), c.loginID(), 0)
		if err != nil || len(rows) != 1 || rows[0].ID() != "2" {
			t.Fatal("pending messages before receipts", rows, err)
		}
	}}
	poll := livePollerFunc(func(context.Context) (zalolib.LastMsgsBatch, error) {
		n++
		return zalolib.LastMsgsBatch{Messages: []zalolib.LiveMessage{{ConversationID: "2002", SenderUID: "2002", MsgID: strconv.Itoa(n), Kind: zalolib.LiveKindText, Text: "text"}}}, nil
	})
	c.pollLiveOnce(t.Context(), poll, nil, 0)
	c.pollLiveOnce(t.Context(), poll, nil, 0)
	if lookups != 1 {
		t.Fatal(lookups)
	}
}

func TestLastSeenUsesActiveConversations(t *testing.T) {
	s := outboundSession()
	calls := 0
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		path, params := outboundParams(t, s, r)
		var ids map[string][]string
		if path != "/api/preloadconvers/get-last-seen" || r.Method != "GET" || len(params) != 1 || json.Unmarshal([]byte(firstString(params, "param")), &ids) != nil || ids["oneone"] == nil || ids["group"] == nil {
			t.Fatal("incorrect receipt payload")
		}
		if calls == 0 && (len(ids["oneone"]) != 50 || len(ids["group"]) != 1 || ids["group"][0] != "77") || calls == 1 && (len(ids["oneone"]) != 1 || ids["oneone"][0] != "51" || len(ids["group"]) != 0) {
			t.Fatal(ids)
		}
		calls++
		if calls == 2 {
			return outboundReply(t, s, `{"error_code":0,"data":{"status":0,"data":"{\"error_code\":0,\"data\":{\"delivereds\":[{\"msgId\":\"4\",\"threadId\":\"51\",\"seen\":3}]}}"}}`), nil
		}
		return outboundReply(t, s, `{"error_code":0,"data":{"delivereds":[{"msgId":"3","threadId":"2","seen":3}]}}`), nil
	}
	if _, err := s.GetLastSeen(t.Context()); err != nil || calls != 0 {
		t.Fatal("request for empty snapshot")
	}
	s.receiptThreads = []string{"g77"}
	for i := 1; i <= 51; i++ {
		s.receiptThreads = append(s.receiptThreads, strconv.Itoa(i))
	}
	got, err := s.GetLastSeen(t.Context())
	if err != nil || calls != 2 || len(got) != 2 {
		t.Fatal(got, err, calls)
	}
}

func TestDownloadRetriesOnlyTransientFailures(t *testing.T) {
	for _, tc := range []struct{ code, expected int }{{503, 2}, {403, 1}, {404, 1}, {200, 1}} {
		calls := 0
		_, err := fetchMediaWithRetry(t.Context(), "https://f.dlfl.vn/item", func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
			calls++
			if r.Method != "GET" || len(r.Headers) > 0 {
				t.Fatal("not anonymous")
			}
			return netpolicy.Response{StatusCode: tc.code}, nil
		})
		if err != nil || calls != tc.expected {
			t.Fatal(err, calls)
		}
	}
}

func TestReconnectOrdersSnapshotAndReplayTogether(t *testing.T) {
	ctx := t.Context()
	s := testDelivery(t, ":memory:")
	if _, err := s.save(ctx, "a", nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	wake := make(chan struct{}, 1)
	g := &recoveryGate{wake: wake}
	g.set(true)
	m := zalolib.LiveMessage{ConversationID: "g1", SenderUID: "2", MsgID: "later", TimestampMillis: 52916, Kind: zalolib.LiveKindText}
	if _, err := s.save(ctx, "a", []zalolib.LiveMessage{m}, nil, 0); err != nil {
		t.Fatal(err)
	}
	client := &ZaloClient{connector: &ZaloConnector{delivery: s}, login: &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "a"}}}
	if err := client.drainInbox(ctx, g); err != nil {
		t.Fatal(err)
	}
	m.MsgID = "earlier"
	m.TimestampMillis = 40049
	cursor := "page"
	if _, err := s.save(ctx, "a", []zalolib.LiveMessage{m}, &cursor, 0); err != nil {
		t.Fatal(err)
	}
	g.set(false)
	if len(wake) != 1 || g.waiting() {
		t.Fatal("delivery did not resume")
	}
	rows, err := s.due(ctx, "a", 0)
	if err != nil || len(rows) != 2 || rows[0].ID() != "earlier" || rows[1].ID() != "later" {
		t.Fatal("snapshot overtook replay", err)
	}
	expired := time.Now().Add(-time.Second)
	g.until.Store(&expired)
	g.set(true)
	if g.waiting() {
		t.Fatal("repeated connection attempts blocked snapshot fallback")
	}
}
