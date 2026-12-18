// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
)

const (
	// StateErrorUnimplemented is sent when no Zalo session client is configured.
	StateErrorUnimplemented status.BridgeStateErrorCode = "zalo-network-unimplemented"
	// StateErrorSessionIncomplete is sent when stored credentials are not a full
	// session. A cookie alone cannot open an encrypted session.
	StateErrorSessionIncomplete status.BridgeStateErrorCode = "zalo-session-incomplete"
	// StateErrorNotReady is sent when chats were listed but cannot be queued.
	StateErrorNotReady status.BridgeStateErrorCode = "zalo-bridge-not-ready"
	// StateErrorNetwork is sent for any other session-client failure.
	StateErrorNetwork status.BridgeStateErrorCode = "zalo-network-error"
)

func init() {
	status.BridgeStateHumanErrors[StateErrorUnimplemented] = "Zalo network client is not implemented"
	status.BridgeStateHumanErrors[StateErrorSessionIncomplete] = "Stored Zalo session is incomplete"
	status.BridgeStateHumanErrors[StateErrorNotReady] = "Bridge event queue is not available"
	status.BridgeStateHumanErrors[StateErrorNetwork] = "Zalo session client returned an error"
}

// ZaloClient is one remote login's NetworkAPI. A nil session means the
// session opener failed or is absent; methods then avoid claiming connectivity.
type ZaloClient struct {
	connector     *ZaloConnector
	login         *bridgev2.UserLogin
	meta          *UserLoginMetadata
	session       Session
	remoteUserID  networkid.UserID
	pollCancel    context.CancelFunc
	pollMu        sync.Mutex
	seenMessages  map[string]struct{}
	baselineReady bool
	phoneSync     phoneSyncState
}

type remoteAvatarDownloader interface {
	DownloadAvatar(context.Context, string) ([]byte, string, error)
}

func (c *ZaloClient) avatarForUser(user RemoteUser) *bridgev2.Avatar {
	if c == nil || c.session == nil || user.AvatarURL == "" || !transport.TrustedZaloDownloadURL(user.AvatarURL) {
		return nil
	}
	downloader, ok := c.session.(remoteAvatarDownloader)
	if !ok {
		return nil
	}
	avatarURL := user.AvatarURL
	return &bridgev2.Avatar{
		ID: networkid.AvatarID(avatarURL),
		Get: func(ctx context.Context) ([]byte, error) {
			data, _, err := downloader.DownloadAvatar(ctx, avatarURL)
			if err == nil && len(data) == 0 {
				// bridgev2 would upload and publish the empty body.
				err = errors.New("zalo: avatar download returned no data")
			}
			return data, err
		},
	}
}

var (
	_ bridgev2.NetworkAPI                    = (*ZaloClient)(nil)
	_ bridgev2.NetworkAPIWithUserID          = (*ZaloClient)(nil)
	_ bridgev2.BackfillingNetworkAPI         = (*ZaloClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*ZaloClient)(nil)
)

func (z *ZaloConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	if login == nil {
		return fmt.Errorf("zalo: nil user login")
	}
	meta, ok := login.Metadata.(*UserLoginMetadata)
	if !ok || meta == nil {
		return fmt.Errorf("zalo: user login metadata is %T, want *UserLoginMetadata", login.Metadata)
	}
	login.Client = &ZaloClient{
		connector: z,
		login:     login,
		meta:      meta,
	}
	return nil
}

func (c *ZaloClient) Connect(ctx context.Context) {
	c.sendState(status.BridgeState{StateEvent: status.StateConnecting})
	events, state := c.connectOutcome(ctx)
	if state.StateEvent == status.StateConnected && len(events) > 0 && !c.canQueue() {
		state = status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      StateErrorNotReady,
			Message:    "chat list was read, but the bridge event queue is not available",
		}
		events = nil
	}
	if state.StateEvent == status.StateConnected && c.canQueue() {
		for _, evt := range events {
			c.login.QueueRemoteEvent(evt)
		}
		c.startPoller()
	}
	if state.StateEvent != status.StateConnected && state.Message != "" {
		message := state.Message
		if query := strings.IndexByte(message, '?'); query >= 0 {
			message = message[:query]
		}
		zerolog.Ctx(ctx).Warn().Str("error", message).Msg("Zalo connection failed")
	}
	c.sendState(state)
}

