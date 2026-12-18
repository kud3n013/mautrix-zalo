// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/phonesync"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

// phoneSyncState guards one running phone history sync per login.
type phoneSyncState struct {
	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
}

type phoneSyncThread struct {
	newest  int64
	isGroup bool
}

func (c *ZaloClient) history() *historyStore {
	if c == nil || c.connector == nil {
		return nil
	}
	return c.connector.history
}

func (c *ZaloClient) loginID() string {
	if c == nil || c.login == nil {
		return ""
	}
	return string(c.login.ID)
}

// syncIdentity loads the long-term Sync V2 identity key or creates and saves
// one. The phone recognizes this PC by it, so it must stay stable.
func (c *ZaloClient) syncIdentity(ctx context.Context) (*phonesync.KeyPair, error) {
	if c.meta == nil {
		return nil, errors.New("zalo: login has no metadata")
	}
	if raw := c.meta.SyncIdentity; raw != "" {
		priv, err := base64.StdEncoding.DecodeString(raw)
		if err == nil {
			if kp, err := phonesync.KeyPairFromPrivate(priv); err == nil {
				return kp, nil
			}
		}
		zerolog.Ctx(ctx).Warn().Msg("Stored phone sync identity is invalid, creating a new one")
	}
	kp, err := phonesync.GenerateKeyPair()
	if err != nil {
		return nil, err
	}
	c.meta.SyncIdentity = base64.StdEncoding.EncodeToString(kp.Private[:])
	if c.login != nil {
		if err := c.login.Save(ctx); err != nil {
			return nil, fmt.Errorf("zalo: save phone sync identity: %w", err)
		}
	}
	return kp, nil
}

// notify sends a notice to the user's management room.
func (c *ZaloClient) notify(ctx context.Context, text string) {
	if c == nil || c.login == nil || c.login.User == nil || c.login.Bridge == nil || c.login.Bridge.Bot == nil {
		return
	}
	roomID, err := c.login.User.GetManagementRoom(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get management room for phone sync notice")
		return
	}
	_, err = c.login.Bridge.Bot.SendMessage(ctx, roomID, event.EventMessage, noticeContent(text), nil)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to send phone sync notice")
	}
}

func noticeContent(text string) *event.Content {
	content := format.RenderMarkdown(text, true, false)
	content.MsgType = event.MsgNotice
	return &event.Content{Parsed: &content}
}

// StartPhoneSync asks the phone for message history in the background.
// reply receives user-facing status lines; nil sends them to the management
// room. It returns an error only when a sync cannot be started.
func (c *ZaloClient) StartPhoneSync(reason string, reply func(string)) error {
	if c == nil || c.login == nil || c.login.Bridge == nil {
		return errors.New("zalo: login is not ready")
	}
	session, ok := c.session.(phoneSyncSession)
	if !ok || c.session == nil {
		return errors.New("zalo: not connected to Zalo yet")
	}
	c.phoneSync.mu.Lock()
	if c.phoneSync.running {
		c.phoneSync.mu.Unlock()
		return errors.New("a phone sync is already running")
	}
	ctx, cancel := context.WithTimeout(c.login.Bridge.BackgroundCtx, 3*time.Hour)
	c.phoneSync.running = true
	c.phoneSync.cancel = cancel
	c.phoneSync.mu.Unlock()
	log := c.login.Log.With().Str("action", "phone sync").Str("reason", reason).Logger()
	ctx = log.WithContext(ctx)
	if reply == nil {
		reply = func(text string) { c.notify(ctx, text) }
	}
	go func() {
		defer func() {
			cancel()
			c.phoneSync.mu.Lock()
			c.phoneSync.running = false
			c.phoneSync.cancel = nil
			c.phoneSync.mu.Unlock()
		}()
		c.runPhoneSync(ctx, session, reply)
	}()
	return nil
}

