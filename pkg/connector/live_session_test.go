// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

func TestDownloadAvatarUsesTheLiveSessionTransport(t *testing.T) {
	called := false
	session := &liveSession{
		do: func(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
			called = true
			if req.Method != "GET" || req.URL != "https://ava.zdn.vn/1001.jpg" {
				t.Fatalf("avatar request = %+v", req)
			}
			return netpolicy.Response{
				StatusCode: 200,
				Headers:    map[string][]string{"Content-Type": {"image/png; charset=utf-8"}},
				Body:       []byte("avatar-bytes"),
			}, nil
		},
	}

	body, mimeType, err := session.DownloadAvatar(context.Background(), "https://ava.zdn.vn/1001.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if !called || string(body) != "avatar-bytes" || mimeType != "image/png" {
		t.Fatalf("called=%v body=%q mime=%q", called, body, mimeType)
	}
}

func TestLiveSessionBootstrapsCookieAndUsesAuthenticatedRequests(t *testing.T) {
	secret := bytes.Repeat([]byte{0x22}, 32)
	secretB64 := "IiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiI="
	_ = zalolib.EncodeAES
	calls := 0
	do := func(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
		calls++
		if req.Headers[SessionCookieName] != "sek" || !strings.Contains(req.Headers["Cookie"], "zpw_sek=sek") || !strings.Contains(req.Headers["Cookie"], "_zlang=vi") {
			t.Fatalf("missing session cookie headers: %+v", req.Headers)
		}
		switch {
		case strings.Contains(req.URL, "/api/login/getLoginInfo"):
			if !strings.Contains(req.URL, "enc_ver=v2") || !strings.Contains(req.URL, "signkey=") {
				t.Fatalf("login request is not ParamCipher v2: %s", req.URL)
			}
			return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{
				"uid": "1001", "zpw_enk": secretB64, "display_name": "Ada",
				"phone_number": "84912345678",
				"zpw_chts_new": "https://p5-msg-chat.zaloapp.com",
			}}), nil
		case strings.Contains(req.URL, "/api/social/profile/avatar-url"):
			if !strings.Contains(req.URL, "params=") {
				t.Fatalf("avatar URL request has no encrypted params: %s", req.URL)
			}
			return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{
				"1001": map[string]any{"avatar": "https://ava.zdn.vn/1001.jpg"},
			}}), nil
		case strings.Contains(req.URL, "/api/social/profile/me-v2"):
			return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"profile": map[string]any{
				"uid": "1001", "displayName": "Profile Ada", "zaloName": "Zalo Ada", "avatarUrl": "https://avatar.zaloapp.com/ada.png",
			}}}), nil
		case strings.Contains(req.URL, "/api/social/friend/getprofiles/v2"):
			return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"changed_profiles": map[string]any{
				"2002": map[string]any{"uid": "2002", "displayName": "Profile Bea", "avatarUrl": "https://avatar.zaloapp.com/bea.png"},
			}}}), nil
		case strings.Contains(req.URL, "/api/social/friend/getfriends"):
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
	metadata := session.SessionMetadata()
	if len(metadata.ServiceMap.LPChat) != 1 || metadata.ServiceMap.LPChat[0] != "https://p5-msg-chat.zaloapp.com" {
		t.Fatalf("long-poll service map = %+v", metadata.ServiceMap)
	}
	account, err := session.Account(context.Background())
	if err != nil || account.UserID != "1001" || account.DisplayName != "Profile Ada" || account.Phone != "0912345678" {
		t.Fatalf("account=%+v err=%v", account, err)
	}
	if account.AvatarURL != "https://avatar.zaloapp.com/ada.png" {
		t.Fatalf("account avatar URL = %q", account.AvatarURL)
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
	if calls != 6 {
		t.Fatalf("calls=%d, want 6", calls)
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
	if len(calls) != 4 || !strings.Contains(calls[3], "tt-profile-wpa.chat.zalo.me/api/social/friend/getprofiles/v2") {
		t.Fatalf("calls = %v", calls)
	}
}

func TestLoadOwnProfileUsesDisplayNameFallbackAndAvatarURL(t *testing.T) {
	calls := make([]string, 0, 2)
	session := &liveSession{
		do: func(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
			calls = append(calls, req.URL)
			switch {
			case strings.Contains(req.URL, "/api/social/profile/me-v2"):
				return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"profile": map[string]any{
					"uid": "1001", "zaloName": "Zalo Name", "phoneNumber": "0900000000",
				}}}), nil
			case strings.Contains(req.URL, "/api/social/profile/avatar-url"):
				return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"profile": map[string]any{
					"avatarUrl": "https://avatar.zaloapp.com/own.png",
				}}}), nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL)
				return netpolicy.Response{}, nil
			}
		},
		secret: bytes.Repeat([]byte{0x55}, 32),
		meta: SessionMetadata{
			IMEI:       "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee-0123456789abcdef0123456789abcdef",
			ServiceMap: ServiceMap{Profile: []string{"https://tt-profile-wpa.chat.zalo.me"}},
		},
		account: RemoteAccount{UserID: "1001"},
	}
	if err := session.loadOwnProfile(context.Background()); err != nil {
		t.Fatal(err)
	}
	account, err := session.Account(context.Background())
	if err != nil || account.DisplayName != "Zalo Name" {
		t.Fatalf("account=%+v err=%v", account, err)
	}
	if got := session.AvatarURL("0"); got != "https://avatar.zaloapp.com/own.png" {
		t.Fatalf("own avatar=%q", got)
	}
	if len(calls) != 2 || !strings.Contains(calls[1], "/api/social/profile/avatar-url") {
		t.Fatalf("calls=%v", calls)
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
			case strings.Contains(req.URL, "/api/social/friend/getprofiles/v2"):
				return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{"changed_profiles": map[string]any{
					"1001": map[string]any{"uid": "1001", "displayName": "Ada", "avatarUrl": "https://avatar.zaloapp.com/ada.png"},
					"2002": map[string]any{"uid": "2002", "displayName": "Bea", "avatarUrl": "https://avatar.zaloapp.com/bea.png"},
					"3003": map[string]any{"uid": "3003", "zaloName": "Cid", "avatarUrl": "https://avatar.zaloapp.com/cid.png"},
				}}}), nil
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

