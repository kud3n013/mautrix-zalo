// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
)

const seenBotRoom = "!bot:test"

// say sends a text to the bridge's command handler and returns the answer.
func (b *recallBridge) say(room id.RoomID, text string) string {
	b.t.Helper()
	br := b.login.Bridge
	br.Bot = recallIntent{m: b.matrix, mxid: "@bot:test"}
	user, err := br.GetUserByMXID(b.t.Context(), "@u:test")
	if err != nil || len(user.GetUserLogins()) == 0 {
		b.t.Fatal("no login for the command", err)
	}
	proc := commands.NewProcessor(br).(*commands.Processor)
	proc.AddHandlers(seenCommand, pollCommand)
	before := len(b.matrix.sent)
	proc.Handle(b.t.Context(), room, "$command", user, text, "")
	if len(b.matrix.sent) != before+1 || b.matrix.sent[before].as != "@bot:test" {
		b.t.Fatalf("%q got %d answers", text, len(b.matrix.sent)-before)
	}
	return b.matrix.sent[before].body
}

func (b *recallBridge) expect(room id.RoomID, text string, want ...string) string {
	b.t.Helper()
	got := b.say(room, text)
	for _, part := range want {
		if !strings.Contains(got, part) {
			b.t.Fatalf("%q answered %q, without %q", text, got, part)
		}
	}
	return got
}

func (b *recallBridge) chosen(chat string) seenChoice {
	b.t.Helper()
	rule, err := b.seenRule(b.t.Context(), chat)
	if err != nil {
		b.t.Fatal(err)
	}
	return rule.choice
}

func (b *recallBridge) nameChat(chat, name string) {
	b.t.Helper()
	key, err := b.portalKey(chat)
	if err != nil {
		b.t.Fatal(err)
	}
	b.exec("DELETE FROM portal WHERE id=$1", chat)
	if err = b.login.Bridge.DB.Portal.Insert(b.t.Context(), &database.Portal{BridgeID: "test", PortalKey: key, MXID: id.RoomID("!" + chat + ":test"), Name: name}); err != nil {
		b.t.Fatal(err)
	}
}

// nameSeenChats gives the test chats invented names.
func (b *recallBridge) nameSeenChats() {
	b.nameChat("2002", "Đặng Thử Nghiệm")
	b.nameChat("2003", "Trần Thử Hai")
	b.nameChat("g42", "Nhóm *Thử* Bếp")
}

func TestSeenOffAndOn(t *testing.T) {
	reply := `{"error_code":0}`
	b, got := receiptBridge(t, &reply)
	b.nameSeenChats()
	b.expect("!2002:test", "seen off", "Seen is off for this chat.", "can't see when you read or type")
	b.unread("2002", 1)
	read := b.unread("2002", 2)
	if err := b.read(read, 0); err != nil || len(*got) != 0 {
		t.Fatalf("hidden chat: %v, %d receipts", err, len(*got))
	}
	// Other chats still follow the option.
	if err := b.read(b.unread("g42", 3), 0); err != nil || len(*got) != 1 {
		t.Fatalf("other chat: %v, %d receipts", err, len(*got))
	}
	b.expect(seenBotRoom, "seen on dang", "Seen is on for Đặng Thử Nghiệm.")
	// The same receipt again, and one that starts before the hidden messages,
	// must not report what was read while hidden.
	for _, last := range []int64{0, 2, 5} {
		if err := b.read(read, last); err != nil || len(*got) != 1 {
			t.Fatalf("read while hidden, last %d: %v, %d receipts", last, err, len(*got))
		}
	}
	b.unread("2002", 6)
	if err := b.read(b.unread("2002", 7), 1); err != nil || len(*got) != 2 {
		t.Fatalf("shown again: %v, %d receipts", err, len(*got))
	}
	if data := (*got)[1].info.Data; len(data) != 2 || data[0].CliMsgID != "56" || data[1].CliMsgID != "57" {
		t.Fatalf("receipt after hiding %+v", data)
	}
}

