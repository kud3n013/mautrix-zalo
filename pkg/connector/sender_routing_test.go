// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"testing"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func testZaloClientForSenderRouting() *ZaloClient {
	return &ZaloClient{
		login:        &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "1001"}},
		remoteUserID: "1001",
	}
}

func TestEventSenderLeavesContactWithoutSenderLogin(t *testing.T) {
	client := testZaloClientForSenderRouting()
	got, err := client.eventSender("2002")
	if err != nil {
		t.Fatal(err)
	}
	if got.IsFromMe {
		t.Fatal("contact was marked as the logged-in user")
	}
	if got.SenderLogin != "" {
		t.Fatalf("contact SenderLogin = %q, want empty", got.SenderLogin)
	}
	if got.Sender != "2002" {
		t.Fatalf("contact Sender = %q, want 2002", got.Sender)
	}
}

func TestEventSenderUsesSourceLoginForSelf(t *testing.T) {
	client := testZaloClientForSenderRouting()
	got, err := client.eventSender("1001")
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsFromMe {
		t.Fatal("self was not marked as the logged-in user")
	}
	if got.SenderLogin != client.login.ID {
		t.Fatalf("self SenderLogin = %q, want %q", got.SenderLogin, client.login.ID)
	}
}

func TestRemoteMessageEventRejectsUnknownSender(t *testing.T) {
	client := testZaloClientForSenderRouting()
	_, err := client.remoteMessageEvent(RemoteMessage{ChatID: "2002", ID: "m1", Text: "hello"})
	if err == nil {
		t.Fatal("remote message with unknown sender was accepted")
	}
}

