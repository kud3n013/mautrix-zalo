// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// signals counts what Zalo was told.
type signals struct {
	seen   []zalolib.SeenItem
	typing int
}

func signalBridge(t *testing.T) (*recallBridge, *signals) {
	b := newRecallBridge(t)
	s, got := outboundSession(), &signals{}
	s.meta.ServiceMap.Group = []string{"https://tt-group-wpa.chat.zalo.me"}
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		path, params := outboundParams(t, s, r)
		if strings.HasSuffix(path, "/typing") {
			got.typing++
		} else {
			var info struct{ Data []zalolib.SeenItem }
			if err := json.Unmarshal([]byte(params["msgInfos"].(string)), &info); err != nil {
				t.Error(err)
			}
			got.seen = append(got.seen, info.Data...)
		}
		return netpolicy.Response{StatusCode: 200, Body: []byte(`{"error_code":0}`)}, nil
	}
	b.session = s
	b.connector.Config.SendReadReceipts, b.connector.Config.SendTyping = true, true
	b.nameSeenChats()
	return b, got
}

// readAt is a receipt for a message that was read at a certain time.
func (b *recallBridge) readAt(msg *database.Message, last int64, at time.Time) {
	b.t.Helper()
	evt := &bridgev2.MatrixReadReceipt{Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: msg.Room}}, ExactMessage: msg,
		ReadUpTo: msg.Timestamp, Receipt: event.ReadReceipt{Timestamp: at}}
	if last > 0 {
		evt.LastRead = time.UnixMilli(last)
	}
	if err := b.HandleMatrixReadReceipt(b.t.Context(), evt); err != nil {
		b.t.Fatal(err)
	}
}

func (b *recallBridge) typeIn(chat networkid.PortalID) error {
	b.typing = typingThrottle{}
	return b.HandleMatrixTyping(b.t.Context(), &bridgev2.MatrixTyping{Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: chat}}}, IsTyping: true})
}

// check reads n in a chat and types there.
func (b *recallBridge) check(got *signals, chat string, n int, seen, typing bool) {
	b.t.Helper()
	before := *got
	b.readAt(b.unread(chat, n), 0, time.Now())
	if err := b.typeIn(networkid.PortalID(chat)); err != nil {
		b.t.Fatal(err)
	}
	if s, ty := len(got.seen) > len(before.seen), got.typing > before.typing; s != seen || ty != typing {
		b.t.Fatalf("%s: seen %v, typing %v, want %v and %v", chat, s, ty, seen, typing)
	}
}

func TestSeenAllOffAndOn(t *testing.T) {
	b, got := signalBridge(t)
	b.check(got, "2002", 1, true, true)
	answer := b.expect(seenBotRoom, "Seen Off ALL", "Seen is off for all chats that don't have their own setting.", "can't see when you read or type")
	if strings.Contains(answer, "These chats") {
		t.Fatalf("answer %q", answer)
	}
	// Neither chat has a row for its choice.
	b.check(got, "2002", 2, false, false)
	b.check(got, "g42", 3, false, false)
	b.expect(seenBotRoom, "seen", "General setting: Others can't see when you read or type", "No chat is different.")
	b.open()
	b.check(got, "2002", 4, false, false)
	read, later := b.unread("2002", 5), b.unread("2002", 6)
	b.readAt(read, 4, time.Now())
	count := len(got.seen)
	b.expect(seenBotRoom, "seen on all", "Seen is on for all chats", "Others can see when you read and type")
	b.open()
	// What was read while hidden stays unreported, also when a receipt starts
	// far before it. A message that was still unread then is reported.
	b.readAt(read, 0, time.Now())
	b.readAt(read, 1, time.Now())
	if len(got.seen) != count {
		t.Fatalf("%d messages reported that were read while hidden", len(got.seen)-count)
	}
	b.readAt(later, 1, time.Now())
	if len(got.seen) != count+1 || got.seen[count].CliMsgID != "56" {
		t.Fatalf("after hiding: %+v", got.seen[count:])
	}
	b.check(got, "g42", 7, true, true)
}

