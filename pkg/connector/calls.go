// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"slices"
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
// does not alert, and group calls that ring. The end of a group call names
// neither the chat nor the type.
type callTracker struct {
	mu      sync.Mutex
	over    map[string]time.Time
	ringing map[string]zalolib.CallSignal
}

func (t *callTracker) ring(sig zalolib.CallSignal, now time.Time) {
	fresh := func(sig zalolib.CallSignal) bool {
		return now.Sub(time.UnixMilli(sig.TimestampMillis)) <= callOverKeep
	}
	if !sig.Group || sig.Own || sig.CallID == "" || sig.ChatID == "" || !fresh(sig) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ringing == nil {
		t.ringing = make(map[string]zalolib.CallSignal)
	}
	for id, old := range t.ringing {
		if !fresh(old) {
			delete(t.ringing, id)
		}
	}
	t.ringing[sig.CallID] = sig
}

// receipt returns the group call that sig ends for this account. It reports
// each call once, so the caller hanging up later does not make an answered
// call a missed one.
func (t *callTracker) receipt(sig zalolib.CallSignal, now time.Time) (zalolib.CallSignal, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	call, ok := t.ringing[sig.CallID]
	if !ok || sig.Stage != zalolib.CallOver || !slices.ContainsFunc(sig.OverKeys, func(key string) bool { return slices.Contains(call.OverKeys, key) }) {
		return call, false
	}
	delete(t.ringing, sig.CallID)
	call.Stage, call.Outcome, call.TimestampMillis = zalolib.CallOver, sig.Outcome, sig.TimestampMillis
	if call.TimestampMillis == 0 {
		call.TimestampMillis = now.UnixMilli()
	}
	return call, true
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

// callMessages reads one frame of controls and returns the calls to post: the
// ones to alert, and the group calls that ended. It runs in the socket's read
// loop, so it must not block.
func (c *ZaloClient) callMessages(cmd uint16, controls []any, mediaUID string, now time.Time) (posts []zalolib.CallSignal) {
	var signals []zalolib.CallSignal
	var raw []map[string]any
	for _, item := range controls {
		ctrl, _ := item.(map[string]any)
		if sig, ok := zalolib.ParseCallSignal(ctrl, string(c.remoteUserID), mediaUID); ok {
			signals = append(signals, sig)
			raw = append(raw, ctrl)
		}
	}
	// A replayed page can hold both the ring and the end of a call.
	for _, sig := range signals {
		switch sig.Stage {
		case zalolib.CallOver:
			c.calls.end(sig, now)
		case zalolib.CallRinging:
			c.calls.ring(sig, now)
		}
	}
	for i, sig := range signals {
		log := c.login.Log.Debug().Uint16("cmd", cmd).Bool("group", sig.Group).Str("call_id", sig.CallID).
			Bool("has_details", sig.HasDetails)
		addCallShape(log, raw[i], mediaUID)
		if sig.TimestampMillis != 0 {
			log.Dur("age", now.Sub(time.UnixMilli(sig.TimestampMillis)))
		}
		if sig.Stage == zalolib.CallRinging {
			log.Str("call_type", sig.CallType).Bool("own", sig.Own)
			if reason := c.callSkipReason(sig, now); reason != "" {
				log.Str("no_alert", reason)
			} else {
				posts = append(posts, sig)
			}
		}
		if call, ok := c.calls.receipt(sig, now); ok {
			log.Str("receipt", string(call.Outcome))
			posts = append(posts, call)
		}
		log.Msg("Zalo call signal")
	}
	return posts
}

// postCall posts the notification for a ringing call, or the receipt for a
// group call that is over.
func (c *ZaloClient) postCall(ctx context.Context, sig zalolib.CallSignal) {
	log := c.login.Log.With().Str("call_id", sig.CallID).Str("chat_id", sig.ChatID).Logger()
	if sig.Group && !c.knownCaller(ctx, sig.CallerUID) {
		log.Debug().Bool("has_uid", sig.CallerUID != "").Msg("The caller of a group call is not a known user, so the bot posts it")
		sig.CallerUID = ""
	}
	evt, err := c.callEvent(sig)
	if err != nil {
		log.Err(err).Msg("Failed to prepare call message")
		return
	}
	if sig.Group {
		// Do not open a new room on the word of a call signal alone.
		portal, err := c.login.Bridge.GetExistingPortalByKey(ctx, evt.PortalKey)
		if err != nil {
			log.Err(err).Msg("Failed to look up the chat of a group call")
			return
		} else if portal == nil || portal.MXID == "" {
			log.Debug().Msg("No call message: the group is not bridged yet")
			return
		}
	} else {
		c.rememberName(sig.CallerUID, sig.CallerName)
	}
	c.login.QueueRemoteEvent(evt)
}

// knownCaller reports whether uid is a person that Beeper already has.
func (c *ZaloClient) knownCaller(ctx context.Context, uid string) bool {
	userID, err := MakeUserID(uid)
	if err != nil || userID == c.remoteUserID {
		return false
	}
	ghost, err := c.login.Bridge.GetExistingGhostByID(ctx, userID)
	return err == nil && ghost != nil && ghost.Name != ""
}

func (c *ZaloClient) callEvent(sig zalolib.CallSignal) (*simplevent.Message[zalolib.CallSignal], error) {
	portalKey, err := c.portalKey(sig.ChatID)
	if err != nil {
		return nil, err
	}
	// The call id makes repeats, reconnects and restarts the same message.
	kind := "call-"
	if sig.Stage == zalolib.CallOver {
		kind = "call-log-"
	}
	messageID, err := MakeMessageID(portalKey.ID, kind+sig.CallID)
	if err != nil {
		return nil, err
	}
	// Without a known caller the bridge bot posts a group call.
	var sender bridgev2.EventSender
	if !sig.Group || sig.CallerUID != "" {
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
			if sig.Stage == zalolib.CallOver {
				return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{noticePart(groupCallReceipt(sig))}}, nil
			}
			// The chat may have been busy, for example with an import.
			if reason := c.callSkipReason(sig, time.Now()); reason != "" {
				c.login.Log.Debug().Str("call_id", sig.CallID).Str("no_alert", reason).Msg("Dropped call notification")
				return nil, bridgev2.ErrIgnoringRemoteEvent
			}
			return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{{
				Type: event.EventMessage,
				Content: &event.MessageEventContent{
					// Clients do not push notices. There is no BeeperActionMessage
					// on purpose: Beeper would replace the text with a button that
					// opens the network's app, and it only knows a "Self-Hosted" one.
					MsgType: event.MsgText,
					Body:    callAlertText(sig),
				},
			}}}, nil
		},
	}, nil
}

