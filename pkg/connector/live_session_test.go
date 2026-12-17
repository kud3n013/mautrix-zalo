// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
)

func TestLiveSessionBootstrapsCookieAndUsesAuthenticatedRequests(t *testing.T) {
	secret := bytes.Repeat([]byte{0x22}, 32)
	secretB64 := "IiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiI="
	calls := 0
	do := func(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
		calls++
		if req.Headers[SessionCookieName] != "sek" || !strings.Contains(req.Headers["Cookie"], "zpw_sek=sek") {
			t.Fatalf("missing session cookie headers: %+v", req.Headers)
		}
		switch {
		case strings.Contains(req.URL, "/api/login/getLoginInfo"):
			if !strings.Contains(req.URL, "enc_ver=v2") || !strings.Contains(req.URL, "signkey=") {
				t.Fatalf("login request is not ParamCipher v2: %s", req.URL)
			}
			return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{
				"uid": "1001", "zpw_enk": secretB64, "display_name": "Ada",
			}}), nil
		case strings.Contains(req.URL, "/api/social/friend/getfriends"):
			if !strings.Contains(req.URL, "params=") {
				t.Fatalf("getfriends request has no encrypted params: %s", req.URL)
			}
			return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"friends": []any{
				map[string]any{"userId": "2002", "displayName": "Bea", "isGroup": false},
				map[string]any{"groupId": "3003", "name": "Unsupported group", "isGroup": true},
			}}}), nil
		case strings.Contains(req.URL, "/api/message/sms"):
			if !bytes.Contains(req.Body, []byte("params=")) {
				t.Fatalf("send request has no form params: %q", req.Body)
			}
			return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"msgId": "m-1"}}), nil
		default:
			t.Fatalf("unexpected URL: %s", req.URL)
			return netpolicy.Response{}, nil
		}
	}
	session := newLiveSession(do, map[string]string{SessionCookieName: "sek"})
	if err := session.bootstrap(context.Background()); err != nil {
		t.Fatal(err)
	}
	account, err := session.Account(context.Background())
	if err != nil || account.UserID != "1001" || account.DisplayName != "Ada" {
		t.Fatalf("account=%+v err=%v", account, err)
	}
	chats, err := session.ListChats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 2 || chats[0].Kind != ChatKindDM || chats[1].Kind != ChatKindGroup {
		t.Fatalf("chats=%+v", chats)
	}
	msg, err := session.SendText(context.Background(), "2002", "hello")
	if err != nil {
		t.Fatal(err)
	}
	if msg.ID != "m-1" || msg.Text != "hello" || msg.SenderID != "1001" {
		t.Fatalf("message=%+v", msg)
	}
	if calls != 3 {
		t.Fatalf("calls=%d, want 3", calls)
	}
	_ = secret
}

func TestListChatsFallsBackFromStaleFriendHost(t *testing.T) {
	secret := bytes.Repeat([]byte{0x33}, 32)
	calls := make([]string, 0, 2)
	session := &liveSession{
		do: func(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
			calls = append(calls, req.URL)
			if strings.Contains(req.URL, "tt-friend-wpa.chat.zalo.me") || strings.Contains(req.URL, "tt-friend-wpa.zaloapp.com") {
				return netpolicy.Response{StatusCode: 404}, nil
			}
			return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{
				"friends": []any{map[string]any{"userId": "2002", "displayName": "Bea"}},
			}}), nil
		},
		cookies: map[string]string{SessionCookieName: "sek"},
		secret:  secret,
		meta: SessionMetadata{
			IMEI:       "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee-0123456789abcdef0123456789abcdef",
			ServiceMap: ServiceMap{Friend: []string{"https://tt-friend-wpa.chat.zalo.me", "https://tt-friend-wpa.zaloapp.com", "https://tt-profile-wpa.chat.zalo.me"}},
		},
		account: RemoteAccount{UserID: "1001"},
		users:   make(map[string]RemoteUser),
	}

	chats, err := session.ListChats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 1 || chats[0].ID != "2002" {
		t.Fatalf("chats = %+v", chats)
	}
	if len(calls) != 3 || !strings.Contains(calls[2], "tt-profile-wpa.chat.zalo.me") {
		t.Fatalf("calls = %v", calls)
	}
}

func TestServiceMapKeepsVerifiedPrimaries(t *testing.T) {
	got := serviceMapFrom(map[string]any{
		"zpw_service_map_v3": map[string]any{
			"friend":       "https://tt-friend-wpa.zaloapp.com",
			"conversation": "https://tt-convers-wpa.zaloapp.com",
			"profile":      "https://tt-profile-wpa.zaloapp.com",
			"group":        "https://tt-group-wpa.zaloapp.com",
		},
	})
	want := map[string]string{
		"friend":       "https://tt-friend-wpa.chat.zalo.me",
		"conversation": "https://tt-convers-wpa.chat.zalo.me",
		"profile":      "https://tt-profile-wpa.chat.zalo.me",
		"group":        "https://tt-group-wpa.chat.zalo.me",
	}
	for name, actual := range map[string][]string{
		"friend":       got.Friend,
		"conversation": got.Conversation,
		"profile":      got.Profile,
		"group":        got.Group,
	} {
		if len(actual) == 0 || actual[0] != want[name] {
			t.Fatalf("%s primary = %v, want %s first", name, actual, want[name])
		}
	}
	if !containsString(got.Friend, "https://tt-profile-wpa.chat.zalo.me") {
		t.Fatalf("friend candidates = %v, want profile fallback", got.Friend)
	}
}

