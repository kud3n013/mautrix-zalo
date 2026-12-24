// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/phonesync"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// recallMatrix records what the real bridgev2 portal code sends.
type recallMatrix struct {
	bridgev2.MatrixConnector
	sent []recallSend
	fail error
}

type recallSend struct {
	as      id.UserID
	redacts id.EventID
	body    string
	content *event.MessageEventContent
	kind    event.Type
	raw     map[string]any
	// unmarked asks the client not to show that a message was deleted.
	unmarked bool
}

type recallIntent struct {
	bridgev2.MatrixAPI
	m    *recallMatrix
	mxid id.UserID
}

func (m *recallMatrix) Init(*bridgev2.Bridge) {}
func (m *recallMatrix) GetCapabilities() *bridgev2.MatrixCapabilities {
	return &bridgev2.MatrixCapabilities{}
}
func (m *recallMatrix) BotIntent() bridgev2.MatrixAPI { return recallIntent{m: m, mxid: "@bot:test"} }
func (m *recallMatrix) GhostIntent(u networkid.UserID) bridgev2.MatrixAPI {
	return recallIntent{m: m, mxid: m.FormatGhostMXID(u)}
}
func (m *recallMatrix) FormatGhostMXID(u networkid.UserID) id.UserID {
	return id.UserID("@zalo_" + string(u) + ":test")
}
func (m *recallMatrix) ParseGhostMXID(u id.UserID) (networkid.UserID, bool) {
	raw, ok := strings.CutPrefix(string(u), "@zalo_")
	return networkid.UserID(strings.TrimSuffix(raw, ":test")), ok
}
func (m *recallMatrix) NewUserIntent(_ context.Context, u id.UserID, _ string) (bridgev2.MatrixAPI, string, error) {
	return recallIntent{m: m, mxid: u}, "", nil
}
func (m *recallMatrix) SendMessageStatus(context.Context, *bridgev2.MessageStatus, *bridgev2.MessageStatusEventInfo) {
}

func (i recallIntent) GetMXID() id.UserID                           { return i.mxid }
func (i recallIntent) IsDoublePuppet() bool                         { return i.mxid == "@u:test" }
func (i recallIntent) SetDisplayName(context.Context, string) error { return nil }
func (i recallIntent) EnsureJoined(context.Context, id.RoomID, ...bridgev2.EnsureJoinedParams) error {
	return nil
}
func (i recallIntent) SendMessage(_ context.Context, _ id.RoomID, kind event.Type, content *event.Content, _ *bridgev2.MatrixSendExtra) (*mautrix.RespSendEvent, error) {
	if i.m.fail != nil {
		return nil, i.m.fail
	}
	sent := recallSend{as: i.mxid, kind: kind, raw: content.Raw}
	switch c := content.Parsed.(type) {
	case *event.RedactionEventContent:
		sent.redacts, sent.unmarked = c.Redacts, c.DontRenderPlaceholder
	case *event.MessageEventContent:
		sent.body, sent.content = c.Body, c
	}
	i.m.sent = append(i.m.sent, sent)
	return &mautrix.RespSendEvent{EventID: id.EventID("$sent" + string(rune('a'+len(i.m.sent))))}, nil
}

func (m *recallMatrix) redacted() (out []id.EventID) {
	for _, s := range m.sent {
		if s.redacts != "" {
			out = append(out, s.redacts)
		}
	}
	return
}

type recallBridge struct {
	*ZaloClient
	t      *testing.T
	matrix *recallMatrix
	file   string
}

