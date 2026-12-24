// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/phonesync"
)

type historySession struct {
	fakeSession
	recent []RemoteMessage
}

func (h *historySession) ListMessages(context.Context, string, int) ([]RemoteMessage, error) {
	return h.recent, nil
}

func newTestHistoryClient(t *testing.T) (*ZaloClient, *historyStore, *historySession) {
	t.Helper()
	db, err := dbutil.NewWithDialect(":memory:", "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	store, err := newHistoryStore(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	// Creating the table twice must be a no-op (bridge restarts).
	if _, err := newHistoryStore(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	sess := &historySession{fakeSession: fakeSession{account: RemoteAccount{UserID: "9999"}}}
	client := &ZaloClient{
		connector:    &ZaloConnector{history: store},
		login:        &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "9999"}},
		session:      sess,
		remoteUserID: "9999",
	}
	return client, store, sess
}

func historyMsgs(n int) []phonesync.SyncedMessage {
	out := make([]phonesync.SyncedMessage, 0, n)
	for i := 0; i < n; i++ {
		m := phonesync.SyncedMessage{
			ThreadID: "1111", MsgID: string(rune('a'+i)) + "1", SenderID: "1111",
			Timestamp: 1_700_000_000_000 + int64(i)*1000, Kind: "text", Text: "m" + string(rune('a'+i)),
		}
		if i%2 == 1 {
			m.SenderID, m.FromSelf = "9999", true
		}
		out = append(out, m)
	}
	return out
}

