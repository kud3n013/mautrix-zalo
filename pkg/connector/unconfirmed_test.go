// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// cutOff ends the process while Zalo is being asked to post msg.
func (b *captionBridge) cutOff(msg *bridgev2.MatrixMessage) {
	b.t.Helper()
	s := b.session.(*liveSession)
	answer := s.do
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		if !strings.Contains(r.URL, "/upload") {
			panic("the process ends here")
		}
		return answer(ctx, r)
	}
	defer func() {
		if recover() == nil {
			b.t.Fatal("the send was not cut off")
		}
	}()
	_, _ = b.sendQueuedMessage(b.t.Context(), msg)
}

// job reads one column. The database takes a literal $1 for a parameter.
func (b *captionBridge) job(column, mxid string) (value string) {
	b.t.Helper()
	if err := b.connector.delivery.db.QueryRow(b.t.Context(), "SELECT "+column+" FROM zalo_outbox WHERE mxid=$1", mxid).Scan(&value); err != nil {
		b.t.Fatal(err)
	}
	return
}

func (b *captionBridge) wantStatus(m *flakyMatrix, want ...event.MessageStatus) {
	b.t.Helper()
	if got := m.statuses["$1"]; !slices.Equal(got, want) {
		b.t.Fatalf("got statuses %q, want %q", got, want)
	}
}

func TestInterruptedSendIsReportedOnce(t *testing.T) {
	for _, caption := range []string{"", "the report"} { // A text, and a file.
		b := newCaptionBridge(t)
		b.cutOff(captioned("2002", 1, caption))
		uncertain := "uncertain"
		if caption != "" {
			uncertain = "uncertain held"
		}
		b.restart()
		m := b.flaky()
		// Zalo has not answered yet, and then has not had enough time.
		b.work()
		b.echoes.caughtUp(echoWait)
		b.work()
		// Beeper repeats the event. That proves nothing either.
		if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, caption)); !errors.Is(err, errSendChecking) {
			t.Fatal(err)
		}
		b.wantStatus(m)
		b.waitForEchoes()
		b.work()
		b.work()
		b.wantStatus(m, event.MessageStatusFail)
		b.restart()
		m = b.flaky()
		b.waitForEchoes()
		b.work()
		b.wantStatus(m)
		if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, caption)); !errors.Is(err, errSendUnknown) {
			t.Fatal(err)
		}
		if len(b.posts) != 0 || b.states() != uncertain {
			t.Fatalf("posts %q, states %q", b.posts, b.states())
		}
		// Zalo had it after all. The caption of a file follows now.
		echo := textItem("2002", "9999", "777", b.job("client_id", "$1"))
		echo.Text, echo.TimestampMillis = "same", time.Now().Add(-time.Minute).UnixMilli()
		if caption != "" {
			echo.Text, echo.Kind, echo.Media = "", zalolib.LiveKindFile, &zalolib.LiveMedia{URL: "https://files.zdn.vn/17"}
		}
		b.receive(echo)
		b.wantStatus(m, event.MessageStatusSuccess)
		if len(m.sent) != 0 || b.pending() != 0 || slices.Contains(b.posts, "file") {
			t.Fatalf("shown twice: %+v, posts %q", m.sent, b.posts)
		}
	}
}

func TestInterruptedCaptionIsReportedOnce(t *testing.T) {
	b := newCaptionBridge(t)
	s := b.session.(*liveSession)
	answer := s.do
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		if slices.Contains(b.posts, "file") {
			panic("the process ends here")
		}
		return answer(ctx, r)
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = b.sendQueuedMessage(t.Context(), captioned("2002", 1, "the report"))
	}()
	b.expect([]string{"file"}, "accepted uncertain")
	b.restart()
	b.waitForEchoes()
	// The notice is a message, so a failed one is tried again.
	b.matrix.fail = io.ErrUnexpectedEOF
	b.work()
	b.matrix.fail = nil
	b.work()
	b.work()
	if len(b.matrix.sent) != 1 || b.matrix.sent[0].body != captionUnconfirmed {
		t.Fatalf("got %+v", b.matrix.sent)
	}
	echo := textItem("2002", "9999", "778", b.job("client_id", "$1"+captionSuffix))
	echo.Text, echo.TimestampMillis = "the report", time.Now().Add(-time.Minute).UnixMilli()
	b.receive(echo)
	b.receive(echo)
	if len(b.matrix.sent) != 2 || b.matrix.sent[1].body != captionConfirmed || b.states() != "done done" {
		t.Fatalf("got %+v, states %q", b.matrix.sent, b.states())
	}
}

