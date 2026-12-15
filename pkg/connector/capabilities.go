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

// roomCaps advertises nothing the skeleton can actually deliver.
// Text length is omitted because no Zalo limit is known. Non-text Matrix
// messages are rejected in HandleMatrixMessage regardless of these flags.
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