func TestSeenAllAndOwnChoices(t *testing.T) {
	b, got := signalBridge(t)
	// "on" stays a choice of its own although it changes nothing at first.
	b.expect(seenBotRoom, "seen on dang", "Seen is on for Đặng Thử Nghiệm. Others can see when you read and type")
	b.expect(seenBotRoom, "seen", "No chat is different.")
	b.expect(seenBotRoom, "seen off bep")
	b.expect(seenBotRoom, "seen off all", "Seen is on for:\n- Đặng Thử Nghiệm", "These chats keep their own setting.")
	b.check(got, "2002", 1, true, false)
	b.check(got, "g42", 2, false, false)
	b.expect("!2002:test", "seen", "but not when you type. You chose this for this chat.")
	if list := b.expect(seenBotRoom, "seen", "can't see when you read or type", "Seen is on for:\n- Đặng Thử Nghiệm"); strings.Contains(list, "Bếp") {
		t.Fatalf("list %q", list)
	}
	b.expect(seenBotRoom, "seen on all", "Seen is off for:\n- Nhóm *Thử* Bếp (group)")
	b.check(got, "2002", 3, true, true)
	b.check(got, "g42", 4, false, false)
	hidden := b.unread("g42", 5)
	b.readAt(hidden, 0, time.Now())
	b.expect(seenBotRoom, "seen reset bep", "The general setting now applies to Nhóm *Thử* Bếp. Others can see when you read and type")
	count := len(got.seen)
	b.readAt(hidden, 1, time.Now())
	if len(got.seen) != count {
		t.Fatal("reset reported what was read while hidden")
	}
	b.check(got, "g42", 6, true, true)
	b.expect("!2002:test", "seen reset", "The general setting now applies to this chat.")
	b.expect(seenBotRoom, "seen off all")
	b.check(got, "2002", 7, false, false)
	b.check(got, "g42", 8, false, false)
	if b.chosen("2002") != seenDefault {
		t.Fatal("reset left a choice")
	}
}

// Receipts wait in the chat's event loop, but the command does not.
func TestSeenReceiptOlderThanTheCommand(t *testing.T) {
	b, got := signalBridge(t)
	for i, cmd := range [][2]string{{"seen off all", "seen on all"}, {"seen off dang", "seen on dang"}, {"seen off dang", "seen reset dang"}} {
		b.expect(seenBotRoom, cmd[0])
		msg, at := b.unread("2002", 10+i), time.Now()
		b.expect(seenBotRoom, cmd[1])
		count := len(got.seen)
		b.readAt(msg, 0, at)
		b.readAt(msg, 1, time.Now()) // It stays unreported.
		if len(got.seen) != count {
			t.Fatalf("%s: reported what was read before it", cmd[1])
		}
		b.check(got, "2002", 20+i, true, true)
	}
	// Repeating "on" hides nothing, because the chat was already shown.
	at := time.Now()
	b.expect(seenBotRoom, "seen on all")
	count := len(got.seen)
	b.readAt(b.unread("2002", 30), 0, at)
	if len(got.seen) != count+1 {
		t.Fatal("a receipt was lost when nothing changed")
	}
}

func TestSeenOnInsideTheChatAfterAll(t *testing.T) {
	b, got := signalBridge(t)
	b.expect(seenBotRoom, "seen off all")
	msg := b.unread("2002", 2)
	b.expect("!2002:test", "seen on")
	// The receipt for the bot's answer covers everything in the chat.
	if err := b.HandleMatrixReadReceipt(t.Context(), &bridgev2.MatrixReadReceipt{Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: msg.Room}},
		ReadUpTo: time.Now(), LastRead: time.UnixMilli(1), Receipt: event.ReadReceipt{Timestamp: time.Now()}}); err != nil || len(got.seen) != 0 {
		t.Fatalf("%v, reported %+v", err, got.seen)
	}
}

