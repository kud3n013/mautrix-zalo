// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"encoding/json"
	"errors"
	"net"
	"slices"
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

	"go.mau.fi/mautrix-zalo/pkg/phonesync"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

type mentionMatrix struct{ retryMatrix }

func (*mentionMatrix) FormatGhostMXID(user networkid.UserID) id.UserID {
	return id.UserID("@zalo_" + string(user) + ":test")
}

func (*mentionMatrix) ParseGhostMXID(user id.UserID) (networkid.UserID, bool) {
	name, ok := strings.CutPrefix(string(user), "@zalo_")
	if !ok {
		return "", false
	}
	return networkid.UserID(strings.TrimSuffix(name, ":test")), true
}

// addMentionBridge gives the client a bridge that knows a few ghosts.
func addMentionBridge(t *testing.T, c *ZaloClient) {
	t.Helper()
	addTestBridge(t, c, &mentionMatrix{retryMatrix{bot: &faultDownload{}}})
}

func addTestBridge(t *testing.T, c *ZaloClient, matrix bridgev2.MatrixConnector) {
	t.Helper()
	db, err := dbutil.NewWithDialect(t.TempDir()+"/bridge.db", "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	br := bridgev2.NewBridge("test", db, zerolog.Nop(), nil, matrix, c.connector, func(*bridgev2.Bridge) bridgev2.CommandProcessor { return nil })
	br.Config.SplitPortals = true
	br.BackgroundCtx = t.Context()
	if err = br.DB.Upgrade(t.Context()); err != nil {
		t.Fatal(err)
	}
	for user, name := range map[networkid.UserID]string{"8": "Nguyễn Ân", "9": "Ba", "9999": "Me"} {
		ghost, err := br.GetGhostByID(t.Context(), user)
		if err != nil {
			t.Fatal(err)
		}
		ghost.Name = name
	}
	c.login.Bridge = br
	c.login.UserMXID = "@me:test"
}

func pill(user, label string) string {
	return `<a href="https://matrix.to/#/` + user + `">` + label + `</a>`
}

func mentionMessage(n int, chat, body, formatted string, mentions *event.Mentions) *bridgev2.MatrixMessage {
	msg := queuedText(n)
	msg.Portal.ID = networkid.PortalID(chat)
	msg.Content = &event.MessageEventContent{MsgType: event.MsgText, Body: body, Mentions: mentions}
	if formatted != "" {
		msg.Content.Format, msg.Content.FormattedBody = event.FormatHTML, formatted
	}
	return msg
}

func users(list ...id.UserID) *event.Mentions { return &event.Mentions{UserIDs: list} }

func TestOutgoingMentions(t *testing.T) {
	c, _, _ := quoteClient(t, ":memory:")
	addMentionBridge(t, c)
	an, ba := pill("@zalo_8:test", "@Nguyễn Ân"), pill("@zalo_9:test", "@Ba")
	for _, tc := range []struct {
		name, body, html string
		mentions         *event.Mentions
		text             string
		want             []zalolib.Mention
	}{
		{"two people after an emoji", "👨‍👩‍👧 @Nguyễn Ân, @Ba ơi", "👨‍👩‍👧 " + an + ", " + ba + " ơi", users("@zalo_8:test", "@zalo_9:test"),
			"👨‍👩‍👧 @Nguyễn Ân, @Ba ơi", []zalolib.Mention{{Pos: 9, Len: 10, UID: "8"}, {Pos: 21, Len: 3, UID: "9"}}},
		{"label without @", "Ba hi", pill("@zalo_9:test", "Ba") + " hi", users("@zalo_9:test"), "@Ba hi", []zalolib.Mention{{Len: 3, UID: "9"}}},
		{"label is the Matrix ID", "x", pill("@zalo_9:test", "@zalo_9:test"), users("@zalo_9:test"), "@Ba", []zalolib.Mention{{Len: 3, UID: "9"}}},
		{"escaped name and line break", "x", "a &lt;b&gt;<br>" + pill("@zalo_9:test", "@B &amp; &lt;C&gt;"), nil, "a <b>\n@B & <C>", []zalolib.Mention{{Pos: 6, Len: 8, UID: "9"}}},
		{"named twice", "x", ba + " " + ba, users("@zalo_9:test"), "@Ba @Ba", []zalolib.Mention{{Len: 3, UID: "9"}}},
		{"unknown ghost beside a known one", "x", pill("@zalo_404:test", "@Gone") + " " + ba, nil, "@Gone @Ba", []zalolib.Mention{{Pos: 6, Len: 3, UID: "9"}}},
		{"unknown ghost", "@Gone **hi**", pill("@zalo_404:test", "@Gone") + " <b>hi</b>", users("@zalo_404:test"), "@Gone **hi**", nil},
		{"not a Zalo user", "@Pat hi", pill("@pat:other", "@Pat") + " hi", users("@pat:other"), "@Pat hi", nil},
		{"self", "@Me hi", pill("@zalo_9999:test", "@Me") + " hi", users("@zalo_9999:test"), "@Me hi", nil},
		{"link that mentions nobody", "@Ba hi", ba + " hi", &event.Mentions{}, "@Ba hi", nil},
		{"code", "@Ba", "<code>" + ba + "</code>", users("@zalo_9:test"), "@Ba", nil},
		{"typed name", "@Ba hi", "", users("@zalo_9:test"), "@Ba hi", nil},
		{"marks in the text", "x", "\uFDD0" + ba + "\uFDD1", nil, "@Ba", []zalolib.Mention{{Len: 3, UID: "9"}}},
		{"everyone", "ê 😀 @room!", "", &event.Mentions{Room: true}, "ê 😀 @All!", []zalolib.Mention{{Pos: 5, Len: 4, UID: "-1", Type: 1}}},
		{"everyone and one person", "x", ba + " @room", &event.Mentions{Room: true, UserIDs: []id.UserID{"@zalo_9:test"}}, "@Ba @All", []zalolib.Mention{{Len: 3, UID: "9"}, {Pos: 4, Len: 4, UID: "-1", Type: 1}}},
		{"only typed @room", "@room @All", "", &event.Mentions{}, "@room @All", nil},
		{"typed @room without mention data", "@room @All", "", nil, "@room @All", nil},
		{"room mention without the word", "me@room.vn @rooms", "", &event.Mentions{Room: true}, "me@room.vn @rooms", nil},
	} {
		text, got := c.outgoingMentions(t.Context(), mentionMessage(1, "g77", tc.body, tc.html, tc.mentions))
		if text != tc.text || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q %+v", tc.name, text, got)
		}
		// Every range must cover the name when read the way Zalo reads it.
		if spans := zalolib.MentionSpans(text, got); len(spans) != len(got) {
			t.Errorf("%s: unusable ranges %+v", tc.name, got)
		} else {
			for _, span := range spans {
				if text[span.Start] != '@' {
					t.Errorf("%s: %q", tc.name, text[span.Start:span.End])
				}
			}
		}
	}
	room := mentionMessage(1, "2002", "@room "+"@Ba", "@room "+ba, &event.Mentions{Room: true, UserIDs: []id.UserID{"@zalo_9:test"}})
	if text, got := c.outgoingMentions(t.Context(), room); text != "@room @Ba" || got != nil {
		t.Fatal("mention in a direct chat", text, got)
	}
}