func TestStringSliceAcceptsZaloServiceMapShapes(t *testing.T) {
	if got := stringSlice("https://example.zaloapp.com/"); len(got) != 1 || got[0] != "https://example.zaloapp.com" {
		t.Fatalf("string shape = %#v", got)
	}
	if got := stringSlice([]any{"https://one.zaloapp.com/", "https://two.zaloapp.com"}); len(got) != 2 || got[0] != "https://one.zaloapp.com" {
		t.Fatalf("array shape = %#v", got)
	}
}

// lastMsgsSession simulates the real get-last-msgs endpoint, which ignores the
// requested thread and returns the account's most recent messages across all
// chats. Zalo marks the logged-in user as "0" in uidFrom/idTo.
func lastMsgsSession(t *testing.T, calls *int) *liveSession {
	t.Helper()
	return &liveSession{
		do: func(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
			switch {
			case strings.Contains(req.URL, "/api/preloadconvers/get-last-msgs"):
				if calls != nil {
					*calls++
				}
				return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{
					"msgs": []any{
						map[string]any{"msgId": "incoming", "uidFrom": "2002", "idTo": "0", "content": "hello", "ts": int64(1700000000000)},
						map[string]any{"msgId": "outgoing", "uidFrom": "0", "idTo": "3003", "content": "reply", "ts": int64(1700000001000)},
						map[string]any{"msgId": "self-uid", "uidFrom": "1001", "idTo": "2002", "content": "again", "ts": int64(1700000002000)},
						map[string]any{"msgId": "unroutable", "uidFrom": "4004", "idTo": "5005", "content": "?", "ts": int64(1700000003000)},
					},
				}}), nil
			case strings.Contains(req.URL, "/api/social/friend/getfriends"):
				return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"friends": []any{
					map[string]any{"userId": "2002", "displayName": "Bea"},
					map[string]any{"userId": "3003", "displayName": "Cid"},
					map[string]any{"userId": "6006", "displayName": "Dee"},
				}}}), nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL)
				return netpolicy.Response{}, nil
			}
		},
		cookies: map[string]string{SessionCookieName: "sek"},
		secret:  bytes.Repeat([]byte{0x44}, 32),
		meta: SessionMetadata{
			IMEI:       "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee-0123456789abcdef0123456789abcdef",
			ServiceMap: ServiceMap{Conversation: []string{"https://tt-convers-wpa.chat.zalo.me"}, Friend: []string{"https://tt-profile-wpa.chat.zalo.me"}},
		},
		account: RemoteAccount{UserID: "1001"},
		users:   make(map[string]RemoteUser),
	}
}

func TestPollRoutesByParticipantsNotRequestedChat(t *testing.T) {
	calls := 0
	session := lastMsgsSession(t, &calls)
	messages, err := session.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("get-last-msgs calls = %d, want 1 per poll", calls)
	}
	want := map[string][2]string{
		"incoming": {"2002", "2002"},
		"outgoing": {"3003", "1001"},
		"self-uid": {"2002", "1001"},
	}
	if len(messages) != len(want) {
		t.Fatalf("messages = %+v", messages)
	}
	for _, msg := range messages {
		w, ok := want[msg.ID]
		if !ok || msg.ChatID != w[0] || msg.SenderID != w[1] {
			t.Fatalf("message %s routed to chat=%s sender=%s, want %v", msg.ID, msg.ChatID, msg.SenderID, w)
		}
	}
}

func TestListMessagesOnlyReturnsThatChat(t *testing.T) {
	session := lastMsgsSession(t, nil)
	for chatID, wantIDs := range map[string][]string{"2002": {"incoming", "self-uid"}, "3003": {"outgoing"}, "6006": nil} {
		messages, err := session.ListMessages(context.Background(), chatID, 20)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) != len(wantIDs) {
			t.Fatalf("chat %s messages = %+v, want %v", chatID, messages, wantIDs)
		}
		for i, msg := range messages {
			if msg.ID != wantIDs[i] || msg.ChatID != chatID {
				t.Fatalf("chat %s message %d = %+v", chatID, i, msg)
			}
		}
	}
}

func jsonResponse(value any) netpolicy.Response {
	body, _ := json.Marshal(value)
	return netpolicy.Response{StatusCode: 200, Body: body}
}
