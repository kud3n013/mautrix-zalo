// SPDX-License-Identifier: Apache-2.0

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

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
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
		if errors.Is(err, ErrNotImplemented) {
			return nil, err
		}
		// Groups and senders who are not friends are not in the friend list,
		// but a live message still needs a room. Build the minimal chat.
		zerolog.Ctx(ctx).Debug().Str("chat_id", string(portal.ID)).Str("error", stripQuery(err.Error())).Msg("Chat not in Zalo friend list; using minimal chat info")
		chat = c.minimalChat(string(portal.ID))
	}
	info, err := c.chatInfo(chat)
	if err != nil {
		return nil, err
	}
	c.queueGroupMembers(chat)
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
		// Group members and new contacts are not friends; fall back to the
		// dName seen on their live messages.
		name := c.knownName(string(ghost.ID))
		if name == "" || errors.Is(err, ErrNotImplemented) {
			return nil, err
		}
		user = RemoteUser{ID: string(ghost.ID), DisplayName: name}
	}
	return c.userInfo(user)
}

// planChatResyncs turns a session chat list into portal events.
// Direct chats and groups are included. Other kinds are returned in skipped so
// the caller can report them instead of creating a portal.
func (c *ZaloClient) planChatResyncs(ctx context.Context, chats []RemoteChat) ([]*simplevent.ChatResync, []string, error) {
	events := make([]*simplevent.ChatResync, 0, len(chats))
	var skipped []string
	latest, err := c.history().latestByChat(ctx, c.loginID())
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Could not load stored history for chat resync")
	}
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
		if ts, found := latest[string(evt.PortalKey.ID)]; found {
			evt.ChatInfo.CanBackfill = true
			setHistoryBoundary(evt, ts)
			delete(latest, string(evt.PortalKey.ID))
		}
		events = append(events, evt)
	}
	// A crash after a phone batch was saved may have prevented its resync.
	// Restore these rooms from the saved thread identity, preserving groups.
	for chatID, ts := range latest {
		evt, ok := c.phoneSyncResync(nil, chatID, phoneSyncThread{newest: ts, isGroup: zalolib.IsGroupConversationID(chatID)})
		if !ok {
			skipped = append(skipped, chatID)
			continue
		}
		evt.ChatInfo.CanBackfill = true
		events = append(events, evt)
	}
	return events, skipped, nil
}

