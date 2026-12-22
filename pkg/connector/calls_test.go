// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// The controls below have the shape that Zalo's web client, ctdozlite and
// zalo-for-linux read. All ids and names are made up.

const testMediaUID = "111"

func voip(act string, data any) any {
	raw, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	var ctrl map[string]any
	item, _ := json.Marshal(map[string]any{"actionId": "100", "content": map[string]any{"act_type": "voip", "act": act, "data": string(raw)}})
	if err = decodeJSON(item, &ctrl); err != nil {
		panic(err)
	}
	return ctrl
}

func directRing(callID int, callType any, age time.Duration) map[string]any {
	extend, _ := json.Marshal(map[string]any{"callType": callType, "serverAddr": []any{}})
	params, _ := json.Marshal(map[string]any{"Dname": "An", "extendData": string(extend), "sessId": "s"})
	return map[string]any{"callId": callID, "uidN": "2002", "uidFrom": "222", "uidTo": testMediaUID,
		"ts": time.Now().Add(-age).UnixMilli(), "params": string(params)}
}

func groupRing(callID int, callType any) map[string]any {
	return map[string]any{"id": callID, "groupId": 77, "groupNoiseId": "42", "hostCall": 222, "receiverId": 111, "callType": callType, "groupName": "Team",
		"ts":          fmt.Sprint(time.Now().UnixMilli()),
		"callSetting": map[string]any{"session": "s"},
		"partnerInfo": []any{map[string]any{"userId": 222, "name": "Bao\nTran"}}}
}

func with(data map[string]any, key string, value any) map[string]any {
	if value == nil {
		delete(data, key)
	} else {
		data[key] = value
	}
	return data
}

// signal handles one socket frame of controls.
func (b *recallBridge) signal(controls ...any) {
	b.t.Helper()
	for _, sig := range b.callMessages(601, controls, testMediaUID, time.Now()) {
		b.postCall(b.t.Context(), sig)
	}
}

func (b *recallBridge) wantAlerts(want ...string) {
	b.t.Helper()
	var got []string
	for _, s := range b.matrix.sent {
		got = append(got, s.body)
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		b.t.Fatalf("alerts = %q, want %q", got, want)
	}
}

// pushes counts messages that notify, so not the receipts.
func (b *recallBridge) pushes() (n int) {
	for _, s := range b.matrix.sent {
		if s.content.MsgType == event.MsgText {
			n++
		}
	}
	return
}

func TestIncomingCallAlerts(t *testing.T) {
	for _, tc := range []struct {
		act, body, as string
		data          map[string]any
	}{
		{"request", "Incoming voice call. Answer it in the Zalo app.", "@zalo_2002:test", directRing(7001, 0, 0)},
		{"request", "Incoming video call. Answer it in the Zalo app.", "@zalo_2002:test", directRing(7001, 1, 0)},
		{"request", "Incoming call. Answer it in the Zalo app.", "@zalo_2002:test", directRing(7001, 9, 0)},
		{"group_request", "Incoming voice call from Bao Tran. Answer it in the Zalo app.", "@bot:test", groupRing(7001, 0)},
		{"group_request", "Incoming video call. Answer it in the Zalo app.", "@bot:test", with(groupRing(7001, 1), "partnerInfo", nil)},
	} {
		b := newRecallBridge(t)
		b.signal(voip(tc.act, tc.data))
		b.wantAlerts(tc.body)
		sent := b.matrix.sent[0]
		if string(sent.as) != tc.as {
			t.Errorf("%s: sent as %s, want %s", tc.body, sent.as, tc.as)
		}
		// A notice would not push.
		if sent.content.MsgType != event.MsgText {
			t.Errorf("%s: msgtype %s", tc.body, sent.content.MsgType)
		}
		// It would hide the text behind a button that can't open Zalo.
		if sent.content.BeeperActionMessage != nil {
			t.Errorf("%s: sent as a call action", tc.body)
		}
	}
}

func TestCallAlertsOnce(t *testing.T) {
	for act, data := range map[string]map[string]any{"request": directRing(7001, 0, 0), "group_request": groupRing(7001, 0)} {
		b := newRecallBridge(t)
		b.signal(voip(act, data), voip(act, data))
		b.signal(voip(act, data))
		// A restart forgets the tracker and gets the same page again.
		b.calls = callTracker{}
		b.open()
		b.signal(voip(act, data))
		if len(b.matrix.sent) != 1 {
			t.Fatalf("%s: %d alerts for one call", act, len(b.matrix.sent))
		}
		next := directRing(7002, 0, 0)
		if act == "group_request" {
			next = groupRing(7002, 0)
		}
		b.signal(voip(act, next))
		if len(b.matrix.sent) != 2 {
			t.Fatalf("%s: a second call did not alert", act)
		}
	}
}

