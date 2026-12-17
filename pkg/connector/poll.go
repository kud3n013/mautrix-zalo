// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
)

type sessionPoller interface {
	Poll(context.Context) ([]RemoteMessage, error)
}

func (c *ZaloClient) startPoller() {
	if c == nil || c.login == nil || c.login.Bridge == nil {
		return
	}
	poller, ok := c.session.(sessionPoller)
	if !ok {
		return
	}
	c.pollMu.Lock()
	if c.pollCancel != nil {
		c.pollCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.pollCancel = cancel
	c.seenMessages = make(map[string]struct{})
	c.baselineReady = false
	c.pollMu.Unlock()
	interval := 15 * time.Second
	if c.connector != nil && c.connector.Config.PollIntervalSeconds >= 5 {
		interval = time.Duration(c.connector.Config.PollIntervalSeconds) * time.Second
	}
	go func() {
		c.pollOnce(ctx, poller)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.pollOnce(ctx, poller)
			}
		}
	}()
}

func (c *ZaloClient) pollOnce(ctx context.Context, poller sessionPoller) {
	messages, err := poller.Poll(ctx)
	if err != nil {
		if ctx.Err() == nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Zalo message poll failed")
		}
	}
	c.pollMu.Lock()
	baseline := !c.baselineReady
	c.pollMu.Unlock()
	for _, msg := range messages {
		key := msg.ChatID + "\x00" + msg.ID
		c.pollMu.Lock()
		_, seen := c.seenMessages[key]
		c.seenMessages[key] = struct{}{}
		c.pollMu.Unlock()
		if baseline || seen {
			continue
		}
		event, err := c.remoteMessageEvent(msg)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Dropping malformed Zalo message")
			continue
		}
		c.login.QueueRemoteEvent(event)
	}
	if err == nil {
		c.pollMu.Lock()
		c.baselineReady = true
		c.pollMu.Unlock()
	}
}

func (c *ZaloClient) remoteMessageEvent(msg RemoteMessage) (*simplevent.PreConvertedMessage, error) {
	portalKey, err := c.portalKey(msg.ChatID)
	if err != nil {
		return nil, err
	}
	senderID := msg.SenderID
	if senderID == "" {
		senderID = string(c.remoteUserID)
	}
	sender, err := c.eventSender(senderID)
	if err != nil {
		return nil, err
	}
	part, err := convertRemoteMessage(msg)
	if err != nil {
		return nil, err
	}
	sentAt := unixMillis(msg.TimestampUnixMillis)
	if sentAt.IsZero() {
		sentAt = time.Now().UTC()
	}
	return &simplevent.PreConvertedMessage{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventMessage,
			PortalKey:    portalKey,
			CreatePortal: true,
			Sender:       sender,
			Timestamp:    sentAt,
			StreamOrder:  sentAt.UnixMilli(),
			LogContext: func(log zerolog.Context) zerolog.Context {
				return log.Str("chat_id", msg.ChatID).Str("message_id", msg.ID)
			},
		},
		Data: &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{part}},
		ID:   networkMessageID(msg.ChatID, msg.ID),
	}, nil
}

func networkMessageID(chatID, messageID string) networkid.MessageID {
	id, err := MakeMessageID(networkid.PortalID(chatID), messageID)
	if err != nil {
		return networkid.MessageID(chatID + "/" + messageID)
	}
	return id
}
