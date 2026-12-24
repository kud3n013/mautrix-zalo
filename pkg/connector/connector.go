// SPDX-License-Identifier: Apache-2.0

// Package connector is the mautrix bridgev2 adapter for Zalo.
// It implements the Matrix-facing interfaces and accepts a SessionOpener so
// protocol clients can be tested independently from the Matrix adapter.
// pkg/zalolib contains the shared crypto and transport primitives.
package connector

import (
	"context"
	_ "embed"
	"fmt"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"
)

// officialZaloIcon is the official Zalo SVG icon from the dashboard-icons set.
// It is uploaded to Matrix at startup so network and management-room avatars
// use an mxc:// URI as required by the Matrix room state spec.
//
//go:embed assets/zalo.svg
var officialZaloIcon []byte

// ZaloConnector is the bridge-wide NetworkConnector.
// OpenSession is optional. Nil means UnimplementedSessionOpener.
type ZaloConnector struct {
	Bridge      *bridgev2.Bridge
	Config      Config
	OpenSession SessionOpener
	networkIcon id.ContentURIString
	history     *historyStore
	delivery    *deliveryStore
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
		NetworkURL:           "https://chat.zalo.me",
		NetworkIcon:          z.networkIcon,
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
	if z == nil || z.Bridge == nil {
		return nil
	}
	if z.Bridge.DB != nil && z.Bridge.DB.Database != nil {
		store, err := newHistoryStore(ctx, z.Bridge.DB.Database)
		if err != nil {
			return err
		}
		z.history = store
		z.delivery, err = newDeliveryStore(ctx, z.Bridge.DB.Database)
		if err != nil {
			return err
		}
		if err = upgradeReactions(ctx, z.Bridge.DB.Database); err != nil {
			return err
		}
	}
	if proc, ok := z.Bridge.Commands.(*commands.Processor); ok {
		proc.AddHandlers(phoneSyncCommand, historyRepairCommand, seenCommand, pollCommand)
	}
	if z.Bridge.Bot == nil {
		return nil
	}
	icon, _, err := z.Bridge.Bot.UploadMedia(ctx, "", officialZaloIcon, "zalo.svg", "image/svg+xml")
	if err != nil {
		z.Bridge.Log.Warn().Err(err).Msg("Failed to upload official Zalo network icon")
		return nil
	}
	z.networkIcon = icon
	if icon != "" {
		if err := z.Bridge.Bot.SetAvatarURL(ctx, icon); err != nil {
			z.Bridge.Log.Warn().Err(err).Msg("Failed to set official Zalo bot avatar")
		}
	}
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
