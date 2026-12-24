// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

type sessionPoller interface {
	Poll(context.Context) ([]RemoteMessage, error)
}

// liveEventPoller returns the whole routed get-last-msgs batch: DMs, group
// messages, media, reactions, and notices. It is preferred over
// sessionPoller, which only carries text.
type liveEventPoller interface {
	PollLive(context.Context) (zalolib.LastMsgsBatch, error)
}

// receiptSource is the get-last-seen client (cmd 12009) owned by the
// outbound session. Its rows are the reduced delivereds[] and groupSeens[]
// entries ({msgId, cliMsgId, seen, seenUids, deliveredUids, groupId|threadId}).
// The poller applies them when the session implements this interface.
type receiptSource interface {
	GetLastSeen(context.Context) ([]zalolib.ReceiptEntry, error)
}

// liveReceiveState is per-login state for live receive. It lives beside
// ZaloClient because the struct is owned by client.go.
type liveReceiveState struct {
	mu sync.Mutex
	// cliToMsg maps conversation + cliMsgId to the server msgId, so a
	// reaction whose gMsgID is "0" can still find its target.
	cliToMsg map[string]string
	// names keeps dName from messages for senders who are not friends.
	names map[string]string
}

var liveStates sync.Map // *ZaloClient -> *liveReceiveState

func (c *ZaloClient) live() *liveReceiveState {
	if state, ok := liveStates.Load(c); ok {
		return state.(*liveReceiveState)
	}
	state, _ := liveStates.LoadOrStore(c, &liveReceiveState{
		cliToMsg: make(map[string]string),
		names:    make(map[string]string),
	})
	return state.(*liveReceiveState)
}

func (c *ZaloClient) rememberName(uid, name string) {
	name = strings.TrimSpace(name)
	if c == nil || uid == "" || name == "" {
		return
	}
	state := c.live()
	state.mu.Lock()
	state.names[uid] = name
	state.mu.Unlock()
}

func (c *ZaloClient) knownName(uid string) string {
	if c == nil {
		return ""
	}
	state := c.live()
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.names[uid]
}

func (c *ZaloClient) startPoller() {
	if c == nil || c.login == nil || c.login.Bridge == nil {
		return
	}
	wake := make(chan struct{}, 1)
	var poll func(context.Context)
	if live, ok := c.session.(liveEventPoller); ok {
		started := time.Now().UnixMilli()
		poll = func(ctx context.Context) { c.pollLiveOnce(ctx, live, wake, started) }
	} else if poller, ok := c.session.(sessionPoller); ok {
		poll = func(ctx context.Context) { c.pollOnce(ctx, poller) }
	} else {
		return
	}
	c.pollMu.Lock()
	if c.pollCancel != nil {
		c.pollCancel()
	}
	ctx, cancel := context.WithCancel(c.login.Log.WithContext(context.Background()))
	c.pollCancel = cancel
	c.seenMessages = make(map[string]struct{})
	c.baselineReady = false
	c.pollMu.Unlock()
	go c.runMemberSync(ctx)
	go c.runMemberCheck(ctx)
	if c.connector != nil && c.connector.delivery != nil {
		gate := &recoveryGate{wake: wake}
		c.echoes.restart()
		go c.runOutbox(ctx)
		if chatStreamEnabled() {
			gate.set(true)
			go c.streamLoop(ctx, wake, gate)
		}
		go c.runDelivery(ctx, wake, gate)
		go c.runPolls(ctx)
	}
	interval := 30 * time.Second
	if c.connector != nil && c.connector.Config.PollIntervalSeconds >= 5 {
		interval = time.Duration(max(30, c.connector.Config.PollIntervalSeconds)) * time.Second
	}
	go func() {
		poll(ctx)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				poll(ctx)
			}
		}
	}()
}