func TestSeenAllIsNeverAChat(t *testing.T) {
	b, got := signalBridge(t)
	b.nameChat("2003", "All")
	b.nameChat("2002", "Football")
	b.expect(seenBotRoom, "seen off all", "Seen is off for all chats")
	if n := b.count("SELECT COUNT(*) FROM zalo_seen_choice"); n != 0 {
		t.Fatalf("%d chats changed", n)
	}
	b.check(got, "g42", 1, false, false)
	b.expect(seenBotRoom, "seen reset all", "Nothing changed. Reset is for one chat.")
	// The chat itself can still be reached, in it or from a list.
	b.expect("!2003:test", "seen on", "Seen is on for this chat.")
	b.expect(seenBotRoom, "seen off al", "1. All\n2. Football")
	b.expect(seenBotRoom, "1", "Seen is off for All.")
	// In a chat it changes neither that chat nor the general setting.
	for _, cmd := range []string{"seen on all", "seen off All", "seen reset all"} {
		b.expect("!2002:test", cmd, "Nothing changed.", "bot's chat")
	}
	general, err := b.seenRule(t.Context(), "2002")
	if err != nil || general.general != seenOff || general.choice != seenDefault {
		t.Fatalf("%v %+v", err, general)
	}
}

func TestSeenAllWhileOptionsAreOff(t *testing.T) {
	b, got := signalBridge(t)
	b.connector.Config = Config{}
	if b.unread("2002", 1).Metadata.(*MessageMetadata).Seen != nil {
		t.Fatal("receipt data stored without any choice")
	}
	b.expect(seenBotRoom, "seen on all", "Others can see when you read in Beeper, but not when you type.")
	b.check(got, "2002", 2, true, false)
	b.expect(seenBotRoom, "seen off all")
	unread := b.unread("2002", 3)
	b.expect(seenBotRoom, "seen on all")
	b.readAt(unread, 0, time.Now())
	if len(got.seen) != 2 {
		t.Fatalf("a message read after hiding: %+v", got.seen)
	}
	// The command counts more than the options.
	b.connector.Config = Config{SendReadReceipts: true, SendTyping: true}
	b.expect(seenBotRoom, "seen off all")
	b.open()
	b.check(got, "2002", 4, false, false)
}

func (b *recallBridge) secondLogin() *ZaloClient {
	b.t.Helper()
	br := b.login.Bridge
	login := &database.UserLogin{BridgeID: "test", ID: "8888", UserMXID: "@u:test", RemoteName: "Second", Metadata: &UserLoginMetadata{}}
	if err := br.DB.UserLogin.Insert(b.t.Context(), login); err != nil {
		b.t.Fatal(err)
	}
	loaded, err := br.GetExistingUserLoginByID(b.t.Context(), "8888")
	if err != nil || loaded == nil {
		b.t.Fatal("no second login", err)
	}
	if err = br.DB.Portal.Insert(b.t.Context(), &database.Portal{BridgeID: "test", PortalKey: networkid.PortalKey{ID: "2002", Receiver: "8888"}, MXID: "!second:test", Name: "Lý Mẫu"}); err != nil {
		b.t.Fatal(err)
	}
	return loaded.Client.(*ZaloClient)
}

func TestSeenAllWithSeveralLogins(t *testing.T) {
	b, got := signalBridge(t)
	second := b.secondLogin()
	shows := func(want bool) {
		t.Helper()
		rule, err := second.seenRule(t.Context(), "2002")
		if err != nil || second.showsSeen(rule) != want {
			t.Fatalf("second login: %v %+v", err, rule)
		}
	}
	shows(true)
	b.expect(seenBotRoom, "seen off all")
	b.check(got, "2002", 1, false, false)
	shows(false)
	b.expect(seenBotRoom, "seen on ly mau", "Seen is on for Lý Mẫu.")
	shows(true)
	b.check(got, "2002", 2, false, false) // The same contact in the other login.
	// A login that was added later has no general choice yet.
	b.exec("DELETE FROM zalo_seen_general WHERE login_id='8888'")
	b.expect(seenBotRoom, "seen", "General setting for Second: Others can see when you read and type", "General setting for 9999: Others can't see")
	// If one login can't be saved, none changes.
	b.exec("CREATE TRIGGER refuse BEFORE INSERT ON zalo_seen_general WHEN NEW.login_id='9999' BEGIN SELECT RAISE(ABORT,'full'); END")
	b.expect(seenBotRoom, "seen off all", "Nothing changed.")
	if n := b.count("SELECT COUNT(*) FROM zalo_seen_general"); n != 1 {
		t.Fatalf("%d general choices after a failed save", n)
	}
}