func TestHistoryStoreAndFetchMessages(t *testing.T) {
	ctx := context.Background()
	client, store, sess := newTestHistoryClient(t)
	msgs := historyMsgs(10)
	added, err := store.Insert(ctx, "9999", msgs)
	if err != nil || added != 10 {
		t.Fatalf("Insert = %d, %v", added, err)
	}
	if added, err := store.Insert(ctx, "9999", msgs[:3]); err != nil || added != 0 {
		t.Fatalf("duplicate Insert = %d, %v", added, err)
	}
	if got := store.MaxTimestamp(ctx, "9999", "1111"); got != msgs[9].Timestamp {
		t.Fatalf("MaxTimestamp = %d", got)
	}
	if got := store.MaxTimestamp(ctx, "other", "1111"); got != 0 {
		t.Fatalf("MaxTimestamp for other login = %d", got)
	}
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "1111", Receiver: "9999"}}}
	// A live message newer than all history is merged in.
	sess.recent = []RemoteMessage{{ChatID: "1111", ID: "live1", SenderID: "1111", Text: "live", TimestampUnixMillis: msgs[9].Timestamp + 5000}}

	// Initial forward backfill: newest 4 messages, oldest first, and a cursor.
	resp, err := client.FetchMessages(ctx, bridgev2.FetchMessagesParams{Portal: portal, Forward: true, Count: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Messages) != 4 || resp.Messages[3].ID != "1111/live1" || resp.Messages[0].ID != "1111/h1" {
		t.Fatalf("forward ids = %v", backfillIDs(resp.Messages))
	}
	if !resp.HasMore || resp.Cursor == "" || !resp.UpdateBackfillTask {
		t.Fatalf("forward resp = has_more %v cursor %q update %v", resp.HasMore, resp.Cursor, resp.UpdateBackfillTask)
	}
	if !resp.Messages[0].Sender.IsFromMe || resp.Messages[1].Sender.IsFromMe || resp.Messages[1].Sender.Sender != "1111" {
		t.Fatalf("sender routing: %+v %+v", resp.Messages[0].Sender, resp.Messages[1].Sender)
	}

	// Backward pages from the cursor until history is exhausted.
	var all []string
	cursor := resp.Cursor
	for page := 0; page < 5; page++ {
		back, err := client.FetchMessages(ctx, bridgev2.FetchMessagesParams{Portal: portal, Forward: false, Cursor: cursor, Count: 3})
		if err != nil {
			t.Fatal(err)
		}
		all = append(backfillIDs(back.Messages), all...)
		if !back.HasMore {
			break
		}
		cursor = back.Cursor
	}
	if strings.Join(all, ",") != "1111/a1,1111/b1,1111/c1,1111/d1,1111/e1,1111/f1,1111/g1" {
		t.Fatalf("backward ids = %v", all)
	}

	// Backward with no cursor starts before the oldest bridged message.
	anchor := &database.Message{ID: "1111/c1", Timestamp: time.UnixMilli(msgs[2].Timestamp)}
	back, err := client.FetchMessages(ctx, bridgev2.FetchMessagesParams{Portal: portal, Forward: false, AnchorMessage: anchor, Count: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(backfillIDs(back.Messages), ","); got != "1111/a1,1111/b1" || back.HasMore {
		t.Fatalf("anchored backward = %s has_more %v", got, back.HasMore)
	}

	// Forward catch-up after an anchor returns only newer messages.
	anchor = &database.Message{ID: "1111/i1", Timestamp: time.UnixMilli(msgs[8].Timestamp)}
	fwd, err := client.FetchMessages(ctx, bridgev2.FetchMessagesParams{Portal: portal, Forward: true, AnchorMessage: anchor, Count: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(backfillIDs(fwd.Messages), ","); got != "1111/j1,1111/live1" || fwd.UpdateBackfillTask {
		t.Fatalf("catch-up = %s", got)
	}
}

func backfillIDs(msgs []*bridgev2.BackfillMessage) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = string(m.ID)
	}
	return out
}

func TestConvertHistoryRow(t *testing.T) {
	cases := []struct {
		row  historyRow
		typ  event.MessageType
		body string
	}{
		{historyRow{Kind: "text", Text: "hello"}, event.MsgText, "hello"},
		{historyRow{Kind: "call", Text: "📞 Voice call (0:18)"}, event.MsgNotice, "📞 Voice call (0:18)"},
		{historyRow{Kind: "unsupported", Text: "message type 99"}, event.MsgNotice, "Unsupported Zalo message: message type 99"},
	}
	for _, tc := range cases {
		part := convertHistoryRow(context.Background(), nil, "", tc.row, nil)
		if part.Content.MsgType != tc.typ || part.Content.Body != tc.body {
			t.Errorf("%s: got %s %q", tc.row.Kind, part.Content.MsgType, part.Content.Body)
		}
	}
}

// Phone-sync media rows without an href keep their recovery fields so the
// backfill can fall back to a thumbnail or the static sticker image.
func TestHistoryStoreKeepsMediaRecoveryFields(t *testing.T) {
	ctx := context.Background()
	_, store, _ := newTestHistoryClient(t)
	msgs := []phonesync.SyncedMessage{
		{ThreadID: "1111", MsgID: "s1", SenderID: "1111", Timestamp: 1_700_000_000_000, Kind: "sticker", MediaMissing: true, StickerCatID: 10293, StickerID: 46512},
		{ThreadID: "1111", MsgID: "p1", SenderID: "1111", Timestamp: 1_700_000_001_000, Kind: "photo", MediaMissing: true, ThumbURL: "https://f.zdn.vn/t.jpg"},
	}
	if _, err := store.Insert(ctx, "9999", msgs); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Newer(ctx, "9999", "1111", 0, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("Newer = %d rows, %v", len(rows), err)
	}
	if r := rows[0]; !r.MediaMissing || r.StickerCatID != 10293 || r.StickerID != 46512 {
		t.Fatalf("sticker row = %+v", r)
	}
	if r := rows[1]; !r.MediaMissing || r.ThumbURL != "https://f.zdn.vn/t.jpg" {
		t.Fatalf("photo row = %+v", r)
	}
	older, _, err := store.Older(ctx, "9999", "1111", 1_700_000_001_000, "p1", 10)
	if err != nil || len(older) != 1 || older[0].StickerID != 46512 {
		t.Fatalf("Older = %+v, %v", older, err)
	}
}

// A table created by an earlier build gains the new columns on startup and
// its old rows read back with empty recovery fields.
func TestHistoryStoreMigratesOldTable(t *testing.T) {
	ctx := context.Background()
	db, err := dbutil.NewWithDialect(":memory:", "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(ctx, `CREATE TABLE zalo_phone_history (
		login_id TEXT NOT NULL, chat_id TEXT NOT NULL, msg_id TEXT NOT NULL,
		sender_id TEXT NOT NULL, from_self BOOLEAN NOT NULL, ts BIGINT NOT NULL,
		kind TEXT NOT NULL, text TEXT NOT NULL, media_url TEXT NOT NULL, file_name TEXT NOT NULL,
		PRIMARY KEY (login_id, chat_id, msg_id))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO zalo_phone_history VALUES ('9999','1111','old1','1111',false,1700000000000,'sticker','','','')`); err != nil {
		t.Fatal(err)
	}
	store, err := newHistoryStore(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newHistoryStore(ctx, db); err != nil {
		t.Fatalf("second migration: %v", err)
	}
	rows, err := store.Newer(ctx, "9999", "1111", 0, 10)
	if err != nil || len(rows) != 1 || rows[0].MsgID != "old1" || rows[0].MediaMissing || rows[0].StickerID != 0 || rows[0].ThumbURL != "" {
		t.Fatalf("old rows = %+v, %v", rows, err)
	}
}

func TestHistoryCursor(t *testing.T) {
	ts, id, ok := parseHistoryCursor(historyCursor(1700000000000, "123"))
	if !ok || ts != 1700000000000 || id != "123" {
		t.Fatalf("round trip = %d %q %v", ts, id, ok)
	}
	for _, bad := range []string{"", "abc", "0:x", "-5:x", "12"} {
		if _, _, ok := parseHistoryCursor(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestHistorySameMillisecondPagesAndRetries(t *testing.T) {
	ctx := context.Background()
	client, store, sess := newTestHistoryClient(t)
	msgs := historyMsgs(5)
	for i := range msgs {
		msgs[i].Timestamp = msgs[0].Timestamp
	}
	if _, err := store.Insert(ctx, "9999", msgs); err != nil {
		t.Fatal(err)
	}
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "1111", Receiver: "9999"}}}
	sess.recent = []RemoteMessage{
		{ChatID: "1111", ID: "e1", SenderID: "1111", TimestampUnixMillis: msgs[0].Timestamp, Text: "duplicate"},
		{ChatID: "2222", ID: "wrong", SenderID: "2222", TimestampUnixMillis: msgs[0].Timestamp, Text: "unrelated"},
	}
	for i := 0; i < 2; i++ {
		resp, err := client.FetchMessages(ctx, bridgev2.FetchMessagesParams{Portal: portal, Forward: true, Count: 2})
		if err != nil {
			t.Fatal(err)
		}
		if !resp.AggressiveDeduplication || !resp.HasMore || !resp.MarkRead || resp.Messages[1].Parts[0].Content.Body != "me" {
			t.Fatalf("bad forward response: %+v", resp)
		}
		ids := backfillIDs(resp.Messages)
		for resp.HasMore {
			resp, err = client.FetchMessages(ctx, bridgev2.FetchMessagesParams{Portal: portal, Cursor: resp.Cursor, Count: 2})
			if err != nil {
				t.Fatal(err)
			}
			if !resp.AggressiveDeduplication || len(resp.Messages) == 0 {
				t.Fatal("no progress or deduplication disabled")
			}
			ids = append(backfillIDs(resp.Messages), ids...)
		}
		if strings.Join(ids, ",") != "1111/a1,1111/b1,1111/c1,1111/d1,1111/e1" {
			t.Fatalf("ids %v", ids)
		}
	}
	anchor := &database.Message{ID: "1111/b1", Timestamp: time.UnixMilli(msgs[0].Timestamp)}
	resp, err := client.FetchMessages(ctx, bridgev2.FetchMessagesParams{Portal: portal, AnchorMessage: anchor, Forward: true, Count: 4})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.AggressiveDeduplication || strings.Join(backfillIDs(resp.Messages), ",") != "1111/a1,1111/c1,1111/d1,1111/e1" {
		t.Fatalf("catchup = %+v", resp)
	}
}

func TestHistoryReimportFillsMissingMediaOnlyForSameMessage(t *testing.T) {
	ctx := context.Background()
	_, store, _ := newTestHistoryClient(t)
	rows := historyMsgs(3)
	rows[0].Kind = "sticker"
	rows[1].Kind, rows[2].Kind = "photo", "file"
	for i := range rows {
		rows[i].MediaMissing = true
	}
	if _, err := store.Insert(ctx, "9999", rows); err != nil {
		t.Fatal(err)
	}
	rows[0].StickerCatID, rows[0].StickerID = 5, 25
	rows[1].MediaURL, rows[1].ThumbURL = "https://f.zdn.vn/image", "https://f.zdn.vn/thumb"
	rows[2].MediaURL, rows[2].SenderID = "https://f.zdn.vn/file", "other"
	rows[0].Text = "new text"
	if n, err := store.Insert(ctx, "9999", rows); err != nil || n != 0 {
		t.Fatalf("reimport %d %v", n, err)
	}
	rows[1].MediaURL, rows[1].ThumbURL = "http://bad.example", ""
	if _, err := store.Insert(ctx, "9999", rows); err != nil {
		t.Fatal(err)
	}
	got, err := store.Newer(ctx, "9999", "1111", 0, 10)
	if err != nil || len(got) != 3 {
		t.Fatalf("rows %v %v", got, err)
	}
	if got[0].StickerID != 25 || got[0].StickerCatID != 5 || got[0].Text != "ma" || got[1].MediaMissing ||
		got[1].MediaURL != "https://f.zdn.vn/image" || got[1].ThumbURL != "https://f.zdn.vn/thumb" || got[2].MediaURL != "" {
		t.Fatalf("unexpected rows %+v", got)
	}
}

func TestHistoryRestoresInactiveRooms(t *testing.T) {
	ctx := context.Background()
	client, store, _ := newTestHistoryClient(t)
	rows := historyMsgs(3)
	rows[1].ThreadID = "g5555"
	rows[2].ThreadID = "3333"
	rows[2].SenderID = "3333"
	if _, err := store.Insert(ctx, "9999", rows); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Insert(ctx, "other", []phonesync.SyncedMessage{{ThreadID: "5555", MsgID: "x1", Timestamp: rows[0].Timestamp}}); err != nil {
		t.Fatal(err)
	}
	events, skipped, err := client.planChatResyncs(ctx, []RemoteChat{{ID: "1111", Kind: ChatKindDM}, {ID: "2222", Kind: ChatKindDM}})
	if err != nil || len(events) != 4 || len(skipped) != 0 {
		t.Fatalf("events %d skipped %v err %v", len(events), skipped, err)
	}
	want := map[networkid.PortalID]bool{"1111": true, "2222": false, "g5555": true, "3333": true}
	for _, evt := range events {
		expect, ok := want[evt.PortalKey.ID]
		if !ok || evt.ChatInfo.CanBackfill != expect || evt.LatestMessageTS.IsZero() == expect || evt.PortalKey.Receiver != "9999" {
			t.Fatalf("event %+v", evt)
		}
		if evt.PortalKey.ID == "g5555" && *evt.ChatInfo.Type != database.RoomTypeDefault {
			t.Fatal("group became DM")
		}
		delete(want, evt.PortalKey.ID)
	}
}

type historyUploadBot struct {
	bridgev2.MatrixAPI
	rooms []id.RoomID
}

func (b *historyUploadBot) UploadMedia(_ context.Context, room id.RoomID, data []byte, name, mime string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	b.rooms = append(b.rooms, room)
	return "", &event.EncryptedFileInfo{URL: "mxc://example.org/encrypted"}, nil
}

func TestHistoryBackfillUsesEncryptedRoomUploadsInBothDirections(t *testing.T) {
	ctx := context.Background()
	client, store, _ := newTestHistoryClient(t)
	bot := &historyUploadBot{}
	client.login.Bridge = &bridgev2.Bridge{Bot: bot}
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "g11", Receiver: "9999"}, MXID: "!group:example.org"}}
	rows := historyMsgs(2)
	rows[0].ThreadID, rows[0].Kind, rows[0].StickerID = "g11", "sticker", 9
	rows[1].ThreadID, rows[1].Kind, rows[1].MediaURL = "g11", "photo", "https://f.zdn.vn/p"
	if _, err := store.Insert(ctx, "9999", rows); err != nil {
		t.Fatal(err)
	}
	prev := liveMediaFetch
	t.Cleanup(func() { liveMediaFetch = prev })
	liveMediaFetch = fakeFetch(webpBytes, "image/webp", nil, nil)
	params := bridgev2.FetchMessagesParams{Portal: portal, Forward: true, Count: 1}
	for i, typ := range []event.Type{event.EventMessage, event.EventSticker} {
		resp, err := client.FetchMessages(ctx, params)
		if err != nil || len(resp.Messages) != 1 {
			t.Fatalf("page %d: %+v %v", i, resp, err)
		}
		part := resp.Messages[0].Parts[0]
		if part.Type != typ || part.Content.URL != "" || part.Content.File == nil || part.Content.File.URL != "mxc://example.org/encrypted" ||
			len(bot.rooms) != i+1 || bot.rooms[i] != portal.MXID || resp.Messages[0].Sender.IsFromMe != (i == 0) {
			t.Fatalf("page %d wrong upload %+v %+v", i, part, bot.rooms)
		}
		params.Forward = false
		params.Cursor = resp.Cursor
	}
}

// The queue can reach a room before the forward backfill has filled it. That
// page must not end the chat's import while older messages are stored.
func TestQueuedBackfillOfEmptyRoomKeepsOlderHistory(t *testing.T) {
	ctx := t.Context()
	client, store, _ := newTestHistoryClient(t)
	msgs := historyMsgs(5)
	if _, err := store.Insert(ctx, client.loginID(), msgs); err != nil {
		t.Fatal(err)
	}
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: networkid.PortalID(msgs[0].ThreadID), Receiver: "9999"}}}
	params := bridgev2.FetchMessagesParams{Portal: portal, Count: 2, Task: &database.BackfillTask{}}
	seen := map[networkid.MessageID]bool{}
	for page, want := range []struct {
		count          int
		more, markRead bool
	}{{2, true, true}, {2, true, false}, {1, false, false}} {
		resp, err := client.FetchMessages(ctx, params)
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Messages) != want.count || resp.HasMore != want.more || resp.MarkRead != want.markRead || resp.Forward {
			t.Fatalf("page %d: %d messages, more %v, read %v", page, len(resp.Messages), resp.HasMore, resp.MarkRead)
		}
		for _, msg := range resp.Messages {
			seen[msg.ID] = true
		}
		params.Cursor = resp.Cursor
	}
	if len(seen) != len(msgs) {
		t.Fatalf("got %d of %d messages", len(seen), len(msgs))
	}
}

func TestPartialPhoneImportKeepsLastCompleteBoundary(t *testing.T) {
	ctx := t.Context()
	c, h, _ := newTestHistoryClient(t)
	login := c.loginID()
	rows := historyMsgs(3)
	chat := rows[0].ThreadID
	if _, err := h.Insert(ctx, login, rows[:1]); err != nil {
		t.Fatal(err)
	}
	if err := h.recordCompleted(ctx, login, map[string]phoneSyncThread{chat: {newest: rows[0].Timestamp}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Insert(ctx, login, rows[2:]); err != nil {
		t.Fatal(err)
	}
	restarted, err := newHistoryStore(ctx, h.db)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.completedThrough(ctx, login, chat) != rows[0].Timestamp || restarted.completedThrough(ctx, "other", chat) != 0 || restarted.MaxTimestamp(ctx, login, chat) != rows[2].Timestamp {
		t.Fatal("partial batch advanced transfer checkpoint")
	}
}

func TestPhoneCatchupPagesAcrossEqualTimestamps(t *testing.T) {
	ctx := t.Context()
	c, h, _ := newTestHistoryClient(t)
	c.login.Bridge = &bridgev2.Bridge{ID: "test"}
	msgs := historyMsgs(7)
	for i := range msgs[:5] {
		msgs[i].Timestamp = msgs[0].Timestamp
	}
	if _, err := h.Insert(ctx, "9999", msgs); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(ctx, `CREATE TABLE message (bridge_id TEXT, room_receiver TEXT, id TEXT);
 INSERT INTO message VALUES ('test','9999','1111/b1'),('another','9999','1111/a1'),('test','other','1111/c1')`); err != nil {
		t.Fatal(err)
	}
	evt, ok := c.phoneSyncResync(nil, "1111", phoneSyncThread{newest: msgs[0].Timestamp})
	if !ok {
		t.Fatal("missing resync")
	}
	anchor := &database.Message{Timestamp: time.UnixMilli(msgs[0].Timestamp)}
	if needs, err := evt.CheckNeedsBackfill(ctx, anchor); err != nil || !needs {
		t.Fatal("same millisecond was ignored")
	}
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: evt.PortalKey}}
	for i, want := range []string{"1111/a1,1111/c1", "1111/d1,1111/e1", "1111/f1,1111/g1", ""} {
		page, err := c.fetchCatchup(ctx, h, portal, anchor.Timestamp.UnixMilli(), 2)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(backfillIDs(page.Messages), ","); got != want || (page.CompleteCallback != nil) != (i < 2) {
			t.Fatalf("page %d: %s", i, got)
		}
		for _, msg := range page.Messages {
			if _, err := h.db.Exec(ctx, "INSERT INTO message VALUES ('test','9999',$1)", msg.ID); err != nil {
				t.Fatal(err)
			}
			anchor.Timestamp = msg.Timestamp
		}
	}
	if needs, _ := evt.CheckNeedsBackfill(ctx, anchor); needs {
		t.Fatal("resync behind anchor")
	}
}

func TestRecoverUnsupportedHistory(t *testing.T) {
	_, h, _ := newTestHistoryClient(t)
	ctx := context.Background()
	old := phonesync.SyncedMessage{ThreadID: "g1", MsgID: "123", Timestamp: 1000, SenderID: "7", MsgType: 26, Kind: "unsupported", Text: "empty message type 26"}
	for _, login := range []string{"1", "2"} {
		if n, err := h.Insert(ctx, login, []phonesync.SyncedMessage{old}); n != 1 || err != nil {
			t.Fatal(n, err)
		}
	}
	fixed := old
	fixed.Kind, fixed.Text = "system", "Voted in poll: Lunch?"
	changed := map[string]bool{}
	replay := func(m phonesync.SyncedMessage) {
		t.Helper()
		if n, err := h.insertBatch(ctx, "1", []phonesync.SyncedMessage{m}, changed); err != nil || n != 0 || len(changed) != 0 {
			t.Fatal(n, changed, err)
		}
	}
	for _, edit := range []func(*phonesync.SyncedMessage){
		func(m *phonesync.SyncedMessage) { m.SenderID = "8" },
		func(m *phonesync.SyncedMessage) { m.Timestamp++ },
		func(m *phonesync.SyncedMessage) { m.FromSelf = true },
		func(m *phonesync.SyncedMessage) { m.MsgType = 24 },
		func(m *phonesync.SyncedMessage) { m.Text = "" },
	} {
		m := fixed
		m.Text = "unexpected"
		edit(&m)
		replay(m)
	}
	replay(fixed)
	replay(fixed)
	replay(old)
	edited := fixed
	edited.Text = "changed"
	replay(edited)
	for login, want := range map[string]phonesync.SyncedMessage{"1": fixed, "2": old} {
		rows, err := h.Newer(ctx, login, old.ThreadID, 0, 10)
		if err != nil || len(rows) != 1 || rows[0].Text != want.Text || rows[0].Kind != want.Kind {
			t.Fatal(rows, err)
		}
	}
}