func (c *ZaloClient) pollOnce(ctx context.Context, poller sessionPoller) {
	messages, err := poller.Poll(ctx)
	if err != nil {
		if ctx.Err() == nil {
			zerolog.Ctx(ctx).Warn().Str("error", stripQuery(err.Error())).Msg("Zalo message poll failed")
		}
	}
	c.pollMu.Lock()
	baseline := !c.baselineReady
	c.pollMu.Unlock()
	for _, msg := range messages {
		key := msg.ChatID + "\x00" + msg.ID
		if !c.markSeen(key) || baseline {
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

// markSeen records key and reports whether it was new.
func (c *ZaloClient) markSeen(key string) bool {
	c.pollMu.Lock()
	defer c.pollMu.Unlock()
	if c.seenMessages == nil {
		c.seenMessages = make(map[string]struct{})
	}
	if _, seen := c.seenMessages[key]; seen {
		return false
	}
	c.seenMessages[key] = struct{}{}
	return true
}

// pollLiveOnce runs one get-last-msgs poll, plus get-last-seen when the
// session provides it. On first login, only rows older than the start of
// polling belong to the baseline. A slow or retried snapshot may already
// contain new messages that will also appear in the socket replay.
func (c *ZaloClient) pollLiveOnce(ctx context.Context, poller liveEventPoller, wake chan<- struct{}, started int64) {
	log := zerolog.Ctx(ctx)
	batch, err := poller.PollLive(ctx)
	if err != nil && ctx.Err() == nil {
		log.Warn().Str("error", stripQuery(err.Error())).Msg("Zalo message poll failed")
	}
	if err != nil {
		return
	}
	if batch.Dropped > 0 || batch.PageMsgs > 0 {
		log.Debug().Int("dropped", batch.Dropped).Int("page_msgs", batch.PageMsgs).Msg("Skipped unroutable Zalo items")
	}
	durable := c.connector != nil && c.connector.delivery != nil
	if durable {
		base, saveErr := c.ingest(ctx, batch, nil, wake, started)
		if saveErr != nil {
			log.Warn().Str("error_type", fmt.Sprintf("%T", saveErr)).Msg("Zalo snapshot was not saved")
			return
		}
		if base {
			return
		}
	}
	// The receipt endpoint may stall. Messages are already on disk and
	// available to the delivery worker by the time we call it.
	if source, ok := c.session.(receiptSource); ok {
		receipts, rerr := source.GetLastSeen(ctx)
		if rerr != nil && ctx.Err() == nil {
			log.Warn().Str("error", stripQuery(rerr.Error())).Msg("Zalo receipt poll failed")
		}
		if durable {
			c.queueReceipts(receipts)
		} else {
			batch.Receipts = append(batch.Receipts, receipts...)
		}
	}
	if durable {
		return
	}
	c.pollMu.Lock()
	baseline := !c.baselineReady
	c.pollMu.Unlock()
	events := c.collectLiveEvents(ctx, batch, baseline)
	if c.login != nil {
		for _, evt := range events {
			c.login.QueueRemoteEvent(evt)
		}
	}
	if err == nil {
		c.pollMu.Lock()
		c.baselineReady = true
		c.pollMu.Unlock()
	}
}

// collectLiveEvents turns a batch into bridge events, skipping anything
// already seen. With baseline set it only records state.
func (c *ZaloClient) collectLiveEvents(ctx context.Context, batch zalolib.LastMsgsBatch, baseline bool) []bridgev2.RemoteEvent {
	log := zerolog.Ctx(ctx)
	c.indexLiveBatch(batch)
	var out []bridgev2.RemoteEvent
	for i := range batch.Messages {
		msg := batch.Messages[i]
		if !c.markSeen("m\x00"+msg.ConversationID+"\x00"+msg.ID()) || baseline {
			continue
		}
		if msg.Poll != nil && !msg.Poll.NamesSender() {
			// Without the store there is no poll to update, only text lines.
			continue
		}
		var (
			events []bridgev2.RemoteEvent
			err    error
		)
		if msg.Kind == zalolib.LiveKindReaction && msg.Reaction != nil {
			events, err = c.liveReactionEvents(msg)
		} else if msg.Kind == zalolib.LiveKindRecall {
			events, err = c.liveRecallEvents(msg)
		} else {
			var evt bridgev2.RemoteEvent
			evt, err = c.liveMessageEvent(msg)
			if evt != nil {
				events = []bridgev2.RemoteEvent{evt}
			}
		}
		if err != nil {
			log.Warn().Err(err).Str("chat_id", msg.ConversationID).Str("message_id", msg.ID()).Msg("Dropping Zalo live item")
			continue
		}
		out = append(out, events...)
	}
	for _, entry := range batch.Receipts {
		out = append(out, c.liveReceiptEvents(entry, baseline)...)
	}
	return out
}

// liveSender attributes an event. "0" and the real uin are the logged-in
// user; SenderLogin is set only for that user, never for ordinary contacts.
func (c *ZaloClient) liveSender(uid string) (bridgev2.EventSender, error) {
	self := ""
	if c != nil {
		self = string(c.remoteUserID)
	}
	if uid == zalolib.SelfUID {
		if self == "" {
			return bridgev2.EventSender{}, fmt.Errorf("zalo: self sender but the logged-in uid is unknown")
		}
		uid = self
	}
	userID, err := MakeUserID(uid)
	if err != nil {
		return bridgev2.EventSender{}, err
	}
	sender := bridgev2.EventSender{Sender: userID}
	if self != "" && uid == self {
		sender.IsFromMe = true
		if c.login != nil && c.login.ID != "" {
			sender.SenderLogin = c.login.ID
		} else if loginID, err := MakeUserLoginID(uid); err == nil {
			sender.SenderLogin = loginID
		}
	}
	return sender, nil
}

func liveSenderUID(msg zalolib.LiveMessage) string {
	if msg.FromSelf {
		return zalolib.SelfUID
	}
	return msg.SenderUID
}

func liveTime(ms int64) time.Time {
	if t := unixMillis(ms); !t.IsZero() {
		return t
	}
	return time.Now().UTC()
}

func (c *ZaloClient) liveMessageEvent(msg zalolib.LiveMessage) (bridgev2.RemoteEvent, error) {
	portalKey, err := c.portalKey(msg.ConversationID)
	if err != nil {
		return nil, err
	}
	var sender bridgev2.EventSender
	// Activity in a poll names nobody, so it comes from the bridge bot.
	if msg.Poll == nil || msg.Poll.NamesSender() {
		if sender, err = c.liveSender(liveSenderUID(msg)); err != nil {
			return nil, err
		}
	}
	messageID, err := MakeMessageID(portalKey.ID, msg.ID())
	if err != nil {
		return nil, err
	}
	sentAt := liveTime(msg.TimestampMillis)
	data := msg
	return &simplevent.Message[*zalolib.LiveMessage]{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventMessage,
			PortalKey:    portalKey,
			CreatePortal: true,
			Sender:       sender,
			Timestamp:    sentAt,
			StreamOrder:  sentAt.UnixMilli(),
			LogContext: func(log zerolog.Context) zerolog.Context {
				return log.Str("chat_id", msg.ConversationID).Str("message_id", msg.ID()).Str("wire_type", msg.WireType)
			},
		},
		Data:               &data,
		ID:                 messageID,
		ConvertMessageFunc: c.convertLiveMessage,
	}, nil
}

func (c *ZaloClient) convertLiveMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *zalolib.LiveMessage) (*bridgev2.ConvertedMessage, error) {
	return c.renderMessage(ctx, portal, intent, msg, nil)
}

func (c *ZaloClient) convertQueuedMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *zalolib.LiveMessage) (*bridgev2.ConvertedMessage, error) {
	return c.renderMessage(ctx, portal, intent, msg, c.connector.delivery)
}

