// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

func numbered(chat string, n int) zalolib.LiveMessage {
	msg := textItem(chat, "2002", fmt.Sprint(100+n), fmt.Sprint(500+n))
	msg.TimestampMillis += int64(n)
	msg.Text = fmt.Sprint(n)
	return msg
}

func refused(status int) error {
	return mautrix.HTTPError{Response: &http.Response{StatusCode: status}, Message: "refused"}
}

func (b *recallBridge) wantBodies(m *flakyMatrix, want ...string) {
	b.t.Helper()
	if got := m.bodies(); !slices.Equal(got, want) {
		b.t.Fatalf("got %q, want %q", got, want)
	}
}

func (b *recallBridge) holds(mid string) int {
	return b.count("SELECT hold FROM zalo_inbox WHERE mid='" + mid + "'")
}

func setBeeperReachable(t *testing.T, up bool) {
	previous := beeperReachable
	t.Cleanup(func() { beeperReachable = previous })
	beeperReachable = func(context.Context, bridgev2.MatrixAPI) bool { return up }
}

// Beeper refuses one message for good. Its chat waits a limited time, another
// chat not at all, and the message still arrives if Beeper accepts it later.
func TestRefusedMessageLetsChatContinue(t *testing.T) {
	b := newCaptionBridge(t)
	m := b.flaky()
	block := true
	m.fault = func(body string) (bool, error) {
		if body == "1" && block {
			return false, refused(413)
		}
		return false, nil
	}
	b.receive(numbered("2002", 0), numbered("2002", 1), numbered("2002", 2), numbered("2002", 3), numbered("g42", 4))
	for range limitRefused - 1 {
		b.wantBodies(m, "0", "4")
		b.drain()
	}
	b.wantBodies(m, "0", "4", "2", "3")
	if b.pending() != 1 || b.holds("101") != givenUp {
		t.Fatal("the refused message was dropped", b.pending())
	}
	if soon := b.count(fmt.Sprintf("SELECT COUNT(*) FROM zalo_inbox WHERE mid='101' AND retry<%d", time.Now().Unix()+waitGivenUp-30)); soon != 0 {
		t.Fatal("a hopeless message is retried too often")
	}
	b.receive(numbered("2002", 5))
	block = false
	b.drain()
	b.wantBodies(m, "0", "4", "2", "3", "5", "1")
	if b.pending() != 0 {
		t.Fatal("still waiting")
	}
}

// However long Beeper is away, no message may lose its place.
func TestOutageKeepsOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		err   error
		up    bool
		wants []string
	}{
		"no connection": {err: io.ErrUnexpectedEOF, wants: []string{"0", "1", "2"}},
		"gateway":       {err: refused(502), wants: []string{"0", "1", "2"}},
		"rate limit":    {err: refused(429), wants: []string{"0", "1", "2"}},
		// Beeper works, so the message itself must be the cause.
		"only this message": {err: refused(500), up: true, wants: []string{"1", "2", "0"}},
	} {
		t.Run(name, func(t *testing.T) {
			setBeeperReachable(t, tc.up)
			b := newCaptionBridge(t)
			m := b.flaky()
			down := true
			m.fault = func(body string) (bool, error) {
				if down && (!tc.up || body == "0") {
					return false, tc.err
				}
				return false, nil
			}
			b.receive(numbered("2002", 0), numbered("2002", 1), numbered("2002", 2))
			for range limitUnclear + 5 {
				b.drain()
			}
			if hold := b.holds("100"); (hold == givenUp) != tc.up {
				t.Fatal("wrong count of failures", hold)
			}
			down = false
			b.drain()
			b.wantBodies(m, tc.wants...)
		})
	}
}

