// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"slices"
	"time"
)

// ErrNotImplemented is returned for an operation the current client does not
// support. It is not a transient network failure.
var ErrNotImplemented = errors.New("zalo network operation is not implemented")

// ErrUnsupportedChat means the session described a chat this bridge will not
// create a portal for. Callers must surface it; dropping the chat silently is wrong.
var ErrUnsupportedChat = errors.New("zalo: chat type is not supported")

// ChatKind is the session client's classification of a remote chat.
// ChatKindDM and ChatKindGroup become portals. Other kinds are unsupported
// until a protocol spike says how they should be mapped.
type ChatKind string

const (
	ChatKindDM          ChatKind = "dm"
	ChatKindGroup       ChatKind = "group"
	ChatKindUnsupported ChatKind = "unsupported"
)

// RemoteAccount is the logged-in Zalo user, as reported by a session client.
type RemoteAccount struct {
	UserID      string
	DisplayName string
	Phone       string
	AvatarURL   string
}

// RemoteUser is a Zalo user the session client already resolved.
type RemoteUser struct {
	ID          string
	DisplayName string
	AvatarURL   string
}

// RemoteChat is a Zalo chat the session client already resolved.
type RemoteChat struct {
	ID      string
	Title   string
	Kind    ChatKind
	Members []RemoteUser
	// Roster lists the members of a group. Their profiles are not loaded.
	Roster GroupRoster
}

// GroupRoster is a group's member list as Zalo's directory gave it.
type GroupRoster struct {
	IDs []string // The owner and the admins come first.
	// Total is how many members Zalo says there are, or zero if unknown.
	Total int
	// Hidden is set if the group keeps its member list from ordinary members.
	Hidden bool
	// Type and SubType are Zalo's codes for the kind of group.
	Type, SubType string
	Version       string
	// At is when the list was requested.
	At time.Time
}

// state sorts the list for the log.
func (r GroupRoster) state(self string) string {
	switch {
	case len(r.IDs) == 0:
		return "missing"
	case r.complete(self):
		return "complete"
	case r.Hidden:
		return "hidden"
	}
	return "short"
}

// complete reports whether everybody is listed. Only a complete list can show
// that a person is no longer in the group. self must be on it, which also
// rules out the list of a group that this account has left.
func (r GroupRoster) complete(self string) bool {
	return len(r.IDs) > 0 && len(r.IDs) == r.Total && !r.Hidden && self != "" && slices.Contains(r.IDs, self)
}

// RemoteMessage is one Zalo message. UnsupportedReason non-empty means the
// payload is not text and must be shown as an explicit unsupported notice.
type RemoteMessage struct {
	ChatID              string
	ID                  string
	SenderID            string
	Text                string
	UnsupportedReason   string
	TimestampUnixMillis int64
}

// Session is the Zalo network client. UnimplementedSession is retained for
// tests and explicit unsupported configurations; the production command wires
// the live session opener.
type Session interface {
	Account(ctx context.Context) (RemoteAccount, error)
	ListChats(ctx context.Context) ([]RemoteChat, error)
	GetChat(ctx context.Context, chatID string) (RemoteChat, error)
	GetUser(ctx context.Context, userID string) (RemoteUser, error)
	SendText(ctx context.Context, chatID, text string) (RemoteMessage, error)
	// ListMessages returns history for one chat. There is no cursor: the client
	// must return an error instead of a partial page, because the bridge reports
	// the slice it receives as the whole available history.
	ListMessages(ctx context.Context, chatID string, limit int) ([]RemoteMessage, error)
	MarkRead(ctx context.Context, chatID, messageID string) error
	Logout(ctx context.Context) error
}

// SessionOpener builds a Session from the stored session metadata.
// The IMEI is part of the authenticated session contract and must be reused
// when reconnecting; a cookie alone is not enough for Zalo's API.
type SessionOpener func(ctx context.Context, metadata *SessionMetadata) (Session, error)

// UnimplementedSession is the explicit stand-in for a missing Zalo client.
type UnimplementedSession struct{}

var _ Session = UnimplementedSession{}

func (UnimplementedSession) Account(context.Context) (RemoteAccount, error) {
	return RemoteAccount{}, ErrNotImplemented
}

func (UnimplementedSession) ListChats(context.Context) ([]RemoteChat, error) {
	return nil, ErrNotImplemented
}

func (UnimplementedSession) GetChat(context.Context, string) (RemoteChat, error) {
	return RemoteChat{}, ErrNotImplemented
}

func (UnimplementedSession) GetUser(context.Context, string) (RemoteUser, error) {
	return RemoteUser{}, ErrNotImplemented
}

func (UnimplementedSession) SendText(context.Context, string, string) (RemoteMessage, error) {
	return RemoteMessage{}, ErrNotImplemented
}

func (UnimplementedSession) ListMessages(context.Context, string, int) ([]RemoteMessage, error) {
	return nil, ErrNotImplemented
}

func (UnimplementedSession) MarkRead(context.Context, string, string) error {
	return ErrNotImplemented
}

func (UnimplementedSession) Logout(context.Context) error {
	return ErrNotImplemented
}

// UnimplementedSessionOpener is the default SessionOpener. It does not read
// session metadata and does not dial a network.
func UnimplementedSessionOpener(context.Context, *SessionMetadata) (Session, error) {
	return nil, ErrNotImplemented
}
