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
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"
)

func (z *ZaloConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Portal: func() any {
			return &PortalMetadata{}
		},
		Ghost: func() any {
			return &GhostMetadata{}
		},
		Message: func() any {
			return &MessageMetadata{}
		},
		Reaction: nil,
		UserLogin: func() any {
			return &UserLoginMetadata{}
		},
	}
}

// UserLoginMetadata is the session stored on a framework user login.
// Cookies are not a config setting and are not sent by this package.
type UserLoginMetadata struct {
	Cookies     map[string]string `json:"cookies,omitempty"`
	UserID      string            `json:"user_id,omitempty"`
	DisplayName string            `json:"display_name,omitempty"`
}

var _ database.MetaMerger = (*UserLoginMetadata)(nil)

func (m *UserLoginMetadata) CopyFrom(other any) {
	updated := other.(*UserLoginMetadata)
	m.Cookies = cloneCookies(updated.Cookies)
	m.UserID = updated.UserID
	m.DisplayName = updated.DisplayName
}

// PortalMetadata records the chat kind the session client reported.
type PortalMetadata struct {
	Kind ChatKind `json:"kind,omitempty"`
}

// GhostMetadata records the last display name supplied for a remote user.
type GhostMetadata struct {
	DisplayName string `json:"display_name,omitempty"`
}

// MessageMetadata holds the remote message id when it is distinct from the
// framework message id. This skeleton does not write messages.
type MessageMetadata struct {
	RemoteID string `json:"remote_id,omitempty"`
}

func statusRemoteProfile(account RemoteAccount) status.RemoteProfile {
	return status.RemoteProfile{
		Username: account.UserID,
		Name:     account.DisplayName,
	}
}

func cloneCookies(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
