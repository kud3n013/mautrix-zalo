// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type reactionRequest struct {
	path string
	body map[string]any
	list []map[string]any
}

func reactionClient(t *testing.T, replies ...string) (*ZaloClient, *[]reactionRequest) {
	t.Helper()
	c, _, _ := newTestHistoryClient(t)
	s := outboundSession()
	s.meta.ServiceMap.Reaction = []string{"https://reaction.chat.zalo.me"}
	var got []reactionRequest
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		u, err := url.Parse(r.URL)
		if err != nil || u.Host != "reaction.chat.zalo.me" || r.Method != "POST" {
			t.Fatalf("wrong reaction endpoint %s", r.URL)
		}
		form, err := url.ParseQuery(string(r.Body))
		if err != nil {
			t.Fatal(err)
		}
		plain, err := zalolib.DecodeAES(s.secret, form.Get("params"))
		if err != nil {
			t.Fatal(err)
		}
		req := reactionRequest{path: u.Path}
		var wire struct {
			List []struct {
				Message  string `json:"message"`
				ClientID int64  `json:"clientId"`
			} `json:"react_list"`
		}
		if json.Unmarshal([]byte(plain), &req.body) != nil || json.Unmarshal([]byte(plain), &wire) != nil {
			t.Fatal("request is not JSON with numeric client ids")
		}
		for _, entry := range wire.List {
			var message map[string]any
			if json.Unmarshal([]byte(entry.Message), &message) != nil || entry.ClientID == 0 {
				t.Fatal("bad react_list entry")
			}
			req.list = append(req.list, message)
		}
		got = append(got, req)
		reply := `{"error_code":0,"data":{}}`
		if len(got) <= len(replies) {
			reply = replies[len(got)-1]
		}
		return outboundReply(t, s, reply), nil
	}
	c.session = s
	c.connector.delivery = testDelivery(t, t.TempDir()+"/reactions.db")
	return c, &got
}

func reactTo(t *testing.T, c *ZaloClient, chat, message, emoji string) error {
	t.Helper()
	msg := &bridgev2.MatrixReaction{TargetMessage: &database.Message{ID: networkid.MessageID(chat + "/" + message)}}
	msg.Portal = &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: networkid.PortalID(chat)}}}
	msg.Content = &event.ReactionEventContent{RelatesTo: event.RelatesTo{Key: emoji}}
	pre, err := c.PreHandleMatrixReaction(t.Context(), msg)
	if err != nil {
		return err
	}
	if pre.SenderID != c.remoteUserID || pre.EmojiID == "" || pre.MaxReactions != 0 {
		t.Fatalf("%+v", pre)
	}
	msg.PreHandleResp = &pre
	_, err = c.HandleMatrixReaction(t.Context(), msg)
	return err
}

func TestSendReactionRequests(t *testing.T) {
	c, got := reactionClient(t)
	login := string(c.login.ID)
	for _, a := range [][4]string{{"2002", "2002", "1766000000001", "555"}, {"g77", "8", "1766000000002", "900"}, {"2002", "2002", "1766000000003", "1766000000003"}} {
		if _, err := canonicalMessageID(t.Context(), c.connector.delivery.db, login, a[0], a[1], a[2], a[3]); err != nil {
			t.Fatal(err)
		}
	}
	if err := reactTo(t, c, "2002", "555", "👍🏽"); err != nil {
		t.Fatal(err)
	}
	first := (*got)[0]
	want := map[string]any{"rIcon": "/-strong", "rType": 3.0, "source": 6.0, "rMsg": []any{map[string]any{"gMsgID": "555", "cMsgID": 1766000000001.0, "msgType": 1.0}}}
	if first.path != "/api/message/reaction" || first.body["toid"] != "2002" || first.body["grid"] != nil || len(first.list) != 1 || !reflect.DeepEqual(first.list[0], want) {
		t.Fatalf("%+v", first)
	}
	// Another reaction is added next to the first one.
	if err := reactTo(t, c, "g77", "900", "❤️"); err != nil {
		t.Fatal(err)
	}
	second := (*got)[1]
	if second.path != "/api/group/reaction" || second.body["grid"] != "77" || second.body["toid"] != nil || second.body["imei"] == nil || len(second.list) != 1 || second.list[0]["rIcon"] != "/-heart" {
		t.Fatalf("%+v", second)
	}
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "2002"}}}
	// Zalo clears everything at once, so the kept reaction follows in order.
	stored := []*database.Reaction{{EmojiID: ":>"}, {EmojiID: "/-heart"}, {EmojiID: "/-strong"}}
	if err := c.sendReactions(t.Context(), portal, "2002/client:4:2002:1766000000003", removeReaction(stored, "/-heart")); err != nil {
		t.Fatal(err)
	}
	third := (*got)[2]
	target := third.list[0]["rMsg"].([]any)[0].(map[string]any)
	if len(third.list) != 3 || third.list[0]["rType"] != -1.0 || third.list[0]["rIcon"] != "" || third.list[1]["rIcon"] != "/-strong" || third.list[2]["rIcon"] != ":>" || target["gMsgID"] != "" || target["cMsgID"] != 1766000000003.0 {
		t.Fatalf("%+v", third)
	}
}