// Beeper also sends a receipt for the bot's own answer. Then only the time is
// known, and the messages before it were already on screen.
func TestSeenOnInsideTheChat(t *testing.T) {
	reply := `{"error_code":0}`
	b, got := receiptBridge(t, &reply)
	b.nameSeenChats()
	readAnswer := func(room networkid.PortalKey) {
		t.Helper()
		if err := b.HandleMatrixReadReceipt(t.Context(), &bridgev2.MatrixReadReceipt{Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: room}},
			ReadUpTo: time.Now(), LastRead: time.UnixMilli(1)}); err != nil {
			t.Fatal(err)
		}
	}
	b.expect("!2002:test", "seen off")
	msg := b.unread("2002", 2)
	b.expect("!2002:test", "seen on")
	readAnswer(msg.Room)
	if len(*got) != 0 {
		t.Fatalf("%d receipts for a chat that was open while hidden", len(*got))
	}
	// From the bot's chat, new messages may still be unread.
	b.expect(seenBotRoom, "seen off bep")
	msg = b.unread("g42", 3)
	b.expect(seenBotRoom, "seen on bep")
	readAnswer(msg.Room)
	if len(*got) != 1 {
		t.Fatalf("%d receipts for a message read after hiding", len(*got))
	}
}

func TestSeenOnWhileOptionIsOff(t *testing.T) {
	reply := `{"error_code":0}`
	b, got := receiptBridge(t, &reply)
	b.connector.Config = Config{}
	b.nameSeenChats()
	b.expect(seenBotRoom, "seen on dang", "Others can see when you read in Beeper, but not when you type.")
	if err := b.read(b.unread("2002", 1), 0); err != nil || len(*got) != 1 {
		t.Fatalf("chosen chat: %v, %d receipts", err, len(*got))
	}
	other := b.unread("g42", 2)
	if err := b.read(other, 0); err != nil || len(*got) != 1 || other.Metadata.(*MessageMetadata).Seen != nil {
		t.Fatalf("other chat: %v, %d receipts", err, len(*got))
	}
	// "off" is kept even though the option is off, for when it is turned on.
	b.expect("!g42:test", "seen off")
	if b.chosen("g42") != seenOff || b.chosen("2002") != seenOn {
		t.Fatal("choices were not kept")
	}
	b.connector.Config.SendReadReceipts = true
	if err := b.read(b.unread("g42", 3), 0); err != nil || len(*got) != 1 {
		t.Fatalf("option turned on: %v, %d receipts", err, len(*got))
	}
}

func TestSeenHidesTyping(t *testing.T) {
	b := newRecallBridge(t)
	s := outboundSession()
	s.meta.ServiceMap.Group = []string{"https://tt-group-wpa.chat.zalo.me"}
	sent := 0
	s.do = func(context.Context, netpolicy.Request) (netpolicy.Response, error) {
		sent++
		return netpolicy.Response{StatusCode: 200, Body: []byte(`{"error_code":0}`)}, nil
	}
	b.session = s
	b.connector.Config.SendTyping = true
	typing := func(chat networkid.PortalID, want int) {
		t.Helper()
		err := b.HandleMatrixTyping(t.Context(), &bridgev2.MatrixTyping{Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: chat}}}, IsTyping: true})
		if err != nil || sent != want {
			t.Fatalf("typing in %s: %v, %d sent", chat, err, sent)
		}
	}
	b.expect("!2002:test", "seen off")
	typing("2002", 0)
	typing("g42", 1)
	b.expect("!2002:test", "seen on", "Others can see when you read and type in Beeper.")
	typing("2002", 2)
}

func TestSeenChoiceFailsClosed(t *testing.T) {
	reply := `{"error_code":0}`
	b, got := receiptBridge(t, &reply)
	b.connector.Config.SendTyping = true
	msg := b.unread("2002", 1)
	b.exec("DROP TABLE zalo_seen_choice")
	if err := b.read(msg, 0); err == nil || len(*got) != 0 {
		t.Fatalf("receipt without the choice: %v, %d sent", err, len(*got))
	}
	if err := b.HandleMatrixTyping(t.Context(), &bridgev2.MatrixTyping{Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: msg.Room}}, IsTyping: true}); err == nil || len(*got) != 0 {
		t.Fatalf("typing without the choice: %v, %d sent", err, len(*got))
	}
	b.expect("!2002:test", "seen off", "Nothing changed")
}

