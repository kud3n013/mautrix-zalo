// SPDX-License-Identifier: Apache-2.0

// Package connector is the mautrix bridgev2 adapter for Zalo.
// It implements the Matrix-facing interfaces and accepts a SessionOpener so
// protocol clients can be tested independently from the Matrix adapter.
// pkg/zalolib contains the shared crypto and transport primitives.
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
	// 5..3600 matches packaging/contract.py and pkg/configval. The live
	// connector uses this value for direct-message polling.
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
