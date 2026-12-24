// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
	"go.mau.fi/util/exmime"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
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
	loginMu       sync.RWMutex // bridgev2 polls IsLoggedIn while Connect publishes the session
	session       Session
	remoteUserID  networkid.UserID
	pollCancel    context.CancelFunc
	pollMu        sync.Mutex
	outboxMu      [64]sync.Mutex
	echoes        echoWindow
	seenMessages  map[string]struct{}
	baselineReady bool
	phoneSync     phoneSyncState
	sentReactions sentReactionSet
	pollCreating  sync.Map // Chats where a poll from Beeper is being created.
	avatarMu      sync.Mutex
	avatarFailed  map[string]time.Time

	historyFailures historyFailures
	calls           callTracker
	members         memberSync
	friendCache     friendList
	typing          typingThrottle
}

type remoteAvatarDownloader interface {
	DownloadAvatar(context.Context, string) ([]byte, string, error)
}

const (
	ghostAvatarTimeout = 15 * time.Second
	ghostAvatarBackoff = 30 * time.Minute
)

// ghostAvatarUpdate returns a ghost ExtraUpdates hook that sets a contact's
// avatar. bridgev2's own Avatar.Get path uploads with the ghost's intent,
// which hungryserv rejects (media/create as a ghost fails with a FOREIGN KEY
// error), so the image is uploaded by the bridge bot and only the resulting
// MXC is applied to the ghost. The logged-in account gets no ghost avatar.
// A failed download keeps the cached avatar and is not retried for a while.
func (c *ZaloClient) ghostAvatarUpdate(user RemoteUser) bridgev2.ExtraUpdater[*bridgev2.Ghost] {
	if c == nil || c.session == nil || user.AvatarURL == "" || !transport.TrustedZaloDownloadURL(user.AvatarURL) {
		return nil
	}
	if c.remoteUserID != "" && user.ID == string(c.remoteUserID) {
		return nil
	}
	downloader, ok := c.session.(remoteAvatarDownloader)
	if !ok {
		return nil
	}
	avatarURL := user.AvatarURL
	avatarID := networkid.AvatarID(avatarURL)
	return func(ctx context.Context, ghost *bridgev2.Ghost) bool {
		if ghost == nil || ghost.Ghost == nil {
			return false
		}
		if ghost.AvatarID == avatarID && ghost.AvatarMXC != "" {
			if ghost.AvatarSet {
				return false
			}
			// Uploaded earlier but never applied to the profile: re-apply.
			return applyGhostAvatar(ctx, ghost, &bridgev2.Avatar{ID: avatarID, MXC: ghost.AvatarMXC, Hash: ghost.AvatarHash})
		}
		if c.avatarBackingOff(avatarURL) {
			return false
		}
		bot := c.bridgeBot()
		if bot == nil {
			return false
		}
		fetchCtx, cancel := context.WithTimeout(ctx, ghostAvatarTimeout)
		data, mimeType, err := downloader.DownloadAvatar(fetchCtx, avatarURL)
		cancel()
		if err == nil && len(data) == 0 {
			err = errors.New("zalo: avatar download returned no data")
		}
		if err != nil {
			c.markAvatarFailed(avatarURL)
			zerolog.Ctx(ctx).Debug().Str("error", stripQuery(err.Error())).Msg("Failed to download Zalo contact avatar")
			return false
		}
		hash := sha256.Sum256(data)
		if hash == ghost.AvatarHash && ghost.AvatarMXC != "" {
			ghost.AvatarID = avatarID
			return true
		}
		if sniffed := sniffImageMIME(data); strings.HasPrefix(sniffed, "image/") {
			mimeType = sniffed
		}
		mxc, _, err := bot.UploadMedia(ctx, "", data, "avatar"+exmime.ExtensionFromMimetype(mimeType), mimeType)
		if err != nil || mxc == "" {
			c.markAvatarFailed(avatarURL)
			zerolog.Ctx(ctx).Warn().AnErr("error", err).Msg("Failed to upload Zalo contact avatar")
			return false
		}
		return applyGhostAvatar(ctx, ghost, &bridgev2.Avatar{ID: avatarID, MXC: mxc, Hash: hash})
	}
}

func applyGhostAvatar(ctx context.Context, ghost *bridgev2.Ghost, avatar *bridgev2.Avatar) bool {
	replaceEntire, bridgeName := false, bridgev2.BridgeName{}
	if ghost.Bridge != nil && ghost.Bridge.Matrix != nil && ghost.Bridge.Network != nil {
		replaceEntire = ghost.Bridge.Matrix.GetCapabilities().ReplaceEntireProfile
		bridgeName = ghost.Bridge.Network.GetName()
	}
	return setGhostAvatar(ctx, ghost, avatar, replaceEntire, bridgeName)
}