func TestPollUsesLongPollingMessageQueue(t *testing.T) {
	calls := 0
	session := &liveSession{
		do: func(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
			calls++
			if !strings.Contains(req.URL, "p5-msg-chat.zaloapp.com/") {
				t.Fatalf("poll used non-queue endpoint: %s", req.URL)
			}
			if !strings.Contains(req.URL, "zpw_ver=697") {
				t.Fatalf("poll used wrong long-poll protocol version: %s", req.URL)
			}
			parsed, err := url.Parse(req.URL)
			if err != nil {
				t.Fatalf("poll URL is invalid: %v", err)
			}
			params := parsed.Query().Get("params")
			parts := strings.SplitN(params, ",", 3)
			if len(parts) != 3 || parts[0] != "1" || parts[1] != "1" || !strings.HasSuffix(parts[2], ",1") {
				t.Fatalf("poll queue cursor = %q", params)
			}
			queueJSON, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(parts[2], ",1"))
			if err != nil {
				t.Fatalf("poll queue cursor is not base64: %v", err)
			}
			var queues map[string]map[string]any
			if err := json.Unmarshal(queueJSON, &queues); err != nil || len(queues) != 3 {
				t.Fatalf("poll queue state = %s: %v", queueJSON, err)
			}
			for _, queue := range queues {
				if _, ok := queue["ids"].([]any); !ok {
					t.Fatalf("poll queue ids is not an array: %v", queue["ids"])
				}
			}
			if !strings.Contains(req.URL, "ts=") || !strings.Contains(req.URL, "params=") {
				t.Fatalf("poll request missing long-poll parameters: %s", req.URL)
			}
			return jsonResponse(map[string]any{"error_code": 0, "data": map[string]any{
				"lastActionId": "123",
				"msgs": []any{map[string]any{
					"msgId": "queued-1", "uidFrom": "2002", "idTo": "0",
					"content": "queued", "ts": int64(1700000000000),
				}},
			}}), nil
		},
		cookies: map[string]string{SessionCookieName: "sek"},
		secret:  bytes.Repeat([]byte{0x55}, 32),
		meta: SessionMetadata{
			IMEI: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee-0123456789abcdef0123456789abcdef",
			ServiceMap: ServiceMap{
				LPChat:       []string{"https://p5-msg-chat.zaloapp.com"},
				Conversation: []string{"https://tt-convers-wpa.chat.zalo.me"},
			},
		},
		account: RemoteAccount{UserID: "1001"},
		users:   make(map[string]RemoteUser),
	}

	messages, err := session.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(messages) != 1 || messages[0].ID != "queued-1" || messages[0].ChatID != "2002" {
		t.Fatalf("calls=%d messages=%+v", calls, messages)
	}
	if session.pollState.LastActionID != "123" {
		t.Fatalf("long-poll cursor = %q, want 123", session.pollState.LastActionID)
	}
}

func TestLongPollCursorMatchesZaloQueueContract(t *testing.T) {
	state := newLongPollState()
	ids := make([]any, 0, 14)
	for id := 87; id <= 100; id++ {
		ids = append(ids, id)
	}
	ids = append(ids, 101)
	state.update(map[string]any{"data": map[string]any{
		"lastActionId": "100",
		"queueStatus": map[string]any{
			"1":  map[string]any{"lastId": "100", "ids": ids},
			"15": map[string]any{"lastId": "999", "ids": []any{"999"}},
		},
	}})
	queue := state.Queues["1"]
	if len(queue.IDs) != 10 || queue.IDs[0] != "91" || queue.IDs[9] != "100" {
		t.Fatalf("queue cursor = %+v", queue)
	}
	if _, ok := state.Queues["15"]; ok {
		t.Fatal("socket-only queue was added to HTTP poll state")
	}
	encoded := state.encode()
	if strings.Contains(encoded, "null") {
		t.Fatalf("queue cursor contains null IDs: %s", encoded)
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