func TestSendReactionRefusals(t *testing.T) {
	c, got := reactionClient(t)
	if err := reactTo(t, c, "2002", "555", "🎉"); !errors.Is(err, errReactionUnsupported) {
		t.Fatal(err)
	}
	if err := reactTo(t, c, "2002", "555", "👍"); !errors.Is(err, errReactionNoTarget) {
		t.Fatal(err)
	}
	if len(*got) != 0 {
		t.Fatal("sent a reaction that Zalo could not match")
	}
	// Own messages can be reacted to before their echo arrives.
	if _, err := c.connector.delivery.db.Exec(t.Context(), `INSERT INTO zalo_outbox(login_id,mxid,chat,room,sender,txn,client_id,kind,body,state,remote_id)
 VALUES ($1,'$e','2002','!r','@u','',1766000000009,'m.text','','done','556')`, string(c.login.ID)); err != nil {
		t.Fatal(err)
	}
	if err := reactTo(t, c, "2002", "556", "👍"); err != nil || len(*got) != 1 {
		t.Fatal(err)
	}
}

func TestSendReactionRetriesOnlyBusy(t *testing.T) {
	old := reactionRetryDelay
	reactionRetryDelay = time.Millisecond
	defer func() { reactionRetryDelay = old }()
	busy, denied := `{"error_code":112,"error_message":"busy"}`, `{"error_code":-69,"error_message":"no"}`
	for _, tc := range []struct {
		replies []string
		calls   int
		ok      bool
	}{{[]string{busy}, 2, true}, {[]string{busy, busy, busy}, 2, false}, {[]string{denied}, 1, false}} {
		c, got := reactionClient(t, tc.replies...)
		if _, err := canonicalMessageID(t.Context(), c.connector.delivery.db, string(c.login.ID), "2002", "2002", "17", "555"); err != nil {
			t.Fatal(err)
		}
		err := reactTo(t, c, "2002", "555", "👍")
		if (err == nil) != tc.ok || len(*got) != tc.calls {
			t.Fatalf("%v: %d calls, %v", tc.replies, len(*got), err)
		}
		if remembered := len(c.sentReactions.ids) == 1; remembered != tc.ok {
			t.Fatal("a failed reaction must not hide a later echo")
		}
	}
}

func reactionEventFor(id, target, client string, ts int64) zalolib.LiveMessage {
	return zalolib.LiveMessage{ConversationID: "2002", SenderUID: "2002", MsgID: zalolib.ReactionIDPrefix + id, CliMsgID: client, Kind: zalolib.LiveKindReaction, TimestampMillis: ts,
		Reaction: &zalolib.LiveReaction{Icon: "/-strong", Type: 3, Emoji: "👍", Targets: []zalolib.ReactionTarget{{MsgID: target}}}}
}