func (c *ZaloClient) chatResync(ctx context.Context, chat RemoteChat) (*simplevent.ChatResync, error) {
	chat = groupSafeChat(chat)
	if chat.Kind != ChatKindDM && chat.Kind != ChatKindGroup {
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
			PostHandleFunc: func(context.Context, *bridgev2.Portal) { c.queueGroupMembers(chat) },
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

// minimalChat describes a chat the session could not list: a "g" group id
// becomes a group, anything else a DM with that user.
func (c *ZaloClient) minimalChat(chatID string) RemoteChat {
	if zalolib.IsGroupConversationID(chatID) {
		return RemoteChat{ID: chatID, Kind: ChatKindGroup}
	}
	members := []RemoteUser{{ID: chatID, DisplayName: c.knownName(chatID)}}
	if c != nil && c.remoteUserID != "" && string(c.remoteUserID) != chatID {
		members = append(members, RemoteUser{ID: string(c.remoteUserID)})
	}
	return RemoteChat{ID: chatID, Kind: ChatKindDM, Members: members}
}

// groupSafeChat makes every identifiable group a ChatKindGroup under its "g"
// conversation id, so a group is never opened as a DM or keyed by its bare id.
// The group id itself is dropped from the members: the chat list names the
// peer by the chat id, which for a group is not a user.
func groupSafeChat(chat RemoteChat) RemoteChat {
	if chat.Kind == ChatKindDM && zalolib.IsGroupConversationID(chat.ID) {
		chat.Kind = ChatKindGroup
	}
	if chat.Kind != ChatKindGroup {
		return chat
	}
	rawID := chat.ID
	chat.ID = zalolib.GroupConversationID(rawID)
	members := make([]RemoteUser, 0, len(chat.Members))
	for _, member := range chat.Members {
		if member.ID != rawID && member.ID != chat.ID {
			members = append(members, member)
		}
	}
	chat.Members = members
	return chat
}

// groupChatInfo builds a group room. Its members are added afterwards by
// syncGroupMembers, so the list always includes the logged-in user and is
// never marked full.
func (c *ZaloClient) groupChatInfo(chat RemoteChat) (*bridgev2.ChatInfo, error) {
	if !zalolib.IsGroupConversationID(chat.ID) {
		return nil, fmt.Errorf("zalo: group chat id %q has no %q prefix", chat.ID, zalolib.GroupIDPrefix)
	}
	if _, err := MakePortalID(chat.ID); err != nil {
		return nil, fmt.Errorf("zalo: chat id: %w", err)
	}
	roomType := database.RoomTypeDefault
	info := &bridgev2.ChatInfo{
		Type: &roomType,
		Members: &bridgev2.ChatMemberList{
			IsFull:    false,
			MemberMap: make(bridgev2.ChatMemberMap, len(chat.Members)+1),
			// Beeper offers @room only to users who may notify the room.
			// Zalo decides who can mention everyone.
			PowerLevels: &bridgev2.PowerLevelOverrides{RoomMention: ptr.Ptr(0)},
		},
	}
	if chat.Title != "" {
		title := chat.Title
		info.Name = &title
	}
	members := chat.Members
	if c != nil && c.remoteUserID != "" {
		members = append(append([]RemoteUser(nil), members...), RemoteUser{ID: string(c.remoteUserID)})
	}
	for _, member := range members {
		sender, err := c.liveSender(member.ID)
		if err != nil {
			return nil, fmt.Errorf("zalo: chat member: %w", err)
		}
		if _, ok := info.Members.MemberMap[sender.Sender]; ok {
			continue
		}
		chatMember := bridgev2.ChatMember{EventSender: sender, Membership: event.MembershipJoin}
		if !sender.IsFromMe && member.DisplayName != "" {
			userInfo, err := c.userInfo(member)
			if err != nil {
				return nil, err
			}
			chatMember.UserInfo = userInfo
		}
		info.Members.MemberMap[sender.Sender] = chatMember
	}
	return info, nil
}

func (c *ZaloClient) chatInfo(chat RemoteChat) (*bridgev2.ChatInfo, error) {
	chat = groupSafeChat(chat)
	if chat.Kind == ChatKindGroup {
		return c.groupChatInfo(chat)
	}
	if chat.Kind != ChatKindDM {
		return nil, ErrUnsupportedChat
	}
	if _, err := MakePortalID(chat.ID); err != nil {
		return nil, fmt.Errorf("zalo: chat id: %w", err)
	}
	recipient, err := MakeUserID(chat.ID)
	if err != nil {
		return nil, fmt.Errorf("zalo: chat recipient: %w", err)
	}
	info := &bridgev2.ChatInfo{
		CanBackfill: false,
		Members: &bridgev2.ChatMemberList{
			IsFull:           len(chat.Members) > 0,
			TotalMemberCount: len(chat.Members),
			OtherUserID:      recipient,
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
	return &bridgev2.UserInfo{
		Identifiers:  []string{string(userID)},
		Name:         ptr.Ptr(c.displayname(user.DisplayName, string(userID))),
		ExtraUpdates: c.ghostAvatarUpdate(user),
	}, nil
}

func (c *ZaloClient) displayname(name, userID string) string {
	cfg := Config{}
	if c != nil && c.connector != nil {
		cfg = c.connector.Config
	}
	return cfg.FormatDisplayname(name, userID)
}

// A phone import can add a sibling at the exact millisecond already bridged.
// FetchMessages checks IDs before converting or uploading that sibling.
func setHistoryBoundary(evt *simplevent.ChatResync, ts int64) {
	evt.LatestMessageTS = unixMillis(ts)
	evt.CheckNeedsBackfillFunc = func(_ context.Context, latest *database.Message) (bool, error) {
		return ts > 0 && (latest == nil || latest.Timestamp.UnixMilli() <= ts), nil
	}
}
