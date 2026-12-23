// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"strings"
	"testing"

	up "go.mau.fi/util/configupgrade"
	"gopkg.in/yaml.v3"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
)

func TestOfficialZaloIconEmbedded(t *testing.T) {
	if len(officialZaloIcon) == 0 {
		t.Fatal("official Zalo icon was not embedded")
	}
	if !strings.HasPrefix(string(officialZaloIcon), "<svg") {
		t.Fatalf("embedded icon is not the official SVG: %q", officialZaloIcon[:32])
	}
}

func TestGetName(t *testing.T) {
	name := (&ZaloConnector{}).GetName()
	if name.DisplayName != "Zalo" {
		t.Fatalf("display name = %q, want Zalo", name.DisplayName)
	}
	if name.NetworkID != "zalo" || name.BeeperBridgeType != "zalo" || name.DefaultPort != 29342 || name.DefaultCommandPrefix != "!zalo" {
		t.Fatalf("identity = %+v", name)
	}
	if name.NetworkURL != "https://chat.zalo.me" {
		t.Fatalf("network url %q", name.NetworkURL)
	}
	if name.NetworkIcon != "" {
		t.Fatalf("network icon should stay empty until one is uploaded, got %q", name.NetworkIcon)
	}
}

func TestLoginFlow(t *testing.T) {
	connector := &ZaloConnector{}
	flows := connector.GetLoginFlows()
	if len(flows) != 1 || flows[0].ID != LoginFlowIDQR {
		t.Fatalf("flows = %+v", flows)
	}
	if _, err := connector.CreateLogin(context.Background(), nil, "password"); !errors.Is(err, bridgev2.ErrInvalidLoginFlowID) {
		t.Fatalf("unknown flow error = %v", err)
	}
	process, err := connector.CreateLogin(context.Background(), nil, LoginFlowIDCookies)
	if err != nil {
		t.Fatal(err)
	}
	step, err := process.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if step.Type != bridgev2.LoginStepTypeCookies || step.StepID != LoginStepIDCookies {
		t.Fatalf("step = %+v", step)
	}
	if step.CookiesParams.URL != "https://chat.zalo.me" {
		t.Fatalf("login url %q", step.CookiesParams.URL)
	}
	if len(step.CookiesParams.Fields) != 1 || step.CookiesParams.Fields[0].ID != SessionCookieName || !step.CookiesParams.Fields[0].Required {
		t.Fatalf("cookie fields = %+v", step.CookiesParams.Fields)
	}
	if strings.Contains(step.CookiesParams.URL, "api.") || step.CookiesParams.ExtractJS != "" {
		t.Fatalf("login step invented a network call: %+v", step.CookiesParams)
	}
}

func TestSubmitCookiesDoesNotOpenASession(t *testing.T) {
	login := &CookieLogin{Main: &ZaloConnector{}}
	_, err := login.SubmitCookies(context.Background(), map[string]string{})
	if !errors.Is(err, ErrLoginMissingSessionCookie) {
		t.Fatalf("missing cookie error = %v", err)
	}
	_, err = login.SubmitCookies(context.Background(), map[string]string{SessionCookieName: "sek"})
	var resp bridgev2.RespError
	if !errors.As(err, &resp) {
		t.Fatalf("error = %v", err)
	}
	if resp.ErrCode != ErrLoginNetworkNotImplemented.ErrCode {
		t.Fatalf("errcode = %s", resp.ErrCode)
	}
	if login.User != nil {
		t.Fatal("login user was set")
	}
}

func TestNewLoginRowCopiesCookies(t *testing.T) {
	cookies := map[string]string{SessionCookieName: "sek", "other": "keep"}
	row, err := newLoginRow(RemoteAccount{UserID: "user-1", DisplayName: "Ada", Phone: "0912345678"}, cookies)
	if err != nil {
		t.Fatal(err)
	}
	cookies[SessionCookieName] = "changed"
	meta := row.Metadata.(*UserLoginMetadata)
	if meta.Cookies[SessionCookieName] != "sek" || meta.UserID != "user-1" || meta.Phone != "0912345678" {
		t.Fatalf("metadata = %+v", meta)
	}
	if _, err := newLoginRow(RemoteAccount{}, cookies); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("empty user id error = %v", err)
	}
}

func TestNewLoginRowRetainsAvatarURLForProfileRefresh(t *testing.T) {
	row, err := newLoginRow(RemoteAccount{
		UserID:    "user-1",
		AvatarURL: "https://ava.zdn.vn/user-1.jpg",
	}, map[string]string{SessionCookieName: "sek"})
	if err != nil {
		t.Fatal(err)
	}
	meta := row.Metadata.(*UserLoginMetadata)
	if meta.AvatarURL != "https://ava.zdn.vn/user-1.jpg" {
		t.Fatalf("avatar URL = %q, want the Zalo profile avatar URL", meta.AvatarURL)
	}
}