func (c *ZaloClient) renderMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *zalolib.LiveMessage, inbox *deliveryStore) (*bridgev2.ConvertedMessage, error) {
	if msg == nil {
		return nil, fmt.Errorf("zalo: live message is nil")
	}
	var uploader mediaUploader
	if c != nil && c.login != nil && c.login.Bridge != nil && c.login.Bridge.Bot != nil {
		uploader = c.login.Bridge.Bot
	} else if intent != nil {
		uploader = intent
	}
	var roomID = portalRoomID(portal)
	fetch := liveMediaFetch
	if msg.Sticker != nil && c != nil {
		fetch = c.mediaFetch(msg.Sticker.CatID, msg.Sticker.ID)
	}
	if inbox != nil && uploader != nil {
		converted, err := inbox.convertQueuedMedia(ctx, c.loginID(), uploader, roomID, *msg, fetch)
		if err == nil {
			c.renderLiveMentions(*msg, converted)
			c.linkLiveQuote(ctx, portal, *msg, converted)
		}
		return converted, err
	}
	part := convertLivePart(ctx, uploader, roomID, *msg, fetch)
	converted := &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{part}}
	c.renderLiveMentions(*msg, converted)
	c.linkLiveQuote(ctx, portal, *msg, converted)
	return converted, nil
}

