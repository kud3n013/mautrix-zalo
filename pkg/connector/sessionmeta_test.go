// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"encoding/base64"
	"testing"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"
)

func TestConnectRejectsCookieOnlySession(t *testing.T) {
	called := false
	client := &ZaloClient{
		connector: &ZaloConnector{OpenSession: func(ctx context.Context, metadata *SessionMetadata) (Session, error) {
			called = true
			return &fakeSession{account: RemoteAccount{UserID: "user-1"}}, nil
		}},
		meta:  &UserLoginMetadata{Cookies: map[string]string{SessionCookieName: "fixture-sek"}},
		login: &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "user-1"}},
	}
	events, state := client.connectOutcome(context.Background())
	if called {
		t.Fatal("session client was opened with only zpw_sek")
	}
	if state.StateEvent != status.StateBadCredentials || state.Error != StateErrorSessionIncomplete || len(events) != 0 {
		t.Fatalf("events=%d state=%+v", len(events), state)
	}
	if client.IsLoggedIn() {
		t.Fatal("cookie-only session left the client logged in")
	}
}

func TestSessionMetadataValidationIsFailClosed(t *testing.T) {
	meta := fixtureSessionMetadata()
	if err := meta.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := meta
	bad.ServiceMap.Chat = []string{"https://evil.example"}
	if err := bad.Validate(); err == nil {
		t.Fatal("untrusted chat host accepted")
	}
	bad = meta
	bad.ZpwEnk = "short"
	if err := bad.Validate(); err == nil {
		t.Fatal("invalid zpw_enk accepted")
	}
}

func fixtureSessionMetadata() SessionMetadata {
	key := bytes.Repeat([]byte{0x11}, 32)
	encoded := base64.StdEncoding.EncodeToString(key)
	return SessionMetadata{
		ZpwSek: "fixture-sek", ZpwEnk: encoded, SecretKeyB64: encoded,
		IMEI:         "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee-0123456789abcdef0123456789abcdef",
		ComputerName: "fixture-pc", UIN: "fixture-uin",
		ServiceMap: ServiceMap{
			Chat: []string{"https://tt-chat3-wpa.chat.zalo.me"}, Friend: []string{"https://tt-friend-wpa.chat.zalo.me"},
			Conversation: []string{"https://tt-convers-wpa.chat.zalo.me"}, Profile: []string{"https://tt-profile-wpa.chat.zalo.me"},
			Group: []string{"https://tt-group-wpa.chat.zalo.me"},
		},
	}
}

func fixtureLoginMeta() *UserLoginMetadata {
	meta := fixtureSessionMetadata()
	return &UserLoginMetadata{Cookies: map[string]string{SessionCookieName: meta.ZpwSek}, UserID: "user-1", DisplayName: "Ada", SessionMetadata: &meta}
}