func TestSendMentions(t *testing.T) {
	c, got, _ := quoteClient(t, ":memory:")
	addMentionBridge(t, c)
	ba := pill("@zalo_9:test", "@Ba")
	if _, err := canonicalMessageID(t.Context(), c.connector.delivery.db, string(c.login.ID), "g77", "8", "1766000000002", "900"); err != nil {
		t.Fatal(err)
	}
	quoted := mentionMessage(2, "g77", "@Ba yes", ba+" yes", users("@zalo_9:test"))
	quoted.ReplyTo = replyIn(2, "g77", "900", "8").ReplyTo
	for i, msg := range []*bridgev2.MatrixMessage{
		mentionMessage(1, "g77", "@Ba hi", ba+" hi", users("@zalo_9:test")), quoted,
		mentionMessage(3, "g77", "@Ba hi", "", nil),
		mentionMessage(4, "2002", "@Ba hi", ba+" hi", users("@zalo_9:test")),
		mentionMessage(5, "g77", "@room", "", &event.Mentions{Room: true}),
	} {
		if _, err := c.sendQueuedMessage(t.Context(), msg); err != nil {
			t.Fatal(i, err)
		}
	}
	const one = `[{"pos":0,"len":3,"uid":"9","type":0}]`
	for i, want := range []struct{ path, text, info string }{
		{"/api/group/mention", "@Ba hi", one},
		{"/api/group/quote", "@Ba yes", one},
		{"/api/group/sendmsg", "@Ba hi", ""},
		{"/api/message/sms", "@Ba hi", ""},
		{"/api/group/mention", "@All", `[{"pos":0,"len":4,"uid":"-1","type":1}]`},
	} {
		sent := (*got)[i]
		info, _ := sent.body["mentionInfo"].(string)
		if !strings.HasSuffix(sent.path, want.path) || sent.body["message"] != want.text || info != want.info {
			t.Errorf("%d: %+v", i, sent)
		}
		if want.path == "/api/group/mention" && (sent.body["grid"] != "77" || sent.body["language"] == nil || sent.body["visibility"] == nil || sent.body["clientId"] == nil || sent.body["imei"] != nil) {
			t.Errorf("%d: %+v", i, sent.body)
		}
	}
	if (*got)[1].body["qmsgOwner"] != "8" {
		t.Errorf("quote lost: %+v", (*got)[1].body)
	}
}

