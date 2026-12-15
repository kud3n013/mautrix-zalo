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
)

// ErrNotImplemented is returned for every Zalo network operation this skeleton
// cannot perform. It is not a transient network failure.
var ErrNotImplemented = errors.New("zalo network operation is not implemented")

// ErrUnsupportedChat means the session described a chat this bridge will not
// create a portal for. Callers must surface it; dropping the chat silently is wrong.
var ErrUnsupportedChat = errors.New("zalo: chat type is not supported")

// ChatKind is the session client's classification of a remote chat.
// Only ChatKindDM becomes a portal. Other kinds are unsupported until a
// protocol spike says how they should be mapped.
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
}

// RemoteUser is a Zalo user the session client already resolved.
type RemoteUser struct {
	ID          string
	DisplayName string
}

// RemoteChat is a Zalo chat the session client already resolved.
type RemoteChat struct {
	ID      string
	Title   string
	Kind    ChatKind
	Members []RemoteUser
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

// Session is the Zalo network client. This package ships no implementation
// that contacts Zalo. UnimplementedSession returns ErrNotImplemented.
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

// SessionOpener builds a Session from cookies the login flow collected.
// The default opener ignores the cookies and returns ErrNotImplemented.
type SessionOpener func(ctx context.Context, cookies map[string]string) (Session, error)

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
// the cookie values and does not dial a network.
func UnimplementedSessionOpener(context.Context, map[string]string) (Session, error) {
	return nil, ErrNotImplemented
}