func TestOpaqueIDs(t *testing.T) {
	userID, err := MakeUserID("user-1")
	if err != nil {
		t.Fatal(err)
	}
	portalID, err := MakePortalID("chat-1")
	if err != nil {
		t.Fatal(err)
	}
	messageID, err := MakeMessageID(portalID, "msg-1")
	if err != nil {
		t.Fatal(err)
	}
	gotPortal, gotMessage, err := ParseMessageID(messageID)
	if err != nil || gotPortal != portalID || gotMessage != "msg-1" {
		t.Fatalf("parse %q -> %q %q %v", messageID, gotPortal, gotMessage, err)
	}
	for _, raw := range []string{"", " ", "a/b", "a\nb", "has space"} {
		if _, err := MakeUserID(raw); !errors.Is(err, ErrInvalidID) {
			t.Fatalf("MakeUserID(%q) error = %v", raw, err)
		}
	}
	if (&ZaloConnector{}).ValidateUserID(userID) != true || (&ZaloConnector{}).ValidateUserID("a/b") != false {
		t.Fatal("ValidateUserID")
	}
}

func TestHandleMatrixMessage(t *testing.T) {
	fake := &fakeSession{account: RemoteAccount{UserID: "user-1"}}
	client := &ZaloClient{session: fake, remoteUserID: "user-1"}
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "chat-1"}}}

	_, err := client.HandleMatrixMessage(context.Background(), matrixMessage(portal, event.MsgImage, "pic"))
	if !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("image error = %v", err)
	}
	_, err = client.HandleMatrixMessage(context.Background(), matrixMessage(portal, event.MsgNotice, "note"))
	if !errors.Is(err, bridgev2.ErrUnsupportedMessageType) {
		t.Fatalf("notice error = %v", err)
	}
	if fake.sent != 0 {
		t.Fatalf("non-text called SendText %d times", fake.sent)
	}

	resp, err := client.HandleMatrixMessage(context.Background(), matrixMessage(portal, event.MsgText, "hello"))
	if err != nil {
		t.Fatal(err)
	}
	if fake.sent != 1 || fake.lastChat != "chat-1" || fake.lastText != "hello" {
		t.Fatalf("send = %d %q %q", fake.sent, fake.lastChat, fake.lastText)
	}
	if resp.DB.ID != "chat-1/m1" || resp.StreamOrder != 1700000000000 {
		t.Fatalf("response id %q order %d", resp.DB.ID, resp.StreamOrder)
	}

	bare := &ZaloClient{}
	_, err = bare.HandleMatrixMessage(context.Background(), matrixMessage(portal, event.MsgText, "hello"))
	if !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("missing session error = %v", err)
	}
	if _, err := bare.GetChatInfo(context.Background(), portal); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("GetChatInfo error = %v", err)
	}
	ghost := &bridgev2.Ghost{Ghost: &database.Ghost{ID: "user-2"}}
	if _, err := bare.GetUserInfo(context.Background(), ghost); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("GetUserInfo error = %v", err)
	}
	if _, err := bare.FetchMessages(context.Background(), bridgev2.FetchMessagesParams{Portal: portal}); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("FetchMessages error = %v", err)
	}
	if err := bare.HandleMatrixReadReceipt(context.Background(), &bridgev2.MatrixReadReceipt{Portal: portal}); err != nil {
		t.Fatalf("read receipt error = %v", err)
	}
}