func TestCallsThatDoNotAlert(t *testing.T) {
	stub := map[string]any{"callId": 7001, "uidN": "2002", "uidFrom": "222", "status": 5, "ts": time.Now().UnixMilli()}
	for name, ctrl := range map[string]any{
		"stale":               voip("request", directRing(7001, 0, 61*time.Second)),
		"no timestamp":        voip("request", with(directRing(7001, 0, 0), "ts", nil)),
		"no call id":          voip("request", with(directRing(7001, 0, 0), "callId", nil)),
		"zero call id":        voip("request", with(directRing(7001, 0, 0), "callId", 0)),
		"no caller":           voip("request", with(directRing(7001, 0, 0), "uidN", "0")),
		"caller is not an id": voip("request", with(directRing(7001, 0, 0), "uidN", "a/b")),
		"own call":            voip("request", with(directRing(7001, 0, 0), "uidN", "9999")),
		"own call, media id":  voip("request", with(directRing(7001, 0, 0), "uidFrom", testMediaUID)),
		"own group call":      voip("group_request", with(groupRing(7001, 0), "hostCall", 111)),
		"group not bridged":   voip("group_request", with(groupRing(7001, 0), "groupNoiseId", "43")),
		"only the short id":   voip("group_request", with(groupRing(7001, 0), "groupNoiseId", nil)),
		"no group":            voip("group_request", with(with(groupRing(7001, 0), "groupNoiseId", nil), "groupId", nil)),
		"stub":                voip("answer", stub),
		"ringing elsewhere":   voip("ring_ring", stub),
		"unknown act":         voip("requested", directRing(7001, 0, 0)),
		"no data":             voip("request", nil),
		"not a call":          map[string]any{"content": map[string]any{"act_type": "typing", "act": "request"}},
		"not an object":       "x",
	} {
		b := newRecallBridge(t)
		b.signal(ctrl)
		if len(b.matrix.sent) != 0 {
			t.Errorf("%s: alerted %q", name, b.matrix.sent[0].body)
		}
		if n := b.count("SELECT COUNT(*) FROM portal"); n != 2 {
			t.Errorf("%s: %d portals", name, n)
		}
	}

	off := false
	b := newRecallBridge(t)
	b.connector.Config.CallStartNotices = &off
	b.signal(voip("request", directRing(7001, 0, 0)))
	b.wantAlerts()
}

func TestFinishedCallDoesNotAlert(t *testing.T) {
	direct := func() any { return voip("request", directRing(7001, 0, 0)) }
	group := func() any { return voip("group_request", groupRing(7001, 0)) }
	member := func(act string, from any, status any) any {
		return voip(act, map[string]any{"id": 7001, "fromId": from, "status": status})
	}
	for name, tc := range map[string]struct {
		ring, end any
		over      bool
	}{
		"cancelled":               {direct(), voip("cancel", map[string]any{"callId": 7001}), true},
		"ended":                   {direct(), voip("end_call", map[string]any{"callId": "7001"}), true},
		"answered elsewhere":      {direct(), voip("answer", map[string]any{"callId": 7001, "status": 0}), true},
		"declined elsewhere":      {direct(), voip("answer", map[string]any{"callId": 7001, "params": `{"status":3}`}), true},
		"phone starts to ring":    {direct(), voip("answer", map[string]any{"callId": 7001, "status": 5}), false},
		"another call ends":       {direct(), voip("cancel", map[string]any{"callId": 7002}), false},
		"group call, same id":     {direct(), member("group_cancel", 0, nil), false},
		"host cancels":            {group(), member("group_cancel", 222, nil), true},
		"server ends":             {group(), member("group_end_call", 0, nil), true},
		"declined here":           {group(), member("group_end_call", 111, nil), true},
		"member leaves":           {group(), member("group_end_call", 333, nil), false},
		"group answered here":     {group(), member("group_answer", 111, 0), true},
		"member answers":          {group(), member("group_answer", 333, 0), false},
		"group phone rings":       {group(), member("group_answer", 111, 5), false},
		"group phone rings, new":  {group(), voip("group_answer", map[string]any{"id": 7001, "fromId": 111, "status": 0, "extraData": `{"status":5}`}), false},
		"host answers his own":    {group(), member("group_answer", 222, 0), false},
		"direct call, same id":    {group(), voip("cancel", map[string]any{"callId": 7001}), false},
		"end without a call id":   {direct(), voip("cancel", map[string]any{}), false},
		"group end without an id": {group(), voip("group_cancel", map[string]any{"fromId": 0}), false},
	} {
		want := 1
		if tc.over {
			want = 0
		}
		b := newRecallBridge(t)
		// One replayed page with both, in the order they happened.
		b.signal(tc.ring, tc.end)
		if b.pushes() != want {
			t.Errorf("%s: same page: %d alerts, want %d", name, b.pushes(), want)
		}
		b = newRecallBridge(t)
		b.signal(tc.end)
		b.signal(tc.ring)
		if b.pushes() != want {
			t.Errorf("%s: late ring: %d alerts, want %d", name, b.pushes(), want)
		}
	}
}