// A copy that waited in the portal's queue for longer than its lease is
// followed by a second copy. Only the current one may act.
func TestOldQueuedCopyDoesNothing(t *testing.T) {
	ctx := t.Context()
	b := newCaptionBridge(t)
	s := b.connector.delivery
	msg, later := numbered("2002", 0), numbered("2002", 1)
	cursor := "c"
	if _, err := s.save(ctx, "9999", []zalolib.LiveMessage{msg, later}, &cursor, 0); err != nil {
		t.Fatal(err)
	}
	b.exec("UPDATE zalo_inbox SET retry=50,hold=1")
	for _, tc := range []struct {
		msg   zalolib.LiveMessage
		lease int64
		want  bool
	}{{msg, 49, false}, {later, 50, false}, {msg, 50, true}, {msg, 50, false}} {
		if got, err := s.claim(ctx, "9999", tc.msg, tc.lease); err != nil || got != tc.want {
			t.Fatalf("%s with lease %d: %t %v", tc.msg.Text, tc.lease, got, err)
		}
	}
	// The later message is back in line and holds nothing.
	if b.holds("101") != 0 || b.count("SELECT retry FROM zalo_inbox WHERE mid='101'") != 0 {
		t.Fatal("the later message lost its place")
	}
	if err := s.complete(ctx, "9999", msg); err != nil {
		t.Fatal(err)
	}
	if got, err := s.claim(ctx, "9999", msg, 0); err != nil || got {
		t.Fatal("a finished message was sent again", err)
	}
}

// Reactions and recalls can concern the message that waits.
func TestActivityWaitsForHeldMessage(t *testing.T) {
	b := newCaptionBridge(t)
	m := b.flaky()
	m.fault = func(string) (bool, error) { return false, io.ErrUnexpectedEOF }
	first, second := numbered("2002", 0), numbered("2002", 1)
	react := reactionEventFor("1", second.MsgID, "77", second.TimestampMillis+1)
	recall := recallItem("1", "2002", "2002", zalolib.LiveRecall{MsgID: first.MsgID, CliMsgID: first.CliMsgID, SenderUID: "2002"})
	b.receive(first, second)
	b.receive(react, recall)
	if len(m.sent) != 0 || b.pending() != 3 { // The first message is gone.
		t.Fatalf("%d sent, %d waiting", len(m.sent), b.pending())
	}
	m.fault = nil
	b.drain()
	b.drain()
	var kinds []string
	for _, sent := range m.sent {
		kinds = append(kinds, sent.kind.Type)
	}
	// The recalled text never appears. The reaction is far older than ten
	// minutes, and still finds its message.
	if !slices.Equal(kinds, []string{"m.room.message", "m.reaction"}) || m.sent[0].body != "1" {
		t.Fatalf("got %q, %+v", kinds, m.sent)
	}
	b.exec("UPDATE zalo_recall SET seen=0")
	b.connector.delivery.opened = time.Now().Add(-recallTargetWait)
	if b.drain(); b.pending() != 0 {
		t.Fatal("still waiting", b.pending())
	}
}

// A reaction that comes long after the chat stopped waiting for its message.
func TestReactionWaitsForGivenUpMessage(t *testing.T) {
	b := newCaptionBridge(t)
	m := b.flaky()
	m.fault = func(string) (bool, error) { return false, refused(400) }
	msg := numbered("2002", 0)
	b.receive(msg, reactionEventFor("1", msg.MsgID, "77", msg.TimestampMillis+1))
	for range limitRefused + 1 {
		b.drain()
	}
	if b.holds("100") != givenUp || b.pending() != 2 {
		t.Fatal("lost a reaction", b.pending())
	}
	m.fault = nil
	b.drain()
	b.drain()
	if len(m.sent) != 2 || b.pending() != 0 {
		t.Fatal(len(m.sent), b.pending())
	}
}

type uploadingBot struct {
	captionBot
	err error
}

func (u *uploadingBot) UploadMedia(context.Context, id.RoomID, []byte, string, string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	return "mxc://matrix.test/up", nil, u.err
}