func TestBackfillUnsupportedIsExplicit(t *testing.T) {
	client := &ZaloClient{remoteUserID: "user-1"}
	part, err := convertRemoteMessage(RemoteMessage{ID: "m1", UnsupportedReason: "sticker"})
	if err != nil {
		t.Fatal(err)
	}
	if part.Content.MsgType != event.MsgNotice || !strings.Contains(part.Content.Body, "sticker") {
		t.Fatalf("part = %+v", part.Content)
	}
	msg, err := client.backfillMessage("chat-1", RemoteMessage{
		ID: "m1", SenderID: "user-2", Text: "hi", TimestampUnixMillis: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if msg.ID != "chat-1/m1" || msg.ConvertedMessage.Parts[0].Content.Body != "hi" {
		t.Fatalf("backfill = %+v", msg)
	}
	if _, err := client.backfillMessage("chat-1", RemoteMessage{ID: "m2", Text: "x"}); err == nil {
		t.Fatal("missing timestamp was accepted")
	}
}

func TestConnectDoesNotPretend(t *testing.T) {
	client := &ZaloClient{
		connector: &ZaloConnector{},
		meta:      fixtureLoginMeta(),
		login:     &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "user-1"}},
	}
	events, state := client.connectOutcome(context.Background())
	if state.StateEvent == status.StateConnected || state.Error != StateErrorUnimplemented || len(events) != 0 {
		t.Fatalf("events=%d state=%+v", len(events), state)
	}
	client.Connect(context.Background())
	if client.IsLoggedIn() {
		t.Fatal("unimplemented opener left the client logged in")
	}

	fake := &fakeSession{
		account: RemoteAccount{UserID: "user-1", DisplayName: "Ada"},
		chats: []RemoteChat{
			{ID: "chat-a", Kind: ChatKindDM, Title: "A", Members: []RemoteUser{{ID: "user-1", DisplayName: "Ada"}, {ID: "user-2", DisplayName: "Bea"}}},
			{ID: "chat-b", Kind: ChatKindDM, Title: "B"},
			{ID: "g9009", Kind: ChatKindGroup, Title: "Group"},
			{ID: "other-1", Kind: ChatKindUnsupported, Title: "Other"},
		},
	}
	client.connector.OpenSession = func(ctx context.Context, metadata *SessionMetadata) (Session, error) {
		if metadata == nil || metadata.ZpwSek != "fixture-sek" {
			t.Fatalf("metadata = %+v", metadata)
		}
		return fake, nil
	}
	events, state = client.connectOutcome(context.Background())
	if state.StateEvent != status.StateConnected {
		t.Fatalf("state = %+v", state)
	}
	skipped, _ := state.Info["unsupported_chats"].([]string)
	if len(events) != 3 || len(skipped) != 1 || skipped[0] != "other-1" {
		t.Fatalf("events=%d skipped=%v", len(events), skipped)
	}
	if events[2].PortalKey.ID != "g9009" || events[2].ChatInfo.Type == nil || *events[2].ChatInfo.Type != database.RoomTypeDefault {
		t.Fatalf("group portal = %+v", events[2].PortalKey)
	}
	if !events[0].CreatePortal || events[0].PortalKey.ID != "chat-a" || events[0].PortalKey.Receiver != "user-1" {
		t.Fatalf("portal = %+v", events[0].PortalKey)
	}
	if events[0].ChatInfo.Type == nil || *events[0].ChatInfo.Type != database.RoomTypeDM {
		t.Fatal("dm type was not set")
	}
	if !client.IsLoggedIn() || !client.IsThisUser(context.Background(), "user-1") || client.IsThisUser(context.Background(), "user-2") {
		t.Fatal("logged-in user check")
	}
}

func TestLoadUserLoginAndConfig(t *testing.T) {
	connector := &ZaloConnector{}
	login := &bridgev2.UserLogin{UserLogin: &database.UserLogin{Metadata: &UserLoginMetadata{UserID: "user-1"}}}
	if err := connector.LoadUserLogin(context.Background(), login); err != nil {
		t.Fatal(err)
	}
	if _, ok := login.Client.(*ZaloClient); !ok {
		t.Fatalf("client = %T", login.Client)
	}
	login.Metadata = nil
	if err := connector.LoadUserLogin(context.Background(), login); err == nil {
		t.Fatal("accepted missing metadata")
	}

	var doc map[string]any
	if err := yaml.Unmarshal([]byte(ExampleConfig), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc) != 6 || doc["displayname_template"] == nil || doc["poll_interval_seconds"] == nil || doc["phone_sync_on_login"] != true || doc["call_start_notices"] != true || doc["send_read_receipts"] != false || doc["send_typing"] != false {
		t.Fatalf("example keys = %#v", doc)
	}
	for _, banned := range []string{"homeserver:", "appservice:", "encryption:", "logging:"} {
		if strings.Contains(ExampleConfig, banned) {
			t.Fatalf("example config contains %s", banned)
		}
	}
	if doc["poll_interval_seconds"] != 30 {
		t.Fatalf("example poll = %#v", doc["poll_interval_seconds"])
	}
	connector.Config.PollIntervalSeconds = -1
	connector.Config.DisplaynameTemplate = "{{.UserID}}"
	if err := connector.ValidateConfig(); err == nil {
		t.Fatal("negative poll interval was accepted")
	}
	connector.Config.PollIntervalSeconds = 0
	if err := connector.ValidateConfig(); err == nil {
		t.Fatal("zero poll interval was accepted")
	}
	connector.Config.PollIntervalSeconds = 5
	if err := connector.ValidateConfig(); err != nil {
		t.Fatal(err)
	}
	if err := connector.Config.PostProcess(); err != nil {
		t.Fatal(err)
	}
	if got := connector.Config.FormatDisplayname("Ada", "user-1"); got != "user-1" {
		t.Fatalf("displayname %q", got)
	}

	meta := &UserLoginMetadata{}
	meta.CopyFrom(&UserLoginMetadata{Cookies: map[string]string{SessionCookieName: "sek"}, UserID: "user-1"})
	if meta.Cookies[SessionCookieName] != "sek" || meta.UserID != "user-1" {
		t.Fatalf("copy = %+v", meta)
	}
	creators := connector.GetDBMetaTypes()
	if _, ok := creators.UserLogin().(*UserLoginMetadata); !ok {
		t.Fatal("user login metadata creator")
	}
	if _, ok := creators.Portal().(*PortalMetadata); !ok || creators.Ghost() == nil || creators.Message() == nil {
		t.Fatal("metadata creators")
	}
	if creators.Reaction != nil {
		t.Fatal("reaction metadata was invented")
	}
}

