// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"errors"
	"strings"
	"unicode"

	"maunium.net/go/mautrix/bridgev2/networkid"
)

// ErrInvalidID means a remote id is empty or contains a character this bridge
// uses as syntax. Ids are opaque; they are not parsed as numbers.
var ErrInvalidID = errors.New("zalo: invalid remote id")

func validOpaqueID(raw string) bool {
	if raw == "" || strings.Contains(raw, "/") {
		return false
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func MakeUserID(raw string) (networkid.UserID, error) {
	if !validOpaqueID(raw) {
		return "", ErrInvalidID
	}
	return networkid.UserID(raw), nil
}

func MakeUserLoginID(raw string) (networkid.UserLoginID, error) {
	if !validOpaqueID(raw) {
		return "", ErrInvalidID
	}
	return networkid.UserLoginID(raw), nil
}

func MakePortalID(raw string) (networkid.PortalID, error) {
	if !validOpaqueID(raw) {
		return "", ErrInvalidID
	}
	return networkid.PortalID(raw), nil
}

// MakeMessageID joins a chat id and a message id. Both parts stay opaque.
func MakeMessageID(chatID networkid.PortalID, messageID string) (networkid.MessageID, error) {
	if !validOpaqueID(string(chatID)) || !validOpaqueID(messageID) {
		return "", ErrInvalidID
	}
	return networkid.MessageID(string(chatID) + "/" + messageID), nil
}

func ParseMessageID(id networkid.MessageID) (networkid.PortalID, string, error) {
	chatID, messageID, ok := strings.Cut(string(id), "/")
	if !ok || !validOpaqueID(chatID) || !validOpaqueID(messageID) {
		return "", "", ErrInvalidID
	}
	return networkid.PortalID(chatID), messageID, nil
}