// reactionTargetID resolves a reaction target. gMsgID wins; with gMsgID
// empty, cMsgID is mapped through messages seen earlier, and finally used
// as-is for messages that were stored under their cliMsgId.
func (c *ZaloClient) reactionTargetID(conversationID string, target zalolib.ReactionTarget) (networkid.MessageID, error) {
	id := target.MsgID
	if id == "" && target.CliMsgID != "" {
		state := c.live()
		state.mu.Lock()
		id = state.cliToMsg[conversationID+"\x00"+target.CliMsgID]
		state.mu.Unlock()
		if id == "" {
			id = target.CliMsgID
		}
	}
	return MakeMessageID(networkid.PortalID(conversationID), id)
}

// liveReactionEvents maps chat.reaction to Matrix. Zalo keeps one current
// reaction per user per message and rType -1 removes it, so the emoji id is
// empty: a new reaction replaces the old one and a removal finds it.
func (c *ZaloClient) liveReactionEvents(msg zalolib.LiveMessage) ([]bridgev2.RemoteEvent, error) {
	var out []bridgev2.RemoteEvent
	for _, target := range msg.Reaction.Targets {
		targetID, err := c.reactionTargetID(msg.ConversationID, target)
		if err != nil {
			return nil, err
		}
		evt, err := c.reactionEvent(msg, targetID)
		if err != nil {
			return nil, err
		}
		out = append(out, evt)
	}
	return out, nil
}

func (c *ZaloClient) reactionEvent(msg zalolib.LiveMessage, targetID networkid.MessageID) (bridgev2.RemoteEvent, error) {
	portalKey, err := c.portalKey(msg.ConversationID)
	if err != nil {
		return nil, err
	}
	sender, err := c.liveSender(liveSenderUID(msg))
	if err != nil {
		return nil, err
	}
	meta := simplevent.EventMeta{
		Type:      bridgev2.RemoteEventReaction,
		PortalKey: portalKey,
		Sender:    sender,
		Timestamp: liveTime(msg.TimestampMillis),
		LogContext: func(log zerolog.Context) zerolog.Context {
			return log.Str("chat_id", msg.ConversationID).Str("reaction_id", msg.ID()).Str("target_id", string(targetID))
		},
	}
	if msg.Reaction.Remove {
		// Zalo's remove clears every reaction this person added.
		meta.Type = bridgev2.RemoteEventReactionSync
		return &simplevent.ReactionSync{
			EventMeta:     meta,
			TargetMessage: targetID,
			Reactions: &bridgev2.ReactionSyncData{Users: map[networkid.UserID]*bridgev2.ReactionSyncUser{
				sender.Sender: {HasAllReactions: true},
			}},
		}, nil
	}
	reaction, ok := zalolib.ReactionForEmoji(msg.Reaction.Emoji)
	if !ok {
		return nil, errReactionUnsupported
	}
	return &simplevent.Reaction{
		EventMeta:     meta,
		TargetMessage: targetID,
		EmojiID:       networkid.EmojiID(reaction.Icon),
		Emoji:         reaction.Emoji,
	}, nil
}

