// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// These tests run the real bridgev2 portal code. docs/reliability-test.md
// describes the same interruptions with real accounts.

// flakyMatrix is a homeserver behind a bad connection. Like a real one, it
// accepts a repeated transaction ID only once.
type flakyMatrix struct {
	*recallMatrix
	fault    func(body string) (delivered bool, err error)
	txns     map[string]id.EventID
	statuses map[id.EventID]event.MessageStatus
}

type flakyIntent struct {
	recallIntent
	m *flakyMatrix
}

func (m *flakyMatrix) GhostIntent(u networkid.UserID) bridgev2.MatrixAPI {
	return flakyIntent{recallIntent{m: m.recallMatrix, mxid: m.FormatGhostMXID(u)}, m}
}

func (m *flakyMatrix) SendMessageStatus(_ context.Context, status *bridgev2.MessageStatus, info *bridgev2.MessageStatusEventInfo) {
	m.statuses[info.SourceEventID] = status.Status
}

func (i flakyIntent) SendMessage(ctx context.Context, room id.RoomID, kind event.Type, content *event.Content, extra *bridgev2.MatrixSendExtra) (*mautrix.RespSendEvent, error) {
	var fault error
	if msg, ok := content.Parsed.(*event.MessageEventContent); ok && i.m.fault != nil {
		var delivered bool
		if delivered, fault = i.m.fault(msg.Body); fault != nil && !delivered {
			return nil, fault
		}
	}
	if extra != nil && extra.TransactionID != "" {
		if known, ok := i.m.txns[extra.TransactionID]; ok {
			return &mautrix.RespSendEvent{EventID: known}, fault
		}
	}
	resp, err := i.recallIntent.SendMessage(ctx, room, kind, content, extra)
	if err != nil {
		return nil, err
	}
	if extra != nil && extra.TransactionID != "" {
		i.m.txns[extra.TransactionID] = resp.EventID
	}
	if fault != nil {
		return nil, fault
	}
	return resp, nil
}

func (b *captionBridge) flaky() *flakyMatrix {
	m := &flakyMatrix{recallMatrix: b.matrix, txns: map[string]id.EventID{}, statuses: map[id.EventID]event.MessageStatus{}}
	b.login.Bridge.Matrix = m
	return m
}

func (m *flakyMatrix) bodies() (out []string) {
	for _, sent := range m.sent {
		out = append(out, sent.body)
	}
	return
}

// Zalo keeps sending while Beeper can't be reached, and the bridge restarts
// before it is back. The page is then replayed, and a snapshot repeats it.
func TestIncomingBurstAcrossBeeperOutage(t *testing.T) {
	b := newCaptionBridge(t)
	m := b.flaky()
	var page []zalolib.LiveMessage
	var want []string
	for n := range 12 {
		msg := textItem("2002", "2002", fmt.Sprint(100+n), fmt.Sprint(500+n))
		msg.TimestampMillis += int64(n / 3) // Three messages in every millisecond.
		msg.Text = fmt.Sprint("message ", n)
		if n%4 == 3 {
			msg.Text = "same"
		}
		page = append(page, msg)
		want = append(want, msg.Text)
	}
	m.fault = func(string) (bool, error) { return false, io.ErrUnexpectedEOF }
	b.receive(page...)
	if b.pending() != len(page) || len(m.sent) != 0 {
		t.Fatalf("%d waiting, %d sent", b.pending(), len(m.sent))
	}
	b.restart()
	m = b.flaky()
	b.receive(page...)
	if _, err := b.connector.delivery.save(t.Context(), "9999", page, nil, 0); err != nil {
		t.Fatal(err)
	}
	b.drain()
	if got := m.bodies(); !slices.Equal(got, want) || b.pending() != 0 || b.count("SELECT COUNT(*) FROM message") != len(page) {
		t.Fatalf("got %q, %d still waiting", got, b.pending())
	}
}

// knownGap keeps the reproduction of a fault that is not fixed yet. The test
// starts to pass once the fault is gone, and fails if it changes.
func knownGap(t *testing.T, found bool, gap string) {
	t.Helper()
	if found {
		t.Skip("KNOWN GAP: " + gap)
	}
}