func (c *ZaloClient) canQueue() bool {
	return c != nil && c.login != nil && c.login.Bridge != nil
}

func (c *ZaloClient) sendState(state status.BridgeState) {
	if c == nil || c.login == nil {
		return
	}
	c.login.BridgeState.Send(state)
}

// connectOutcome decides the bridge state without queueing Matrix events.
// StateConnected is returned only after a session client listed chats.
func (c *ZaloClient) connectOutcome(ctx context.Context) ([]*simplevent.ChatResync, status.BridgeState) {
	if c == nil || c.meta == nil || c.meta.SessionMetadata == nil {
		return nil, status.BridgeState{StateEvent: status.StateBadCredentials, Error: StateErrorSessionIncomplete, Message: "stored Zalo session has no metadata"}
	}
	if err := c.meta.SessionMetadata.Validate(); err != nil {
		return nil, status.BridgeState{StateEvent: status.StateBadCredentials, Error: StateErrorSessionIncomplete, Message: "stored Zalo session is incomplete"}
	}
	if c.meta.Cookies[SessionCookieName] != c.meta.SessionMetadata.ZpwSek {
		return nil, status.BridgeState{StateEvent: status.StateBadCredentials, Error: StateErrorSessionIncomplete, Message: "stored Zalo session cookie does not match metadata"}
	}
	opener := UnimplementedSessionOpener
	if c.connector != nil {
		opener = c.connector.opener()
	}
	session, err := opener(ctx, c.meta.SessionMetadata)
	if err != nil {
		return nil, stateForErr(err)
	}
	account, err := session.Account(ctx)
	if err != nil {
		return nil, stateForErr(err)
	}
	userID, err := MakeUserID(account.UserID)
	if err != nil {
		return nil, stateForErr(fmt.Errorf("zalo: session user id: %w", err))
	}
	c.session = session
	c.remoteUserID = userID
	if provider, ok := session.(interface{ SessionMetadata() SessionMetadata }); ok {
		refreshed := provider.SessionMetadata()
		if refreshed.ZpwSek == c.meta.Cookies[SessionCookieName] {
			if err := refreshed.Validate(); err == nil {
				c.meta.SessionMetadata = &refreshed
			}
		}
	}
	c.refreshRemoteProfile(ctx, account)
	chats, err := session.ListChats(ctx)
	if err != nil {
		return nil, stateForErr(err)
	}
	events, skipped, err := c.planChatResyncs(ctx, chats)
	if err != nil {
		return nil, stateForErr(err)
	}
	state := status.BridgeState{StateEvent: status.StateConnected}
	if len(skipped) > 0 {
		state.Message = fmt.Sprintf("skipped %d unsupported chats", len(skipped))
		state.Info = map[string]any{"unsupported_chats": skipped}
		zerolog.Ctx(ctx).Error().Strs("chat_ids", skipped).Msg("Skipped unsupported Zalo chats")
	}
	return events, state
}

