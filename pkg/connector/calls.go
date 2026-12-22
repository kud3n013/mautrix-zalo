// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// The bridge only watches calls. Nothing here answers Zalo: a reply such as
// "ringing" can stop the user's phone from joining the call.

const (
	// callAlertMaxAge is the limit that Zalo Web uses for the same signal.
	callAlertMaxAge = time.Minute
	callOverKeep    = 5 * time.Minute
)

// callTracker remembers calls that are over, so that a late or replayed ring
// does not alert.
type callTracker struct {
	mu   sync.Mutex
	over map[string]time.Time
}

func (t *callTracker) end(sig zalolib.CallSignal, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.over == nil {
		t.over = make(map[string]time.Time)
	}
	for key, at := range t.over {
		if now.Sub(at) > callOverKeep {
			delete(t.over, key)
		}
	}
	for _, key := range sig.OverKeys {
		t.over[key] = now
	}
}

func (t *callTracker) isOver(sig zalolib.CallSignal) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, key := range sig.OverKeys {
		if _, ok := t.over[key]; ok {
			return true
		}
	}
	return false
}

// callSkipReason explains why a ringing call gets no alert. It is empty if the
// call should alert.
func (c *ZaloClient) callSkipReason(sig zalolib.CallSignal, now time.Time) string {
	switch {
	case !c.connector.Config.NotifyCallStart():
		return "turned off in config"
	case sig.Own:
		return "own call"
	case sig.CallID == "":
		return "no call id"
	case sig.ChatID == "":
		return "no chat id"
	case sig.TimestampMillis == 0:
		return "no timestamp"
	case now.Sub(time.UnixMilli(sig.TimestampMillis)) > callAlertMaxAge:
		return "too old"
	case c.calls.isOver(sig):
		return "call is over"
	}
	return ""
}

// ringingCalls reads one frame of controls and returns the calls to alert.
// It runs in the socket's read loop, so it must not block.
func (c *ZaloClient) ringingCalls(controls []any, mediaUID string, now time.Time) (ringing []zalolib.CallSignal) {
	var signals []zalolib.CallSignal
	for _, item := range controls {
		ctrl, _ := item.(map[string]any)
		if sig, ok := zalolib.ParseCallSignal(ctrl, string(c.remoteUserID), mediaUID); ok {
			signals = append(signals, sig)
		}
	}
	// A replayed page can hold both the ring and the end of a call.
	for _, sig := range signals {
		if sig.Stage == zalolib.CallOver {
			c.calls.end(sig, now)
		}
	}
	for _, sig := range signals {
		// Never log names, relay addresses or session keys.
		log := c.login.Log.Info().Str("act", sig.Act[:min(len(sig.Act), 40)]).Str("call_id", sig.CallID).
			Bool("has_details", sig.HasDetails)
		if sig.Status != "" {
			log.Str("status", sig.Status[:min(len(sig.Status), 40)])
		}
		if sig.TimestampMillis != 0 {
			log.Dur("age", now.Sub(time.UnixMilli(sig.TimestampMillis)))
		}
		if sig.Stage == zalolib.CallRinging {
			log.Str("call_type", sig.CallType)
			if reason := c.callSkipReason(sig, now); reason != "" {
				log.Str("no_alert", reason)
			} else {
				ringing = append(ringing, sig)
			}
		}
		log.Msg("Zalo call signal")
	}
	return ringing
}

// alertCall posts the notification for a ringing call.
func (c *ZaloClient) alertCall(ctx context.Context, sig zalolib.CallSignal) {
	log := c.login.Log.With().Str("call_id", sig.CallID).Str("chat_id", sig.ChatID).Logger()
	evt, err := c.callEvent(sig)
	if err != nil {
		log.Err(err).Msg("Failed to prepare call notification")
		return
	}
	if sig.Group {
		// Do not open a new room on the word of a call signal alone.
		portal, err := c.login.Bridge.GetExistingPortalByKey(ctx, evt.PortalKey)
		if err != nil {
			log.Err(err).Msg("Failed to look up the chat of a group call")
			return
		} else if portal == nil || portal.MXID == "" {
			log.Info().Msg("No call notification: the group is not bridged yet")
			return
		}
	} else {
		c.rememberName(sig.CallerUID, sig.CallerName)
	}
	c.login.QueueRemoteEvent(evt)
}

func (c *ZaloClient) callEvent(sig zalolib.CallSignal) (*simplevent.Message[zalolib.CallSignal], error) {
	portalKey, err := c.portalKey(sig.ChatID)
	if err != nil {
		return nil, err
	}
	// The call id makes repeats, reconnects and restarts the same message.
	messageID, err := MakeMessageID(portalKey.ID, "call-"+sig.CallID)
	if err != nil {
		return nil, err
	}
	// A group call names its host only by a 32-bit id that has no ghost, so
	// the bridge bot posts it.
	var sender bridgev2.EventSender
	if !sig.Group {
		if sender, err = c.liveSender(sig.CallerUID); err != nil {
			return nil, err
		}
	}
	sentAt := liveTime(sig.TimestampMillis)
	return &simplevent.Message[zalolib.CallSignal]{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventMessage,
			PortalKey:    portalKey,
			CreatePortal: !sig.Group,
			Sender:       sender,
			Timestamp:    sentAt,
			StreamOrder:  sentAt.UnixMilli(),
			LogContext: func(log zerolog.Context) zerolog.Context {
				return log.Str("chat_id", sig.ChatID).Str("call_id", sig.CallID)
			},
		},
		ID:   messageID,
		Data: sig,
		ConvertMessageFunc: func(_ context.Context, _ *bridgev2.Portal, _ bridgev2.MatrixAPI, sig zalolib.CallSignal) (*bridgev2.ConvertedMessage, error) {
			// The chat may have been busy, for example with an import.
			if reason := c.callSkipReason(sig, time.Now()); reason != "" {
				c.login.Log.Info().Str("call_id", sig.CallID).Str("no_alert", reason).Msg("Dropped call notification")
				return nil, bridgev2.ErrIgnoringRemoteEvent
			}
			return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					// Clients do not push notices.
					MsgType: event.MsgText,
					Body:    callAlertText(sig),
					BeeperActionMessage: &event.BeeperActionMessage{
						Type:     event.BeeperActionMessageCall,
						CallType: event.BeeperActionMessageCallType(sig.CallType),
					},
				},
			}}}, nil
		},
	}, nil
}

func callAlertText(sig zalolib.CallSignal) string {
	words := []string{"Incoming"}
	if sig.Group {
		words = append(words, "group")
	}
	if sig.CallType != "" {
		words = append(words, sig.CallType)
	}
	words = append(words, "call")
	if name := strings.Join(strings.Fields(sig.CallerName), " "); sig.Group && name != "" {
		words = append(words, "from", name)
	}
	return strings.Join(words, " ") + ". Answer it in the Zalo app."
}

// callMediaUID is the account's 32-bit id, the second field of its session key.
func callMediaUID(sek string) string {
	fields := strings.SplitN(sek, ".", 3)
	if len(fields) < 3 {
		return ""
	}
	return fields[1]
}
