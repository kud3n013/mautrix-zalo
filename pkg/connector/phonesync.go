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

	"go.mau.fi/mautrix-zalo/pkg/phonesync"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// phoneSyncState guards one running phone history sync per login.
type phoneSyncState struct {
	mu         sync.Mutex
	running    bool
	watching   bool // an import watcher is running
	cancel     context.CancelFunc
	stream     *phonesync.Runner
	socketDone chan struct{}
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
	return c.startPhoneSync(reason, "", reply)
}

func (c *ZaloClient) startPhoneSync(reason, onlyThread string, reply func(string)) error {
	if c == nil || c.login == nil || c.login.Bridge == nil || c.history() == nil || (reason == "here" && onlyThread == "") {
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
		if reason == "login" {
			c.runFirstSync(ctx, session, reply)
			return
		}
		_ = c.runPhoneSync(ctx, session, reply, reason, onlyThread)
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

func (c *ZaloClient) runPhoneSync(ctx context.Context, session phoneSyncSession, reply func(string), reason, onlyThread string) error {
	// The sync that sign-in starts retries by itself. Its caller reports
	// failures, and only messages that need the user are sent on the way.
	first := reason == "login"
	fail := reply
	if first {
		fail = func(string) {}
	}
	full := reason == "full" || onlyThread != ""
	recovery := reason == "recover"
	log := zerolog.Ctx(ctx)
	identity, err := c.syncIdentity(ctx)
	if err != nil {
		log.Err(err).Msg("Phone sync identity unavailable")
		fail("Couldn't start the phone message sync: " + err.Error())
		return err
	}
	defer identity.Wipe()
	params := session.phoneSyncParams()
	if params.Sek == "" || params.UIN == "" {
		fail("Couldn't start the phone message sync: the Zalo session is incomplete.")
		return errors.New("the Zalo session is incomplete")
	}
	runner, release := c.phoneRunner(ctx, session, params)
	defer release()
	socket := runner.Socket

	reply("📲 Requesting your message history from Zalo on your phone. Open Zalo on the phone and approve the sync request when it appears.")
	waitCtx, cancelWait := context.WithTimeout(ctx, 30*time.Second)
	err = socket.WaitConnected(waitCtx)
	cancelWait()
	if err != nil {
		log.Warn().Err(err).Msg("Zalo control socket did not connect")
		fail("Couldn't connect to Zalo's realtime service for the phone sync. Try again with `sync-phone`.")
		return err
	}
	// Let the queued controls (including transfer_after_login) arrive first.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
	}

	store := c.history()
	loginID := c.loginID()
	touched := map[string]phoneSyncThread{}
	var touchedMu sync.Mutex
	var changed map[string]bool
	if recovery {
		changed = make(map[string]bool)
	}
	added := 0
	lastStage := phonesync.Stage(-1)
	lastReceivingNotice := time.Time{}
	result, err := runner.Run(ctx, phonesync.Options{
		OnlyThread:           onlyThread,
		UIN:                  params.UIN,
		DeviceName:           params.ComputerName,
		Identity:             identity,
		FirstResponseTimeout: 3 * time.Minute,
		ConfirmTimeout:       5 * time.Minute,
		Since: func(threadID string) int64 {
			if full || recovery {
				return 0
			}
			return store.completedThrough(ctx, loginID, threadID)
		},
		OnProgress: func(p phonesync.Progress) {
			if p.Stage == lastStage && p.Stage != phonesync.StageReceiving {
				return
			}
			newStage := p.Stage != lastStage
			lastStage = p.Stage
			if first && p.Stage != phonesync.StagePhoneIdle {
				return
			}
			switch p.Stage {
			case phonesync.StageWaitingConfirm:
				reply("📲 Your phone is showing the sync request. Tap **Sync** (Đồng bộ) in Zalo on the phone to continue.")
			case phonesync.StageConfirmed:
				reply("✅ Approved on the phone. Keep Zalo open in the foreground on the phone while it sends your messages.")
			case phonesync.StagePhoneIdle:
				reply("⏸️ Zalo on the phone went to the background. Open it again so the sync can continue.")
			case phonesync.StageDiscovered:
				reply(fmt.Sprintf("🔎 Found %d conversations on the phone. Downloading their history…", p.Conversations))
			case phonesync.StageReceiving:
				if newStage || time.Since(lastReceivingNotice) > 2*time.Minute {
					lastReceivingNotice = time.Now()
					text := fmt.Sprintf("📥 Received %d messages so far…", p.Messages)
					if recovery {
						text += fmt.Sprintf(" %d newly stored.", added) + phoneDropSummary(p.Drops)
						log.Info().Int("received", p.Messages).Int("inserted", added).Interface("drops", p.Drops).Msg("Phone recovery progress")
					}
					reply(text)
				}
			}
		},
		OnMessages: func(ctx context.Context, msgs []phonesync.SyncedMessage) error {
			if store == nil {
				return errors.New("phone history store is not available")
			}
			touchedMu.Lock()
			defer touchedMu.Unlock()
			n, err := store.insertBatch(ctx, loginID, msgs, changed)
			if err != nil {
				return fmt.Errorf("store phone history: %w", err)
			}
			added += n
			for _, m := range msgs {
				thread := touched[m.ThreadID]
				if m.Timestamp > thread.newest {
					thread.newest = m.Timestamp
				}
				thread.isGroup = thread.isGroup || m.IsGroup
				touched[m.ThreadID] = thread
			}
			return nil
		},
	})
	receivedChats := len(touched)
	// Recall and deletion markers have no message body to retry. Chats that
	// arrived completely count even when the transfer stopped later, so the
	// next one asks only for the rest.
	if result != nil && ctx.Err() == nil && result.Dropped == result.Drops.Recalled && len(result.Warnings) == 0 {
		if saveErr := store.recordCompleted(ctx, loginID, finishedThreads(touched, result.Unfinished)); saveErr != nil {
			result.Warnings = append(result.Warnings, "progress was not recorded")
		}
	}
	if full && err == nil && onlyThread != "" {
		if ts := store.MaxTimestamp(ctx, loginID, onlyThread); ts > 0 {
			touched[onlyThread] = phoneSyncThread{newest: ts, isGroup: zalolib.IsGroupConversationID(onlyThread)}
		}
	}
	if full && err == nil && onlyThread == "" {
		// Include unchanged chats, even when the device sent nothing for a
		// previously saved thread. A transfer is separate from Matrix delivery.
		if loadErr := c.includeStoredThreads(ctx, touched); loadErr != nil {
			result.Warnings = append(result.Warnings, "some stored conversations could not be scheduled")
		}
	}
	if recovery {
		for chat := range touched {
			if !changed[chat] {
				delete(touched, chat)
			}
		}
	}
	if result != nil {
		log.Info().Int("inserted", added).Int("scheduled_candidates", len(touched)).Interface("drops", result.Drops).Int("missing_links", result.MissingMedia).Msg("Phone transfer counts")
	}
	scheduled := c.scheduleHistoryBackfill(ctx, touched)
	switch {
	case err == nil:
		msg := fmt.Sprintf("Phone transfer received %d messages from %d chats.", result.Messages, receivedChats)
		if recovery {
			msg += fmt.Sprintf(" Saved %d new records. These can include recent messages.", added)
		}
		if scheduled > 0 {
			msg += fmt.Sprintf(" Queued %d chats for history import.", scheduled)
		}
		if unscheduled := len(touched) - scheduled; unscheduled > 0 {
			msg += fmt.Sprintf(" Could not queue %d chats.", unscheduled)
		}
		if onlyThread != "" && result.Conversations == 0 {
			msg += " The phone index did not match this chat. No message history was requested."
		}
		msg += phoneDropSummary(result.Drops)
		if n := len(result.Warnings); n > 0 {
			msg += fmt.Sprintf(" %d transfer warnings. Some history may be missing. Run `sync-phone report` to check stored history.", n)
		}
		if first {
			// An earlier attempt may have delivered a part already.
			messages, chats := result.Messages, receivedChats
			if m, n, countErr := store.totals(ctx, loginID); countErr == nil {
				messages, chats = m, n
			}
			msg = fmt.Sprintf("📥 Your phone sent %d messages from %d chats. You can close Zalo on the phone. The import into Beeper runs by itself, and I'll tell you when it's done.", messages, chats)
		}
		if n := len(result.Unfinished); n > 0 {
			msg += fmt.Sprintf(" ⚠️ The phone did not finish sending %d chats. Open Zalo on the phone and send `sync-phone` to get the rest.", n)
		}
		reply(msg)
		log.Info().Int("messages", result.Messages).Int("chats", receivedChats).Int("dropped", result.Dropped).Int("warnings", len(result.Warnings)).Int("unfinished", len(result.Unfinished)).Msg("Phone sync finished")
	case errors.Is(err, context.Canceled):
		fail("Phone sync cancelled.")
	default:
		log.Warn().Err(err).Int("messages", resultMessages(result)).Msg("Phone sync failed")
		text := "⚠️ Phone sync stopped: " + userFacingSyncError(err)
		if n := resultMessages(result); n > 0 {
			text += fmt.Sprintf(" Received %d messages before it stopped. Stored %d new records and queued %d chats.", n, added, scheduled)
		}
		if result != nil {
			text += phoneDropSummary(result.Drops)
		}
		text += " Send `sync-phone` to try again."
		fail(text)
	}
	return err
}

// finishedThreads leaves out chats that the phone did not completely send.
func finishedThreads(touched map[string]phoneSyncThread, unfinished map[string]bool) map[string]phoneSyncThread {
	out := make(map[string]phoneSyncThread, len(touched))
	for id, thread := range touched {
		if !unfinished[id] {
			out[id] = thread
		}
	}
	return out
}

func (c *ZaloClient) includeStoredThreads(ctx context.Context, touched map[string]phoneSyncThread) error {
	latest, err := c.history().latestByChat(ctx, c.loginID())
	if err != nil {
		return err
	}
	for id, ts := range latest {
		thread := touched[id]
		thread.newest = max(thread.newest, ts)
		thread.isGroup = thread.isGroup || zalolib.IsGroupConversationID(id)
		touched[id] = thread
	}
	return nil
}

// Only counts belong in the management room and diagnostic logs.
func phoneDropSummary(d phonesync.DropCounts) string {
	var out strings.Builder
	for _, item := range []struct {
		n     int
		label string
	}{
		{d.Recalled, "recall or deletion records"},
		{d.NoID, "messages missing an ID"},
		{d.NoTimestamp, "messages missing a timestamp"},
		{d.UnresolvedThread, "messages with an unresolved chat"},
		{d.UnresolvedSender, "messages with an unresolved sender"},
		{d.UnknownSender, "messages with an unknown sender"},
		{d.UnroutableConversations, "unmatched conversations"},
	} {
		if item.n > 0 {
			fmt.Fprintf(&out, " Skipped %d %s.", item.n, item.label)
		}
	}
	return out.String()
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
	if ctx.Err() != nil || len(touched) == 0 || !c.canQueue() {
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
		if ctx.Err() != nil {
			break
		}
		evt, ok := c.phoneSyncResync(friends, chatID, thread)
		if !ok {
			continue
		}
		key := evt.PortalKey
		if res := c.login.QueueRemoteEvent(evt); !res.Success || res.Ignored {
			continue
		}
		portal, err := br.GetExistingPortalByKey(ctx, key)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to check history portal")
			continue
		}
		if portal != nil && portal.MXID != "" {
			if err := br.DB.BackfillTask.EnsureExists(ctx, key, c.login.ID); err != nil {
				log.Warn().Err(err).Str("chat_id", chatID).Msg("Failed to ensure backfill task")
				continue
			} else if err := br.DB.BackfillTask.MarkNotDone(ctx, key, c.login.ID); err != nil {
				log.Warn().Err(err).Str("chat_id", chatID).Msg("Failed to reopen backfill task")
				continue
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
	info.CanBackfill = true
	if !ok {
		// Unknown contact: don't overwrite an existing ghost name with the bare id.
		for sender, member := range info.Members.MemberMap {
			if member.UserInfo != nil && !member.IsFromMe {
				member.UserInfo = nil
				info.Members.MemberMap[sender] = member
			}
		}
	}
	evt := &simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    key,
			CreatePortal: true,
			LogContext: func(l zerolog.Context) zerolog.Context {
				return l.Str("chat_id", chatID).Str("source", "phone_sync")
			},
		},
		ChatInfo: info,
	}
	setHistoryBoundary(evt, thread.newest)
	return evt, true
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
		Description: "Load your Zalo message history from your phone. Approve the request in Zalo on the phone. Use `here` in a bridged room for that chat only, `full` to request all available history again, `recover` to recheck skipped records and queue only changed chats, `report` to inspect stored history, or `cancel` to stop.",
		Args:        "[here|full|recover|report|cancel]",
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
		if len(ce.Args) > 1 {
			ce.Reply("Usage: sync-phone [here|full|recover|report|cancel]")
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
		reason, onlyThread := "command", ""
		if len(ce.Args) > 0 {
			switch strings.ToLower(ce.Args[0]) {
			case "here":
				portal, err := ce.Bridge.DB.Portal.GetByMXID(ce.Ctx, ce.OrigRoomID)
				if err != nil || portal == nil || portal.Receiver != login.ID || portal.ID == "" || portal.MXID != ce.OrigRoomID {
					ce.Reply("Use `sync-phone here` inside one of your bridged Zalo conversations.")
					return
				}
				reason, onlyThread = "here", string(portal.ID)
			case "recover":
				if ce.Sudo || ce.OrigRoomID == "" || ce.OrigRoomID != ce.User.ManagementRoom || len(ce.User.GetUserLoginIDs()) != 1 {
					ce.Reply("Use recovery in the bridge bot DM with exactly one Zalo login.")
					return
				}
				reason = "recover"
			case "full":
				reason = "full"
			case "report":
				report, err := client.HistoryRepairReport(ce.Ctx)
				if err != nil {
					ce.Reply("Could not check stored history.")
				} else {
					ce.Reply("%s", report)
				}
				return
			default:
				ce.Reply("Usage: sync-phone [here|full|recover|report|cancel]")
				return
			}
		}
		roomID := ce.RoomID
		bot := ce.Bridge.Bot
		reply := func(text string) {
			_, err := bot.SendMessage(context.WithoutCancel(ce.Ctx), roomID, event.EventMessage, noticeContent(text), nil)
			if err != nil {
				login.Log.Warn().Err(err).Msg("Failed to send phone sync status")
			}
		}
		if err := client.startPhoneSync(reason, onlyThread, reply); err != nil {
			ce.Reply("Couldn't start the phone sync: %s", err.Error())
		}
	},
}