func (c *ZaloClient) refreshRemoteProfile(ctx context.Context, account RemoteAccount) {
	if c == nil || c.login == nil {
		return
	}
	if account.UserID != "" {
		if c.meta != nil {
			c.meta.UserID = account.UserID
		}
		c.login.RemoteProfile.Username = account.UserID
	}
	if account.DisplayName != "" {
		c.login.RemoteName = account.DisplayName
		if c.meta != nil {
			c.meta.DisplayName = account.DisplayName
		}
		c.login.RemoteProfile.Name = account.DisplayName
	}
	if account.Phone != "" {
		if c.meta != nil {
			c.meta.Phone = account.Phone
		}
		c.login.RemoteProfile.Phone = account.Phone
	}

	avatarNeedsUpdate := account.AvatarURL != "" && (c.meta == nil || c.meta.AvatarURL != account.AvatarURL || c.login.RemoteProfile.Avatar == "")
	if avatarNeedsUpdate && c.login.Bridge != nil && c.login.Bridge.Bot != nil {
		if downloader, ok := c.session.(remoteAvatarDownloader); ok {
			avatar, mimeType, err := downloader.DownloadAvatar(ctx, account.AvatarURL)
			if err == nil && len(avatar) == 0 {
				err = errors.New("zalo: avatar download returned no data")
			}
			if err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to download Zalo account avatar")
			} else {
				uri, _, err := c.login.Bridge.Bot.UploadMedia(ctx, "", avatar, "zalo-account-avatar", mimeType)
				if err != nil {
					zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to upload Zalo account avatar")
				} else {
					if uri == "" {
						zerolog.Ctx(ctx).Warn().Msg("Matrix returned an empty URI for Zalo account avatar")
					} else {
						c.login.RemoteProfile.Avatar = uri
						if c.meta != nil {
							c.meta.AvatarURL = account.AvatarURL
						}
					}
				}
			}
		}
	}

	if c.login.Bridge != nil && c.login.Bridge.DB != nil {
		if err := c.login.Save(ctx); err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to save Zalo account profile")
		}
	}
}

func stateForErr(err error) status.BridgeState {
	code := StateErrorNetwork
	if errors.Is(err, ErrNotImplemented) {
		code = StateErrorUnimplemented
	}
	message := ""
	if err != nil {
		message = err.Error()
	}
	return status.BridgeState{
		StateEvent: status.StateUnknownError,
		Error:      code,
		Message:    message,
	}
}

func (c *ZaloClient) Disconnect() {
	if c == nil {
		return
	}
	c.pollMu.Lock()
	if c.pollCancel != nil {
		c.pollCancel()
		c.pollCancel = nil
	}
	c.pollMu.Unlock()
}

func (c *ZaloClient) IsLoggedIn() bool {
	return c != nil && c.session != nil && c.remoteUserID != ""
}

func (c *ZaloClient) LogoutRemote(ctx context.Context) {
	if c == nil || c.session == nil {
		return
	}
	c.Disconnect()
	err := c.session.Logout(ctx)
	if err != nil && !errors.Is(err, ErrNotImplemented) {
		zerolog.Ctx(ctx).Err(err).Msg("Zalo logout failed")
	}
	if errors.Is(err, ErrNotImplemented) {
		zerolog.Ctx(ctx).Warn().Msg("Zalo logout is not implemented; local session was dropped and the remote cookie was not revoked")
	}
	c.session = nil
	c.remoteUserID = ""
}

func (c *ZaloClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return c.IsLoggedIn() && userID == c.remoteUserID
}

func (c *ZaloClient) GetUserID() networkid.UserID {
	if c == nil {
		return ""
	}
	return c.remoteUserID
}

func (c *ZaloClient) eventSender(userID string) (bridgev2.EventSender, error) {
	sender, err := MakeUserID(userID)
	if err != nil {
		return bridgev2.EventSender{}, err
	}
	if c == nil || c.remoteUserID == "" || sender != c.remoteUserID {
		return bridgev2.EventSender{Sender: sender}, nil
	}
	loginID := networkid.UserLoginID("")
	if c.login != nil {
		loginID = c.login.ID
	}
	if loginID == "" {
		loginID, err = MakeUserLoginID(string(c.remoteUserID))
		if err != nil {
			return bridgev2.EventSender{}, err
		}
	}
	return bridgev2.EventSender{IsFromMe: true, SenderLogin: loginID, Sender: sender}, nil
}

func unixMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