func TestReactionInboxBaselineAndReplay(t *testing.T) {
	c, _ := reactionClient(t)
	ctx, s, login := t.Context(), c.connector.delivery, string(c.login.ID)
	if err := c.saveReactions(ctx, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	page := []zalolib.LiveMessage{reactionEventFor("1", "555", "", now-86400000), reactionEventFor("2", "555", "", now+5)}
	for range 2 {
		if err := c.saveReactions(ctx, page); err != nil {
			t.Fatal(err)
		}
		due, err := s.due(ctx, login, now)
		if err != nil || len(due) != 1 || due[0].ID() != "reaction:2" {
			t.Fatalf("%+v %v", due, err)
		}
	}
	if err := s.complete(ctx, login, page[1]); err != nil {
		t.Fatal(err)
	}
	if err := c.saveReactions(ctx, page); err != nil {
		t.Fatal(err)
	}
	if due, err := s.due(ctx, login, now); err != nil || len(due) != 0 {
		t.Fatal("replayed a delivered reaction", err)
	}
}

func TestIncomingReactionTargets(t *testing.T) {
	c, _ := reactionClient(t)
	ctx, login := t.Context(), string(c.login.ID)
	db, err := dbutil.NewWithDialect(t.TempDir()+"/bridge.db", "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	br := bridgev2.NewBridge("test", db, zerolog.Nop(), nil, &retryMatrix{bot: &faultDownload{}}, c.connector, func(*bridgev2.Bridge) bridgev2.CommandProcessor { return nil })
	br.Config.SplitPortals = true
	br.BackgroundCtx = ctx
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
	if err = br.DB.Portal.Insert(ctx, &database.Portal{BridgeID: "test", PortalKey: key, MXID: "!r:test"}); err != nil {
		t.Fatal(err)
	}
	// 41 is stored under its provisional id, then learns its server id.
	provisional, err := canonicalMessageID(ctx, db, login, "2002", "2002", "41", "41")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = canonicalMessageID(ctx, db, login, "2002", "2002", "41", "700"); err != nil {
		t.Fatal(err)
	}
	for _, a := range [][3]string{{"2002", "42", "555"}, {"2002", "43", "601"}, {"9999", "43", "602"}} {
		if _, err = canonicalMessageID(ctx, db, login, "2002", a[0], a[1], a[2]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = br.GetGhostByID(ctx, "2002"); err != nil {
		t.Fatal(err)
	}
	for i, mid := range []string{"555", provisional, "601", "602"} {
		if err = br.DB.Message.Insert(ctx, &database.Message{BridgeID: "test", ID: networkid.MessageID("2002/" + mid), MXID: id.EventID("$" + string(rune('a'+i))), Room: key, SenderID: "2002", SenderMXID: "@g:test", Timestamp: time.UnixMilli(1)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		target zalolib.ReactionTarget
		want   string
	}{
		{zalolib.ReactionTarget{MsgID: "555"}, "2002/555"},
		{zalolib.ReactionTarget{MsgID: "700", CliMsgID: "41"}, "2002/" + provisional},
		{zalolib.ReactionTarget{CliMsgID: "42"}, "2002/555"},
		{zalolib.ReactionTarget{CliMsgID: "43"}, ""}, // two senders share this id
		{zalolib.ReactionTarget{MsgID: "999"}, ""},
	} {
		if got, err := c.bridgedReactionTarget(ctx, key, tc.target); err != nil || string(got) != tc.want {
			t.Fatalf("%+v = %q %v, want %q", tc.target, got, err, tc.want)
		}
	}
	now := time.Now().UnixMilli()
	if err = c.dispatchReaction(ctx, reactionEventFor("1", "999", "", now)); !errors.Is(err, errReactionTargetPending) {
		t.Fatal("reaction was dropped before its message arrived", err)
	}
	if err = c.dispatchReaction(ctx, reactionEventFor("2", "999", "", now-3600000)); err != nil {
		t.Fatal("reaction to an unknown message retries forever", err)
	}
	echo := reactionEventFor("3", "999", "88", now)
	echo.FromSelf = true
	c.sentReactions.add("88")
	if err = c.dispatchReaction(ctx, echo); err != nil {
		t.Fatal("own echo was not recognized", err)
	}
	if !strings.HasPrefix(echo.ID(), zalolib.ReactionIDPrefix) {
		t.Fatal(echo.ID())
	}
}

func TestUpgradeReactionsKeepsOneRowPerEmoji(t *testing.T) {
	db, err := dbutil.NewWithDialect(t.TempDir()+"/up.db", "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	db.RawDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	c, _, _ := newTestHistoryClient(t)
	br := bridgev2.NewBridge("test", db, zerolog.Nop(), nil, &retryMatrix{bot: &faultDownload{}}, c.connector, func(*bridgev2.Bridge) bridgev2.CommandProcessor { return nil })
	ctx := t.Context()
	if err = br.DB.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	key := networkid.PortalKey{ID: "2002", Receiver: "9999"}
	if err = br.DB.Portal.Insert(ctx, &database.Portal{BridgeID: "test", PortalKey: key, MXID: "!r:test"}); err != nil {
		t.Fatal(err)
	}
	if _, err = br.GetGhostByID(ctx, "2002"); err != nil {
		t.Fatal(err)
	}
	if err = br.DB.Message.Insert(ctx, &database.Message{BridgeID: "test", ID: "2002/5", MXID: "$m", Room: key, SenderID: "2002", SenderMXID: "@g:test", Timestamp: time.UnixMilli(1)}); err != nil {
		t.Fatal(err)
	}
	if err = br.DB.Reaction.Upsert(ctx, &database.Reaction{BridgeID: "test", Room: key, MessageID: "2002/5", SenderID: "2002", SenderMXID: "@g:test", MXID: "$r", Emoji: "❤️", Timestamp: time.UnixMilli(2)}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = upgradeReactions(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	all, err := br.DB.Reaction.GetAllToMessageBySender(ctx, "9999", "2002/5", "2002")
	if err != nil || len(all) != 1 || all[0].EmojiID != "/-heart" || all[0].Emoji != "" || all[0].MXID != "$r" {
		t.Fatalf("%+v %v", all, err)
	}
}