func TestChatResyncCreatesGroupPortal(t *testing.T) {
	client := testZaloClientForSenderRouting()
	evt, err := client.chatResync(context.Background(), RemoteChat{
		ID:    "g7007",
		Kind:  ChatKindGroup,
		Title: "Old group",
		Members: []RemoteUser{
			{ID: "8008", DisplayName: "Eve"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.PortalKey.ID != "g7007" || !evt.CreatePortal {
		t.Fatalf("portal = %+v", evt.EventMeta)
	}
	if evt.ChatInfo.Type == nil || *evt.ChatInfo.Type != database.RoomTypeDefault {
		t.Fatalf("group room type = %+v", evt.ChatInfo.Type)
	}
	if evt.ChatInfo.Members == nil || evt.ChatInfo.Members.OtherUserID != "" {
		t.Fatalf("group members = %+v", evt.ChatInfo.Members)
	}
}

func TestPhoneSyncChatPreservesGroupKind(t *testing.T) {
	client := testZaloClientForSenderRouting()
	for _, tc := range []struct {
		name    string
		thread  string
		isGroup bool
		want    ChatKind
	}{
		{name: "sync metadata", thread: "7007", isGroup: true, want: ChatKindGroup},
		{name: "group thread id", thread: "g7007", want: ChatKindGroup},
		{name: "direct thread", thread: "2002", want: ChatKindDM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat := client.phoneSyncChat(tc.thread, tc.isGroup)
			if chat.Kind != tc.want {
				t.Fatalf("chat kind = %q, want %q", chat.Kind, tc.want)
			}
		})
	}
}

func TestChatInfoSetsDMRecipientToChatID(t *testing.T) {
	client := testZaloClientForSenderRouting()
	info, err := client.chatInfo(RemoteChat{
		ID:    "2002",
		Kind:  ChatKindDM,
		Title: "Bea",
		Members: []RemoteUser{
			{ID: "2002", DisplayName: "Bea"},
			{ID: "1001", DisplayName: "Ada"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if info.Members.OtherUserID != "2002" {
		t.Fatalf("OtherUserID = %q, want 2002", info.Members.OtherUserID)
	}
}

func TestRefreshRemoteProfileUsesZaloAccount(t *testing.T) {
	client := &ZaloClient{
		login: &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "1001"}},
		meta:  &UserLoginMetadata{},
	}
	client.refreshRemoteProfile(context.Background(), RemoteAccount{
		UserID:      "1001",
		DisplayName: "Ada",
		Phone:       "0912345678",
	})

	if client.login.RemoteName != "Ada" {
		t.Fatalf("RemoteName = %q, want Ada", client.login.RemoteName)
	}
	if client.login.RemoteProfile.Username != "1001" || client.login.RemoteProfile.Name != "Ada" || client.login.RemoteProfile.Phone != "0912345678" {
		t.Fatalf("RemoteProfile = %+v", client.login.RemoteProfile)
	}
	if client.meta.UserID != "1001" || client.meta.DisplayName != "Ada" || client.meta.Phone != "0912345678" {
		t.Fatalf("metadata = %+v", client.meta)
	}
}

type metadataFakeSession struct {
	*fakeSession
	metadata SessionMetadata
}

func (s *metadataFakeSession) SessionMetadata() SessionMetadata {
	return s.metadata
}

func TestReconnectRefreshesStoredSessionMetadata(t *testing.T) {
	stored := fixtureSessionMetadata()
	fresh := stored
	fresh.ServiceMap.LPChat = []string{"https://p5-msg-chat.zaloapp.com"}
	session := &metadataFakeSession{
		fakeSession: &fakeSession{account: RemoteAccount{UserID: "user-1"}},
		metadata:    fresh,
	}
	client := &ZaloClient{
		connector: &ZaloConnector{OpenSession: func(context.Context, *SessionMetadata) (Session, error) {
			return session, nil
		}},
		meta:  &UserLoginMetadata{Cookies: map[string]string{SessionCookieName: "fixture-sek"}, SessionMetadata: &stored},
		login: &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "user-1"}},
	}

	_, state := client.connectOutcome(context.Background())
	if state.StateEvent != status.StateConnected {
		t.Fatalf("reconnect state = %+v", state)
	}
	if client.meta.SessionMetadata == nil || len(client.meta.SessionMetadata.ServiceMap.LPChat) != 1 || client.meta.SessionMetadata.ServiceMap.LPChat[0] != fresh.ServiceMap.LPChat[0] {
		t.Fatalf("stored session metadata was not refreshed: %+v", client.meta.SessionMetadata)
	}
}

type avatarDownloadSession struct {
	*fakeSession
	body []byte
}

func (s *avatarDownloadSession) DownloadAvatar(context.Context, string) ([]byte, string, error) {
	return s.body, "image/png", nil
}

type avatarUploadRecorder struct {
	bridgev2.MatrixAPI
	uri          id.ContentURIString
	avatar       id.ContentURIString
	profile      any
	profileErrs  []error
	profileCalls int
	calls        int
	data         []byte
	mime         string
}

func (r *avatarUploadRecorder) UploadMedia(_ context.Context, _ id.RoomID, data []byte, _ string, mimeType string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	r.calls++
	r.data = append([]byte(nil), data...)
	r.mime = mimeType
	return r.uri, nil, nil
}

func (r *avatarUploadRecorder) SetAvatarURL(_ context.Context, avatarURL id.ContentURIString) error {
	r.avatar = avatarURL
	return nil
}

func (r *avatarUploadRecorder) SetProfile(_ context.Context, data any) error {
	r.profileCalls++
	if len(r.profileErrs) > 0 {
		err := r.profileErrs[0]
		r.profileErrs = r.profileErrs[1:]
		if err != nil {
			return err
		}
	}
	r.profile = data
	return nil
}

func TestUserInfoCarriesTrustedAvatarIntoGhostProfile(t *testing.T) {
	downloaded := &avatarDownloadSession{fakeSession: &fakeSession{}, body: []byte("avatar")}
	client := &ZaloClient{session: downloaded}
	info, err := client.userInfo(RemoteUser{
		ID:          "2002",
		DisplayName: "Bea",
		AvatarURL:   "https://avatar.zaloapp.com/bea.png",
	})
	if err != nil {
		t.Fatal(err)
	}
	if info.ExtraUpdates == nil {
		t.Fatal("user info did not carry an avatar update")
	}
}

func TestRefreshRemoteProfileUploadsTrustedAvatar(t *testing.T) {
	uploader := &avatarUploadRecorder{uri: "mxc://example/avatar"}
	client := &ZaloClient{
		session: &avatarDownloadSession{fakeSession: &fakeSession{account: RemoteAccount{UserID: "1001"}}, body: []byte("avatar")},
		login:   &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "1001"}, Bridge: &bridgev2.Bridge{Bot: uploader}},
		meta:    &UserLoginMetadata{},
	}

	client.refreshRemoteProfile(context.Background(), RemoteAccount{UserID: "1001", AvatarURL: "https://ava.zdn.vn/1001.jpg"})

	if uploader.calls != 1 || string(uploader.data) != "avatar" || uploader.mime != "image/png" {
		t.Fatalf("avatar upload = calls:%d data:%q mime:%q", uploader.calls, uploader.data, uploader.mime)
	}
	if client.login.RemoteProfile.Avatar != uploader.uri || client.meta.AvatarURL != "https://ava.zdn.vn/1001.jpg" {
		t.Fatalf("avatar profile=%q metadata=%q", client.login.RemoteProfile.Avatar, client.meta.AvatarURL)
	}
}

func TestRefreshRemoteProfileDoesNotPersistEmptyAvatarURI(t *testing.T) {
	uploader := &avatarUploadRecorder{}
	client := &ZaloClient{
		session: &avatarDownloadSession{fakeSession: &fakeSession{account: RemoteAccount{UserID: "1001"}}, body: []byte("avatar")},
		login:   &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "1001"}, Bridge: &bridgev2.Bridge{Bot: uploader}},
		meta:    &UserLoginMetadata{},
	}

	client.refreshRemoteProfile(context.Background(), RemoteAccount{UserID: "1001", AvatarURL: "https://ava.zdn.vn/1001.jpg"})

	if uploader.calls != 1 {
		t.Fatalf("avatar upload calls = %d, want 1", uploader.calls)
	}
	if client.login.RemoteProfile.Avatar != "" || client.meta.AvatarURL != "" {
		t.Fatalf("empty avatar URI was persisted: profile=%q metadata=%q", client.login.RemoteProfile.Avatar, client.meta.AvatarURL)
	}
}

func TestStartUploadsOfficialIconAndPublishesIt(t *testing.T) {
	uploader := &avatarUploadRecorder{uri: "mxc://example/zalo"}
	connector := &ZaloConnector{Bridge: &bridgev2.Bridge{Bot: uploader}}

	if err := connector.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if uploader.calls != 1 || string(uploader.data) != string(officialZaloIcon) || uploader.mime != "image/svg+xml" {
		t.Fatalf("icon upload = calls:%d bytes:%d mime:%q", uploader.calls, len(uploader.data), uploader.mime)
	}
	if uploader.avatar != uploader.uri {
		t.Fatalf("bot avatar = %q, want %q", uploader.avatar, uploader.uri)
	}
	if got := connector.GetName().NetworkIcon; got != uploader.uri {
		t.Fatalf("published network icon = %q, want %q", got, uploader.uri)
	}
}
