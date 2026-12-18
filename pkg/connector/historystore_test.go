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
		{historyRow{Kind: "photo", Text: "cat", MediaURL: "https://f.zdn.vn/a.jpg"}, event.MsgText, "📷 Photo: cat\nhttps://f.zdn.vn/a.jpg"},
		{historyRow{Kind: "file", FileName: "a.pdf", MediaURL: "https://f.zdn.vn/a.pdf"}, event.MsgText, "📎 File: a.pdf\nhttps://f.zdn.vn/a.pdf"},
		{historyRow{Kind: "sticker"}, event.MsgNotice, "Sticker was not bridged: Zalo sent no sticker id"},
		{historyRow{Kind: "call", Text: "📞 Voice call (0:18)"}, event.MsgNotice, "📞 Voice call (0:18)"},
		{historyRow{Kind: "unsupported", Text: "message type 99"}, event.MsgNotice, "Unsupported Zalo message: message type 99"},
	}
	for _, tc := range cases {
		part := convertHistoryRow(tc.row)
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
