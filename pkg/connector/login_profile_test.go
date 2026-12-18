// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"
)

// ownAvatarSession is a fake logged-in session that serves the account's own
// avatar the way liveSession.avatarForUpload does.
type ownAvatarSession struct {
	*fakeSession
	data []byte
	mime string
	err  error
}

func (s *ownAvatarSession) avatarForUpload(context.Context) ([]byte, string, string, error) {
	if s.err != nil {
		return nil, "", "", s.err
	}
	return s.data, s.mime, "avatar.png", nil
}

// existingLoginCreator mimics bridgev2.User.NewLogin for an account that is
// already logged in: RemoteName is replaced but RemoteProfile is merged, so
// the stale stored name and avatar win over the fresh login row.
func existingLoginCreator(bot bridgev2.MatrixAPI, stale status.RemoteProfile) (loginCreator, **bridgev2.UserLogin) {
	var created *bridgev2.UserLogin
	return func(_ context.Context, row *database.UserLogin, _ *bridgev2.NewLoginParams) (*bridgev2.UserLogin, error) {
		row.RemoteProfile = stale.Merge(row.RemoteProfile)
		created = &bridgev2.UserLogin{UserLogin: row, Bridge: &bridgev2.Bridge{Bot: bot}}
		return created, nil
	}, &created
}

type loginFlowCompleter func(context.Context, Session, loginCreator) (*bridgev2.LoginStep, error)

func loginFlowsUnderTest() map[string]loginFlowCompleter {
	return map[string]loginFlowCompleter{
		"qr": func(ctx context.Context, session Session, create loginCreator) (*bridgev2.LoginStep, error) {
			login := &qrLogin{newLogin: create}
			return login.complete(ctx, session, "fixture-sek")
		},
		"cookies": func(ctx context.Context, session Session, create loginCreator) (*bridgev2.LoginStep, error) {
			login := &CookieLogin{
				Main: &ZaloConnector{OpenSession: func(context.Context, *SessionMetadata) (Session, error) {
					return session, nil
				}},
				newLogin: create,
			}
			return login.SubmitCookies(ctx, map[string]string{SessionCookieName: "fixture-sek"})
		},
	}
}

func staleOwnProfile() status.RemoteProfile {
	return status.RemoteProfile{Username: "1001", Name: "Old Ada", Avatar: "mxc://example/old"}
}

func freshOwnAccountSession(avatarErr error) *ownAvatarSession {
	return &ownAvatarSession{
		fakeSession: &fakeSession{account: RemoteAccount{
			UserID:      "1001",
			DisplayName: "Ada",
			Phone:       "0912345678",
			AvatarURL:   "https://ava.zdn.vn/1001.jpg",
		}},
		data: []byte("\x89PNG avatar"),
		mime: "image/png",
		err:  avatarErr,
	}
}

func TestLoginCompletionRefreshesOwnNameAndAvatar(t *testing.T) {
	for name, complete := range loginFlowsUnderTest() {
		t.Run(name, func(t *testing.T) {
			uploader := &avatarUploadRecorder{uri: "mxc://example/new"}
			create, created := existingLoginCreator(uploader, staleOwnProfile())

			step, err := complete(context.Background(), freshOwnAccountSession(nil), create)
			if err != nil {
				t.Fatal(err)
			}
			ul := *created
			if ul == nil || step == nil || step.CompleteParams == nil || step.CompleteParams.UserLogin != ul {
				t.Fatalf("login step = %+v", step)
			}
			if uploader.calls != 1 || string(uploader.data) != "\x89PNG avatar" || uploader.mime != "image/png" {
				t.Fatalf("avatar upload = calls:%d data:%q mime:%q", uploader.calls, uploader.data, uploader.mime)
			}
			if ul.RemoteName != "Ada" || ul.RemoteProfile.Name != "Ada" || ul.RemoteProfile.Phone != "0912345678" {
				t.Fatalf("own name was not refreshed: name=%q profile=%+v", ul.RemoteName, ul.RemoteProfile)
			}
			if ul.RemoteProfile.Avatar != "mxc://example/new" {
				t.Fatalf("own avatar = %q, want the freshly uploaded MXC", ul.RemoteProfile.Avatar)
			}
		})
	}
}

