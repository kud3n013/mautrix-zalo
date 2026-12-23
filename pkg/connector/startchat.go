// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

const (
	friendListTTL    = 5 * time.Minute
	maxSearchResults = 50
	// Zalo user ids are longer than any phone number, which has at most 15 digits.
	minPhoneDigits = 8
	maxPhoneDigits = 15

	phoneNotFound = 216
)

// phoneLookupLimits are the codes for which the web client says when phone
// numbers can be looked up again.
var phoneLookupLimits = []int64{312, 313}

var (
	errUserNotFound     = errors.New("zalo: user not found")
	errChatIdentifier   = bridgev2.WrapRespErr(errors.New("enter a phone number, or search for a Zalo friend by name"), mautrix.MInvalidParam)
	errChatSelf         = bridgev2.WrapRespErr(errors.New("this is your own Zalo account"), mautrix.MInvalidParam)
	errChatNoUser       = bridgev2.WrapRespErr(errors.New("no Zalo account was found for this ID"), mautrix.MNotFound)
	errChatNoPhone      = bridgev2.WrapRespErr(errors.New("no Zalo account was found for this phone number. Its owner may not allow others to find them by phone number"), mautrix.MNotFound)
	errChatPhoneLimit   = bridgev2.WrapRespErr(errors.New("Zalo doesn't allow more phone number searches for now. Try again later"), mautrix.MLimitExceeded)
	errPhoneLookupReply = errors.New("zalo: phone lookup returned no user")
)

var (
	_ bridgev2.IdentifierResolvingNetworkAPI = (*ZaloClient)(nil)
	_ bridgev2.ContactListingNetworkAPI      = (*ZaloClient)(nil)
	_ bridgev2.UserSearchingNetworkAPI       = (*ZaloClient)(nil)
)

type phoneFinder interface {
	findByPhone(ctx context.Context, phone string) (RemoteUser, error)
}

// friendList keeps the last list, because each request loads every profile.
type friendList struct {
	mu    sync.Mutex
	at    time.Time
	users []RemoteUser
}

func (c *ZaloClient) friends(ctx context.Context) ([]RemoteUser, error) {
	c.friendCache.mu.Lock()
	defer c.friendCache.mu.Unlock()
	if c.friendCache.users != nil && time.Since(c.friendCache.at) < friendListTTL {
		return c.friendCache.users, nil
	}
	chats, err := c.session.ListChats(ctx)
	if err != nil {
		return nil, err
	}
	users := make([]RemoteUser, 0, len(chats))
	for _, chat := range chats {
		if chat = groupSafeChat(chat); chat.Kind != ChatKindDM || chat.ID == string(c.remoteUserID) || !validOpaqueID(chat.ID) {
			continue
		}
		user := RemoteUser{ID: chat.ID, DisplayName: chat.Title}
		for _, member := range chat.Members {
			if member.ID == chat.ID {
				user.AvatarURL = member.AvatarURL
			}
		}
		users = append(users, user)
	}
	c.friendCache.users, c.friendCache.at = users, time.Now()
	return users, nil
}

// ResolveIdentifier finds a person by phone number or Zalo user id. It only
// prepares the room. Zalo learns about the chat with the first message.
func (c *ZaloClient) ResolveIdentifier(ctx context.Context, identifier string, _ bool) (*bridgev2.ResolveIdentifierResponse, error) {
	if c == nil || c.session == nil || c.remoteUserID == "" {
		return nil, bridgev2.ErrNotLoggedIn
	}
	user, err := c.findPerson(ctx, strings.TrimSpace(identifier))
	if err != nil {
		return nil, err
	}
	if user.ID == string(c.remoteUserID) || user.ID == zalolib.SelfUID {
		return nil, errChatSelf
	}
	return c.resolved(ctx, user)
}

func (c *ZaloClient) findPerson(ctx context.Context, identifier string) (RemoteUser, error) {
	phone, isPhone := phoneNumber(identifier)
	if n, err := strconv.ParseUint(identifier, 10, 64); err == nil && n != 0 && identifier[0] != '0' {
		if identifier == string(c.remoteUserID) {
			return RemoteUser{}, errChatSelf
		}
		// A friend with a short id wins over a phone number without "+".
		friends, err := c.friends(ctx)
		if err != nil {
			return RemoteUser{}, err
		}
		if i := slices.IndexFunc(friends, func(u RemoteUser) bool { return u.ID == identifier }); i >= 0 {
			return friends[i], nil
		}
		if !isPhone {
			return c.findByID(ctx, identifier)
		}
	}
	if !isPhone {
		return RemoteUser{}, errChatIdentifier
	}
	finder, ok := c.session.(phoneFinder)
	if !ok {
		return RemoteUser{}, ErrNotImplemented
	}
	return finder.findByPhone(ctx, phone)
}

func (c *ZaloClient) findByID(ctx context.Context, id string) (RemoteUser, error) {
	user, err := c.session.GetUser(ctx, id)
	if err == nil && user.ID == id {
		return user, nil
	}
	if err != nil && !errors.Is(err, errUserNotFound) {
		return RemoteUser{}, err
	}
	// Someone seen in a group can be missing from the profile service.
	if name := c.knownName(id); name != "" {
		return RemoteUser{ID: id, DisplayName: name}, nil
	}
	return RemoteUser{}, errChatNoUser
}