// A chat can be busy with an import between the signal and the message.
func TestCallAlertIsCheckedAgainWhenSent(t *testing.T) {
	b := newRecallBridge(t)
	ringing := b.callMessages(601, []any{voip("request", directRing(7001, 0, 0))}, testMediaUID, time.Now())
	if len(ringing) != 1 {
		t.Fatalf("ringing = %+v", ringing)
	}
	b.signal(voip("cancel", map[string]any{"callId": 7001}))
	b.postCall(t.Context(), ringing[0])
	b.wantAlerts()

	ringing = b.callMessages(601, []any{voip("request", directRing(7002, 0, 0))}, testMediaUID, time.Now())
	ringing[0].TimestampMillis -= 2 * callAlertMaxAge.Milliseconds()
	b.postCall(t.Context(), ringing[0])
	b.wantAlerts()
}

func TestCallTrackerForgets(t *testing.T) {
	var tracker callTracker
	now := time.Now()
	over := func(id string) zalolib.CallSignal { return zalolib.CallSignal{OverKeys: []string{"d/" + id}} }
	tracker.end(over("1"), now)
	tracker.end(over("2"), now.Add(callOverKeep+time.Second))
	if tracker.isOver(over("1")) || !tracker.isOver(over("2")) {
		t.Fatalf("over = %v", tracker.over)
	}
}

// The log entry arrives as a normal message after the call. It is its own
// line, and a notice, so one call pushes once.
func TestCallLogFollowsAlert(t *testing.T) {
	b := newRecallBridge(t)
	b.signal(voip("request", directRing(7001, 0, 0)))
	b.signal(voip("cancel", map[string]any{"callId": 7001}))
	b.receive(zalolib.LiveMessage{ConversationID: "2002", SenderUID: "2002", MsgID: "8001", CliMsgID: "81", Kind: zalolib.LiveKindCall,
		TimestampMillis: time.Now().UnixMilli(), Notice: &zalolib.LiveNotice{Action: zalolib.ActionMissCall, CallType: zalolib.CallTypeVoice}})
	b.wantAlerts("Incoming voice call. Answer it in the Zalo app.", "📞 Missed voice call")
	if log := b.matrix.sent[1]; log.content.MsgType != event.MsgNotice || log.content.RelatesTo != nil {
		t.Fatalf("log entry = %+v", log.content)
	}
}

func TestCallMediaUID(t *testing.T) {
	for sek, want := range map[string]string{"a.111.b.c": "111", "a.111": "", "": ""} {
		if got := callMediaUID(sek); got != want {
			t.Errorf("callMediaUID(%q) = %q, want %q", sek, got, want)
		}
	}
}

// Zalo sends no log entry for a group call, so the bridge writes the receipt.
// The first three ends have the shape of real calls.
func TestGroupCallReceipt(t *testing.T) {
	const alert = "Incoming video call from Bao Tran. Answer it in the Zalo app."
	for name, tc := range map[string]struct {
		act  string
		end  map[string]any
		want string
	}{
		"caller hangs up":    {"group_cancel", map[string]any{"id": 7001, "hostCall": 222, "userId": 222, "receiverId": 111, "status": 3}, "📞 Missed video call from Bao Tran"},
		"answered on phone":  {"group_end_call", map[string]any{"id": 7001, "hostCall": 222, "fromId": 111, "userId": 111, "status": 0, "reason": 1}, "📞 Video call from Bao Tran"},
		"declined, call end": {"group_end_call", map[string]any{"id": 7001, "hostCall": 222, "fromId": 111, "userId": 111, "status": 0, "reason": 2}, "📞 Declined video call from Bao Tran"},
		"caller ends":        {"group_end_call", map[string]any{"id": 7001, "hostCall": 222, "fromId": 222, "receiverId": 111, "status": 0}, "📞 Missed video call from Bao Tran"},
		"server ends":        {"group_end_call", map[string]any{"id": 7001, "fromId": 0}, "📞 Missed video call from Bao Tran"},
		"declined on phone":  {"group_answer", map[string]any{"id": 7001, "fromId": 111, "status": 3}, "📞 Declined video call from Bao Tran"},
		"handled, unknown":   {"group_end_call", map[string]any{"id": 7001, "fromId": 111, "reason": 9}, "📞 Video call from Bao Tran"},
		"member leaves":      {"group_end_call", map[string]any{"id": 7001, "fromId": 333, "receiverId": 111}, ""},
		"member leaves, new": {"group_end_call", map[string]any{"id": 7001, "userId": 333, "receiverId": 111}, ""},
		"another call":       {"group_cancel", map[string]any{"id": 7002, "userId": 222}, ""},
	} {
		want := []string{alert}
		if tc.want != "" {
			want = append(want, tc.want)
		}
		b := newRecallBridge(t)
		b.signal(voip("group_request", groupRing(7001, 1)))
		b.signal(voip(tc.act, tc.end))
		b.signal(voip(tc.act, tc.end))
		t.Log(name)
		b.wantAlerts(want...)
		if tc.want == "" {
			continue
		}
		// Like the log entry of a direct call, it does not push.
		if got := b.matrix.sent[1]; got.content.MsgType != event.MsgNotice || got.as != "@bot:test" {
			t.Errorf("%s: sent %s as %s", name, got.content.MsgType, got.as)
		}
		// The caller ends the call later, and a restart replays all of it.
		later := voip("group_end_call", map[string]any{"id": 7001, "fromId": 222, "receiverId": 111})
		b.signal(later)
		b.calls = callTracker{}
		b.open()
		b.signal(voip("group_request", groupRing(7001, 1)), voip(tc.act, tc.end), later)
		b.wantAlerts(want...)
	}
}