// A photo that can't be fetched gives way to the texts behind it, unless
// nothing works at all.
func TestBrokenPhotoLetsChatContinue(t *testing.T) {
	previous, reach := liveMediaFetch, zaloReachable
	t.Cleanup(func() { liveMediaFetch, zaloReachable = previous, reach })
	for _, online := range []bool{true, false} {
		b := newCaptionBridge(t)
		m := b.flaky()
		b.login.Bridge.Bot = &uploadingBot{captionBot: b.login.Bridge.Bot.(captionBot)}
		zaloReachable = func(context.Context) bool { return online }
		liveMediaFetch = fakeFetch(nil, "", &mediaDownloadError{status: 503}, nil)
		photo := numbered("2002", 0)
		photo.Kind, photo.Text, photo.Media = zalolib.LiveKindPhoto, "", &zalolib.LiveMedia{URL: "https://photo.zdn.vn/a.jpg"}
		b.receive(photo, numbered("2002", 1))
		for range limitTransfer - 1 {
			if len(m.sent) != 0 {
				t.Fatal("the text did not wait")
			}
			b.drain()
		}
		if b.drain(); (len(m.sent) == 1) != online {
			t.Fatalf("online %t, sent %d", online, len(m.sent))
		}
		// The wait between transfers stays short while others wait.
		if b.count(fmt.Sprintf("SELECT COUNT(*) FROM zalo_inbox WHERE hold>0 AND retry>%d", time.Now().Unix()+61)) != 0 {
			t.Fatal("the chat waits too long")
		}
		liveMediaFetch = fakeFetch([]byte("photo"), "image/jpeg", nil, nil)
		b.drain()
		var kinds []event.MessageType
		for _, sent := range m.sent {
			kinds = append(kinds, sent.content.MsgType)
		}
		want := []event.MessageType{event.MsgImage, event.MsgText}
		if online {
			slices.Reverse(want)
		}
		if !slices.Equal(kinds, want) || b.pending() != 0 {
			t.Fatalf("online %t: got %q, %d waiting", online, kinds, b.pending())
		}
	}
}

// The poll itself holds the chat, its text line and votes do not.
func TestPollHoldsItsChat(t *testing.T) {
	b := newPollBridge(t, lunch(7))
	b.matrix.fail = errors.New("offline")
	poll := b.event("700", "create", "3003", 7)
	b.receive(poll)
	b.matrix.fail = nil
	// The text comes before it is time to try the poll again.
	text := textItem("g42", "3003", "701", "9701")
	text.TimestampMillis = poll.TimestampMillis + 1
	cursor := "c"
	if _, err := b.connector.delivery.save(t.Context(), "9999", []zalolib.LiveMessage{text}, &cursor, 0); err != nil {
		t.Fatal(err)
	}
	b.drainDue()
	b.wantSent()
	b.drain()
	if b.wantSent("poll.start", "m.room.message"); b.pending() != 0 {
		t.Fatal("still pending")
	}
}

// The real queue works on its own goroutine, so later messages are already in
// it when the first one fails.
func TestOrderInRealPortalQueue(t *testing.T) {
	previous := waitCounted
	t.Cleanup(func() { waitCounted = previous })
	clear(waitCounted[:])
	b := newCaptionBridge(t)
	b.login.Bridge.Config.PortalEventBuffer = 64
	m := b.flaky()
	var mu sync.Mutex
	failures := map[string]int{"3": 1, "7": 2, "20": 1}
	m.fault = func(body string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if failures[body] > 0 {
			failures[body]--
			return false, io.ErrUnexpectedEOF
		}
		return false, nil
	}
	var page []zalolib.LiveMessage
	var want []string
	for n := range 40 {
		page = append(page, numbered("2002", n))
		want = append(want, fmt.Sprint(n))
	}
	// The reaction is in the same page as its message, which is still in the
	// portal's queue then. It must not have to wait for the next retry.
	last := page[len(page)-1]
	page = append(page, reactionEventFor("1", last.MsgID, "77", last.TimestampMillis+1))
	want = append(want, "")
	cursor := "c"
	if _, err := b.connector.delivery.save(t.Context(), "9999", page, &cursor, 0); err != nil {
		t.Fatal(err)
	}
	// An interrupted run left leases that end in five minutes.
	b.exec("UPDATE zalo_inbox SET retry=$1", time.Now().Unix()+300)
	ctx, stop := context.WithCancel(t.Context())
	finished := make(chan struct{})
	wake := make(chan struct{}, 1)
	go func() {
		defer close(finished)
		b.runDelivery(ctx, wake, &recoveryGate{wake: wake})
	}()
	for deadline := time.Now().Add(20 * time.Second); b.pending() > 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		select {
		case wake <- struct{}{}: // Instead of the ticker.
		default:
		}
	}
	stop()
	<-finished
	if b.pending() != 0 {
		t.Fatal("still waiting", b.pending())
	}
	b.wantBodies(m, want...)
}