func TestMentionSurvivesRestart(t *testing.T) {
	file := t.TempDir() + "/outbox.db"
	c, got, fail := quoteClient(t, file)
	addMentionBridge(t, c)
	msg := mentionMessage(1, "g77", "😀 @Ba", "😀 "+pill("@zalo_9:test", "@Ba"), users("@zalo_9:test"))
	*fail = &net.OpError{Op: "dial", Err: errors.New("offline")}
	if _, err := c.sendQueuedMessage(t.Context(), msg); !errors.Is(err, errSendPending) {
		t.Fatal(err)
	}
	_ = c.connector.delivery.db.Close()
	c.connector.delivery = testDelivery(t, file)
	// The queued job must not depend on the ghost any more.
	c.login.Bridge = nil
	*fail = nil
	if _, err := c.sendQueuedMessage(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 1 || !strings.HasSuffix((*got)[0].path, "/api/group/mention") || (*got)[0].body["message"] != "😀 @Ba" || (*got)[0].body["mentionInfo"] != `[{"pos":3,"len":3,"uid":"9","type":0}]` {
		t.Fatalf("%+v", *got)
	}
}

func TestMentionEchoMatches(t *testing.T) {
	c, _, _ := quoteClient(t, ":memory:")
	addMentionBridge(t, c)
	// Beeper's body differs from the text that Zalo received.
	msg := mentionMessage(1, "g77", "Ba, @room", pill("@zalo_9:test", "Ba")+", @room", &event.Mentions{Room: true, UserIDs: []id.UserID{"@zalo_9:test"}})
	if _, err := c.sendQueuedMessage(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	s := c.connector.delivery
	var client string
	if err := s.db.QueryRow(t.Context(), "SELECT client_id FROM zalo_outbox").Scan(&client); err != nil {
		t.Fatal(err)
	}
	text, mentions := c.outgoingMentions(t.Context(), msg)
	// The confirmation was lost, so only the echo can settle the message.
	if _, err := s.db.Exec(t.Context(), "UPDATE zalo_outbox SET state='uncertain',remote_id='',body=$1,mentions=$2", text, encodeMentions(mentions)); err != nil {
		t.Fatal(err)
	}
	echo := zalolib.LiveMessage{Kind: zalolib.LiveKindText, IsGroup: true, FromSelf: true, SenderUID: "9999", ConversationID: "g77", MsgID: "7000", CliMsgID: client, TimestampMillis: time.Now().UnixMilli(), Text: "Ba, @room", Mentions: mentions}
	if ok, err := c.reconcileEcho(t.Context(), echo); err != nil || ok {
		t.Fatal("matched another text", err)
	}
	echo.Text = "@Ba, @All"
	if ok, err := c.reconcileEcho(t.Context(), echo); err != nil || !ok {
		t.Fatal("did not match its echo", err)
	}
}

func TestIncomingMentions(t *testing.T) {
	c, _, _ := newTestHistoryClient(t)
	addMentionBridge(t, c)
	for _, tc := range []struct {
		name       string
		msg        zalolib.LiveMessage
		html       string
		wantUsers  []id.UserID
		noMentions bool
	}{
		{name: "someone else, with HTML", msg: zalolib.LiveMessage{Text: "<b>😀 @A<i>&\nx", Mentions: []zalolib.Mention{{Pos: 6, Len: 6, UID: "8"}}},
			html: "&lt;b&gt;😀 " + pill("@zalo_8:test", "@A&lt;i&gt;&amp;") + "<br/>x", wantUsers: []id.UserID{"@zalo_8:test"}},
		{name: "this user", msg: zalolib.LiveMessage{Text: "@Me hi", Mentions: []zalolib.Mention{{Len: 3, UID: "9999"}}}, html: pill("@me:test", "@Me") + " hi", wantUsers: []id.UserID{"@me:test"}},
		{name: "this user as 0", msg: zalolib.LiveMessage{Text: "@Me", Mentions: []zalolib.Mention{{Len: 3, UID: "0"}}}, html: pill("@me:test", "@Me"), wantUsers: []id.UserID{"@me:test"}},
		{name: "everyone", msg: zalolib.LiveMessage{Text: "@All hi", Mentions: []zalolib.Mention{{Len: 4, UID: "-1", Type: 1}}}, wantUsers: []id.UserID{"@me:test"}},
		{name: "own message to everyone", msg: zalolib.LiveMessage{FromSelf: true, Text: "@All @Me", Mentions: []zalolib.Mention{{Len: 4, UID: "-1", Type: 1}, {Pos: 5, Len: 3, UID: "9999"}}}, html: "@All " + pill("@me:test", "@Me")},
		{name: "plain @All", msg: zalolib.LiveMessage{Text: "@All @Me"}, noMentions: true},
		{name: "bad offsets", msg: zalolib.LiveMessage{Text: "😀 @An", Mentions: []zalolib.Mention{{Pos: 1, Len: 3, UID: "8"}, {Pos: 3, Len: 90, UID: "8"}, {Pos: -4, Len: 3, UID: "9999"}}}, noMentions: true},
		{name: "bad user", msg: zalolib.LiveMessage{Text: "@An", Mentions: []zalolib.Mention{{Len: 3, UID: "a/b"}}}, noMentions: true},
	} {
		tc.msg.Kind = zalolib.LiveKindText
		converted := textPart(tc.msg.Text)
		c.renderLiveMentions(tc.msg, converted)
		content := converted.Parts[0].Content
		if content.Body != tc.msg.Text || content.FormattedBody != tc.html || (content.Mentions == nil) != tc.noMentions {
			t.Errorf("%s: %+v", tc.name, content)
		} else if !tc.noMentions && (content.Mentions.Room || !slices.Equal(content.Mentions.UserIDs, tc.wantUsers)) {
			t.Errorf("%s: %+v", tc.name, content.Mentions)
		}
	}
	// A caption whose text no longer fits the offsets stays plain.
	photo := textPart("@An look")
	photo.Parts[0].Content.MsgType = event.MsgImage
	c.renderLiveMentions(zalolib.LiveMessage{Kind: zalolib.LiveKindPhoto, Mentions: []zalolib.Mention{{Pos: 1, Len: 3, UID: "8"}}}, photo)
	if photo.Parts[0].Content.FormattedBody != "" {
		t.Error("linked the wrong part of a caption")
	}
	c.renderLiveMentions(zalolib.LiveMessage{Kind: zalolib.LiveKindPhoto, Mentions: []zalolib.Mention{{Len: 3, UID: "8"}}}, photo)
	if photo.Parts[0].Content.FormattedBody != pill("@zalo_8:test", "@An")+" look" {
		t.Error(photo.Parts[0].Content.FormattedBody)
	}
	// A quote whose original is unknown is added to both forms of the text.
	reply := textPart("@An hi")
	c.renderLiveMentions(zalolib.LiveMessage{Kind: zalolib.LiveKindText, Mentions: []zalolib.Mention{{Len: 3, UID: "8"}}}, reply)
	showQuoteText(reply, "a<b")
	if content := reply.Parts[0].Content; content.Body != "> a<b\n\n@An hi" || content.FormattedBody != "<blockquote>a&lt;b</blockquote>"+pill("@zalo_8:test", "@An")+" hi" {
		t.Errorf("%+v", content)
	}
	c.login.Bridge = nil
	c.renderLiveMentions(zalolib.LiveMessage{Kind: zalolib.LiveKindText, Mentions: []zalolib.Mention{{Len: 3, UID: "8"}}}, textPart("@An"))
}

func TestInboxKeepsMentions(t *testing.T) {
	s := testDelivery(t, ":memory:")
	base := zalolib.LiveMessage{ConversationID: "g1", SenderUID: "2", MsgID: "1", Kind: zalolib.LiveKindText, Text: "old"}
	if _, err := s.save(t.Context(), "a", []zalolib.LiveMessage{base}, nil, 0); err != nil {
		t.Fatal(err)
	}
	base.MsgID, base.Text, base.Mentions = "2", "@An", []zalolib.Mention{{Len: 3, UID: "8"}}
	if _, err := s.save(t.Context(), "a", []zalolib.LiveMessage{base}, nil, 0); err != nil {
		t.Fatal(err)
	}
	if due, err := s.due(t.Context(), "a", 0); err != nil || len(due) != 1 || !slices.Equal(due[0].Mentions, base.Mentions) {
		t.Fatalf("%+v %v", due, err)
	}
}

func TestHistoryMentions(t *testing.T) {
	c, store, _ := newTestHistoryClient(t)
	addMentionBridge(t, c)
	ctx := t.Context()
	row := phonesync.SyncedMessage{ThreadID: "g77", IsGroup: true, MsgID: "1", SenderID: "8", Timestamp: 1000, Kind: "text", Text: "@Me @Ba @All"}
	bad := phonesync.SyncedMessage{ThreadID: "g77", IsGroup: true, MsgID: "2", SenderID: "8", Timestamp: 2000, Kind: "text", Text: "short"}
	if _, err := store.Insert(ctx, "9999", []phonesync.SyncedMessage{row, bad}); err != nil {
		t.Fatal(err)
	}
	// An earlier build stored these rows without their mentions.
	row.Mentions = []zalolib.Mention{{Len: 3, UID: "9999"}, {Pos: 4, Len: 3, UID: "9"}, {Pos: 8, Len: 4, UID: "-1", Type: 1}}
	bad.Mentions = []zalolib.Mention{{Pos: 3, Len: 30, UID: "9"}}
	edited := row
	edited.Text, edited.Mentions = "another text", []zalolib.Mention{{Len: 1, UID: "9"}}
	if _, err := store.Insert(ctx, "9999", []phonesync.SyncedMessage{edited, row, bad}); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Newer(ctx, "9999", "g77", 0, 10)
	if err != nil || len(rows) != 2 || rows[0].Mentions != encodeMentions(row.Mentions) {
		t.Fatalf("%+v %v", rows, err)
	}
	for i, html := range []string{pill("@me:test", "@Me") + " " + pill("@zalo_9:test", "@Ba") + " @All", ""} {
		msg, err := c.historyBackfillMessage(ctx, &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "g77", Receiver: "9999"}}}, rows[i], &historyPage{})
		if err != nil {
			t.Fatal(err)
		}
		content := msg.Parts[0].Content
		if content.Body != rows[i].Text || content.FormattedBody != html {
			t.Errorf("%d: %+v", i, content)
		}
		if (content.Mentions != nil) != (html != "") || (content.Mentions != nil && (content.Mentions.Room || len(content.Mentions.UserIDs) > 0)) {
			t.Error("imported history would notify")
		}
	}
}