func TestLoginCompletionKeepsCachedAvatarWhenFetchFails(t *testing.T) {
	for name, complete := range loginFlowsUnderTest() {
		t.Run(name, func(t *testing.T) {
			uploader := &avatarUploadRecorder{uri: "mxc://example/new"}
			create, created := existingLoginCreator(uploader, staleOwnProfile())

			if _, err := complete(context.Background(), freshOwnAccountSession(errors.New("transient")), create); err != nil {
				t.Fatalf("a failed avatar fetch must not fail the login: %v", err)
			}
			ul := *created
			if uploader.calls != 0 {
				t.Fatalf("avatar upload calls = %d, want 0", uploader.calls)
			}
			if ul.RemoteProfile.Avatar != "mxc://example/old" {
				t.Fatalf("cached avatar = %q, want it kept", ul.RemoteProfile.Avatar)
			}
			if ul.RemoteProfile.Name != "Ada" {
				t.Fatalf("own name = %q, want Ada even when the avatar fetch fails", ul.RemoteProfile.Name)
			}
			// The connect-time refresh skips the avatar when the stored URL
			// matches, so a failed upload must not record the new URL as done.
			if got := ul.Metadata.(*UserLoginMetadata).AvatarURL; got == "https://ava.zdn.vn/1001.jpg" {
				t.Fatalf("metadata avatar URL = %q after a failed fetch; reconnect would not retry", got)
			}
		})
	}
}

func TestLoginCompletionNeverStoresEmptyAvatarURI(t *testing.T) {
	for name, complete := range loginFlowsUnderTest() {
		t.Run(name, func(t *testing.T) {
			uploader := &avatarUploadRecorder{}
			create, created := existingLoginCreator(uploader, staleOwnProfile())

			if _, err := complete(context.Background(), freshOwnAccountSession(nil), create); err != nil {
				t.Fatal(err)
			}
			if uploader.calls != 1 {
				t.Fatalf("avatar upload calls = %d, want 1", uploader.calls)
			}
			if got := (*created).RemoteProfile.Avatar; got != "mxc://example/old" {
				t.Fatalf("avatar = %q, want the cached MXC kept after an empty upload URI", got)
			}
			if got := (*created).Metadata.(*UserLoginMetadata).AvatarURL; got == "https://ava.zdn.vn/1001.jpg" {
				t.Fatalf("metadata avatar URL = %q after an empty upload URI; reconnect would not retry", got)
			}
		})
	}
}

func TestReconnectProfileRefreshKeepsCachedAvatarOnEmptyOrFailedDownload(t *testing.T) {
	for name, session := range map[string]*failingAvatarDownloadSession{
		"download error": {fakeSession: &fakeSession{}, err: errors.New("transient")},
		"empty body":     {fakeSession: &fakeSession{}},
	} {
		t.Run(name, func(t *testing.T) {
			uploader := &avatarUploadRecorder{uri: "mxc://example/new"}
			login := &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "1001"}, Bridge: &bridgev2.Bridge{Bot: uploader}}
			login.RemoteProfile.Avatar = "mxc://example/old"
			client := &ZaloClient{session: session, login: login, meta: &UserLoginMetadata{}}

			client.refreshRemoteProfile(context.Background(), RemoteAccount{UserID: "1001", AvatarURL: "https://ava.zdn.vn/1001.jpg"})

			if uploader.calls != 0 {
				t.Fatalf("avatar upload calls = %d, want 0", uploader.calls)
			}
			if login.RemoteProfile.Avatar != "mxc://example/old" || client.meta.AvatarURL != "" {
				t.Fatalf("avatar profile=%q metadata=%q, want cached MXC and a retry on reconnect", login.RemoteProfile.Avatar, client.meta.AvatarURL)
			}
		})
	}
}

