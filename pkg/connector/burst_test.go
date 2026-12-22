// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"

	"go.mau.fi/mautrix-zalo/pkg/phonesync"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// Different devices can both start with the same millisecond client ID.
// Exercise the actual parser and on-disk inbox, including replay from a
// different source after the first page was delivered.
func TestBurstSameClientIDs(t *testing.T) {
	ctx := t.Context()
	file := t.TempDir() + "/burst.db"
	s := testDelivery(t, file)
	cursor := "page"
	var messages []zalolib.LiveMessage
	var history []phonesync.SyncedMessage
	for n := range 150 {
		ts := 1700000000000 + int64(n)
		for _, chat := range []string{"22", "g42"} {
			for _, from := range []string{"22", "0"} {
				list, to := "msgs", "0"
				if from == "0" {
					to = "22"
				}
				if chat == "g42" {
					list, to = "groupMsgs", "42"
				}
				raw := fmt.Sprintf(`{"%s":[{"cliMsgId":"%d","uidFrom":"%s","idTo":"%s","msgType":"webchat","content":"same","ts":%d}]}`, list, ts, from, to, ts)
				batch, err := zalolib.ParseLastMsgs([]byte(raw), "99")
				if err != nil || len(batch.Messages) != 1 {
					t.Fatal(err)
				}
				m := batch.Messages[0]
				messages = append(messages, m)
				history = append(history, phonesync.SyncedMessage{ThreadID: chat, SenderID: m.SenderUID, FromSelf: m.FromSelf, MsgID: fmt.Sprint(900000 + len(messages)), CliMsgID: m.CliMsgID, Timestamp: ts, Text: "same", Kind: "text"})
			}
		}
	}
	if _, err := s.save(ctx, "99", nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.save(ctx, "99", messages, &cursor, 0); err != nil {
		t.Fatal(err)
	}
	first, err := s.due(ctx, "99", 0)
	if err != nil || len(first) != 256 {
		t.Fatal(len(first), err)
	}
	ids := map[string]bool{}
	drain := func(rows []zalolib.LiveMessage) {
		for _, m := range rows {
			k := m.ConversationID + "/" + m.ID()
			if ids[k] {
				t.Fatal("duplicate delivery")
			}
			ids[k] = true
			if err := s.complete(ctx, "99", m); err != nil {
				t.Fatal(err)
			}
		}
	}
	drain(first)
	if err = s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s = testDelivery(t, file)
	for {
		rows, err := s.due(ctx, "99", 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			break
		}
		drain(rows)
	}
	if len(ids) != 600 {
		t.Fatalf("retained %d of 600 messages", len(ids))
	}
	h, err := newHistoryStore(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := h.Insert(ctx, "99", history); err != nil || n != 600 {
		t.Fatal(n, err)
	}
	for _, chat := range []string{"22", "g42"} {
		saved, err := h.Newer(ctx, "99", chat, 0, 600)
		if err != nil || len(saved) != 300 {
			t.Fatal(len(saved), err)
		}
		for _, row := range saved {
			if !ids[chat+"/"+row.MsgID] {
				t.Fatal("history did not reconcile")
			}
		}
	}
	for j := range messages {
		messages[j].MsgID = history[j].MsgID
	}
	if _, err = s.save(ctx, "99", messages, nil, 0); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.due(ctx, "99", 0); err != nil || len(rows) != 0 {
		t.Fatal("replayed delivered messages", len(rows), err)
	}
}

func TestConcurrentTextRedelivery(t *testing.T) {
	c, _, _ := newTestHistoryClient(t)
	c.connector.delivery = testDelivery(t, ":memory:")
	session := &burstSession{}
	c.session = session
	var wg sync.WaitGroup
	for range 2 {
		for n := range 128 {
			wg.Go(func() {
				if _, err := c.sendQueuedMessage(t.Context(), queuedText(n)); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	if len(session.calls) != 128 {
		t.Fatal(len(session.calls))
	}
	var last int64
	for _, client := range session.calls {
		id, err := strconv.ParseInt(client, 10, 64)
		if err != nil || id <= last {
			t.Fatal("reused client ID")
		}
		last = id
	}
}

func TestPendingPagesPassBlockedRoom(t *testing.T) {
	ctx := t.Context()
	s := testDelivery(t, ":memory:")
	for n := 1; n <= 205; n++ {
		chat := "blocked"
		if n > 200 {
			chat = "active"
		}
		if _, err := s.db.Exec(ctx, "INSERT INTO zalo_outbox ("+sendColumns+") VALUES ('a',$1,$2,'room','user','txn',$3,'m.text','same','queued','',0,'','')", fmt.Sprint(n), chat, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, after := range []int64{0, 100, 200} {
		page, err := s.pendingPage(ctx, "a", after, 205)
		if err != nil || len(page) != min(100, 204-int(after)) {
			t.Fatal(len(page), err)
		}
		for n, j := range page {
			if j.clientID != fmt.Sprint(after+int64(n)+1) || (after == 200 && j.chat != "active") {
				t.Fatal("skipped queued message")
			}
		}
	}
}

func TestLegacyAliasRemainsStable(t *testing.T) {
	ctx := t.Context()
	s := testDelivery(t, ":memory:")
	if _, err := s.db.Exec(ctx, "INSERT INTO zalo_message_alias VALUES ('a','g1','2','123','123','')"); err != nil {
		t.Fatal(err)
	}
	for _, mid := range []string{"123", "456", "123"} {
		id, err := canonicalMessageID(ctx, s.db, "a", "g1", "2", "123", mid)
		if err != nil || id != "123" {
			t.Fatal(id, err)
		}
	}
}

func TestFirstSnapshotKeepsConcurrentMessages(t *testing.T) {
	ctx := t.Context()
	s := testDelivery(t, ":memory:")
	c, _, _ := newTestHistoryClient(t)
	c.connector.delivery = s
	const start = 1700000000000
	var msgs []zalolib.LiveMessage
	for n := -1; n < 100; n++ {
		msgs = append(msgs, zalolib.LiveMessage{ConversationID: "22", SenderUID: "22", Kind: zalolib.LiveKindText, MsgID: fmt.Sprint(n + 10), TimestampMillis: int64(start + n), Text: "same"})
	}
	c.pollLiveOnce(ctx, livePollerFunc(func(context.Context) (zalolib.LastMsgsBatch, error) {
		return zalolib.LastMsgsBatch{Messages: msgs}, nil
	}), nil, start)
	cursor := "page"
	if _, err := s.save(ctx, c.loginID(), msgs, &cursor, 0); err != nil {
		t.Fatal(err)
	}
	rows, err := s.due(ctx, c.loginID(), 0)
	if err != nil || len(rows) != 100 || rows[0].TimestampMillis != start {
		t.Fatal(len(rows), err)
	}
}