// phoneNumber returns the digits with the country code. Like Zalo's own
// client, it reads a leading 0 as a Vietnamese number.
func phoneNumber(raw string) (string, bool) {
	raw = strings.TrimPrefix(raw, "tel:")
	digits, err := bridgev2.CleanNonInternationalPhoneNumber(raw)
	if err != nil {
		return "", false
	}
	international := strings.HasPrefix(digits, "+")
	digits = strings.TrimPrefix(digits, "+")
	if rest, ok := strings.CutPrefix(digits, "0"); ok {
		if international || strings.HasPrefix(rest, "0") {
			return "", false
		}
		digits = "84" + rest
	}
	return digits, len(digits) >= minPhoneDigits && len(digits) <= maxPhoneDigits
}

func (c *ZaloClient) resolved(ctx context.Context, user RemoteUser) (*bridgev2.ResolveIdentifierResponse, error) {
	resp, err := c.contact(ctx, user)
	if err != nil {
		return nil, err
	}
	if resp.UserInfo, err = c.userInfo(user); err != nil {
		return nil, err
	}
	resp.Chat.PortalInfo, err = c.chatInfo(RemoteChat{ID: user.ID, Title: user.DisplayName, Kind: ChatKindDM, Members: []RemoteUser{user, {ID: string(c.remoteUserID), DisplayName: c.ownName()}}})
	return resp, err
}

func (c *ZaloClient) ownName() string {
	if c.meta == nil {
		return ""
	}
	return c.meta.DisplayName
}

// contact describes a person for a list. An existing name is not refreshed,
// so that a list doesn't download every picture.
func (c *ZaloClient) contact(ctx context.Context, user RemoteUser) (*bridgev2.ResolveIdentifierResponse, error) {
	userID, err := MakeUserID(user.ID)
	if err != nil {
		return nil, err
	}
	key, err := c.portalKey(user.ID)
	if err != nil {
		return nil, err
	}
	resp := &bridgev2.ResolveIdentifierResponse{UserID: userID, Chat: &bridgev2.CreateChatResponse{PortalKey: key}}
	if c.canQueue() {
		if resp.Ghost, err = c.login.Bridge.GetGhostByID(ctx, networkid.UserID(user.ID)); err != nil {
			return nil, err
		}
	}
	if resp.Ghost == nil || resp.Ghost.Name == "" {
		resp.UserInfo, err = c.userInfo(user)
	}
	return resp, err
}

func (c *ZaloClient) GetContactList(ctx context.Context) ([]*bridgev2.ResolveIdentifierResponse, error) {
	return c.listContacts(ctx, "", 0)
}

// SearchUsers looks through the friend list. Zalo has no search for strangers
// by name.
func (c *ZaloClient) SearchUsers(ctx context.Context, query string) ([]*bridgev2.ResolveIdentifierResponse, error) {
	if query = foldName(query); query == "" {
		return nil, nil
	}
	return c.listContacts(ctx, query, maxSearchResults)
}

func (c *ZaloClient) listContacts(ctx context.Context, query string, limit int) ([]*bridgev2.ResolveIdentifierResponse, error) {
	if c == nil || c.session == nil || c.remoteUserID == "" {
		return nil, bridgev2.ErrNotLoggedIn
	}
	friends, err := c.friends(ctx)
	if err != nil {
		return nil, err
	}
	var out []*bridgev2.ResolveIdentifierResponse
	for _, user := range friends {
		if query != "" && !strings.Contains(foldName(user.DisplayName), query) {
			continue
		}
		contact, err := c.contact(ctx, user)
		if err != nil {
			return nil, err
		}
		if out = append(out, contact); len(out) == limit {
			break
		}
	}
	return out, nil
}

// foldName drops case and Vietnamese marks, so that "duc" finds "Đức".
func foldName(name string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case unicode.Is(unicode.Mn, r):
			return -1
		case r == 'đ' || r == 'Đ':
			return 'd'
		}
		return unicode.ToLower(r)
	}, norm.NFD.String(name)))
}

// findByPhone follows getUserByPhone in the web client, command 11420. Zalo
// limits how often it can be used, so it makes one attempt. The errors never
// contain the number.
func (s *liveSession) findByPhone(ctx context.Context, phone string) (RemoteUser, error) {
	s.mu.RLock()
	hosts := slices.Clone(s.meta.ServiceMap.Friend)
	payload := map[string]any{"phone": phone, "avatar_size": 240, "language": "vi", "imei": s.meta.IMEI}
	s.mu.RUnlock()
	if len(hosts) == 0 {
		hosts = []string{defaultFriendServiceHost}
	}
	var response map[string]any
	var err error
	for _, host := range hosts {
		response, err = s.encryptedRequest(ctx, "GET", host, "/api/friend/profile/get", payload)
		if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
			break
		}
	}
	if err != nil {
		return RemoteUser{}, errors.New(stripQuery(err.Error()))
	}
	switch code := responseCode(response); {
	case code == phoneNotFound:
		return RemoteUser{}, errChatNoPhone
	case slices.Contains(phoneLookupLimits, code):
		return RemoteUser{}, errChatPhoneLimit
	case code != 0:
		return RemoteUser{}, fmt.Errorf("zalo: phone lookup error %d", code)
	}
	data := responseData(response)
	user := RemoteUser{ID: firstString(data, "uid"), DisplayName: firstString(data, "display_name", "displayName", "zalo_name", "zaloName"), AvatarURL: firstString(data, "avatar")}
	if n, err := strconv.ParseUint(user.ID, 10, 64); err != nil || n == 0 {
		return RemoteUser{}, errPhoneLookupReply
	}
	return user, nil
}