// setGhostAvatar applies an already uploaded avatar. When the homeserver only
// accepts whole-profile replacement (hungryserv answers the avatar_url
// endpoint with 404 for ghosts), the full profile is sent the way bridgev2's
// own pushProfileChanges builds it: Beeper contact fields merged over the
// ghost's extra profile, plus the display name and the new avatar_url.
func setGhostAvatar(ctx context.Context, ghost *bridgev2.Ghost, avatar *bridgev2.Avatar, replaceEntire bool, bridgeName bridgev2.BridgeName) bool {
	if !replaceEntire {
		return ghost.UpdateAvatar(ctx, avatar)
	}
	profile := make(map[string]any, len(ghost.ExtraProfile)+8)
	for key, value := range ghost.ExtraProfile {
		profile[key] = json.RawMessage(value)
	}
	base, err := json.Marshal(&event.BeeperProfileExtra{
		RemoteID:     string(ghost.ID),
		Identifiers:  ghost.Identifiers,
		Service:      bridgeName.BeeperBridgeType,
		Network:      bridgeName.NetworkID,
		IsNetworkBot: ghost.IsBot,
	})
	if err == nil {
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(base, &fields); err == nil {
			for key, value := range fields {
				profile[key] = value
			}
		}
	}
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to build Zalo ghost profile")
		return false
	}
	if ghost.Name != "" {
		profile["displayname"] = ghost.Name
	}
	profile["avatar_url"] = avatar.MXC
	err = ghost.Intent.SetProfile(ctx, profile)
	if errors.Is(err, mautrix.MNotFound) {
		// The homeserver has no profile for this ghost: the appservice was
		// re-registered and its users are gone, while the bridge state
		// store still marks them registered. Register again and retry.
		if regErr := registerGhost(ctx, ghost.Intent); regErr != nil {
			zerolog.Ctx(ctx).Warn().Err(regErr).Msg("Failed to re-register Zalo ghost")
		} else {
			err = ghost.Intent.SetProfile(ctx, profile)
		}
	}
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to set Zalo contact avatar")
		return false
	}
	ghost.AvatarID = avatar.ID
	ghost.AvatarMXC = avatar.MXC
	ghost.AvatarHash = avatar.Hash
	ghost.AvatarSet = true
	return true
}

// registerGhost registers a ghost user with the homeserver, bypassing the
// state store's cached "registered" flag. A user that already exists is fine.
var registerGhost = func(ctx context.Context, intent bridgev2.MatrixAPI) error {
	as, ok := intent.(*matrix.ASIntent)
	if !ok {
		return fmt.Errorf("zalo: cannot register ghost intent %T", intent)
	}
	if err := as.Matrix().Register(ctx); err != nil && !errors.Is(err, mautrix.MUserInUse) {
		return err
	}
	return nil
}

func (c *ZaloClient) bridgeBot() bridgev2.MatrixAPI {
	if c == nil || c.login == nil || c.login.Bridge == nil {
		return nil
	}
	return c.login.Bridge.Bot
}

func (c *ZaloClient) avatarBackingOff(avatarURL string) bool {
	c.avatarMu.Lock()
	defer c.avatarMu.Unlock()
	failed, ok := c.avatarFailed[avatarURL]
	return ok && time.Since(failed) < ghostAvatarBackoff
}

func (c *ZaloClient) markAvatarFailed(avatarURL string) {
	c.avatarMu.Lock()
	defer c.avatarMu.Unlock()
	if c.avatarFailed == nil {
		c.avatarFailed = make(map[string]time.Time)
	}
	c.avatarFailed[avatarURL] = time.Now()
}

var (
	_ bridgev2.NetworkAPI                    = (*ZaloClient)(nil)
	_ bridgev2.NetworkAPIWithUserID          = (*ZaloClient)(nil)
	_ bridgev2.BackfillingNetworkAPI         = (*ZaloClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*ZaloClient)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI    = (*ZaloClient)(nil)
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
		c.resumeFirstSync(ctx)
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
	if c.login != nil && c.login.UserLogin != nil && c.login.ID != "" && string(c.login.ID) != account.UserID {
		return nil, status.BridgeState{StateEvent: status.StateBadCredentials, Error: StateErrorSessionIncomplete, Message: "stored login belongs to a different Zalo account"}
	}
	c.setSession(session, userID)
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
	if directory, ok := session.(interface {
		ListGroups(context.Context) ([]RemoteChat, error)
	}); ok {
		groups, groupErr := directory.ListGroups(ctx)
		if groupErr != nil {
			zerolog.Ctx(ctx).Warn().Msg("Zalo group directory incomplete")
		}
		chats = mergeGroups(chats, groups)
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
	if c == nil {
		return false
	}
	c.loginMu.RLock()
	defer c.loginMu.RUnlock()
	return c.session != nil && c.remoteUserID != ""
}

func (c *ZaloClient) setSession(session Session, uid networkid.UserID) {
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	c.session, c.remoteUserID = session, uid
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
	c.setSession(nil, "")
}

func (c *ZaloClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	if c == nil {
		return false
	}
	c.loginMu.RLock()
	defer c.loginMu.RUnlock()
	return c.session != nil && c.remoteUserID != "" && userID == c.remoteUserID
}

func (c *ZaloClient) GetUserID() networkid.UserID {
	if c == nil {
		return ""
	}
	c.loginMu.RLock()
	defer c.loginMu.RUnlock()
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