// The tables as the previous build creates them, with quotes but no mentions.
func TestUpgradeAddsMentions(t *testing.T) {
	db, err := dbutil.NewWithDialect(":memory:", "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	outbox := strings.Replace(outboxSchema, " mentions TEXT NOT NULL DEFAULT '',", "", 1)
	history := strings.Replace(historySchema, "	mentions       TEXT    NOT NULL DEFAULT '',\n", "", 1)
	if outbox == outboxSchema || history == historySchema {
		t.Fatal("schema changed")
	}
	for _, query := range []string{outbox, history,
		"INSERT INTO zalo_outbox(login_id,mxid,chat,room,sender,txn,client_id,kind,body,state,quote) VALUES ('a','$1','g2','r','s','t',7,'m.text','x','queued','{}')",
		"INSERT INTO zalo_phone_history(login_id,chat_id,msg_id,sender_id,from_self,ts,kind,text,media_url,file_name,reply_to) VALUES ('a','g2','5','8',false,1000,'text','hi','','','4')",
	} {
		if _, err = db.Exec(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		s, err := newDeliveryStore(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		h, err := newHistoryStore(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		if page, err := s.pendingPage(t.Context(), "a", 0, 100); err != nil || len(page) != 1 || page[0].quote != "{}" || page[0].mentions != "" || page[0].body != "x" {
			t.Fatal(page, err)
		}
		if rows, err := h.Newer(t.Context(), "a", "g2", 0, 10); err != nil || len(rows) != 1 || rows[0].ReplyTo != "4" || rows[0].Mentions != "" {
			t.Fatal(rows, err)
		}
	}
}

func TestGroupRoomMentionPowerLevel(t *testing.T) {
	c, _, _ := newTestHistoryClient(t)
	info, err := c.groupChatInfo(RemoteChat{ID: "g77", Kind: ChatKindGroup, Title: "x"})
	if err != nil || info.Members.PowerLevels == nil || info.Members.PowerLevels.RoomMention == nil || *info.Members.PowerLevels.RoomMention != 0 {
		t.Fatalf("%+v %v", info, err)
	}
}

func TestDecodeMentions(t *testing.T) {
	want := []zalolib.Mention{{Pos: 1, Len: 2, UID: "3"}}
	if got := decodeMentions(encodeMentions(want)); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if decodeMentions("{") != nil || decodeMentions("") != nil || encodeMentions(nil) != "" || !json.Valid([]byte(encodeMentions(want))) {
		t.Fatal("bad encoding")
	}
}
