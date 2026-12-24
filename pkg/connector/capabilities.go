// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

func (z *ZaloConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	// The seen command can only hide typing, and HandleMatrixTyping checks that
	// for each repeat. So the option alone decides whether there are repeats.
	var typingRepeat time.Duration
	if z != nil && z.Config.SendTyping {
		typingRepeat = typingInterval
	}
	return &bridgev2.NetworkGeneralCapabilities{
		TypingRepeatInterval: typingRepeat,
		DisappearingMessages: false,
		AggressiveUpdateInfo: false,
		Provisioning: bridgev2.ProvisioningCapabilities{ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{
			CreateDM: true, LookupPhone: true, ContactList: true, Search: true,
		}},
	}
}

func (z *ZaloConnector) GetBridgeInfoVersion() (info, capabilities int) {
	return 2, 8
}

// Mark these paths partial: unknown stickers become photos and fresh
// video/voice sends can fall back to ordinary files. Only a photo carries its
// caption. For other files it becomes a separate text.
func mediaFeatures(mime string, caption event.CapabilitySupportLevel) *event.FileFeatures {
	return &event.FileFeatures{
		MimeTypes: map[string]event.CapabilitySupportLevel{mime: event.CapLevelPartialSupport},
		MaxSize:   maxLiveMediaBytes, Caption: caption,
	}
}

var roomCaps = &event.RoomFeatures{
	ID: "fi.mau.zalo.capabilities.v9",
	File: event.FileFeatureMap{
		event.MsgImage:      mediaFeatures("image/*", event.CapLevelPartialSupport),
		event.CapMsgSticker: mediaFeatures("image/*", event.CapLevelRejected),
		event.MsgFile:       mediaFeatures("*/*", event.CapLevelPartialSupport),
		event.MsgVideo:      mediaFeatures("video/*", event.CapLevelPartialSupport),
		event.CapMsgGIF:     mediaFeatures("*/*", event.CapLevelPartialSupport),
		event.MsgAudio:      mediaFeatures("audio/*", event.CapLevelPartialSupport),
		event.CapMsgVoice:   mediaFeatures("audio/*", event.CapLevelRejected),
	},
	Reply:               event.CapLevelPartialSupport, // text replies only
	Thread:              event.CapLevelRejected,
	Edit:                event.CapLevelRejected,
	Delete:              event.CapLevelPartialSupport, // own messages only, as a recall; a redaction never says "only for me"
	Reaction:            event.CapLevelFullySupported,
	AllowedReactions:    zalolib.SupportedReactions(),
	Poll:                event.CapLevelRejected,
	LocationMessage:     event.CapLevelRejected,
	ReadReceipts:        false,
	TypingNotifications: false,
}

// Mentions and polls exist only in groups. Beeper sends user links only when
// they are fully supported.
var groupCaps = func() *event.RoomFeatures {
	caps := *roomCaps
	caps.ID += "+group"
	caps.Formatting = event.FormattingFeatureMap{
		event.FmtUserLink:      event.CapLevelFullySupported,
		event.FmtAtRoomMention: event.CapLevelFullySupported,
	}
	// Beeper asks the bridge for the results, because Zalo's anonymous and
	// hidden votes can't be sent as events. bridgev2 doesn't pass on the end of
	// a poll, so closing one from Beeper is not possible.
	caps.Poll = event.CapLevelPartialSupport
	caps.PollResultsAPI = true
	caps.PollEnd = event.CapLevelRejected
	caps.PollHiddenVotes = event.CapLevelRejected
	caps.PollDuplicateOptions = event.CapLevelRejected
	caps.PollMaxOptions = zalolib.PollMaxOptions
	caps.PollOptionMaxLength = zalolib.PollOptionLength
	return &caps
}()

func (c *ZaloClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	caps := roomCaps
	if portal != nil && portal.Portal != nil && zalolib.IsGroupConversationID(string(portal.ID)) {
		caps = groupCaps
	}
	// These say what the bridge supports, so they follow the config and not the
	// seen command. Otherwise each change would send an event to every room.
	receipts, typing := c.sendsReadReceipts(), c.sendsTyping()
	if !receipts && !typing {
		return caps
	}
	own := *caps
	if own.ReadReceipts = receipts; receipts {
		own.ID += "+receipts"
	}
	if own.TypingNotifications = typing; typing {
		own.ID += "+typing"
	}
	return &own
}