// liveReceiptEvents maps one get-last-seen row: Seen (3) and Read (4) become
// Matrix read receipts, Delivered (2) a delivery receipt, Sent (1) nothing.
// "0" is the logged-in user.
func (c *ZaloClient) liveReceiptEvents(entry zalolib.ReceiptEntry, baseline bool) []bridgev2.RemoteEvent {
	msgID := entry.MsgID
	if msgID == "" && entry.CliMsgID != "" {
		state := c.live()
		state.mu.Lock()
		msgID = state.cliToMsg[entry.ConversationID+"\x00"+entry.CliMsgID]
		state.mu.Unlock()
		if msgID == "" {
			msgID = entry.CliMsgID
		}
	}
	portalKey, err := c.portalKey(entry.ConversationID)
	if err != nil {
		return nil
	}
	target, err := MakeMessageID(portalKey.ID, msgID)
	if err != nil {
		return nil
	}
	var out []bridgev2.RemoteEvent
	add := func(uid string, status zalolib.MessageStatus) {
		if !c.markSeen(fmt.Sprintf("r\x00%s\x00%s\x00%s\x00%d", entry.ConversationID, msgID, uid, status)) || baseline {
			return
		}
		sender, err := c.liveSender(uid)
		if err != nil {
			return
		}
		meta := simplevent.EventMeta{Type: bridgev2.RemoteEventReadReceipt, PortalKey: portalKey, Sender: sender}
		receipt := &simplevent.Receipt{EventMeta: meta, LastTarget: target}
		if status == zalolib.StatusDelivered {
			receipt.Type = bridgev2.RemoteEventDeliveryReceipt
			receipt.LastTarget = ""
			receipt.Targets = []networkid.MessageID{target}
		}
		out = append(out, receipt)
	}
	for _, uid := range entry.Readers() {
		add(uid, zalolib.StatusSeen)
	}
	for _, uid := range entry.DeliveredOnly() {
		add(uid, zalolib.StatusDelivered)
	}
	return out
}

// PollLive fetches get-last-msgs once and routes every item by its own
// fields, including groupMsgs. Defined here, next to the poller, because the
// parser lives in zalolib.ParseLastMsgs.
func (s *liveSession) PollLive(ctx context.Context) (zalolib.LastMsgsBatch, error) {
	s.mu.RLock()
	chatIDs := s.pollThreads
	s.mu.RUnlock()
	if chatIDs == nil {
		if _, err := s.ListChats(ctx); err != nil {
			return zalolib.LastMsgsBatch{}, err
		}
	}
	s.mu.RLock()
	chatIDs = s.pollThreads
	host := firstOr(s.meta.ServiceMap.Conversation, "https://tt-convers-wpa.chat.zalo.me")
	imei := s.meta.IMEI
	selfID := s.account.UserID
	s.mu.RUnlock()
	cursor := make(map[string]string, len(chatIDs))
	for _, chatID := range chatIDs {
		cursor[chatID+"_0"] = "1"
	}
	cursorRaw, _ := json.Marshal(cursor)
	payload := map[string]any{"threadIdLocalMsgId": string(cursorRaw), "imei": imei}
	response, err := s.encryptedRequest(ctx, "GET", host, "/api/preloadconvers/get-last-msgs", payload)
	if err != nil {
		return zalolib.LastMsgsBatch{}, err
	}
	if code := responseCode(response); code != 0 {
		return zalolib.LastMsgsBatch{}, fmt.Errorf("zalo: get-last-msgs error %d: %s", code, responseMessage(response))
	}
	raw, err := json.Marshal(responseData(response))
	if err != nil {
		return zalolib.LastMsgsBatch{}, err
	}
	batch, err := zalolib.ParseLastMsgs(raw, selfID)
	if err != nil {
		return batch, err
	}
	// The receipt endpoint expects the active conversations, including
	// groups that were absent from the DM cursor in the snapshot request.
	var threads []string
	seen := map[string]bool{}
	for _, msg := range batch.Messages {
		if id := msg.ConversationID; id != "" && !seen[id] {
			seen[id] = true
			threads = append(threads, id)
		}
	}
	s.mu.Lock()
	s.receiptThreads = threads
	s.mu.Unlock()
	return batch, nil
}