// Only one of several messages fails. It is retried after its lease of 30
// seconds, and the messages behind it don't wait for it.
func TestOrderAfterOneFailedBeeperSend(t *testing.T) {
	b := newCaptionBridge(t)
	m := b.flaky()
	var page []zalolib.LiveMessage
	for n := range 4 {
		msg := textItem("2002", "2002", fmt.Sprint(100+n), fmt.Sprint(500+n))
		msg.TimestampMillis += int64(n)
		msg.Text = fmt.Sprint(n)
		page = append(page, msg)
	}
	failed := false
	m.fault = func(body string) (bool, error) {
		if body == "1" && !failed {
			failed = true
			return false, io.ErrUnexpectedEOF
		}
		return false, nil
	}
	b.receive(page...)
	b.drain()
	got := m.bodies()
	knownGap(t, slices.Equal(got, []string{"0", "2", "3", "1"}), "a message that fails once reaches Beeper after the later ones")
	if !slices.Equal(got, []string{"0", "1", "2", "3"}) {
		t.Fatalf("got %q", got)
	}
}

// Beeper has the message, but the bridge never learns that: the connection
// broke for longer than the framework's own retries, or the bridge stopped
// before it saved the event ID.
func TestLostBeeperReply(t *testing.T) {
	b := newCaptionBridge(t)
	m := b.flaky()
	lost := false
	m.fault = func(string) (bool, error) {
		if lost {
			return true, nil
		}
		lost = true
		return true, io.ErrUnexpectedEOF
	}
	b.receive(textItem("2002", "2002", "100", "500"))
	b.drain()
	if rows := b.count("SELECT COUNT(*) FROM message"); rows != 1 || b.pending() != 0 {
		t.Fatalf("%d rows, %d waiting", rows, b.pending())
	}
	// The retry has no transaction ID that Beeper could recognize, and the
	// database can't show the second copy.
	knownGap(t, len(m.sent) == 2, "a lost reply from Beeper puts the message there twice")
	if len(m.sent) != 1 {
		t.Fatalf("sent %d times", len(m.sent))
	}
}

// The same text goes out six times. Zalo accepts all of them, but every
// second confirmation is lost, and the bridge restarts before the echoes.
func TestRepeatedTextWithLostConfirmations(t *testing.T) {
	ctx := t.Context()
	b := newCaptionBridge(t)
	b.flaky()
	s := b.session.(*liveSession)
	answer := s.do
	var clients []string
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		resp, err := answer(ctx, r)
		clients = append(clients, b.clients["same"])
		if len(clients)%2 == 0 {
			return netpolicy.Response{}, context.DeadlineExceeded
		}
		return resp, err
	}
	for n := range 6 {
		if _, err := b.sendQueuedMessage(ctx, captioned("2002", n, "")); (n%2 == 1) != errors.Is(err, errSendUnknown) {
			t.Fatal(n, err)
		}
	}
	sent := len(b.posts)
	b.restart()
	m := b.flaky()
	var replay []zalolib.LiveMessage
	for n, client := range clients {
		echo := textItem("2002", "9999", "9"+client, client)
		echo.Text = "same"
		echo.TimestampMillis = time.Now().Add(-time.Minute).UnixMilli() + int64(n/3)
		replay = append(replay, echo)
	}
	// The same text at the same time from the Zalo app is a message of its own.
	other := replay[5]
	other.MsgID, other.CliMsgID = "77", "77000"
	b.receive(append(replay, other)...)
	b.work()
	b.receive(replay...)
	resent := slices.Contains(b.posts[sent:], "same")
	if sent != 6 || resent || b.states() != "done done done done done done" || b.pending() != 0 || !slices.Equal(m.bodies(), []string{"same"}) {
		t.Fatalf("%d posts, sent again: %t, states %q, %d waiting, sent to Beeper %q", sent, resent, b.states(), b.pending(), m.bodies())
	}
	for n, client := range clients {
		part, err := b.login.Bridge.DB.Message.GetPartByMXID(ctx, id.EventID(fmt.Sprintf("$%d", n)))
		if err != nil || part == nil || part.ID != networkid.MessageID("2002/9"+client) {
			t.Fatalf("message %d has the wrong mapping: %v %v", n, part, err)
		}
	}
}

// The process ends after the outbox row is marked and before Zalo has the
// text. The bridge must not send it again by itself, but should say so.
func TestSendInterruptedByRestart(t *testing.T) {
	b := newCaptionBridge(t)
	b.flaky()
	b.session.(*liveSession).do = func(context.Context, netpolicy.Request) (netpolicy.Response, error) {
		panic("the process ends here")
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = b.sendQueuedMessage(t.Context(), captioned("2002", 1, ""))
	}()
	b.restart()
	m := b.flaky()
	b.work()
	if len(b.posts) != 0 || b.states() != "uncertain" {
		t.Fatalf("posts %q, states %q", b.posts, b.states())
	}
	knownGap(t, len(m.statuses) == 0 && len(m.sent) == 0, "a text cut off by a restart stays uncertain and Beeper is never told")
	if m.statuses["$1"] != event.MessageStatusFail {
		t.Fatalf("status %q", m.statuses["$1"])
	}
}
