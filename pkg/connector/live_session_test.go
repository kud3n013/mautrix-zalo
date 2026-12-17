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

func TestStringSliceAcceptsZaloServiceMapShapes(t *testing.T) {
	if got := stringSlice("https://example.zaloapp.com/"); len(got) != 1 || got[0] != "https://example.zaloapp.com" {
		t.Fatalf("string shape = %#v", got)
	}
	if got := stringSlice([]any{"https://one.zaloapp.com/", "https://two.zaloapp.com"}); len(got) != 2 || got[0] != "https://one.zaloapp.com" {
		t.Fatalf("array shape = %#v", got)
	}
}

func jsonResponse(value any) netpolicy.Response {
	body, _ := json.Marshal(value)
	return netpolicy.Response{StatusCode: 200, Body: body}
}