func TestSeenAllFailsClosed(t *testing.T) {
	b, got := signalBridge(t)
	b.exec("CREATE TRIGGER refuse BEFORE INSERT ON zalo_seen_general BEGIN SELECT RAISE(ABORT,'full'); END")
	b.expect(seenBotRoom, "seen off all", "The bridge couldn't save this. Nothing changed.")
	b.check(got, "2002", 1, true, true)
	b.exec("DROP TABLE zalo_seen_general")
	before := *got
	msg := b.unread("2002", 2)
	if err := b.read(msg, 0); err == nil {
		t.Fatal("receipt without the general choice")
	}
	if err := b.typeIn("2002"); err == nil || len(got.seen) != len(before.seen) || got.typing != before.typing {
		t.Fatalf("typing without the general choice: %v, %+v", err, got)
	}
	b.expect(seenBotRoom, "seen on all", "Nothing changed.")
	b.expect(seenBotRoom, "seen on dang", "Nothing changed.")
	b.expect(seenBotRoom, "seen", "couldn't read the settings")
}

func TestSeenAllDuringReceipts(t *testing.T) {
	b, got := signalBridge(t)
	var messages []*database.Message
	for i := range 60 {
		messages = append(messages, b.unread("2002", 1+i))
	}
	var hidden []string
	var mu sync.Mutex // held while the setting is known not to change
	var wg sync.WaitGroup
	off := false
	wg.Go(func() {
		for i, msg := range messages {
			mu.Lock()
			at := time.Now()
			if off {
				hidden = append(hidden, fmt.Sprintf("5%d", 1+i))
			}
			mu.Unlock()
			// The command may run in between.
			time.Sleep(300 * time.Microsecond)
			evt := &bridgev2.MatrixReadReceipt{Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: msg.Room}}, ExactMessage: msg,
				ReadUpTo: msg.Timestamp, LastRead: time.UnixMilli(int64(i)), Receipt: event.ReadReceipt{Timestamp: at}}
			if err := b.HandleMatrixReadReceipt(context.Background(), evt); err != nil {
				t.Error(err)
			}
		}
	})
	for i := range 30 {
		choice := []seenChoice{seenOff, seenOn}[i%2]
		mu.Lock()
		if err := chooseSeenGeneral(t.Context(), []*ZaloClient{b.ZaloClient}, choice); err != nil {
			t.Error(err)
		}
		off = choice == seenOff
		mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	wg.Wait()
	for _, item := range got.seen {
		for _, id := range hidden {
			if item.CliMsgID == id {
				t.Fatalf("message %s was read while hidden", id)
			}
		}
	}
}

func TestSeenUpgrade(t *testing.T) {
	db, err := dbutil.NewWithDialect(t.TempDir()+"/bridge.db", "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	defer db.Close()
	ctx := t.Context()
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	// The table as the previous version made it.
	exec(`CREATE TABLE zalo_seen_choice (
	login_id TEXT NOT NULL, chat_id TEXT NOT NULL,
	choice TEXT NOT NULL DEFAULT '', read_ts BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY(login_id,chat_id))`)
	exec("INSERT INTO zalo_seen_choice VALUES('9999','2002','off',7),('9999','g42','',9)")
	var store *deliveryStore
	for range 2 {
		if store, err = newDeliveryStore(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	for chat, want := range map[string]seenRule{"2002": {choice: seenOff, readUntil: 7}, "g42": {readUntil: 9}, "2003": {}} {
		if rule, err := store.seenRule(ctx, "9999", chat); err != nil || rule != want {
			t.Fatalf("%s: %v %+v", chat, err, rule)
		}
	}
	if err = store.saveSeenGeneral(ctx, "9999", seenRule{general: seenOff}); err != nil {
		t.Fatal(err)
	}
	// What the previous version does with the table at its start and later.
	exec(seenSchema)
	exec("INSERT INTO zalo_seen_choice(login_id,chat_id,choice) VALUES('9999','2003','on') ON CONFLICT(login_id,chat_id) DO UPDATE SET choice=excluded.choice")
	choices, err := store.seenChoices(ctx, "9999")
	if err != nil || len(choices) != 2 || choices["2002"] != seenOff || choices["2003"] != seenOn {
		t.Fatalf("%v %v", err, choices)
	}
}
