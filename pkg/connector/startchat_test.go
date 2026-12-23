// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/provisionutil"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
)

const testFriends = `{"error_code":0,"data":[{"userId":"2002","displayName":"Đức Test"},{"userId":"9999","displayName":"Me"},{"userId":"9007199254740993001","displayName":"Bea"}]}`

// startChatBridge answers the friend list and phone lookups. It fails the test
// on any other request, so nothing can be sent.
func startChatBridge(t *testing.T, lookup string) (*recallBridge, *[]string) {
	b := newRecallBridge(t)
	s := outboundSession()
	s.account.UserID = "9999"
	s.meta.ServiceMap.Friend = []string{"https://tt-friend-wpa.chat.zalo.me", "https://tt-profile-wpa.chat.zalo.me"}
	calls := &[]string{}
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		path, p := outboundParams(t, s, r)
		u, _ := url.Parse(r.URL)
		switch path {
		case "/api/social/friend/getfriends":
			*calls = append(*calls, "friends")
			return outboundReply(t, s, testFriends), nil
		case "/api/social/friend/getprofiles/v2":
			*calls = append(*calls, "profiles")
			return outboundReply(t, s, `{"error_code":0,"data":{"changed_profiles":{}}}`), nil
		case "/api/friend/profile/get":
			*calls = append(*calls, fmt.Sprint(r.Method, " ", u.Host, " ", p["phone"]))
			if u.Host == "tt-friend-wpa.chat.zalo.me" {
				return netpolicy.Response{StatusCode: 404}, nil
			}
			return outboundReply(t, s, lookup), nil
		}
		t.Fatalf("unexpected request %s", path)
		return netpolicy.Response{}, nil
	}
	b.session = s
	return b, calls
}

func TestStartChatWithFriend(t *testing.T) {
	b, calls := startChatBridge(t, "")
	resp, err := provisionutil.ResolveIdentifier(t.Context(), b.login, "2002", true)
	if err != nil || resp.ID != "2002" || resp.DMRoomID != "!2002:test" || resp.JustCreated || !strings.HasPrefix(resp.Name, "Đức Test") {
		t.Fatalf("%+v %v", resp, err)
	}
	// This id does not fit in a float64.
	direct, err := b.ResolveIdentifier(t.Context(), "9007199254740993001", true)
	if err != nil || direct.Chat.PortalKey.ID != "9007199254740993001" || direct.Chat.PortalKey.Receiver != "9999" {
		t.Fatalf("%+v %v", direct, err)
	}
	members := direct.Chat.PortalInfo.Members
	if members.OtherUserID != "9007199254740993001" || len(members.MemberMap) != 2 || !members.MemberMap["9999"].IsFromMe {
		t.Fatalf("members %+v", members)
	}
	if strings.Join(*calls, " ") != "friends profiles" {
		t.Fatalf("the friend list was not reused: %v", *calls)
	}
	for _, tc := range []struct {
		id   string
		want error
	}{{"9999", errChatSelf}, {"somebody", errChatIdentifier}, {"g42", errChatIdentifier}, {"", errChatIdentifier}, {"9007199254740993999", errChatNoUser}} {
		if _, err := b.ResolveIdentifier(t.Context(), tc.id, true); !errors.Is(err, tc.want) {
			t.Errorf("%q: %v", tc.id, err)
		}
	}
}

func TestStartChatByPhone(t *testing.T) {
	b, calls := startChatBridge(t, `{"error_code":0,"data":{"uid":9007199254740993007,"display_name":"Cam","avatar":""}}`)
	resp, err := b.ResolveIdentifier(t.Context(), "0900 000 001", true)
	if err != nil || resp.UserID != "9007199254740993007" || *resp.UserInfo.Name != "Cam" || resp.Chat.PortalKey.ID != "9007199254740993007" {
		t.Fatalf("%+v %v", resp, err)
	}
	if got := strings.Join(*calls, ","); got != "GET tt-friend-wpa.chat.zalo.me 84900000001,GET tt-profile-wpa.chat.zalo.me 84900000001" {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		reply string
		want  error
	}{
		{`{"error_code":216}`, errChatNoPhone}, {`{"error_code":312,"data":{"expireTs":1}}`, errChatPhoneLimit}, {`{"error_code":313}`, errChatPhoneLimit},
		{`{"error_code":0,"data":{}}`, errPhoneLookupReply}, {`{"error_code":0,"data":{"uid":"9999"}}`, errChatSelf},
	} {
		b, _ := startChatBridge(t, tc.reply)
		if _, err := b.ResolveIdentifier(t.Context(), "+84900000001", true); !errors.Is(err, tc.want) || strings.Contains(err.Error(), "900000001") {
			t.Errorf("%s: %v", tc.reply, err)
		}
	}
	b, _ = startChatBridge(t, `{"error_code":5}`)
	if _, err := b.ResolveIdentifier(t.Context(), "+84900000001", true); err == nil || strings.Contains(err.Error(), "900000001") {
		t.Errorf("unknown code: %v", err)
	}
}

func TestPhoneNumber(t *testing.T) {
	for raw, want := range map[string]string{
		"0900000001": "84900000001", "+84 900-000-001": "84900000001", "84900000001": "84900000001", "+49 1510 0000000": "4915100000000", "tel:+84900000001": "84900000001",
		"+0900000001": "", "00849000000": "", "123": "", "9007199254740993": "", "bea": "", "": "", "+": "",
	} {
		if got, ok := phoneNumber(raw); ok != (want != "") || (ok && got != want) {
			t.Errorf("%q: %q %v", raw, got, ok)
		}
	}
}

func TestSearchFriends(t *testing.T) {
	b, calls := startChatBridge(t, "")
	names := func(list []*bridgev2.ResolveIdentifierResponse, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, r := range list {
			ids = append(ids, string(r.UserID))
		}
		return strings.Join(ids, " ")
	}
	if got := names(b.GetContactList(t.Context())); got != "2002 9007199254740993001" {
		t.Errorf("contacts %q", got)
	}
	for query, want := range map[string]string{"duc": "2002", "ĐỨC": "2002", "be": "9007199254740993001", "zzz": "", "  ": ""} {
		if got := names(b.SearchUsers(t.Context(), query)); got != want {
			t.Errorf("%q: %q", query, got)
		}
	}
	if strings.Join(*calls, " ") != "friends profiles" {
		t.Errorf("requests %v", *calls)
	}
	if _, err := (&ZaloClient{}).GetContactList(t.Context()); !errors.Is(err, bridgev2.ErrNotLoggedIn) {
		t.Error(err)
	}
}

// GetMembers lets bridgev2 see that the user is in the existing room.
func (m *recallMatrix) GetMembers(context.Context, id.RoomID) (map[id.UserID]*event.MemberEventContent, error) {
	return map[id.UserID]*event.MemberEventContent{"@u:test": {Membership: event.MembershipJoin}}, nil
}