func TestSeenChoicePersists(t *testing.T) {
	reply := `{"error_code":0}`
	b, got := receiptBridge(t, &reply)
	b.nameSeenChats()
	portal, err := b.login.Bridge.GetPortalByMXID(t.Context(), "!2002:test")
	if err != nil || portal == nil {
		t.Fatal(err)
	}
	b.expect(seenBotRoom, "seen off dang thu", "Đặng Thử Nghiệm")
	// A chat refresh saves the portal that was loaded before the choice.
	portal.Name = "Đặng Đổi Tên"
	if err = portal.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	read := b.unread("2002", 1)
	if err = b.read(read, 0); err != nil {
		t.Fatal(err)
	}
	b.open()
	if b.chosen("2002") != seenOff {
		t.Fatal("the choice was lost")
	}
	b.expect(seenBotRoom, "seen", "Seen is off for:\n- Đặng Đổi Tên")
	b.expect(seenBotRoom, "seen on dang doi")
	b.open()
	if err = b.read(read, 0); err != nil || len(*got) != 0 {
		t.Fatalf("read while hidden, after a restart: %v, %d receipts", err, len(*got))
	}
}

func TestSeenNames(t *testing.T) {
	b := newRecallBridge(t)
	b.connector.Config.SendReadReceipts = true
	b.nameSeenChats()
	b.expect(seenBotRoom, "seen", "General setting: Others can see when you read", "No chat is different.")
	b.expect(seenBotRoom, "SEEN Off   ĐẶNG  thu", "Seen is off for Đặng Thử Nghiệm.")
	b.expect(seenBotRoom, "seen off bep", "Seen is off for Nhóm *Thử* Bếp.")
	if b.chosen("2002") != seenOff || b.chosen("g42") != seenOff || b.chosen("2003") != seenDefault {
		t.Fatal("wrong chats changed")
	}
	b.expect(seenBotRoom, "seen on dang")
	list := b.expect(seenBotRoom, "seen", "- Nhóm *Thử* Bếp (group)")
	if strings.Contains(list, "Đặng") {
		t.Fatalf("list %q", list)
	}
	b.expect(seenBotRoom, "seen off khong co", "No Zalo chat in Beeper has that name")
	for _, bad := range []string{"seen off", "seen maybe", "seen thu"} {
		b.expect(seenBotRoom, bad, "Use seen off <chat name>")
	}
	b.expect(seenBotRoom, "seen reset dang", "The general setting now applies to Đặng Thử Nghiệm. Others can see when you read")
	b.expect("!2002:test", "seen off bep", "only for that chat")
	b.expect("!2002:test", "seen", "This is your general setting.")
	b.expect("!g42:test", "seen", "You chose this for this chat.")
	if b.chosen("2002") != seenDefault {
		t.Fatal("a name inside a chat changed that chat")
	}
	// A direct chat without its own title uses the contact's name.
	b.nameChat("2003", "")
	ghost, err := b.login.Bridge.GetGhostByID(t.Context(), "2003")
	if err != nil {
		t.Fatal(err)
	}
	ghost.Name = "Lý Mẫu"
	if err = b.login.Bridge.DB.Ghost.Update(t.Context(), ghost.Ghost); err != nil {
		t.Fatal(err)
	}
	b.expect(seenBotRoom, "seen off ly mau", "Seen is off for Lý Mẫu.")
}

func TestSeenNumberedChoice(t *testing.T) {
	b := newRecallBridge(t)
	b.nameSeenChats()
	b.expect(seenBotRoom, "seen off thử", "1. Đặng Thử Nghiệm\n2. Nhóm *Thử* Bếp (group)\n3. Trần Thử Hai", "Answer with the number")
	b.expect(seenBotRoom, "4", "from 1 to 3")
	b.expect(seenBotRoom, "x", "from 1 to 3")
	if n := b.count("SELECT COUNT(*) FROM zalo_seen_choice"); n != 0 {
		t.Fatalf("%d choices before the answer", n)
	}
	b.expect(seenBotRoom, "2", "Seen is off for Nhóm *Thử* Bếp.")
	if b.chosen("g42") != seenOff || b.count("SELECT COUNT(*) FROM zalo_seen_choice") != 1 {
		t.Fatal("the number chose the wrong chat")
	}
	b.expect(seenBotRoom, "2", "Unknown command")
	// The full name comes first, and equal names are told apart.
	b.nameChat("2003", "Thử")
	b.expect(seenBotRoom, "seen off thu", "1. Thử\n")
	b.expect(seenBotRoom, "cancel", "cancelled")
	b.expect(seenBotRoom, "1", "Unknown command")
	b.nameChat("2002", "Thử")
	b.expect(seenBotRoom, "seen off thu", "1. Thử, Zalo ID ending in 2002\n2. Thử, Zalo ID ending in 2003\n")
	b.expect(seenBotRoom, "cancel", "cancelled")
	// A short name is a part of many others, and there is no more of it to type.
	for i := range maxSeenMatches {
		b.nameChat(fmt.Sprint(3000+i), fmt.Sprintf("Bánh %02d", i))
	}
	b.nameChat("2002", "Văn An")
	b.nameChat("2003", "An")
	list := b.expect(seenBotRoom, "seen off an", "22 chats match", "1. An\n2. Văn An\n3. Bánh 00\n", "\n20. Bánh 17\n", "Answer with the number")
	if strings.Contains(list, "21.") {
		t.Fatalf("list %q", list)
	}
	b.expect(seenBotRoom, "21", "from 1 to 20")
	b.expect(seenBotRoom, "1", "Seen is off for An.")
	if b.chosen("2003") != seenOff || b.chosen("2002") != seenDefault {
		t.Fatal("the number chose the wrong chat")
	}
}

