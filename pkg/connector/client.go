// mautrix-zalo - A Matrix-Zalo puppeting bridge.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
)

const (
	// StateErrorUnimplemented is sent when no Zalo session client is configured.
	StateErrorUnimplemented status.BridgeStateErrorCode = "zalo-network-unimplemented"
	// StateErrorSessionMissing is sent when a stored login has no zpw_sek cookie.
	StateErrorSessionMissing status.BridgeStateErrorCode = "zalo-session-missing"
	// StateErrorNotReady is sent when chats were listed but cannot be queued.
	StateErrorNotReady status.BridgeStateErrorCode = "zalo-bridge-not-ready"
	// StateErrorNetwork is sent for any other session-client failure.
	StateErrorNetwork status.BridgeStateErrorCode = "zalo-network-error"
)

func init() {
	status.BridgeStateHumanErrors[StateErrorUnimplemented] = "Zalo network client is not implemented"
	status.BridgeStateHumanErrors[StateErrorSessionMissing] = "Zalo session cookie is missing"
	status.BridgeStateHumanErrors[StateErrorNotReady] = "Bridge event queue is not available"
	status.BridgeStateHumanErrors[StateErrorNetwork] = "Zalo session client returned an error"
}

// ZaloClient is one remote login's NetworkAPI.
// A nil session means the Zalo client is absent. Methods then return ErrNotImplemented
// instead of reporting the bridge connected.
type ZaloClient struct {
	connector    *ZaloConnector
	login        *bridgev2.UserLogin
	meta         *UserLoginMetadata
	session      Session
	remoteUserID networkid.UserID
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
	if c == nil || c.meta == nil || c.meta.Cookies[SessionCookieName] == "" {
		return nil, status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      StateErrorSessionMissing,
			Message:    "stored Zalo session has no zpw_sek cookie",
		}
	}
	opener := UnimplementedSessionOpener
	if c.connector != nil {
		opener = c.connector.opener()
	}
	session, err := opener(ctx, cloneCookies(c.meta.Cookies))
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

func (c *ZaloClient) Disconnect() {}

func (c *ZaloClient) IsLoggedIn() bool {
	return c != nil && c.session != nil && c.remoteUserID != ""
}

func (c *ZaloClient) LogoutRemote(ctx context.Context) {
	if c == nil || c.session == nil {
		return
	}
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
	loginID, err := MakeUserLoginID(userID)
	if err != nil {
		return bridgev2.EventSender{}, err
	}
	return bridgev2.EventSender{
		IsFromMe:    c != nil && c.remoteUserID != "" && sender == c.remoteUserID,
		SenderLogin: loginID,
		Sender:      sender,
	}, nil
}

func unixMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