// newRecallBridge runs the connector on a real bridgev2 database and portal.
func newRecallBridge(t *testing.T) *recallBridge {
	c, _, _ := newTestHistoryClient(t)
	b := &recallBridge{c, t, &recallMatrix{}, t.TempDir() + "/bridge.db"}
	b.open()
	for _, chat := range []string{"2002", "g42"} {
		key, err := c.portalKey(chat)
		if err != nil {
			t.Fatal(err)
		}
		if err = c.login.Bridge.DB.Portal.Insert(t.Context(), &database.Portal{BridgeID: "test", PortalKey: key, MXID: id.RoomID("!" + chat + ":test")}); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func (b *recallBridge) open() {
	b.t.Helper()
	ctx := b.t.Context()
	db, err := dbutil.NewWithDialect(b.file, "sqlite3")
	if err != nil {
		b.t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	b.t.Cleanup(func() { _ = db.Close() })
	br := bridgev2.NewBridge("test", db, zerolog.Nop(), nil, b.matrix, b.connector, func(*bridgev2.Bridge) bridgev2.CommandProcessor { return nil })
	br.Config.SplitPortals = true
	br.BackgroundCtx = ctx
	if err = br.DB.Upgrade(ctx); err != nil {
		b.t.Fatal(err)
	}
	b.login.Bridge = br
	b.login.UserMXID = "@u:test"
	b.login.Client = b.ZaloClient
	b.login.User = &bridgev2.User{User: &database.User{BridgeID: "test", MXID: "@u:test"}, Bridge: br}
	if err = br.DB.User.Insert(ctx, b.login.User.User); err != nil && !strings.Contains(err.Error(), "UNIQUE") {
		b.t.Fatal(err)
	}
	if err = br.DB.UserLogin.Insert(ctx, b.login.UserLogin); err != nil && !strings.Contains(err.Error(), "UNIQUE") {
		b.t.Fatal(err)
	}
	if b.connector.history, err = newHistoryStore(ctx, db); err != nil {
		b.t.Fatal(err)
	}
	if b.connector.delivery, err = newDeliveryStore(ctx, db); err != nil {
		b.t.Fatal(err)
	}
}

// put stores a message that is already on Matrix.
func (b *recallBridge) put(chat, remoteID, sender, senderMXID, mxid string) {
	b.t.Helper()
	key, _ := b.portalKey(chat)
	if _, err := b.login.Bridge.GetGhostByID(b.t.Context(), networkid.UserID(sender)); err != nil {
		b.t.Fatal(err)
	}
	if err := b.login.Bridge.DB.Message.Insert(b.t.Context(), &database.Message{BridgeID: "test", ID: networkid.MessageID(chat + "/" + remoteID), MXID: id.EventID(mxid),
		Room: key, SenderID: networkid.UserID(sender), SenderMXID: id.UserID(senderMXID), Timestamp: time.UnixMilli(1)}); err != nil {
		b.t.Fatal(err)
	}
}

func (b *recallBridge) alias(chat, sender, client, server string) string {
	b.t.Helper()
	canonical, err := canonicalMessageID(b.t.Context(), b.connector.delivery.db, "9999", chat, sender, client, server)
	if err != nil {
		b.t.Fatal(err)
	}
	return canonical
}

func (b *recallBridge) exec(query string, args ...any) {
	b.t.Helper()
	if _, err := b.connector.delivery.db.Exec(b.t.Context(), query, args...); err != nil {
		b.t.Fatal(err)
	}
}

func (b *recallBridge) count(query string) (n int) {
	b.t.Helper()
	if err := b.connector.delivery.db.QueryRow(b.t.Context(), query).Scan(&n); err != nil {
		b.t.Fatal(err)
	}
	return
}

func (b *recallBridge) pending() int {
	return b.count("SELECT COUNT(*) FROM zalo_inbox WHERE payload<>''")
}

// receive stores a page and runs one delivery pass, ignoring earlier leases.
func (b *recallBridge) receive(msgs ...zalolib.LiveMessage) {
	b.t.Helper()
	cursor := "c"
	if _, err := b.connector.delivery.save(b.t.Context(), "9999", msgs, &cursor, 0); err != nil {
		b.t.Fatal(err)
	}
	b.drain()
}

func (b *recallBridge) drain() {
	b.t.Helper()
	b.exec("UPDATE zalo_inbox SET retry=0")
	b.drainDue()
}

// drainDue runs the worker until nothing wakes it any more.
func (b *recallBridge) drainDue() {
	b.t.Helper()
	wake := make(chan struct{}, 1)
	for wake <- struct{}{}; len(wake) > 0; {
		<-wake
		if err := b.drainInbox(b.t.Context(), &recoveryGate{wake: wake}); err != nil {
			b.t.Fatal(err)
		}
	}
}

func recallItem(n, chat, by string, target zalolib.LiveRecall) zalolib.LiveMessage {
	return zalolib.LiveMessage{ConversationID: chat, SenderUID: by, FromSelf: by == "9999", MsgID: zalolib.RecallIDPrefix + n, CliMsgID: "8" + n,
		Kind: zalolib.LiveKindRecall, WireType: zalolib.WireTypeUndo, TimestampMillis: time.Now().UnixMilli(), Recall: &target}
}

func textItem(chat, by, server, client string) zalolib.LiveMessage {
	return zalolib.LiveMessage{ConversationID: chat, SenderUID: by, FromSelf: by == "9999", MsgID: server, CliMsgID: client, Kind: zalolib.LiveKindText, Text: "x", TimestampMillis: 1700000000000}
}

func TestIncomingRecallRemovesOnlyItsTarget(t *testing.T) {
	for _, chat := range []string{"2002", "g42"} {
		b := newRecallBridge(t)
		b.alias(chat, "2002", "41", "555")
		b.put(chat, "555", "2002", "@zalo_2002:test", "$peer")
		b.put(chat, "556", "2002", "@zalo_2002:test", "$other")
		// Someone else used the same client id.
		b.alias(chat, "3003", "41", "557")
		b.put(chat, "557", "3003", "@zalo_3003:test", "$third")
		b.put(chat, "558", "9999", "@u:test", "$mine")
		provisional := b.alias(chat, "2002", "43", "43")
		b.put(chat, provisional, "2002", "@zalo_2002:test", "$early")

		b.receive(recallItem("1", chat, "2002", zalolib.LiveRecall{MsgID: "555", CliMsgID: "41", SenderUID: "2002"}))
		if got := b.matrix.sent; len(got) != 1 || got[0].redacts != "$peer" || got[0].as != "@zalo_2002:test" || got[0].unmarked {
			t.Fatalf("%s: %+v", chat, got)
		}
		// Own message recalled on the phone, then one known only by client id.
		b.receive(recallItem("2", chat, "9999", zalolib.LiveRecall{MsgID: "558", CliMsgID: "44", SenderUID: "9999"}))
		b.receive(recallItem("3", chat, "2002", zalolib.LiveRecall{MsgID: "600", CliMsgID: "43", SenderUID: "2002"}))
		if got := b.matrix.redacted(); !slices.Equal(got, []id.EventID{"$peer", "$mine", "$early"}) || b.matrix.sent[1].as != "@u:test" || b.pending() != 0 {
			t.Fatalf("%s: %v, %d pending", chat, got, b.pending())
		}
		if len(b.matrix.sent) != 3 || b.count("SELECT COUNT(*) FROM message") != 2 {
			t.Fatal("a recall left a notice or removed another message")
		}
		// The next snapshot repeats the item.
		b.receive(recallItem("1", chat, "2002", zalolib.LiveRecall{MsgID: "555", CliMsgID: "41", SenderUID: "2002"}))
		if len(b.matrix.sent) != 3 {
			t.Fatal("recall was replayed")
		}
	}
}

func TestAdminRemovalRedactsAsTheAuthor(t *testing.T) {
	b := newRecallBridge(t)
	b.put("g42", "555", "2002", "@zalo_2002:test", "$m")
	item := recallItem("1", "g42", "3003", zalolib.LiveRecall{MsgID: "555", SenderUID: "2002"})
	b.receive(item)
	if got := b.matrix.sent; len(got) != 1 || got[0].redacts != "$m" || got[0].as != "@zalo_2002:test" || got[0].unmarked {
		t.Fatalf("%+v", got)
	}
}

func deleteItem(n, chat string, target zalolib.LiveRecall) zalolib.LiveMessage {
	item := recallItem(n, chat, "9999", target)
	item.WireType, item.Recall.OnlyForMe = zalolib.WireTypeDelete, true
	return item
}

func TestDeleteForMeIsNotARecall(t *testing.T) {
	for _, chat := range []string{"2002", "g42"} {
		b := newRecallBridge(t)
		calls := b.serve(func(string, map[string]any) (string, error) { return `{"error_code":0}`, nil })
		b.put(chat, "555", "2002", "@zalo_2002:test", "$peer")
		b.put(chat, "556", "9999", "@u:test", "$mine")
		b.put(chat, "557", "2002", "@zalo_2002:test", "$other")
		b.receive(deleteItem("1", chat, zalolib.LiveRecall{MsgID: "555", CliMsgID: "41", SenderUID: "2002"}))
		b.receive(deleteItem("2", chat, zalolib.LiveRecall{MsgID: "556", CliMsgID: "42", SenderUID: "9999"}))
		if got := b.matrix.redacted(); !slices.Equal(got, []id.EventID{"$peer", "$mine"}) || len(b.matrix.sent) != 2 {
			t.Fatalf("%s: %+v", chat, b.matrix.sent)
		}
		// Neither author took anything back, and no deleted marker is shown.
		for _, sent := range b.matrix.sent {
			if sent.as != "@bot:test" || !sent.unmarked {
				t.Fatalf("%s: shown as a recall: %+v", chat, sent)
			}
		}
		// It stays away, and Zalo is not asked to do anything.
		b.receive(textItem(chat, "2002", "555", "41"), textItem(chat, "9999", "556", "42"))
		if n, err := b.connector.history.Insert(t.Context(), "9999", []phonesync.SyncedMessage{{ThreadID: chat, MsgID: "555", CliMsgID: "41", SenderID: "2002", Timestamp: 1, Kind: "text", Text: "x"}}); err != nil || n != 0 {
			t.Fatal(n, err)
		}
		if *calls != 0 || len(b.matrix.sent) != 2 || b.pending() != 0 || b.count("SELECT COUNT(*) FROM message") != 1 {
			t.Fatalf("%s: %d calls, %+v, %d pending", chat, *calls, b.matrix.sent, b.pending())
		}
		if b.count("SELECT COUNT(*) FROM zalo_recall WHERE only_me") != 2 {
			t.Fatal("stored as a recall")
		}
	}
}

func TestDeleteForMeDoesNotReplaceARecall(t *testing.T) {
	b := newRecallBridge(t)
	b.alias("2002", "9999", "41", "555")
	b.put("2002", "555", "9999", "@u:test", "$mine")
	calls := b.serve(func(string, map[string]any) (string, error) { return `{"error_code":0}`, nil })
	target := zalolib.LiveRecall{MsgID: "555", CliMsgID: "41", SenderUID: "9999"}
	cursor := "c"
	if _, err := b.connector.delivery.save(t.Context(), "9999", []zalolib.LiveMessage{deleteItem("1", "2002", target)}, &cursor, 0); err != nil {
		t.Fatal(err)
	}
	// The recipient still has the message, so deleting it in Beeper must recall it.
	if err := b.remove("2002", "555"); err != nil || *calls != 1 {
		t.Fatal("recall was skipped", err, *calls)
	}
	// A later delete-for-me cannot turn the recall back into a local removal.
	b.receive(deleteItem("2", "2002", target))
	if b.count("SELECT COUNT(*) FROM zalo_recall WHERE NOT only_me") != 1 || b.count("SELECT COUNT(*) FROM zalo_recall") != 1 || b.pending() != 0 {
		t.Fatal("the recall was downgraded")
	}
}

func TestRecallNeverGuessesTheTarget(t *testing.T) {
	b := newRecallBridge(t)
	b.alias("2002", "2002", "41", "555")
	b.put("2002", "555", "2002", "@zalo_2002:test", "$m")
	for i, item := range []zalolib.LiveMessage{
		// Same chat and client id, but another server id.
		recallItem("1", "2002", "2002", zalolib.LiveRecall{MsgID: "777", CliMsgID: "41", SenderUID: "2002"}),
		// The client id belongs to the other person.
		recallItem("2", "2002", "9999", zalolib.LiveRecall{CliMsgID: "41", SenderUID: "9999"}),
		// The same ids in another chat.
		recallItem("3", "g42", "2002", zalolib.LiveRecall{MsgID: "555", CliMsgID: "41", SenderUID: "2002"}),
	} {
		b.receive(item)
		if len(b.matrix.sent) != 0 {
			t.Fatalf("case %d removed %v", i+1, b.matrix.sent)
		}
	}
	// A deletion that names no message is finished without a notice.
	b.exec("DELETE FROM zalo_inbox")
	item := recallItem("4", "2002", "2002", zalolib.LiveRecall{})
	item.Recall = nil
	b.receive(item)
	if len(b.matrix.sent) != 0 || b.pending() != 0 {
		t.Fatal("an unsupported deletion was shown or kept")
	}
}

func TestRecallBeforeItsTarget(t *testing.T) {
	b := newRecallBridge(t)
	b.receive(recallItem("1", "2002", "2002", zalolib.LiveRecall{MsgID: "555", CliMsgID: "41", SenderUID: "2002"}))
	if b.pending() != 1 {
		t.Fatal("recall did not wait for its target")
	}
	// The late message is recognized by either id and is never shown.
	b.receive(textItem("2002", "2002", "555", "41"), textItem("2002", "2002", "", "41"))
	if len(b.matrix.sent) != 0 || b.count("SELECT COUNT(*) FROM message") != 0 || b.pending() != 1 {
		t.Fatalf("recalled message was bridged: %+v", b.matrix.sent)
	}
	// A copy that was already on its way, for example in a history page.
	b.put("2002", "555", "2002", "@zalo_2002:test", "$late")
	b.drain()
	if got := b.matrix.redacted(); !slices.Equal(got, []id.EventID{"$late"}) || b.pending() != 0 {
		t.Fatal(got, b.pending())
	}
}

func TestRecallOfUnknownMessageEnds(t *testing.T) {
	b := newRecallBridge(t)
	b.receive(recallItem("1", "2002", "2002", zalolib.LiveRecall{MsgID: "555", SenderUID: "2002"}))
	b.exec("UPDATE zalo_recall SET seen=0")
	b.drain()
	if b.pending() != 1 {
		t.Fatal("a restart must leave time for interrupted work")
	}
	b.connector.delivery.opened = time.Now().Add(-recallTargetWait)
	b.drain()
	if b.pending() != 0 || len(b.matrix.sent) != 0 {
		t.Fatal("recall of an unknown message retries forever")
	}
	b.receive(textItem("2002", "2002", "555", "41"))
	if b.count("SELECT COUNT(*) FROM message") != 0 {
		t.Fatal("the message came back later")
	}
}

func TestRecallSurvivesMatrixFailureAndRestart(t *testing.T) {
	b := newRecallBridge(t)
	b.put("2002", "555", "2002", "@zalo_2002:test", "$m")
	b.matrix.fail = io.ErrUnexpectedEOF
	b.receive(recallItem("1", "2002", "2002", zalolib.LiveRecall{MsgID: "555", SenderUID: "2002"}))
	if b.pending() != 1 || b.count("SELECT COUNT(*) FROM message") != 1 {
		t.Fatal("failed redaction was treated as done")
	}
	if err := b.connector.delivery.db.Close(); err != nil {
		t.Fatal(err)
	}
	b.matrix.fail = nil
	b.open()
	b.drain()
	if got := b.matrix.redacted(); !slices.Equal(got, []id.EventID{"$m"}) || b.pending() != 0 {
		t.Fatal(got, b.pending())
	}
}

func TestRecallKeepsPhoneHistoryOut(t *testing.T) {
	b := newRecallBridge(t)
	ctx, store := t.Context(), b.connector.history
	row := func(server, client, sender string) phonesync.SyncedMessage {
		return phonesync.SyncedMessage{ThreadID: "2002", MsgID: server, CliMsgID: client, SenderID: sender, FromSelf: sender == "9999", Timestamp: 1_700_000_000_000, Kind: "text", Text: "x"}
	}
	rows := []phonesync.SyncedMessage{row("555", "41", "2002"), row("42", "42", "2002"), row("557", "43", "2002"), row("558", "41", "9999")}
	if n, err := store.Insert(ctx, "9999", rows); err != nil || n != 4 {
		t.Fatal(n, err)
	}
	// The first snapshot is a baseline, but its recalls still count.
	recalls := []zalolib.LiveMessage{
		recallItem("1", "2002", "2002", zalolib.LiveRecall{MsgID: "555", CliMsgID: "41", SenderUID: "2002"}),
		recallItem("2", "2002", "2002", zalolib.LiveRecall{MsgID: "556", CliMsgID: "42", SenderUID: "2002"}),
	}
	if base, err := b.connector.delivery.save(ctx, "9999", recalls, nil, 0); err != nil || !base {
		t.Fatal(base, err)
	}
	stored := func() []string {
		left, err := store.Newer(ctx, "9999", "2002", 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, r := range left {
			ids = append(ids, r.MsgID)
		}
		return ids
	}
	if got := stored(); !slices.Equal(got, []string{"557", "558"}) {
		t.Fatal(got)
	}
	// The phone sends the same page again.
	if n, err := store.Insert(ctx, "9999", rows); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if got := stored(); !slices.Equal(got, []string{"557", "558"}) {
		t.Fatal("recalled history came back", got)
	}
	// A recall without a client id is matched through the stored alias.
	b.alias("2002", "2002", "44", "559")
	b.receive(recallItem("3", "2002", "2002", zalolib.LiveRecall{MsgID: "559", SenderUID: "3003"}))
	if n, err := store.Insert(ctx, "9999", []phonesync.SyncedMessage{row("44", "44", "2002"), row("44", "44", "9999")}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	// A page read before the recall is checked again after its downloads.
	page := []*bridgev2.BackfillMessage{{ID: "2002/555"}, {ID: "2002/557"}}
	if page, err := store.keepStored(ctx, "9999", page); err != nil || len(page) != 1 || page[0].ID != "2002/557" {
		t.Fatal(page, err)
	}
}

func (b *recallBridge) serve(respond func(path string, params map[string]any) (string, error)) *int {
	s, calls := outboundSession(), 0
	s.meta.ServiceMap.Chat = []string{"https://chat.chat.zalo.me"}
	s.meta.ServiceMap.Group = []string{"https://group.chat.zalo.me"}
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		calls++
		path, params := outboundParams(b.t, s, r)
		if group := strings.HasPrefix(path, "/api/group/"); r.Method != "POST" || group != strings.HasPrefix(r.URL, "https://group.chat.zalo.me/") {
			b.t.Fatal("wrong recall endpoint ", r.URL)
		}
		reply, err := respond(path, params)
		if err != nil {
			return netpolicy.Response{}, err
		}
		return outboundReply(b.t, s, reply), nil
	}
	b.session = s
	return &calls
}

func (b *recallBridge) remove(chat, remoteID string) error {
	b.t.Helper()
	key, _ := b.portalKey(chat)
	portal, err := b.login.Bridge.GetExistingPortalByKey(b.t.Context(), key)
	if err != nil {
		b.t.Fatal(err)
	}
	part, err := b.login.Bridge.DB.Message.GetFirstPartByID(b.t.Context(), "9999", networkid.MessageID(chat+"/"+remoteID))
	if err != nil || part == nil {
		b.t.Fatal(part, err)
	}
	err = b.HandleMatrixMessageRemove(b.t.Context(), &bridgev2.MatrixMessageRemove{
		MatrixEventBase: bridgev2.MatrixEventBase[*event.RedactionEventContent]{Portal: portal}, TargetMessage: part})
	if err == nil {
		// bridgev2 drops the mapping after a successful removal.
		b.exec("DELETE FROM message WHERE mxid=$1", part.MXID)
	}
	return err
}

func TestSendRecall(t *testing.T) {
	for _, tc := range []struct {
		chat, path string
		want       map[string]any
	}{
		{"2002", "/api/message/undo", map[string]any{"msgId": "555", "cliMsgIdUndo": "41", "toid": "2002"}},
		{"g42", "/api/group/undomsg", map[string]any{"msgId": "555", "cliMsgIdUndo": "41", "grid": "42", "visibility": json.Number("0"), "imei": "test-device"}},
	} {
		b := newRecallBridge(t)
		b.alias(tc.chat, "9999", "41", "555")
		b.put(tc.chat, "555", "9999", "@u:test", "$mine")
		if _, err := b.connector.history.Insert(t.Context(), "9999", []phonesync.SyncedMessage{{ThreadID: tc.chat, MsgID: "555", CliMsgID: "41", SenderID: "9999", FromSelf: true, Timestamp: 1, Kind: "text", Text: "x"}}); err != nil {
			t.Fatal(err)
		}
		calls := b.serve(func(path string, params map[string]any) (string, error) {
			if n := number(params["clientId"]); path != tc.path || n <= 0 || firstString(params, "clientId") == "41" {
				t.Errorf("%s %v", path, params)
			}
			delete(params, "clientId")
			got, _ := json.Marshal(params)
			want, _ := json.Marshal(tc.want)
			if string(got) != string(want) {
				t.Errorf("%s: %s, want %s", path, got, want)
			}
			return `{"error_code":0,"data":{"status":0}}`, nil
		})
		if err := b.remove(tc.chat, "555"); err != nil || *calls != 1 {
			t.Fatal(err, *calls)
		}
		if b.count("SELECT COUNT(*) FROM zalo_phone_history") != 0 || len(b.matrix.sent) != 0 {
			t.Fatal("history kept the message, or a success was reported as a failure")
		}
		// Zalo sends the recall back to every device, this one included.
		b.receive(recallItem("1", tc.chat, "9999", zalolib.LiveRecall{MsgID: "555", CliMsgID: "41", SenderUID: "9999"}))
		b.receive(textItem(tc.chat, "9999", "555", "41"))
		if *calls != 1 || len(b.matrix.sent) != 0 || b.pending() != 0 || b.count("SELECT COUNT(*) FROM message") != 0 {
			t.Fatalf("the echo was handled again: %+v, %d pending", b.matrix.sent, b.pending())
		}
	}
}

func TestSendRecallEchoFirst(t *testing.T) {
	b := newRecallBridge(t)
	b.alias("2002", "9999", "41", "555")
	b.put("2002", "555", "9999", "@u:test", "$mine")
	calls := b.serve(func(string, map[string]any) (string, error) { return `{"error_code":0}`, nil })
	cursor := "c"
	if _, err := b.connector.delivery.save(t.Context(), "9999", []zalolib.LiveMessage{recallItem("1", "2002", "9999", zalolib.LiveRecall{MsgID: "555", CliMsgID: "41", SenderUID: "9999"})}, &cursor, 0); err != nil {
		t.Fatal(err)
	}
	if err := b.remove("2002", "555"); err != nil || *calls != 0 {
		t.Fatal("asked Zalo to recall a message twice", err, *calls)
	}
}

func TestSendRecallRefusesWithoutARequest(t *testing.T) {
	b := newRecallBridge(t)
	calls := b.serve(func(string, map[string]any) (string, error) { return `{"error_code":0}`, nil })
	b.alias("2002", "2002", "41", "555")
	b.put("2002", "555", "2002", "@zalo_2002:test", "$peer")
	b.put("2002", "556", "9999", "@u:test", "$noclient")
	provisional := b.alias("2002", "9999", "43", "43")
	b.put("2002", provisional, "9999", "@u:test", "$noserver")
	for i, tc := range []struct {
		id   string
		want error
	}{{"555", errRecallNotOwn}, {"556", errRecallNoTarget}, {provisional, errRecallNoTarget}} {
		if err := b.remove("2002", tc.id); !errors.Is(err, tc.want) || *calls != 0 {
			t.Fatal(tc.id, err, *calls)
		}
		if len(b.matrix.sent) != i+1 || !strings.Contains(b.matrix.sent[i].body, "still on Zalo") {
			t.Fatalf("no notice: %+v", b.matrix.sent)
		}
	}
	key, _ := b.portalKey("g42")
	portal, _ := b.login.Bridge.GetExistingPortalByKey(t.Context(), key)
	part, _ := b.login.Bridge.DB.Message.GetFirstPartByID(t.Context(), "9999", "2002/556")
	if err := b.recallOwnMessage(t.Context(), &bridgev2.MatrixMessageRemove{MatrixEventBase: bridgev2.MatrixEventBase[*event.RedactionEventContent]{Portal: portal}, TargetMessage: part}); !errors.Is(err, errRecallNoTarget) {
		t.Fatal("accepted a target from another chat", err)
	}
	if b.count("SELECT COUNT(*) FROM zalo_recall") != 0 {
		t.Fatal("a refused recall was recorded")
	}
}

func TestSendRecallReportsFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		reply string
		err   error
		text  string
	}{
		"old recipient": {`{"error_code":211}`, nil, "recipient's Zalo version"},
		"refused":       {`{"error_code":-77,"error_message":"no"}`, nil, "error -77). The time limit"},
		"status":        {`{"error_code":0,"data":{"status":-5}}`, nil, "error -5)"},
		"timeout":       {"", context.DeadlineExceeded, "may or may not have worked"},
		"offline":       {"", &net.OpError{Op: "dial", Err: errors.New("x")}, "could not be sent"},
	} {
		b := newRecallBridge(t)
		b.alias("2002", "9999", "41", "555")
		b.put("2002", "555", "9999", "@u:test", "$mine")
		var paths []string
		calls := b.serve(func(path string, _ map[string]any) (string, error) {
			paths = append(paths, path)
			return tc.reply, tc.err
		})
		err := b.remove("2002", "555")
		var status bridgev2.MessageStatus
		if !errors.As(err, &status) || status.Status != event.MessageStatusFail || !strings.Contains(err.Error(), tc.text) || *calls != 1 {
			t.Fatalf("%s: %v, %d calls", name, err, *calls)
		}
		if len(paths) != 1 || paths[0] != "/api/message/undo" {
			t.Fatalf("%s: a failed recall was replaced by %v", name, paths)
		}
		if len(b.matrix.sent) != 1 || !strings.Contains(b.matrix.sent[0].body, tc.text) || b.matrix.sent[0].as != "@bot:test" {
			t.Fatalf("%s: %+v", name, b.matrix.sent)
		}
		if strings.Contains(b.matrix.sent[0].body, "still on Zalo") == (name == "timeout") {
			t.Fatalf("%s: %q", name, b.matrix.sent[0].body)
		}
		if b.count("SELECT COUNT(*) FROM zalo_recall") != 0 || b.count("SELECT COUNT(*) FROM message") != 1 {
			t.Fatal(name, "was recorded as recalled")
		}
	}
}

func TestSendRecallRightAfterSending(t *testing.T) {
	b := newRecallBridge(t)
	b.put("2002", "555", "9999", "@u:test", "$mine")
	b.exec(`INSERT INTO zalo_outbox(login_id,mxid,chat,room,sender,txn,client_id,kind,body,state,remote_id,ts)
 VALUES ('9999','$mine','2002','!2002:test','@u:test','',1234,'m.text','','accepted','555',1)`)
	calls := b.serve(func(_ string, params map[string]any) (string, error) {
		if params["cliMsgIdUndo"] != "1234" {
			t.Error(params)
		}
		return `{"error_code":0}`, nil
	})
	if err := b.remove("2002", "555"); err != nil || *calls != 1 {
		t.Fatal(err, *calls)
	}
	// The outbox worker must not restore the mapping of the deleted message.
	if err := b.retryMessages(t.Context(), b.session.(identifiedTextSender)); err != nil {
		t.Fatal(err)
	}
	if b.count("SELECT COUNT(*) FROM message") != 0 || b.count("SELECT COUNT(*) FROM zalo_outbox WHERE state='done'") != 1 {
		t.Fatal("recalled message was mapped again")
	}
}

func TestPhoneRecallOfUnmappedSend(t *testing.T) {
	b := newRecallBridge(t)
	b.exec(`INSERT INTO zalo_outbox(login_id,mxid,chat,room,sender,txn,client_id,kind,body,state,remote_id,ts)
 VALUES ('9999','$mine','2002','!2002:test','@u:test','',1234,'m.text','','accepted','555',1)`)
	b.receive(recallItem("1", "2002", "9999", zalolib.LiveRecall{MsgID: "555", CliMsgID: "1234", SenderUID: "9999"}))
	b.serve(func(string, map[string]any) (string, error) { return "", io.ErrUnexpectedEOF })
	if err := b.retryMessages(t.Context(), b.session.(identifiedTextSender)); err != nil {
		t.Fatal(err)
	}
	b.drain()
	if got := b.matrix.redacted(); !slices.Equal(got, []id.EventID{"$mine"}) || b.pending() != 0 {
		t.Fatal(got, b.pending())
	}
}

func TestRecallUpgradeFromCurrentSchema(t *testing.T) {
	ctx := t.Context()
	b := newRecallBridge(t)
	b.put("2002", "555", "2002", "@zalo_2002:test", "$m")
	b.alias("2002", "2002", "41", "555")
	if _, err := b.connector.history.Insert(ctx, "9999", []phonesync.SyncedMessage{{ThreadID: "2002", MsgID: "556", CliMsgID: "42", SenderID: "2002", Timestamp: 1, Kind: "text", Text: "x"}}); err != nil {
		t.Fatal(err)
	}
	// The previous build bridged the recall item as a message of its own.
	b.exec("INSERT INTO zalo_resume(login_id,checkpoint,initialized) VALUES('9999','c',true)")
	b.exec("INSERT INTO zalo_inbox(login_id,chat,mid,ts,payload) VALUES('9999','2002','1',1,'')")
	b.exec("DROP TABLE zalo_recall")
	for range 2 {
		if err := b.connector.delivery.db.Close(); err != nil {
			t.Fatal(err)
		}
		b.open()
	}
	if b.count("SELECT COUNT(*) FROM zalo_phone_history") != 1 || b.count("SELECT COUNT(*) FROM zalo_message_alias") != 2 || b.count("SELECT COUNT(*) FROM zalo_inbox") != 1 || b.count("SELECT COUNT(*) FROM zalo_recall") != 0 {
		t.Fatal("upgrade changed stored data")
	}
	b.receive(recallItem("1", "2002", "2002", zalolib.LiveRecall{MsgID: "555", CliMsgID: "41", SenderUID: "2002"}))
	if got := b.matrix.redacted(); !slices.Equal(got, []id.EventID{"$m"}) || b.pending() != 0 {
		t.Fatal(got, b.pending())
	}
}