// CancelPhoneSync stops a running sync.
func (c *ZaloClient) CancelPhoneSync() bool {
	c.phoneSync.mu.Lock()
	defer c.phoneSync.mu.Unlock()
	if c.phoneSync.cancel == nil {
		return false
	}
	c.phoneSync.cancel()
	return true
}

func (c *ZaloClient) runPhoneSync(ctx context.Context, session phoneSyncSession, reply func(string)) {
	log := zerolog.Ctx(ctx)
	identity, err := c.syncIdentity(ctx)
	if err != nil {
		log.Err(err).Msg("Phone sync identity unavailable")
		reply("Couldn't start the phone message sync: " + err.Error())
		return
	}
	defer identity.Wipe()
	params := session.phoneSyncParams()
	if params.Sek == "" || params.UIN == "" {
		reply("Couldn't start the phone message sync: the Zalo session is incomplete.")
		return
	}
	runner := phonesync.NewRunner(session, log.With().Str("component", "phonesync").Logger())
	dial := func(ctx context.Context, rawURL string, headers map[string]string) (phonesync.WSConn, error) {
		ws, err := netpolicy.Policy{AllowZalo: true}.DialWebSocket(ctx, rawURL, headers)
		if err != nil {
			return nil, err
		}
		return ws, nil
	}
	headers := map[string]string{
		"Cookie":     SessionCookieName + "=" + params.Sek + "; _zlang=vi",
		"Origin":     "https://chat.zalo.me",
		"User-Agent": zaloUserAgent,
	}
	query := "zpw_ver=" + transport.ZPWVer + "&zpw_type=" + transport.ZPWType
	socket := phonesync.NewSocket(dial, params.WS, query, headers, log.With().Str("component", "zalo_ws").Logger(), runner.HandleEvent)
	runner.Socket = socket
	sockCtx, stopSocket := context.WithCancel(ctx)
	defer stopSocket()
	go socket.Run(sockCtx)

	reply("📲 Requesting your message history from Zalo on your phone. Open Zalo on the phone and approve the sync request when it appears.")
	waitCtx, cancelWait := context.WithTimeout(ctx, 30*time.Second)
	err = socket.WaitConnected(waitCtx)
	cancelWait()
	if err != nil {
		log.Warn().Err(err).Msg("Zalo control socket did not connect")
		reply("Couldn't connect to Zalo's realtime service for the phone sync. Try again with `sync-phone`.")
		return
	}
	// Let the queued controls (including transfer_after_login) arrive first.
	select {
	case <-ctx.Done():
		return
	case <-time.After(2 * time.Second):
	}

	store := c.history()
	loginID := c.loginID()
	touched := map[string]phoneSyncThread{}
	var touchedMu sync.Mutex
	lastStage := phonesync.Stage(-1)
	lastReceivingNotice := time.Time{}
	result, err := runner.Run(ctx, phonesync.Options{
		UIN:                  params.UIN,
		DeviceName:           params.ComputerName,
		Identity:             identity,
		FirstResponseTimeout: 3 * time.Minute,
		ConfirmTimeout:       5 * time.Minute,
		Since: func(threadID string) int64 {
			return store.MaxTimestamp(ctx, loginID, threadID)
		},
		OnProgress: func(p phonesync.Progress) {
			if p.Stage == lastStage && p.Stage != phonesync.StageReceiving {
				return
			}
			first := p.Stage != lastStage
			lastStage = p.Stage
			switch p.Stage {
			case phonesync.StageWaitingConfirm:
				reply("📲 Your phone is showing the sync request. Tap **Sync** (Đồng bộ) in Zalo on the phone to continue.")
			case phonesync.StageConfirmed:
				reply("✅ Approved on the phone. Keep Zalo open in the foreground on the phone while it sends your messages.")
			case phonesync.StagePhoneIdle:
				reply("⏸️ Zalo on the phone went to the background. Open it again so the sync can continue.")
			case phonesync.StageDiscovered:
				reply(fmt.Sprintf("🔎 Found %d direct chats on the phone. Downloading their history…", p.Conversations))
			case phonesync.StageReceiving:
				if first || time.Since(lastReceivingNotice) > 2*time.Minute {
					lastReceivingNotice = time.Now()
					reply(fmt.Sprintf("📥 Received %d messages so far…", p.Messages))
				}
			}
		},
		OnMessages: func(ctx context.Context, msgs []phonesync.SyncedMessage) error {
			if store == nil {
				return errors.New("phone history store is not available")
			}
			if _, err := store.Insert(ctx, loginID, msgs); err != nil {
				return fmt.Errorf("store phone history: %w", err)
			}
			touchedMu.Lock()
			for _, m := range msgs {
				thread := touched[m.ThreadID]
				if m.Timestamp > thread.newest {
					thread.newest = m.Timestamp
				}
				thread.isGroup = thread.isGroup || m.IsGroup
				touched[m.ThreadID] = thread
			}
			touchedMu.Unlock()
			return nil
		},
	})
	scheduled := c.scheduleHistoryBackfill(ctx, touched)
	switch {
	case err == nil:
		msg := fmt.Sprintf("🎉 Phone sync finished: %d messages from %d chats.", result.Messages, len(touched))
		if scheduled > 0 {
			msg += " They are being added to your chats now; older history fills in gradually."
		}
		if result.Dropped > 0 {
			msg += fmt.Sprintf(" %d messages could not be matched to a chat and were skipped.", result.Dropped)
		}
		reply(msg)
		log.Info().Int("messages", result.Messages).Int("chats", len(touched)).Int("dropped", result.Dropped).Strs("warnings", result.Warnings).Msg("Phone sync finished")
	case errors.Is(err, context.Canceled):
		reply("Phone sync cancelled.")
	default:
		log.Warn().Err(err).Int("messages", resultMessages(result)).Msg("Phone sync failed")
		text := "⚠️ Phone sync stopped: " + userFacingSyncError(err)
		if n := resultMessages(result); n > 0 {
			text += fmt.Sprintf(" %d messages were saved before it stopped and are being added to your chats.", n)
		}
		text += " Send `sync-phone` to try again."
		reply(text)
	}
}