func TestNoReportWhileOutcomeIsOpen(t *testing.T) {
	b := newCaptionBridge(t)
	b.cutOff(captioned("2002", 1, ""))
	b.restart()
	m := b.flaky()
	b.waitForEchoes()
	// The send is still running.
	lock := b.outgoingLock("2002")
	lock.Lock()
	b.tellNow()
	lock.Unlock()
	b.wantStatus(m)
	// The echo is on disk, behind a message that Beeper doesn't take yet.
	m.fault = func(string) (bool, error) { return false, io.ErrUnexpectedEOF }
	first := numbered("2002", 0)
	echo := textItem("2002", "9999", "777", b.job("client_id", "$1"))
	echo.Text, echo.TimestampMillis = "same", time.Now().Add(-time.Minute).UnixMilli()
	b.receive(first)
	b.receive(echo)
	if b.pending() != 2 {
		t.Fatal("the echo was handled already")
	}
	b.tellNow()
	b.wantStatus(m)
	m.fault = nil
	b.drain()
	b.tellNow()
	b.wantStatus(m, event.MessageStatusSuccess)
	// A message without an answer is reported by the framework, if it can.
	for n, up := range []bool{true, false} {
		setBeeperReachable(t, up)
		text := captioned("2002", 10+n, "")
		text.Content.Body = fmt.Sprint("lost ", n)
		b.fail[text.Content.Body] = context.DeadlineExceeded
		if _, err := b.sendQueuedMessage(t.Context(), text); !errors.Is(err, errSendUnknown) {
			t.Fatal(err)
		}
		if told := b.job("told", fmt.Sprintf("$%d", 10+n)); (told == "1") != up {
			t.Fatalf("Beeper reachable %t, told %s", up, told)
		}
	}
	// Beeper was away. Zalo gets its time again, and Beeper has to be back.
	b.tellNow()
	b.waitForEchoes()
	b.tellNow()
	if len(m.statuses["$11"]) != 0 {
		t.Fatal("reported to nobody")
	}
	setBeeperReachable(t, true)
	b.tellNow()
	b.tellNow()
	if len(m.statuses["$10"]) != 0 || !slices.Equal(m.statuses["$11"], []event.MessageStatus{event.MessageStatusFail}) {
		t.Fatalf("got %q", m.statuses)
	}
}

// The worker does this by itself.
func TestOutboxWorkerReportsUnconfirmed(t *testing.T) {
	b := newCaptionBridge(t)
	b.cutOff(captioned("2002", 1, ""))
	b.restart()
	m := b.flaky()
	b.waitForEchoes()
	ctx, stop := context.WithCancel(t.Context())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		b.runOutbox(ctx)
	}()
	for deadline := time.Now().Add(5 * time.Second); b.job("told", "$1") != "1" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-finished
	b.wantStatus(m, event.MessageStatusFail)
}

func (b *captionBridge) tellNow() {
	b.t.Helper()
	if err := b.tellUnconfirmed(b.t.Context()); err != nil {
		b.t.Fatal(err)
	}
}

func TestEchoWindow(t *testing.T) {
	var w echoWindow
	if w.over() {
		t.Fatal("over before Zalo answered")
	}
	w.caughtUp(time.Hour)
	w.caughtUp(-time.Second) // The realtime connection is back too.
	w.caughtUp(time.Hour)    // Every later poll.
	if !w.over() {
		t.Fatal("a later answer moved the end")
	}
	if w.restart(); w.over() {
		t.Fatal("still over after a new interruption")
	}
	// Only the snapshot works, or everything does.
	for stream, want := range map[string]time.Duration{"1": echoWaitAlone, "0": echoWait} {
		t.Setenv("ZALO_CHAT_STREAM", stream)
		c := newRecallBridge(t)
		for _, step := range []struct {
			cursor *string
			want   time.Duration
		}{{nil, want}, {new(string), echoWait}} {
			if _, err := c.ingest(t.Context(), zalolib.LastMsgsBatch{}, step.cursor, make(chan struct{}, 1), 0); err != nil {
				t.Fatal(err)
			}
			if left := time.Until(c.echoes.ends); left > step.want || left < step.want-time.Minute {
				t.Fatalf("stream %s: %s left, want %s", stream, left, step.want)
			}
		}
	}
}

// Messages of the past must not all be reported after the update.
func TestOutboxUpgradeAddsTold(t *testing.T) {
	ctx := t.Context()
	file := t.TempDir() + "/old.db"
	db, err := dbutil.NewWithDialect(file, "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, outboxSchema); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for mxid, at := range map[string]time.Time{"$old": now.Add(-48 * time.Hour), "$new": now.Add(-time.Minute)} {
		if _, err = db.Exec(ctx, "INSERT INTO zalo_outbox(login_id,mxid,chat,room,sender,txn,client_id,kind,body,state) VALUES ('a',$1,'2','r','s','t',$2,'m.text','x','uncertain')", mxid, at.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s := testDelivery(t, file)
		if jobs, err := s.untold(ctx, "a"); err != nil || len(jobs) != 1 || jobs[0].mxid != "$new" || jobs[0].body != "x" {
			t.Fatal(jobs, err)
		}
		_ = s.db.Close()
	}
}