func TestConfigUpgradeCopiesPollInterval(t *testing.T) {
	var base, cfg yaml.Node
	if err := yaml.Unmarshal([]byte(ExampleConfig), &base); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte("displayname_template: '{{.UserID}}'\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	helper := up.NewHelper(base.Content[0], cfg.Content[0])
	upgradeConfig(helper)
	out, err := yaml.Marshal(base.Content[0])
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if !strings.Contains(text, "poll_interval_seconds") || !strings.Contains(text, "displayname_template") || !strings.Contains(text, "{{.UserID}}") {
		t.Fatalf("upgraded config:\n%s", text)
	}
}

func TestCapabilitiesAreNotALiveMessenger(t *testing.T) {
	caps := (&ZaloConnector{}).GetCapabilities()
	if start := caps.Provisioning.ResolveIdentifier; caps.DisappearingMessages || !start.CreateDM || !start.LookupPhone || start.AnyPhone || start.LookupUsername || start.LookupEmail || len(caps.Provisioning.GroupCreation) != 0 {
		t.Fatalf("caps advertise features that are not implemented: %+v", caps)
	}
	info, capVersion := (&ZaloConnector{}).GetBridgeInfoVersion()
	if info != 2 || capVersion != 8 {
		t.Fatalf("versions %d %d", info, capVersion)
	}
	if roomCaps.Reaction != event.CapLevelFullySupported || roomCaps.ReactionCount != 0 || len(roomCaps.AllowedReactions) != 6 {
		t.Fatalf("reaction caps = %+v", roomCaps)
	}
	if roomCaps.Delete != event.CapLevelPartialSupport || roomCaps.DeleteForMe || roomCaps.DeleteMaxAge != nil {
		t.Fatalf("delete caps = %+v", roomCaps)
	}
	if roomCaps.Reply != event.CapLevelPartialSupport || roomCaps.ReadReceipts || roomCaps.MaxTextLength != 0 {
		t.Fatalf("room caps = %+v", roomCaps)
	}
	client := &ZaloClient{}
	in := func(chat networkid.PortalID) *event.RoomFeatures {
		return client.GetCapabilities(t.Context(), &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: chat}}})
	}
	// Beeper sends a user link only at exactly this level.
	if dm, group := in("2002"), in("g77"); dm.Formatting != nil || group.Formatting[event.FmtUserLink] != event.CapLevelFullySupported || group.Formatting[event.FmtAtRoomMention] != event.CapLevelFullySupported || dm.ID == group.ID || group.Reply != dm.Reply {
		t.Fatalf("mention caps = %+v, %+v", dm, group)
	}
}

func matrixMessage(portal *bridgev2.Portal, msgType event.MessageType, body string) *bridgev2.MatrixMessage {
	return &bridgev2.MatrixMessage{
		MatrixEventBase: bridgev2.MatrixEventBase[*event.MessageEventContent]{
			Content: &event.MessageEventContent{MsgType: msgType, Body: body},
			Portal:  portal,
		},
	}
}

type fakeSession struct {
	account  RemoteAccount
	chats    []RemoteChat
	sent     int
	lastChat string
	lastText string
}

func (f *fakeSession) Account(context.Context) (RemoteAccount, error)  { return f.account, nil }
func (f *fakeSession) ListChats(context.Context) ([]RemoteChat, error) { return f.chats, nil }
func (f *fakeSession) GetChat(context.Context, string) (RemoteChat, error) {
	return RemoteChat{}, ErrNotImplemented
}
func (f *fakeSession) GetUser(context.Context, string) (RemoteUser, error) {
	return RemoteUser{}, ErrNotImplemented
}
func (f *fakeSession) SendText(_ context.Context, chatID, text string) (RemoteMessage, error) {
	f.sent++
	f.lastChat = chatID
	f.lastText = text
	return RemoteMessage{ID: "m1", SenderID: f.account.UserID, Text: text, TimestampUnixMillis: 1700000000000}, nil
}
func (f *fakeSession) ListMessages(context.Context, string, int) ([]RemoteMessage, error) {
	return nil, ErrNotImplemented
}
func (f *fakeSession) Logout(context.Context) error { return ErrNotImplemented }
