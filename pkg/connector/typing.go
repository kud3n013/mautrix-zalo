// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

const (
	// typingInterval is how often the web client sends the signal while someone
	// types, and how long it shows one. Zalo has no signal for the end.
	typingInterval = 10 * time.Second
	// typingMinGap allows for a repeat that comes slightly early.
	typingMinGap         = 9 * time.Second
	typingRequestTimeout = 10 * time.Second
	typingMaxAge         = 30 * time.Second
)

var _ bridgev2.TypingHandlingNetworkAPI = (*ZaloClient)(nil)

type typingSender interface {
	sendTyping(ctx context.Context, chatID string) error
}

type typingThrottle struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (t *typingThrottle) allow(chat string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Sub(t.last[chat]) < typingMinGap {
		return false
	}
	if t.last == nil {
		t.last = make(map[string]time.Time)
	}
	t.last[chat] = now
	return true
}

func (c *ZaloClient) sendsTyping() bool {
	return c != nil && c.connector != nil && c.connector.Config.SendTyping
}

// HandleMatrixTyping does nothing unless send_typing is on and typing is not
// hidden, in the chat or in general. While someone types, bridgev2 calls it
// again and again, so a new choice also counts for typing that already started.
func (c *ZaloClient) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	if !c.sendsTyping() || msg == nil || !msg.IsTyping {
		return nil
	}
	sender, ok := c.session.(typingSender)
	if !ok {
		return ErrNotImplemented
	}
	if msg.Portal == nil || msg.Portal.Portal == nil || msg.Portal.ID == "" {
		return errors.New("zalo: typing is missing a portal id")
	}
	if rule, err := c.seenRule(ctx, string(msg.Portal.ID)); err != nil {
		return fmt.Errorf("zalo: read the seen choice: %w", err)
	} else if !c.showsTyping(rule) {
		return nil
	}
	if !c.typing.allow(string(msg.Portal.ID), time.Now()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, typingRequestTimeout)
	defer cancel()
	return sender.sendTyping(ctx, string(msg.Portal.ID))
}

// sendTyping follows sendIsTyping in the web client: command 11144 for a direct
// chat and 11196 for a group. destType 3 is a person
// (DEST_TYPING.USER).
func (s *liveSession) sendTyping(ctx context.Context, chatID string) error {
	s.mu.RLock()
	host, path := firstOr(s.meta.ServiceMap.Chat, transport.SMSStaleHost), "/api/message/typing"
	payload := map[string]any{"imei": s.meta.IMEI}
	if zalolib.IsGroupConversationID(chatID) {
		host, path = firstOr(s.meta.ServiceMap.Group, ""), "/api/group/typing"
		payload["grid"] = strings.TrimPrefix(chatID, zalolib.GroupIDPrefix)
	} else {
		payload["toid"], payload["destType"] = chatID, 3
	}
	s.mu.RUnlock()
	if host == "" {
		return errors.New("zalo: no service for typing")
	}
	response, err := s.encryptedRequest(ctx, "POST", host, path, payload)
	if err != nil {
		return errors.New(stripQuery(err.Error()))
	}
	if code := responseCode(response); code != 0 {
		return fmt.Errorf("zalo: typing error %d", code)
	}
	return nil
}

type typingSignal struct{ chat, user string }

// parseTyping reads actions[] from a control frame. The object can be nested
// in several "data" fields. An action's own data is a JSON object without its
// braces, as the web client expects it.
func parseTyping(payload map[string]any, now time.Time) []typingSignal {
	node := payload
	for range 4 {
		if node == nil || node["actions"] != nil {
			break
		}
		node = wireObject(node["data"])
	}
	var out []typingSignal
	for _, item := range wireList(node["actions"]) {
		action := wireObject(item)
		if act := action["act"]; action["act_type"] != "typing" || (act != "typing" && act != "gtyping") {
			continue
		}
		raw, _ := action["data"].(string)
		if raw = strings.TrimSpace(raw); !strings.HasPrefix(raw, "{") {
			raw = "{" + raw + "}"
		}
		var data map[string]any
		if !json.Valid([]byte(raw)) || decodeJSON([]byte(raw), &data) != nil {
			continue
		}
		user, group := firstString(data, "uid"), firstString(data, "gid")
		if !isWireUserID(user) || (group != "" && group != "0" && !isWireUserID(group)) {
			continue
		}
		if ts, err := strconv.ParseInt(firstString(data, "ts"), 10, 64); err == nil && now.Sub(time.UnixMilli(ts)) > typingMaxAge {
			continue
		}
		chat := user
		if group != "" && group != "0" {
			chat = zalolib.GroupConversationID(group)
		}
		out = append(out, typingSignal{chat, user})
	}
	return out
}

func isWireUserID(raw string) bool {
	n, err := strconv.ParseUint(raw, 10, 64)
	return err == nil && n != 0
}

// typingSignals shows typing only in rooms that already exist.
func (c *ZaloClient) typingSignals(payload map[string]any, now time.Time) {
	for _, sig := range parseTyping(payload, now) {
		if c.isSelf(sig.user) || !c.canQueue() {
			continue
		}
		go c.showTyping(c.login.Log.WithContext(context.Background()), sig)
	}
}

func (c *ZaloClient) showTyping(ctx context.Context, sig typingSignal) {
	key, err := c.portalKey(sig.chat)
	if err != nil {
		return
	}
	portal, err := c.login.Bridge.GetExistingPortalByKey(ctx, key)
	if err != nil || portal == nil || portal.MXID == "" {
		return
	}
	sender, err := c.liveSender(sig.user)
	if err != nil {
		return
	}
	c.login.QueueRemoteEvent(&simplevent.Typing{
		EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventTyping, PortalKey: key, Sender: sender},
		Timeout:   typingInterval, Type: bridgev2.TypingTypeText,
	})
}