func resultMessages(r *phonesync.Result) int {
	if r == nil {
		return 0
	}
	return r.Messages
}

func userFacingSyncError(err error) string {
	switch {
	case errors.Is(err, phonesync.ErrRejected):
		return "the request was declined on the phone."
	case errors.Is(err, phonesync.ErrConfirmWait), errors.Is(err, phonesync.ErrNoResponse):
		return "the phone didn't respond in time. Make sure Zalo is open on the phone."
	case errors.Is(err, phonesync.ErrV2Unavailable):
		return "Zalo doesn't offer this sync for your phone (the legacy Android sync isn't supported yet)."
	default:
		msg := err.Error()
		if i := strings.IndexByte(msg, '?'); i >= 0 {
			msg = msg[:i]
		}
		return msg
	}
}

// scheduleHistoryBackfill makes the bridge show newly stored phone history:
// new chats get a room (forward backfill on creation), existing rooms get a
// forward catch-up check and a re-opened backward backfill task.
func (c *ZaloClient) scheduleHistoryBackfill(ctx context.Context, touched map[string]phoneSyncThread) int {
	if len(touched) == 0 || !c.canQueue() {
		return 0
	}
	br := c.login.Bridge
	log := zerolog.Ctx(ctx)
	friends := map[string]RemoteChat{}
	if chats, err := c.session.ListChats(ctx); err == nil {
		for _, chat := range chats {
			friends[chat.ID] = chat
		}
	}
	scheduled := 0
	for chatID, thread := range touched {
		evt, ok := c.phoneSyncResync(friends, chatID, thread)
		if !ok {
			continue
		}
		key := evt.PortalKey
		c.login.QueueRemoteEvent(evt)
		if portal, err := br.GetExistingPortalByKey(ctx, key); err == nil && portal != nil && portal.MXID != "" {
			if err := br.DB.BackfillTask.EnsureExists(ctx, key, c.login.ID); err != nil {
				log.Warn().Err(err).Str("chat_id", chatID).Msg("Failed to ensure backfill task")
			} else if err := br.DB.BackfillTask.MarkNotDone(ctx, key, c.login.ID); err != nil {
				log.Warn().Err(err).Str("chat_id", chatID).Msg("Failed to reopen backfill task")
			}
		}
		scheduled++
	}
	br.WakeupBackfillQueue()
	return scheduled
}

