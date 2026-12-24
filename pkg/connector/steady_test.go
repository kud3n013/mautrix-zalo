// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/bridgeconfig"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// specServer follows the Matrix specification: a repeated transaction ID of
// the same user on the same path gives the first event again. Whether Beeper's
// server does that is not known. docs/reliability-test.md has a live check.
type specServer struct {
	*httptest.Server
	mu     sync.Mutex // A dropped answer doesn't order the two sides.
	lose   int        // Answers to drop after the event is stored.
	events map[string]string
	puts   []string // User and path of every send.
	bodies []string
}

func newSpecServer(t *testing.T) *specServer {
	s := &specServer{events: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.URL.Query().Get("user_id")
		if r.Header.Get("Authorization") == "Bearer own" {
			user = "@u:test"
		}
		if !strings.Contains(r.URL.Path, "/send/") {
			_ = json.NewEncoder(w).Encode(map[string]string{"user_id": user, "room_id": "!2002:test"})
			return
		}
		body, _ := io.ReadAll(r.Body)
		key := user + " " + r.URL.Path
		s.mu.Lock()
		defer s.mu.Unlock()
		s.puts, s.bodies = append(s.puts, key), append(s.bodies, string(body))
		if s.events[key] == "" {
			s.events[key] = fmt.Sprintf("$event%d", len(s.events))
		}
		if s.lose > 0 {
			s.lose--
			panic(http.ErrAbortHandler)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"event_id": s.events[key]})
	}))
	s.Config.ErrorLog = nil
	t.Cleanup(s.Close)
	return s
}

func (s *specServer) seen() (puts, bodies []string, events int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.puts), slices.Clone(s.bodies), len(s.events)
}

// scrambler stands in for Megolm, whose output is different every time.
type scrambler struct {
	matrix.Crypto
	n int
}

func (s *scrambler) Encrypt(_ context.Context, _ id.RoomID, _ event.Type, content *event.Content) error {
	s.n++
	content.Parsed = &event.EncryptedEventContent{Algorithm: id.AlgorithmMegolmV1, MegolmCiphertext: fmt.Appendf(nil, "%d", s.n)}
	return nil
}

// realIntents uses the framework's own Matrix client for users.
type realIntents struct {
	*recallMatrix
	real *matrix.Connector
}

func (m realIntents) GhostIntent(u networkid.UserID) bridgev2.MatrixAPI { return m.real.GhostIntent(u) }
func (m realIntents) NewUserIntent(ctx context.Context, u id.UserID, _ string) (bridgev2.MatrixAPI, string, error) {
	return m.real.NewUserIntent(ctx, u, "own")
}

func (b *captionBridge) serveReal(s *specServer, crypto matrix.Crypto) {
	b.t.Helper()
	real := matrix.NewConnector(&bridgeconfig.Config{
		Homeserver: bridgeconfig.HomeserverConfig{Address: s.URL, Domain: "test"},
		AppService: bridgeconfig.AppserviceConfig{ID: "zalo", ASToken: "as", HSToken: "hs", UsernameTemplate: "zalo_{{.}}", Bot: bridgeconfig.BotUserConfig{Username: "bot"}},
	})
	br := b.login.Bridge
	br.Commands = commands.NewProcessor(br)
	real.Init(br)
	if err := real.StateStore.Upgrade(b.t.Context()); err != nil {
		b.t.Fatal(err)
	}
	real.Crypto, real.Config.Encryption.Require = crypto, crypto != nil
	br.Matrix = realIntents{b.matrix, real}
	b.login.Bridge.Bot = &uploadingBot{captionBot: br.Bot.(captionBot)}
}

