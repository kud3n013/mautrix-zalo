// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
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
	Cookies         map[string]string `json:"cookies,omitempty"`
	UserID          string            `json:"user_id,omitempty"`
	DisplayName     string            `json:"display_name,omitempty"`
	Phone           string            `json:"phone,omitempty"`
	AvatarURL       string            `json:"avatar_url,omitempty"`
	SessionMetadata *SessionMetadata  `json:"session_metadata,omitempty"`
	// SyncIdentity is the base64 Curve25519 private key the phone history
	// sync identifies this bridge with. It must stay stable across syncs.
	SyncIdentity string `json:"sync_identity,omitempty"`
	// FirstSync is the unfinished stage of the sync that sign-in started, so
	// a restart can continue it. Empty means there is nothing to continue.
	FirstSync string `json:"first_sync,omitempty"`
}

var _ database.MetaMerger = (*UserLoginMetadata)(nil)

func (m *UserLoginMetadata) CopyFrom(other any) {
	updated := other.(*UserLoginMetadata)
	m.Cookies = cloneCookies(updated.Cookies)
	m.UserID = updated.UserID
	m.DisplayName = updated.DisplayName
	m.Phone = updated.Phone
	m.AvatarURL = updated.AvatarURL
	if updated.SyncIdentity != "" {
		m.SyncIdentity = updated.SyncIdentity
	}
	if updated.SessionMetadata != nil {
		copy := updated.SessionMetadata.clone()
		m.SessionMetadata = &copy
	} else {
		m.SessionMetadata = nil
	}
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
	// Preview is what Zalo shows when a reply quotes this message. Messages
	// from the phone history are looked up there instead.
	Preview string `json:"preview,omitempty"`
	// PollCard identifies the version of a poll that Beeper shows.
	PollCard string `json:"poll_card,omitempty"`
	// Seen is kept for read receipts, and only while they are turned on in the
	// config or for this chat.
	Seen *zalolib.SeenItem `json:"seen,omitempty"`
}

func statusRemoteProfile(account RemoteAccount) status.RemoteProfile {
	return status.RemoteProfile{
		Username: account.UserID,
		Name:     account.DisplayName,
		Phone:    account.Phone,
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
