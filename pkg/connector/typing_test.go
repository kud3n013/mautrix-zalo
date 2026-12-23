// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
)

func TestSendTyping(t *testing.T) {
	b := newRecallBridge(t)
	s := outboundSession()
	s.meta.ServiceMap.Group = []string{"https://tt-group-wpa.chat.zalo.me"}
	var got []string
	reply := `{"error_code":0}`
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		path, params := outboundParams(t, s, r)
		raw, _ := json.Marshal(params)
		got = append(got, r.Method+" "+path+" "+string(raw))
		return netpolicy.Response{StatusCode: 200, Body: []byte(reply)}, nil
	}
	b.session = s
	typing := func(chat networkid.PortalID, on bool) error {
		return b.HandleMatrixTyping(t.Context(), &bridgev2.MatrixTyping{Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: chat}}}, IsTyping: on, Type: bridgev2.TypingTypeText})
	}
	off := b.GetCapabilities(t.Context(), nil)
	if err := typing("2002", true); err != nil || len(got) != 0 || off.TypingNotifications || b.connector.GetCapabilities().TypingRepeatInterval != 0 {
		t.Fatalf("typing while off: %v %v", err, got)
	}
	b.connector.Config.SendTyping = true
	on := b.GetCapabilities(t.Context(), nil)
	if !on.TypingNotifications || on.ReadReceipts || on.ID == off.ID || b.connector.GetCapabilities().TypingRepeatInterval != typingInterval {
		t.Fatalf("capabilities %+v", on)
	}
	for _, chat := range []networkid.PortalID{"2002", "2002", "g42"} {
		if err := typing(chat, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := typing("3003", false); err != nil {
		t.Fatal(err)
	}
	if want := []string{`POST /api/message/typing {"destType":0,"imei":"test-device","toid":"2002"}`, `POST /api/group/typing {"grid":"42","imei":"test-device"}`}; !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
	reply = `{"error_code":7}`
	if err := typing("4004", true); err == nil {
		t.Fatal("error code was ignored")
	}
}

func TestParseTyping(t *testing.T) {
	now := time.UnixMilli(1700000000000)
	action := func(act, data string) string {
		raw, _ := json.Marshal(data)
		return fmt.Sprintf(`{"act_type":"typing","act":%q,"data":%s}`, act, raw)
	}
	for _, tc := range []struct {
		name, payload string
		want          []typingSignal
	}{
		{"direct", `{"data":{"actions":[` + action("typing", `"uid":"9007199254740993001","ts":"1700000000000","isPC":0`) + `]}}`, []typingSignal{{"9007199254740993001", "9007199254740993001"}}},
		{"group, nested", `{"data":{"error_code":0,"data":{"actions":[` + action("gtyping", `"uid":"2002","gid":"42","ts":"1700000000000"`) + `]}}}`, []typingSignal{{"g42", "2002"}}},
		{"numbers and braces", `{"data":{"actions":[` + action("typing", `{"uid":9007199254740993001,"gid":0}`) + `]}}`, []typingSignal{{"9007199254740993001", "9007199254740993001"}}},
		{"old", `{"data":{"actions":[` + action("typing", `"uid":"2002","ts":"1699999900000"`) + `]}}`, nil},
		{"no user", `{"data":{"actions":[` + action("typing", `"uid":"0"`) + `]}}`, nil},
		{"bad group", `{"data":{"actions":[` + action("gtyping", `"uid":"2002","gid":"x"`) + `]}}`, nil},
		{"broken", `{"data":{"actions":[` + action("typing", `"uid":`) + `,null,5]}}`, nil},
		{"other action", `{"data":{"actions":[{"act_type":"fsending","act":"sending","data":"\"uid\":\"2002\""}]}}`, nil},
		{"none", `{"data":{"controls":[]}}`, nil},
	} {
		var payload map[string]any
		if err := decodeJSON([]byte(tc.payload), &payload); err != nil {
			t.Fatal(tc.name, err)
		}
		if got := parseTyping(payload, now); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

// typingRecord is who was shown as typing.
type typingRecord struct {
	room id.RoomID
	as   id.UserID
	time time.Duration
}

var typingShown = make(chan typingRecord, 4)

func (i recallIntent) MarkTyping(_ context.Context, room id.RoomID, _ bridgev2.TypingType, timeout time.Duration) error {
	typingShown <- typingRecord{room, i.mxid, timeout}
	return nil
}

func TestShowTyping(t *testing.T) {
	b := newRecallBridge(t)
	b.showTyping(t.Context(), typingSignal{"5005", "5005"}) // No room yet.
	b.showTyping(t.Context(), typingSignal{"g42", "2002"})
	select {
	case got := <-typingShown:
		if got != (typingRecord{"!g42:test", "@zalo_2002:test", typingInterval}) {
			t.Fatalf("%+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("typing was not shown")
	}
	if n := b.count("SELECT COUNT(*) FROM portal"); n != 2 || len(typingShown) != 0 {
		t.Fatalf("typing created a chat: %d", n)
	}
}
