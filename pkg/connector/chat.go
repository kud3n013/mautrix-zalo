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

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
)

func (c *ZaloClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	if c == nil || c.session == nil {
		return nil, ErrNotImplemented
	}
	if portal == nil || portal.Portal == nil || portal.ID == "" {
		return nil, fmt.Errorf("zalo: chat info request is missing a portal id")
	}
	chat, err := c.session.GetChat(ctx, string(portal.ID))
	if err != nil {
		return nil, err
	}
	info, err := c.chatInfo(chat)
	if err != nil {
		return nil, err
	}
	return info, nil
}

func (c *ZaloClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	if c == nil || c.session == nil {
		return nil, ErrNotImplemented
	}
	if ghost == nil || ghost.Ghost == nil || ghost.ID == "" {
		return nil, fmt.Errorf("zalo: user info request is missing a ghost id")
	}
	user, err := c.session.GetUser(ctx, string(ghost.ID))
	if err != nil {
		return nil, err
	}
	return c.userInfo(user)
}

// planChatResyncs turns a session chat list into portal events.
// Only direct chats are included. Other kinds are returned in skipped so the
// caller can report them instead of creating a portal.
func (c *ZaloClient) planChatResyncs(ctx context.Context, chats []RemoteChat) ([]*simplevent.ChatResync, []string, error) {
	events := make([]*simplevent.ChatResync, 0, len(chats))
	var skipped []string
	for _, chat := range chats {
		evt, err := c.chatResync(ctx, chat)
		if err != nil {
			if errors.Is(err, ErrUnsupportedChat) {
				id := chat.ID
				if id == "" {
					id = "(missing id)"
				}
				skipped = append(skipped, id)
				continue
			}
			return nil, skipped, err
		}
		events = append(events, evt)
	}
	return events, skipped, nil
}

func (c *ZaloClient) chatResync(ctx context.Context, chat RemoteChat) (*simplevent.ChatResync, error) {
	if chat.Kind != ChatKindDM {
		return nil, ErrUnsupportedChat
	}
	info, err := c.chatInfo(chat)
	if err != nil {
		return nil, err
	}
	key, err := c.portalKey(chat.ID)
	if err != nil {
		return nil, err
	}
	return &simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    key,
			CreatePortal: true,
			LogContext: func(log zerolog.Context) zerolog.Context {
				return log.Str("chat_id", chat.ID)
			},
		},
		ChatInfo: info,
	}, nil
}

func (c *ZaloClient) portalKey(chatID string) (networkid.PortalKey, error) {
	portalID, err := MakePortalID(chatID)
	if err != nil {
		return networkid.PortalKey{}, err
	}
	key := networkid.PortalKey{ID: portalID}
	// Every portal is per-login. Shared group rooms are not implemented.
	if c != nil && c.login != nil {
		key.Receiver = c.login.ID
	}
	return key, nil
}

func (c *ZaloClient) chatInfo(chat RemoteChat) (*bridgev2.ChatInfo, error) {
	if chat.Kind != ChatKindDM {
		return nil, ErrUnsupportedChat
	}
	if _, err := MakePortalID(chat.ID); err != nil {
		return nil, fmt.Errorf("zalo: chat id: %w", err)
	}
	info := &bridgev2.ChatInfo{
		CanBackfill: false,
		Members: &bridgev2.ChatMemberList{
			IsFull:           len(chat.Members) > 0,
			TotalMemberCount: len(chat.Members),
			MemberMap:        make(bridgev2.ChatMemberMap, len(chat.Members)),
		},
	}
	roomType := database.RoomTypeDM
	info.Type = &roomType
	if chat.Title != "" {
		title := chat.Title
		info.Name = &title
	}
	for _, member := range chat.Members {
		sender, err := c.eventSender(member.ID)
		if err != nil {
			return nil, fmt.Errorf("zalo: chat member: %w", err)
		}
		userInfo, err := c.userInfo(member)
		if err != nil {
			return nil, err
		}
		info.Members.MemberMap[sender.Sender] = bridgev2.ChatMember{
			EventSender: sender,
			Membership:  event.MembershipJoin,
			UserInfo:    userInfo,
		}
	}
	return info, nil
}

func (c *ZaloClient) userInfo(user RemoteUser) (*bridgev2.UserInfo, error) {
	userID, err := MakeUserID(user.ID)
	if err != nil {
		return nil, fmt.Errorf("zalo: user id: %w", err)
	}
	cfg := Config{}
	if c != nil && c.connector != nil {
		cfg = c.connector.Config
	}
	name := cfg.FormatDisplayname(user.DisplayName, string(userID))
	return &bridgev2.UserInfo{
		Identifiers: []string{string(userID)},
		Name:        ptr.Ptr(name),
	}, nil
}
