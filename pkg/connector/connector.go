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

// Package connector is the mautrix bridgev2 adapter for Zalo.
// It implements the Matrix-facing interfaces and refuses every operation that
// would require a Zalo endpoint. Plug a real client in via ZaloConnector.OpenSession.
// pkg/zalolib is a separate protocol boundary and is not imported here.
// The open zalo-for-linux tree has no chat transport, so the default opener
// stays unimplemented.
package connector

import (
	"context"
	"fmt"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

// ZaloConnector is the bridge-wide NetworkConnector.
// OpenSession is optional. Nil means UnimplementedSessionOpener.
type ZaloConnector struct {
	Bridge      *bridgev2.Bridge
	Config      Config
	OpenSession SessionOpener
}

var (
	_ bridgev2.NetworkConnector            = (*ZaloConnector)(nil)
	_ bridgev2.ConfigValidatingNetwork     = (*ZaloConnector)(nil)
	_ bridgev2.IdentifierValidatingNetwork = (*ZaloConnector)(nil)
)

func (z *ZaloConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName: "Zalo",
		// chat.zalo.me is the web origin named in the protocol study.
		// No MXC is set: this repo has not uploaded a network icon.
		NetworkURL:           "https://chat.zalo.me",
		NetworkID:            "zalo",
		BeeperBridgeType:     "zalo",
		DefaultPort:          29342,
		DefaultCommandPrefix: "!zalo",
	}
}

func (z *ZaloConnector) Init(bridge *bridgev2.Bridge) {
	z.Bridge = bridge
}

func (z *ZaloConnector) Start(ctx context.Context) error {
	return nil
}

func (z *ZaloConnector) ValidateConfig() error {
	if z.Config.DisplaynameTemplate == "" {
		return fmt.Errorf("network.displayname_template is required")
	}
	// 5..3600 matches packaging/contract.py and pkg/configval. The value is
	// reserved: this process does not poll.
	if z.Config.PollIntervalSeconds < 5 || z.Config.PollIntervalSeconds > 3600 {
		return fmt.Errorf("network.poll_interval_seconds must be 5..3600")
	}
	return nil
}

func (z *ZaloConnector) ValidateUserID(id networkid.UserID) bool {
	return validOpaqueID(string(id))
}

func (z *ZaloConnector) opener() SessionOpener {
	if z == nil || z.OpenSession == nil {
		return UnimplementedSessionOpener
	}
	return z.OpenSession
}