func TestOwnAvatarCDNFetchDoesNotSendSessionCookies(t *testing.T) {
	var cdnRequests []netpolicy.Request
	session := &liveSession{
		do: func(_ context.Context, req netpolicy.Request) (netpolicy.Response, error) {
			t.Fatalf("own avatar CDN fetch used the authenticated API transport: %s", req.Method)
			return netpolicy.Response{}, nil
		},
		avatarDo: func(_ context.Context, req netpolicy.Request) (netpolicy.Response, error) {
			cdnRequests = append(cdnRequests, req)
			return netpolicy.Response{
				StatusCode: 200,
				Headers:    map[string][]string{"Content-Type": {"image/png"}},
				Body:       []byte("\x89PNG own"),
			}, nil
		},
		cookies:   map[string]string{SessionCookieName: "fixture-sek"},
		avatarURL: "https://ava.zdn.vn/own.jpg",
	}

	data, mimeType, _, err := session.avatarForUpload(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "\x89PNG own" || mimeType != "image/png" {
		t.Fatalf("avatar = %q %q", data, mimeType)
	}
	if len(cdnRequests) != 1 || cdnRequests[0].URL != "https://ava.zdn.vn/own.jpg" {
		t.Fatalf("CDN requests = %d", len(cdnRequests))
	}
	for name := range cdnRequests[0].Headers {
		if strings.EqualFold(name, "Cookie") || strings.EqualFold(name, SessionCookieName) {
			t.Fatalf("CDN request carried session header %q", name)
		}
	}
}

func TestOwnAvatarCDNFetchRejectsNonImageAndHTTPErrors(t *testing.T) {
	for name, resp := range map[string]netpolicy.Response{
		"http error": {StatusCode: 403, Headers: map[string][]string{"Content-Type": {"image/png"}}, Body: []byte("x")},
		"non image":  {StatusCode: 200, Headers: map[string][]string{"Content-Type": {"text/html"}}, Body: []byte("<html>")},
	} {
		t.Run(name, func(t *testing.T) {
			session := &liveSession{
				avatarDo: func(context.Context, netpolicy.Request) (netpolicy.Response, error) { return resp, nil },
				do: func(context.Context, netpolicy.Request) (netpolicy.Response, error) {
					t.Fatal("authenticated transport used for CDN avatar")
					return netpolicy.Response{}, nil
				},
				avatarURL: "https://ava.zdn.vn/own.jpg",
			}
			if data, _, _, err := session.avatarForUpload(context.Background()); err == nil {
				t.Fatalf("avatarForUpload accepted %d bytes", len(data))
			}
		})
	}
}

func TestConnectRefreshAfterLoginDoesNotReuploadAvatar(t *testing.T) {
	uploader := &avatarUploadRecorder{uri: "mxc://example/new"}
	create, created := existingLoginCreator(uploader, status.RemoteProfile{})
	session := &ownAvatarAndDownloadSession{ownAvatarSession: freshOwnAccountSession(nil)}

	login := &qrLogin{newLogin: create}
	if _, err := login.complete(context.Background(), session, "fixture-sek"); err != nil {
		t.Fatal(err)
	}
	ul := *created
	client := &ZaloClient{session: session, login: ul, meta: ul.Metadata.(*UserLoginMetadata)}
	client.refreshRemoteProfile(context.Background(), session.account)

	if uploader.calls != 1 || session.downloads != 0 {
		t.Fatalf("uploads=%d downloads=%d, want one login-time upload only", uploader.calls, session.downloads)
	}
	if ul.RemoteProfile.Avatar != "mxc://example/new" {
		t.Fatalf("avatar = %q", ul.RemoteProfile.Avatar)
	}
}

type ownAvatarAndDownloadSession struct {
	*ownAvatarSession
	downloads int
}

func (s *ownAvatarAndDownloadSession) DownloadAvatar(context.Context, string) ([]byte, string, error) {
	s.downloads++
	return []byte("\x89PNG again"), "image/png", nil
}

func TestLiveChatMembersKeepAvatarWhenProfileRefreshFails(t *testing.T) {
	session := lastMsgsSession(t, nil)
	if _, err := session.ListChats(context.Background()); err != nil {
		t.Fatal(err)
	}
	working := session.do
	session.do = func(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
		if strings.Contains(req.URL, "/api/social/friend/getprofiles/v2") {
			return netpolicy.Response{StatusCode: 503}, nil
		}
		return working(ctx, req)
	}
	chats, err := session.ListChats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, chat := range chats {
		if chat.ID == "2002" && chat.Members[0].AvatarURL != "https://avatar.zaloapp.com/bea.png" {
			t.Fatalf("cached avatar lost after a failed profile refresh: %q", chat.Members[0].AvatarURL)
		}
	}
	if user, err := session.GetUser(context.Background(), "2002"); err != nil || user.AvatarURL != "https://avatar.zaloapp.com/bea.png" {
		t.Fatalf("GetUser avatar = %q err=%v", user.AvatarURL, err)
	}
}

type failingAvatarDownloadSession struct {
	*fakeSession
	body []byte
	err  error
}

func (s *failingAvatarDownloadSession) DownloadAvatar(context.Context, string) ([]byte, string, error) {
	return s.body, "image/png", s.err
}

func TestUserInfoAvatarFetchFailureIsReportedSoGhostKeepsCachedAvatar(t *testing.T) {
	for name, session := range map[string]*failingAvatarDownloadSession{
		"download error": {fakeSession: &fakeSession{}, err: errors.New("transient")},
		"empty body":     {fakeSession: &fakeSession{}},
	} {
		t.Run(name, func(t *testing.T) {
			client := &ZaloClient{session: session}
			info, err := client.userInfo(RemoteUser{ID: "2002", DisplayName: "Bea", AvatarURL: "https://ava.zdn.vn/bea.jpg"})
			if err != nil {
				t.Fatal(err)
			}
			if info.Avatar == nil {
				t.Fatal("trusted avatar URL was not carried")
			}
			if data, err := info.Avatar.Get(context.Background()); err == nil {
				t.Fatalf("avatar Get returned %d bytes and no error; bridgev2 would replace the cached ghost avatar", len(data))
			}
		})
	}
}

func TestUserInfoOmitsUntrustedAvatarURL(t *testing.T) {
	client := &ZaloClient{session: &avatarDownloadSession{fakeSession: &fakeSession{}, body: []byte("avatar")}}
	for _, rawURL := range []string{
		"http://ava.zdn.vn/bea.jpg",
		"https://evil.example/bea.jpg",
		"https://ava.zdn.vn:8443/bea.jpg",
		"",
	} {
		info, err := client.userInfo(RemoteUser{ID: "2002", DisplayName: "Bea", AvatarURL: rawURL})
		if err != nil {
			t.Fatal(err)
		}
		if info.Avatar != nil {
			t.Fatalf("avatar for %q = %+v, want none", rawURL, info.Avatar)
		}
	}
}

func TestLiveChatMembersCarryFriendProfileAvatars(t *testing.T) {
	session := lastMsgsSession(t, nil)
	chats, err := session.ListChats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	avatars := make(map[string]string)
	for _, chat := range chats {
		for _, member := range chat.Members {
			avatars[member.ID] = member.AvatarURL
		}
	}
	if avatars["2002"] != "https://avatar.zaloapp.com/bea.png" || avatars["3003"] != "https://avatar.zaloapp.com/cid.png" {
		t.Fatalf("member avatars = %v", avatars)
	}
	if avatars["1001"] != "https://avatar.zaloapp.com/ada.png" {
		t.Fatalf("self member avatar = %q", avatars["1001"])
	}
	user, err := session.GetUser(context.Background(), "2002")
	if err != nil {
		t.Fatal(err)
	}
	if user.AvatarURL != "https://avatar.zaloapp.com/bea.png" {
		t.Fatalf("GetUser avatar = %q", user.AvatarURL)
	}
}