type fakeSignIn struct{ answers []string }

func (f *fakeSignIn) Run(ce *commands.Event) {
	f.answers = append(f.answers, ce.RawArgs)
	ce.Reply("ok")
}

func TestSeenKeepsWaitingSignIn(t *testing.T) {
	b := newRecallBridge(t)
	b.nameSeenChats()
	user, err := b.login.Bridge.GetUserByMXID(t.Context(), "@u:test")
	if err != nil {
		t.Fatal(err)
	}
	signIn := &fakeSignIn{}
	commands.StoreCommandState(user, &commands.CommandState{Next: signIn, Action: "Login"})
	b.expect(seenBotRoom, "seen off thu", "1. Đặng Thử Nghiệm", "Numbers don't work now")
	b.expect(seenBotRoom, "1", "ok")
	b.expect(seenBotRoom, "seen off dang", "Seen is off for Đặng Thử Nghiệm.")
	b.expect(seenBotRoom, "code", "ok")
	if len(signIn.answers) != 2 || b.chosen("2003") != seenDefault {
		t.Fatalf("sign-in got %q", signIn.answers)
	}
}

func TestMistypedCommandStaysOutOfZalo(t *testing.T) {
	for text, want := range map[string]bool{
		"!Zalo seen off": true, " !zalo seen off": true, "\n\u00a0!ZALO": true, "!zalo\u00a0seen": true,
		"zalo seen off": false, "!zaloabc": false, "hi !zalo seen": false, "! zalo": false, "!": false, "": false, "seen off": false,
	} {
		if mistypedCommand(text, "!zalo") != want {
			t.Errorf("%q: want %v", text, want)
		}
	}
	b := newRecallBridge(t)
	b.login.Bridge.Config.CommandPrefix = "!zalo"
	var sent []string
	s := outboundSession()
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		_, params := outboundParams(t, s, r)
		raw, _ := json.Marshal(params["message"])
		sent = append(sent, string(raw))
		return netpolicy.Response{StatusCode: 200, Body: []byte(`{"error_code":0,"data":{"msgId":"9001"}}`)}, nil
	}
	b.session = s
	key, _ := b.portalKey("2002")
	send := func(n int, text string) error {
		_, err := b.HandleMatrixMessage(t.Context(), &bridgev2.MatrixMessage{MatrixEventBase: bridgev2.MatrixEventBase[*event.MessageEventContent]{
			Event:   &event.Event{ID: id.EventID(fmt.Sprintf("$text%d", n)), RoomID: "!2002:test", Sender: "@u:test", Timestamp: time.Now().UnixMilli()},
			Content: &event.MessageEventContent{MsgType: event.MsgText, Body: text},
			Portal:  &bridgev2.Portal{Portal: &database.Portal{PortalKey: key, MXID: "!2002:test"}},
		}})
		return err
	}
	if err := send(1, "!Zalo seen off"); err == nil || !strings.Contains(err.Error(), "not sent to Zalo") || len(sent) != 0 {
		t.Fatalf("mistyped command: %v, sent %q", err, sent)
	}
	if n := b.count("SELECT COUNT(*) FROM zalo_outbox"); n != 0 {
		t.Fatalf("%d messages queued", n)
	}
	if err := send(2, "zalo seen off"); err != nil || len(sent) != 1 || sent[0] != `"zalo seen off"` {
		t.Fatalf("ordinary message: %v, sent %q", err, sent)
	}
}
