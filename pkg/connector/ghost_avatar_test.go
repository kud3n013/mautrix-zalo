// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
)

type countingAvatarSession struct {
	*fakeSession
	body      []byte
	err       error
	downloads int
}

func (s *countingAvatarSession) DownloadAvatar(context.Context, string) ([]byte, string, error) {
	s.downloads++
	return s.body, "image/png", s.err
}

func avatarTestClient(session Session, bot *avatarUploadRecorder) *ZaloClient {
	login := &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "1001"}, Bridge: &bridgev2.Bridge{Bot: bot}}
	return &ZaloClient{session: session, login: login, meta: &UserLoginMetadata{}, remoteUserID: "1001"}
}

func testGhost(intent *avatarUploadRecorder) *bridgev2.Ghost {
	return &bridgev2.Ghost{Ghost: &database.Ghost{ID: "2002"}, Intent: intent}
}

// Hungryserv rejects media/create as a ghost (HTTP 500 FOREIGN KEY), so a
// contact avatar is uploaded by the bridge bot and only the MXC is set on
// the ghost profile.
func TestGhostAvatarIsUploadedByBridgeBot(t *testing.T) {
	session := &countingAvatarSession{fakeSession: &fakeSession{}, body: []byte("\x89PNG bea")}
	bot := &avatarUploadRecorder{uri: "mxc://example/bea"}
	client := avatarTestClient(session, bot)
	info, err := client.userInfo(RemoteUser{ID: "2002", DisplayName: "Bea", AvatarURL: "https://ava.zdn.vn/bea.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Avatar != nil {
		t.Fatalf("bridgev2 would upload %+v with the ghost intent", info.Avatar)
	}
	if info.ExtraUpdates == nil {
		t.Fatal("trusted avatar URL was not carried")
	}
	ghostIntent := &avatarUploadRecorder{}
	ghost := testGhost(ghostIntent)
	if !info.ExtraUpdates(context.Background(), ghost) {
		t.Fatal("avatar update reported no change")
	}
	if bot.calls != 1 || ghostIntent.calls != 0 {
		t.Fatalf("bot uploads=%d ghost uploads=%d, want the bot only", bot.calls, ghostIntent.calls)
	}
	if ghost.AvatarMXC != "mxc://example/bea" || ghost.AvatarID != "https://ava.zdn.vn/bea.jpg" || ghostIntent.avatar != "mxc://example/bea" {
		t.Fatalf("ghost avatar mxc=%q id=%q profile=%q", ghost.AvatarMXC, ghost.AvatarID, ghostIntent.avatar)
	}
	// The same avatar is not downloaded or uploaded again.
	if info.ExtraUpdates(context.Background(), ghost) || session.downloads != 1 || bot.calls != 1 {
		t.Fatalf("repeat update downloads=%d uploads=%d", session.downloads, bot.calls)
	}
}

func TestGhostAvatarFailureKeepsCachedAvatarAndBacksOff(t *testing.T) {
	for name, session := range map[string]*countingAvatarSession{
		"download error": {fakeSession: &fakeSession{}, err: errors.New("dial tcp4: i/o timeout")},
		"empty body":     {fakeSession: &fakeSession{}},
	} {
		t.Run(name, func(t *testing.T) {
			bot := &avatarUploadRecorder{uri: "mxc://example/new"}
			client := avatarTestClient(session, bot)
			info, err := client.userInfo(RemoteUser{ID: "2002", AvatarURL: "https://ava.zdn.vn/bea.jpg"})
			if err != nil {
				t.Fatal(err)
			}
			ghost := testGhost(&avatarUploadRecorder{})
			ghost.AvatarID, ghost.AvatarMXC, ghost.AvatarSet = "https://ava.zdn.vn/old.jpg", "mxc://example/old", true
			for range 2 {
				if info.ExtraUpdates(context.Background(), ghost) {
					t.Fatal("failed avatar reported a change")
				}
			}
			if bot.calls != 0 || ghost.AvatarMXC != "mxc://example/old" || !ghost.AvatarSet {
				t.Fatalf("uploads=%d mxc=%q set=%v", bot.calls, ghost.AvatarMXC, ghost.AvatarSet)
			}
			if session.downloads != 1 {
				t.Fatalf("downloads = %d, want 1 (failed URL backs off)", session.downloads)
			}
		})
	}
}

// Hungryserv answers PUT /profile/<ghost>/avatar_url with 404 "Profile not
// found"; only the whole-profile replace works. The avatar must then be sent
// inside the full profile, keeping the name and the Beeper contact fields.
func TestGhostAvatarUsesFullProfileWhenHomeserverReplacesProfiles(t *testing.T) {
	intent := &avatarUploadRecorder{}
	ghost := testGhost(intent)
	ghost.Name = "Bea"
	ghost.Identifiers = []string{"2002"}
	ghost.ExtraProfile = database.ExtraProfile{}
	if err := ghost.ExtraProfile.Set("com.example.keep", true); err != nil {
		t.Fatal(err)
	}
	setGhostAvatar(context.Background(), ghost, &bridgev2.Avatar{ID: "https://ava.zdn.vn/bea.jpg", MXC: "mxc://example/bea"},
		true, bridgev2.BridgeName{BeeperBridgeType: "zalo", NetworkID: "zalo"})
	if intent.avatar != "" {
		t.Fatalf("used the avatar_url endpoint: %q", intent.avatar)
	}
	raw, err := json.Marshal(intent.profile)
	if err != nil {
		t.Fatal(err)
	}
	var profile map[string]any
	if err := json.Unmarshal(raw, &profile); err != nil {
		t.Fatal(err)
	}
	if profile["avatar_url"] != "mxc://example/bea" || profile["displayname"] != "Bea" || profile["com.example.keep"] != true {
		t.Fatalf("profile = %s", raw)
	}
	if profile["com.beeper.bridge.remote_id"] != "2002" || profile["com.beeper.bridge.service"] != "zalo" {
		t.Fatalf("profile lost Beeper contact fields: %s", raw)
	}
	if ghost.AvatarMXC != "mxc://example/bea" || ghost.AvatarID != "https://ava.zdn.vn/bea.jpg" || !ghost.AvatarSet {
		t.Fatalf("ghost avatar mxc=%q id=%q set=%v", ghost.AvatarMXC, ghost.AvatarID, ghost.AvatarSet)
	}
}

// The previous build uploaded avatars but the profile write failed, leaving
// AvatarID/AvatarMXC set with AvatarSet false. Re-apply without re-uploading.
func TestGhostAvatarReappliesUnsetUploadedAvatar(t *testing.T) {
	session := &countingAvatarSession{fakeSession: &fakeSession{}, body: []byte("\x89PNG bea")}
	bot := &avatarUploadRecorder{uri: "mxc://example/new"}
	info, err := avatarTestClient(session, bot).userInfo(RemoteUser{ID: "2002", AvatarURL: "https://ava.zdn.vn/bea.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	intent := &avatarUploadRecorder{}
	ghost := testGhost(intent)
	ghost.AvatarID, ghost.AvatarMXC = "https://ava.zdn.vn/bea.jpg", "mxc://example/earlier"
	if !info.ExtraUpdates(context.Background(), ghost) {
		t.Fatal("unset avatar was not re-applied")
	}
	if session.downloads != 0 || bot.calls != 0 || intent.avatar != "mxc://example/earlier" || !ghost.AvatarSet {
		t.Fatalf("downloads=%d uploads=%d profile=%q set=%v", session.downloads, bot.calls, intent.avatar, ghost.AvatarSet)
	}
}

// After the appservice was re-registered, hungryserv has no profile for the
// old ghosts (404) although the state store marks them registered. The ghost
// is registered again and the profile write retried once.
func TestGhostAvatarReregistersGhostWithoutProfile(t *testing.T) {
	registered := 0
	restore := registerGhost
	registerGhost = func(context.Context, bridgev2.MatrixAPI) error { registered++; return nil }
	t.Cleanup(func() { registerGhost = restore })

	notFound := mautrix.HTTPError{RespError: &mautrix.RespError{ErrCode: mautrix.MNotFound.ErrCode, StatusCode: 404}}
	intent := &avatarUploadRecorder{profileErrs: []error{notFound}}
	ghost := testGhost(intent)
	if !setGhostAvatar(context.Background(), ghost, &bridgev2.Avatar{ID: "a", MXC: "mxc://example/bea"}, true, bridgev2.BridgeName{}) {
		t.Fatal("avatar was not applied after re-registering")
	}
	if registered != 1 || intent.profileCalls != 2 || !ghost.AvatarSet {
		t.Fatalf("registered=%d profile writes=%d set=%v", registered, intent.profileCalls, ghost.AvatarSet)
	}
}

func TestOwnUserGetsNoGhostAvatar(t *testing.T) {
	client := avatarTestClient(&countingAvatarSession{fakeSession: &fakeSession{}, body: []byte("x")}, &avatarUploadRecorder{uri: "mxc://x/y"})
	info, err := client.userInfo(RemoteUser{ID: "1001", AvatarURL: "https://ava.zdn.vn/me.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Avatar != nil || info.ExtraUpdates != nil {
		t.Fatal("own account ghost got an avatar update")
	}
}
