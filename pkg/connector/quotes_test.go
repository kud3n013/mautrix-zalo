// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/phonesync"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

type quoteRequest struct {
	path string
	body map[string]any
}

func quoteClient(t *testing.T, file string) (*ZaloClient, *[]quoteRequest, *error) {
	t.Helper()
	c, _, _ := newTestHistoryClient(t)
	s := outboundSession()
	var got []quoteRequest
	var fail error
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		if fail != nil {
			return netpolicy.Response{}, fail
		}
		path, body := outboundParams(t, s, r)
		got = append(got, quoteRequest{path, body})
		return outboundReply(t, s, `{"error_code":0,"data":{"msgId":"7000"}}`), nil
	}
	c.session = s
	c.connector.delivery = testDelivery(t, file)
	return c, &got, &fail
}

func replyIn(n int, chat, target string, sender networkid.UserID) *bridgev2.MatrixMessage {
	msg := queuedText(n)
	msg.Portal.ID = networkid.PortalID(chat)
	msg.ReplyTo = &database.Message{ID: networkid.MessageID(chat + "/" + target), SenderID: sender, Timestamp: time.UnixMilli(1766000000500), Metadata: &MessageMetadata{Preview: "[Hình ảnh]"}}
	return msg
}

func TestSendQuotes(t *testing.T) {
	c, got, _ := quoteClient(t, ":memory:")
	ctx, login := t.Context(), string(c.login.ID)
	for _, a := range [][4]string{{"2002", "2002", "1766000000001", "555"}, {"g77", "8", "1766000000002", "900"}} {
		if _, err := canonicalMessageID(ctx, c.connector.delivery.db, login, a[0], a[1], a[2], a[3]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.history().Insert(ctx, login, []phonesync.SyncedMessage{{ThreadID: "g77", IsGroup: true, MsgID: "900", SenderID: "8", Timestamp: 1766000000500, Kind: "text", Text: "from history"}}); err != nil {
		t.Fatal(err)
	}
	for i, msg := range []*bridgev2.MatrixMessage{replyIn(1, "2002", "555", "2002"), replyIn(2, "g77", "900", "8"), replyIn(3, "2002", "client:4:2002:5", "2002"), replyIn(4, "2002", "556", "")} {
		if _, err := c.sendQueuedMessage(ctx, msg); err != nil {
			t.Fatal(i, err)
		}
	}
	dm, group := (*got)[0], (*got)[1]
	if !strings.HasSuffix(dm.path, "/api/message/quote") || dm.body["toid"] != "2002" || dm.body["message"] != "same" || dm.body["qmsgOwner"] != "2002" ||
		fmt.Sprint(dm.body["qmsgId"]) != "555" || fmt.Sprint(dm.body["qmsgCliId"]) != "1766000000001" || fmt.Sprint(dm.body["qmsgTs"]) != "1766000000500" || dm.body["qmsg"] != "[Hình ảnh]" || fmt.Sprint(dm.body["qmsgType"]) != "1" {
		t.Fatalf("%+v", dm)
	}
	if !strings.HasSuffix(group.path, "/api/group/quote") || group.body["grid"] != "77" || group.body["toid"] != nil || group.body["qmsgOwner"] != "8" || group.body["qmsg"] != "from history" {
		t.Fatalf("%+v", group)
	}
	// Zalo can't find these originals. The text is still delivered.
	for _, plain := range (*got)[2:] {
		if !strings.HasSuffix(plain.path, "/api/message/sms") || plain.body["qmsgId"] != nil || plain.body["message"] != "same" {
			t.Fatalf("%+v", plain)
		}
	}
	photo := replyIn(5, "2002", "555", "2002")
	photo.Content.MsgType = event.MsgImage
	if c.encodeOutgoingQuote(ctx, photo) != "" {
		t.Fatal("quoted with an attachment")
	}
}

func TestQuoteSurvivesRestart(t *testing.T) {
	file := t.TempDir() + "/outbox.db"
	c, got, fail := quoteClient(t, file)
	*fail = &net.OpError{Op: "dial", Err: errors.New("offline")}
	if _, err := c.sendQueuedMessage(t.Context(), replyIn(1, "2002", "555", "2002")); !errors.Is(err, errSendPending) {
		t.Fatal(err)
	}
	_ = c.connector.delivery.db.Close()
	c.connector.delivery = testDelivery(t, file)
	*fail = nil
	if _, err := c.sendQueuedMessage(t.Context(), replyIn(1, "2002", "555", "2002")); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 1 || !strings.HasSuffix((*got)[0].path, "/api/message/quote") || fmt.Sprint((*got)[0].body["qmsgId"]) != "555" {
		t.Fatalf("%+v", *got)
	}
}

func TestOutboxUpgradeAddsQuote(t *testing.T) {
	db, err := dbutil.NewWithDialect(":memory:", "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	old := strings.Replace(outboxSchema, " quote TEXT NOT NULL DEFAULT '',", "", 1)
	if old == outboxSchema {
		t.Fatal("schema changed")
	}
	if _, err = db.Exec(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(t.Context(), "INSERT INTO zalo_outbox(login_id,mxid,chat,room,sender,txn,client_id,kind,body,state) VALUES ('a','$1','2','r','s','t',7,'m.text','x','queued')"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err := newDeliveryStore(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		if page, err := s.pendingPage(t.Context(), "a", 0, 100); err != nil || len(page) != 1 || page[0].quote != "" || page[0].body != "x" {
			t.Fatal(page, err)
		}
	}
}

func textPart(body string) *bridgev2.ConvertedMessage {
	return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{{Type: event.EventMessage, Content: &event.MessageEventContent{MsgType: event.MsgText, Body: body}}}}
}

func TestIncomingQuotes(t *testing.T) {
	c, _, _ := quoteClient(t, ":memory:")
	ctx := t.Context()
	db, err := dbutil.NewWithDialect(t.TempDir()+"/bridge.db", "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	br := bridgev2.NewBridge("test", db, zerolog.Nop(), nil, &retryMatrix{bot: &faultDownload{}}, c.connector, func(*bridgev2.Bridge) bridgev2.CommandProcessor { return nil })
	br.Config.SplitPortals = true
	if err = br.DB.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	c.login.Bridge = br
	if c.connector.delivery, err = newDeliveryStore(ctx, db); err != nil {
		t.Fatal(err)
	}
	key, err := c.portalKey("2002")
	if err != nil {
		t.Fatal(err)
	}
	portal := &database.Portal{BridgeID: "test", PortalKey: key, MXID: "!r:test"}
	if err = br.DB.Portal.Insert(ctx, portal); err != nil {
		t.Fatal(err)
	}
	if _, err = br.GetGhostByID(ctx, "2002"); err != nil {
		t.Fatal(err)
	}
	if err = br.DB.Message.Insert(ctx, &database.Message{BridgeID: "test", ID: "2002/555", MXID: id.EventID("$a"), Room: key, SenderID: "2002", SenderMXID: "@g:test", Timestamp: time.UnixMilli(1)}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		quote       *zalolib.LiveQuote
		reply, body string
	}{
		{&zalolib.LiveQuote{MsgID: "555", Text: "old"}, "2002/555", "answer"},
		{&zalolib.LiveQuote{MsgID: "404", Text: "old\nlines"}, "", "> old\n> lines\n\nanswer"},
		{&zalolib.LiveQuote{MsgID: "404"}, "", "answer"},
		{nil, "", "answer"},
	} {
		converted := textPart("answer")
		c.linkLiveQuote(ctx, &bridgev2.Portal{Portal: portal}, zalolib.LiveMessage{Kind: zalolib.LiveKindText, Text: "answer", Quote: tc.quote}, converted)
		reply := ""
		if converted.ReplyTo != nil {
			reply = string(converted.ReplyTo.MessageID)
		}
		if reply != tc.reply || converted.Parts[0].Content.Body != tc.body {
			t.Fatalf("%+v: %q %q", tc.quote, reply, converted.Parts[0].Content.Body)
		}
		if meta, ok := converted.Parts[0].DBMetadata.(*MessageMetadata); !ok || meta.Preview != "answer" {
			t.Fatal("no preview kept for later replies")
		}
	}
}

func TestHistoryQuotes(t *testing.T) {
	c, store, _ := newTestHistoryClient(t)
	ctx := t.Context()
	msgs := []phonesync.SyncedMessage{
		{ThreadID: "2002", MsgID: "1", SenderID: "2002", Timestamp: 1000, Kind: "text", Text: "first"},
		{ThreadID: "2002", MsgID: "2", SenderID: "9999", FromSelf: true, Timestamp: 2000, Kind: "text", Text: "second"},
		{ThreadID: "2002", MsgID: "3", SenderID: "2002", Timestamp: 3000, Kind: "text", Text: "third"},
	}
	if _, err := store.Insert(ctx, "9999", msgs); err != nil {
		t.Fatal(err)
	}
	// An earlier build stored these rows without their quotes.
	msgs[1].ReplyTo, msgs[1].ReplyText = "1", "first"
	msgs[2].ReplyTo, msgs[2].ReplyText = "404", "gone"
	msgs = append(msgs, phonesync.SyncedMessage{ThreadID: "2002", MsgID: "4", SenderID: "2002", Timestamp: 4000, Kind: "text", Text: "fourth", ReplyTo: "2", ReplyText: "second"})
	if _, err := store.Insert(ctx, "9999", msgs); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Newer(ctx, "9999", "2002", 0, 10)
	if err != nil || len(rows) != 4 {
		t.Fatal(len(rows), err)
	}
	want := []struct{ reply, user, login, body string }{
		{"", "", "", "first"}, {"2002/1", "2002", "", "second"}, {"", "", "", "> gone\n\nthird"}, {"2002/2", "9999", "9999", "fourth"},
	}
	for i, row := range rows {
		msg, err := c.historyBackfillMessage(ctx, &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "2002", Receiver: "9999"}}}, row, &historyPage{})
		if err != nil {
			t.Fatal(err)
		}
		reply := ""
		if msg.ReplyTo != nil {
			reply = string(msg.ReplyTo.MessageID)
		}
		if w := want[i]; reply != w.reply || string(msg.ReplyToUser) != w.user || string(msg.ReplyToLogin) != w.login || msg.Parts[0].Content.Body != w.body {
			t.Fatalf("row %d: %q %q %q %q", i, reply, msg.ReplyToUser, msg.ReplyToLogin, msg.Parts[0].Content.Body)
		}
	}
}