func TestGroupCallReceiptWithoutAlert(t *testing.T) {
	hangUp := voip("group_cancel", map[string]any{"id": 7001, "userId": 222, "receiverId": 111})
	off := false
	b := newRecallBridge(t)
	b.connector.Config.CallStartNotices = &off
	b.signal(voip("group_request", groupRing(7001, 0)))
	b.signal(hangUp)
	b.wantAlerts("📞 Missed voice call from Bao Tran")

	old := time.Now().Add(-callOverKeep - time.Minute).UnixMilli()
	for name, ring := range map[string]map[string]any{
		"own call":    with(groupRing(7001, 0), "hostCall", 111),
		"not bridged": with(groupRing(7001, 0), "groupNoiseId", "43"),
		"old replay":  with(groupRing(7001, 0), "ts", old),
	} {
		b = newRecallBridge(t)
		b.signal(voip("group_request", ring), hangUp)
		t.Log(name)
		b.wantAlerts()
	}

	// Zalo logs a direct call itself.
	b = newRecallBridge(t)
	b.signal(voip("request", directRing(7001, 0, 0)))
	b.signal(voip("cancel", map[string]any{"callId": 7001, "status": 4}))
	b.wantAlerts("Incoming voice call. Answer it in the Zalo app.")
}

// With a known caller, a group call looks like a direct one.
func TestGroupCallIsPostedAsTheCaller(t *testing.T) {
	const caller = "2002000000000000002"
	hangUp := voip("group_cancel", map[string]any{"id": 7001, "userId": 222, "receiverId": 111})
	for name, tc := range map[string]struct {
		ids   any
		known bool
	}{
		"to the long id":       {map[string]any{"222": caller, "111": "9999"}, true},
		"from the long id":     {map[string]any{caller: 222, "9999": 111}, true},
		"as text":              {`{"222":"` + caller + `"}`, true},
		"someone unknown":      {map[string]any{"222": "3003000000000000003"}, false},
		"this account":         {map[string]any{"222": "9999"}, false},
		"without the caller":   {map[string]any{"111": caller}, false},
		"another form":         {[]any{map[string]any{"a": 222, "b": caller}}, false},
		"broken":               {"x", false},
		"missing":              {nil, false},
		"not a user id at all": {map[string]any{"222": "a/b"}, false},
	} {
		b := newRecallBridge(t)
		ghost, err := b.login.Bridge.GetGhostByID(t.Context(), caller)
		if err != nil {
			t.Fatal(err)
		}
		ghost.Name = "Bao Tran"
		if err = b.login.Bridge.DB.Ghost.Update(t.Context(), ghost.Ghost); err != nil {
			t.Fatal(err)
		}
		b.signal(voip("group_request", with(groupRing(7001, 1), "mapNoiseId", tc.ids)))
		b.signal(hangUp)
		t.Log(name)
		as := "@bot:test"
		if tc.known {
			as = "@zalo_" + caller + ":test"
			b.wantAlerts("Incoming video call. Answer it in the Zalo app.", "📞 Missed video call")
		} else {
			b.wantAlerts("Incoming video call from Bao Tran. Answer it in the Zalo app.", "📞 Missed video call from Bao Tran")
		}
		for _, sent := range b.matrix.sent {
			if string(sent.as) != as {
				t.Errorf("%s: %q sent as %s, want %s", name, sent.body, sent.as, as)
			}
		}
	}
}