// The bridge stops after Beeper has a message and before it learns that. The
// next attempt has to look like the same request in every kind of room.
func TestRetryRepeatsTransaction(t *testing.T) {
	previous := liveMediaFetch
	t.Cleanup(func() { liveMediaFetch = previous })
	liveMediaFetch = fakeFetch([]byte("photo"), "image/jpeg", nil, nil)
	photo := numbered("2002", 0)
	photo.Kind, photo.Text, photo.Media = zalolib.LiveKindPhoto, "", &zalolib.LiveMedia{URL: "https://photo.zdn.vn/a.jpg"}
	own := textItem("2002", "9999", "100", "500")
	for name, tc := range map[string]struct {
		msg       zalolib.LiveMessage
		encrypted bool
		user      string
	}{
		"text":      {msg: numbered("2002", 0), user: "@zalo_2002:test"},
		"photo":     {msg: photo, user: "@zalo_2002:test"},
		"own":       {msg: own, user: "@u:test"},
		"encrypted": {msg: numbered("2002", 0), encrypted: true, user: "@zalo_2002:test"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newCaptionBridge(t)
			server := newSpecServer(t)
			crypto := &scrambler{}
			start := func() {
				if tc.encrypted {
					b.serveReal(server, crypto)
				} else {
					b.serveReal(server, nil)
				}
			}
			start()
			server.lose = 1
			b.receive(tc.msg)
			if puts, _, _ := server.seen(); len(puts) != 1 || b.pending() != 1 {
				t.Fatal(puts, b.pending())
			}
			b.restart()
			start()
			b.drain()
			puts, bodies, events := server.seen()
			if len(puts) != 2 || puts[0] != puts[1] || !strings.HasPrefix(puts[0], tc.user+" ") || events != 1 {
				t.Fatalf("the retry looks like another message: %q", puts)
			}
			if kind := "/send/m.room.encrypted/"; strings.Contains(puts[0], kind) != tc.encrypted || (bodies[0] != bodies[1]) != tc.encrypted {
				t.Fatalf("wrong content %q", bodies)
			}
			if b.count("SELECT COUNT(*) FROM message WHERE mxid='$event0'") != 1 || b.pending() != 0 {
				t.Fatal("the first event was not saved")
			}
			// The same words again are a message of their own.
			again := tc.msg
			again.MsgID, again.CliMsgID, again.TimestampMillis = "999", "998", again.TimestampMillis+1
			b.receive(again)
			if _, _, events = server.seen(); events != 2 {
				t.Fatal("two messages became one")
			}
		})
	}
}

// txnRecorder keeps the transaction IDs that reach the framework.
type txnRecorder struct {
	recallIntent
	txns *[]string
}

func (r txnRecorder) SendMessage(ctx context.Context, room id.RoomID, kind event.Type, content *event.Content, extra *bridgev2.MatrixSendExtra) (resp *mautrix.RespSendEvent, err error) {
	txn := ""
	if extra != nil {
		txn = extra.TransactionID
	}
	*r.txns = append(*r.txns, txn)
	return r.recallIntent.SendMessage(ctx, room, kind, content, extra)
}

// Nothing but another attempt at the same part may share a transaction ID.
func TestSteadyTransactionIDs(t *testing.T) {
	var txns []string
	intent := steadyIntent{txnRecorder{recallIntent{m: &recallMatrix{}}, &txns}}
	send := func(room id.RoomID, login, chat, msg, part, mxid string) string {
		extra := &bridgev2.MatrixSendExtra{Timestamp: time.UnixMilli(1), MessageMeta: &database.Message{
			ID: networkid.MessageID(msg), PartID: networkid.PartID(part), MXID: id.EventID(mxid),
			Room: networkid.PortalKey{ID: networkid.PortalID(chat), Receiver: networkid.UserLoginID(login)}}}
		if _, err := intent.SendMessage(t.Context(), room, event.EventMessage, &event.Content{Parsed: &event.MessageEventContent{}}, extra); err != nil {
			t.Fatal(err)
		}
		if extra.TransactionID != "" {
			t.Fatal("changed the caller's value")
		}
		return txns[len(txns)-1]
	}
	first := send("!r:t", "1", "2", "2/3", "", "")
	if first == "" || first != send("!r:t", "1", "2", "2/3", "", "") || len(first) > 64 || strings.ContainsAny(first, "/+= ") {
		t.Fatalf("unusable ID %q", first)
	}
	seen := []string{first}
	for _, other := range []string{
		send("!new:t", "1", "2", "2/3", "", ""), // A rebuilt room starts empty.
		send("!r:t", "9", "2", "2/3", "", ""),
		send("!r:t", "1", "g2", "2/3", "", ""),
		send("!r:t", "1", "2", "2/4", "", ""),
		send("!r:t", "1", "2", "2/3", "caption", ""),
		send("!r:t", "1", "22", "/3", "", ""),
	} {
		if slices.Contains(seen, other) || other == "" {
			t.Fatalf("shared ID %q", other)
		}
		seen = append(seen, other)
	}
	// Two edits of one message are different events.
	if edit := send("!r:t", "1", "2", "2/3", "", "$known"); edit != "" {
		t.Fatal("an edit got the ID of the message")
	}
	if _, err := intent.SendMessage(t.Context(), "!r:t", event.EventMessage, &event.Content{Parsed: &event.MessageEventContent{}}, nil); err != nil || txns[len(txns)-1] != "" {
		t.Fatal("a notice got an ID", err)
	}
}