// The PC request for cmd 12009 contains a stringified param with up to 50
// bare IDs of each kind. An IMEI alone is rejected with code 111.
func (s *liveSession) GetLastSeen(ctx context.Context) ([]zalolib.ReceiptEntry, error) {
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.Chat, firstOr(s.meta.ServiceMap.Conversation, "https://tt-convers-wpa.chat.zalo.me"))
	threads := s.receiptThreads
	s.mu.RUnlock()
	groups, peers := []string{}, []string{}
	for _, chat := range threads {
		if zalolib.IsGroupConversationID(chat) {
			groups = append(groups, strings.TrimPrefix(chat, zalolib.GroupIDPrefix))
		} else {
			peers = append(peers, chat)
		}
	}
	var out []zalolib.ReceiptEntry
	for len(groups)+len(peers) > 0 {
		g, d := min(len(groups), 50), min(len(peers), 50)
		param, err := json.Marshal(map[string][]string{"group": groups[:g], "oneone": peers[:d]})
		if err != nil {
			return out, err
		}
		groups, peers = groups[g:], peers[d:]
		response, err := s.encryptedRequest(ctx, "GET", host, "/api/preloadconvers/get-last-seen", map[string]string{"param": string(param)})
		if err != nil {
			return out, err
		}
		if code := responseCode(response); code != 0 {
			return out, fmt.Errorf("zalo: get-last-seen error %d", code)
		}
		// The receipt service may wrap its result in a JSON string.
		data := responseData(response)
		if raw, ok := data["data"].(string); ok && raw != "" {
			var nested map[string]any
			if decodeJSON([]byte(raw), &nested) != nil || nested == nil {
				return out, fmt.Errorf("zalo: invalid last-seen data")
			}
			if code := responseCode(nested); code != 0 {
				return out, fmt.Errorf("zalo: get-last-seen result %d", code)
			}
			data = responseData(nested)
		}
		raw, err := json.Marshal(data)
		if err != nil {
			return out, err
		}
		entries, err := zalolib.ParseLastSeen(raw)
		if err != nil {
			return out, err
		}
		out = append(out, entries...)
	}
	return out, nil
}

// stripQuery drops everything after the first '?' so encrypted session
// parameters never reach logs or bridge state.
func stripQuery(s string) string {
	if i := strings.IndexByte(s, '?'); i >= 0 {
		return s[:i]
	}
	return s
}

func (c *ZaloClient) remoteMessageEvent(msg RemoteMessage) (*simplevent.PreConvertedMessage, error) {
	portalKey, err := c.portalKey(msg.ChatID)
	if err != nil {
		return nil, err
	}
	senderID := msg.SenderID
	if senderID == "" {
		return nil, fmt.Errorf("zalo: message %s has no sender", msg.ID)
	}
	sender, err := c.liveSender(senderID)
	if err != nil {
		return nil, err
	}
	part, err := convertRemoteMessage(msg)
	if err != nil {
		return nil, err
	}
	sentAt := liveTime(msg.TimestampUnixMillis)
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

func (c *ZaloClient) indexLiveBatch(batch zalolib.LastMsgsBatch) {
	state := c.live()
	// Record every cliMsgId first so a reaction in the same batch resolves.
	state.mu.Lock()
	for _, msg := range batch.Messages {
		if msg.ID() != "" && msg.CliMsgID != "" && msg.Kind != zalolib.LiveKindReaction && msg.Kind != zalolib.LiveKindRecall {
			state.cliToMsg[msg.ConversationID+"\x00"+msg.CliMsgID] = msg.ID()
		}
	}
	state.mu.Unlock()

	for _, m := range batch.Messages {
		if !m.FromSelf {
			c.rememberName(m.SenderUID, m.DisplayName)
		}
	}
}