func callAlertText(sig zalolib.CallSignal) string {
	return "Incoming " + callName(sig) + ". Answer it in the Zalo app."
}

// groupCallReceipt is the line for a finished group call. Zalo sends a log
// entry for direct calls only. There is no duration, because no signal is
// known for this account leaving a call that others continue.
func groupCallReceipt(sig zalolib.CallSignal) string {
	name := callName(sig)
	switch sig.Outcome {
	case zalolib.CallMissed:
		return "📞 Missed " + name
	case zalolib.CallDeclined:
		return "📞 Declined " + name
	}
	return "📞 " + strings.ToUpper(name[:1]) + name[1:]
}

// callName reads the same in a group as in a direct chat. Only the bot has to
// say who called.
func callName(sig zalolib.CallSignal) string {
	var words []string
	if sig.CallType != "" {
		words = append(words, sig.CallType)
	}
	words = append(words, "call")
	if name := strings.Join(strings.Fields(sig.CallerName), " "); sig.CallerUID == "" && name != "" {
		words = append(words, "from", name)
	}
	return strings.Join(words, " ")
}

// callMediaUID is the account's 32-bit id, the second field of its session key.
func callMediaUID(sek string) string {
	fields := strings.SplitN(sek, ".", 3)
	if len(fields) < 3 {
		return ""
	}
	return fields[1]
}