// phoneSyncResync builds the portal event for one synced thread. friends is
// the session chat list keyed by chat id. It reports false for a thread that
// cannot become a portal.
func (c *ZaloClient) phoneSyncResync(friends map[string]RemoteChat, chatID string, thread phoneSyncThread) (*simplevent.ChatResync, bool) {
	chat, ok := friends[chatID]
	if !ok || (thread.isGroup && chat.Kind != ChatKindGroup) {
		// The sync's group flag outranks a chat list entry that says DM.
		chat, ok = c.phoneSyncChat(chatID, thread.isGroup), false
	}
	chat = groupSafeChat(chat)
	key, err := c.portalKey(chat.ID)
	if err != nil {
		return nil, false
	}
	info, err := c.chatInfo(chat)
	if err != nil {
		return nil, false
	}
	if !ok {
		// Unknown contact: don't overwrite an existing ghost name with the bare id.
		for sender, member := range info.Members.MemberMap {
			if member.UserInfo != nil && !member.IsFromMe {
				member.UserInfo = nil
				info.Members.MemberMap[sender] = member
			}
		}
	}
	return &simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    key,
			CreatePortal: true,
			LogContext: func(l zerolog.Context) zerolog.Context {
				return l.Str("chat_id", chatID).Str("source", "phone_sync")
			},
		},
		ChatInfo:        info,
		LatestMessageTS: unixMillis(thread.newest),
	}, true
}

// phoneSyncChat describes a synced thread the chat list does not know. The
// sync's group flag or a "g" id makes it a group; it is never a DM.
func (c *ZaloClient) phoneSyncChat(threadID string, isGroup bool) RemoteChat {
	if isGroup || zalolib.IsGroupConversationID(threadID) {
		return RemoteChat{ID: zalolib.GroupConversationID(threadID), Kind: ChatKindGroup}
	}
	return c.minimalChat(threadID)
}

// phoneSyncCommand is the `sync-phone` management command.
var phoneSyncCommand = &commands.FullHandler{
	Name:    "sync-phone",
	Aliases: []string{"phone-sync", "sync-history"},
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionAuth,
		Description: "Load your Zalo message history from your phone. Approve the request in Zalo on the phone. Use `sync-phone cancel` to stop.",
		Args:        "[cancel]",
	},
	RequiresLogin: true,
	Func: func(ce *commands.Event) {
		login := ce.User.GetDefaultLogin()
		if login == nil {
			ce.Reply("You're not logged in to Zalo.")
			return
		}
		client, ok := login.Client.(*ZaloClient)
		if !ok || client == nil {
			ce.Reply("This login doesn't support phone sync.")
			return
		}
		if len(ce.Args) > 0 && strings.EqualFold(ce.Args[0], "cancel") {
			if client.CancelPhoneSync() {
				ce.Reply("Cancelling the phone sync…")
			} else {
				ce.Reply("No phone sync is running.")
			}
			return
		}
		roomID := ce.RoomID
		bot := ce.Bridge.Bot
		reply := func(text string) {
			_, err := bot.SendMessage(context.WithoutCancel(ce.Ctx), roomID, event.EventMessage, noticeContent(text), nil)
			if err != nil {
				login.Log.Warn().Err(err).Msg("Failed to send phone sync status")
			}
		}
		if err := client.StartPhoneSync("command", reply); err != nil {
			ce.Reply("Couldn't start the phone sync: %s", err.Error())
		}
	},
}