// History would show a message before the ones in front of it, or a second
// time if only Beeper's answer was lost.
func TestHistoryLeavesWaitingTextToInbox(t *testing.T) {
	b := newCaptionBridge(t)
	m := b.flaky()
	m.fault = func(string) (bool, error) { return false, io.ErrUnexpectedEOF }
	msg := numbered("2002", 0)
	b.receive(msg)
	row := historyRow{Timestamp: msg.TimestampMillis, ChatID: "2002", MsgID: msg.MsgID, SenderID: "2002", Kind: "text", Text: "0"}
	if got, err := b.historyBackfillMessage(t.Context(), nil, row, &historyPage{}); err != nil || got != nil {
		t.Fatal("history took a waiting message", err)
	}
	row.MsgID = "99"
	if got, err := b.historyBackfillMessage(t.Context(), nil, row, &historyPage{}); err != nil || got == nil {
		t.Fatal("history lost another message", err)
	}
}

// The live bridge has rows in every state when it is updated.
func TestInboxUpgradeAddsHold(t *testing.T) {
	ctx := t.Context()
	file := t.TempDir() + "/old.db"
	db, err := dbutil.NewWithDialect(file, "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"CREATE TABLE zalo_inbox (login_id TEXT NOT NULL, chat TEXT NOT NULL, mid TEXT NOT NULL, ts BIGINT NOT NULL, payload TEXT NOT NULL, retry BIGINT NOT NULL DEFAULT 0, PRIMARY KEY(login_id,chat,mid))",
		"CREATE INDEX zalo_pending ON zalo_inbox(login_id,retry,ts) WHERE payload<>''",
		`INSERT INTO zalo_inbox VALUES ('a','1','done',1,'',7), ('a','1','x',2,'{"MsgID":"x","ConversationID":"1"}',7), ('a','1','y',3,'{"MsgID":"y","ConversationID":"1"}',0)`,
	} {
		if _, err = db.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 { // The second start finds the column.
		s := testDelivery(t, file)
		if msgs, err := s.due(ctx, "a", 7); err != nil || len(msgs) != 2 || msgs[0].MsgID != "x" {
			t.Fatal(msgs, err)
		}
		// The previous build can still write to the table.
		if _, err = s.db.Exec(ctx, "INSERT INTO zalo_inbox(login_id,chat,mid,ts,payload) VALUES('a','2','z',1,'') ON CONFLICT DO NOTHING"); err != nil {
			t.Fatal(err)
		}
		_ = s.db.Close()
	}
	s := testDelivery(t, file)
	if err = s.hold(ctx, "a", zalolib.LiveMessage{ConversationID: "1", MsgID: "x"}); err != nil {
		t.Fatal(err)
	}
	plan := ""
	rows, err := s.db.Query(ctx, "EXPLAIN QUERY PLAN SELECT payload FROM zalo_inbox AS i WHERE login_id='a' AND payload<>'' AND retry<=7 AND NOT "+earlierHold)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a, b, c int
		var line string
		if err = rows.Scan(&a, &b, &c, &line); err != nil {
			t.Fatal(err)
		}
		plan += line + "\n"
	}
	// Finished messages stay in the table forever.
	if !strings.Contains(plan, "zalo_held") || !strings.Contains(plan, "zalo_pending") {
		t.Fatalf("the query reads the whole table:\n%s", plan)
	}
}
