// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

func (z *ZaloConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{
		DisappearingMessages: false,
		AggressiveUpdateInfo: false,
	}
}

func (z *ZaloConnector) GetBridgeInfoVersion() (info, capabilities int) {
	return 1, 1
}

// roomCaps advertises only the Matrix features the current HTTP client can
// deliver. Text is handled by HandleMatrixMessage; rich message types and
// synchronization features remain rejected.
var roomCaps = &event.RoomFeatures{
	ID:                  "fi.mau.zalo.capabilities.2026_12_15",
	Reply:               event.CapLevelRejected,
	Thread:              event.CapLevelRejected,
	Edit:                event.CapLevelRejected,
	Delete:              event.CapLevelRejected,
	Reaction:            event.CapLevelRejected,
	Poll:                event.CapLevelRejected,
	LocationMessage:     event.CapLevelRejected,
	ReadReceipts:        false,
	TypingNotifications: false,
}

func (c *ZaloClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	return roomCaps
}
