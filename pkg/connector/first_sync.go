// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-zalo/pkg/phonesync"
)

// Sign-in is meant to be the only step: the phone transfer starts, retries
// and survives restarts by itself, and one message says when it is done.
const (
	firstSyncTransfer = "transfer"
	firstSyncImport   = "import"

	firstSyncAttempts   = 3
	firstSyncRetryDelay = 30 * time.Second
	importCheckInterval = 30 * time.Second
	// A failed backfill page waits an hour for its next try.
	importStallLimit = 3 * time.Hour
	// Some stored chats can never become rooms, such as removed accounts.
	importRoomLimit = 10 * time.Minute
)

func (c *ZaloClient) firstSync() string {
	c.phoneSync.mu.Lock()
	defer c.phoneSync.mu.Unlock()
	if c.meta == nil {
		return ""
	}
	return c.meta.FirstSync
}

func (c *ZaloClient) setFirstSync(ctx context.Context, stage string) {
	if c.meta == nil {
		return
	}
	c.phoneSync.mu.Lock()
	changed := c.meta.FirstSync != stage
	c.meta.FirstSync = stage
	c.phoneSync.mu.Unlock()
	if !changed || c.login == nil || c.login.Bridge == nil || c.login.Bridge.DB == nil {
		return
	}
	if err := c.login.Save(ctx); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to save first sync progress")
	}
}

// resumeFirstSync continues a sync that a restart interrupted.
func (c *ZaloClient) resumeFirstSync(ctx context.Context) {
	switch c.firstSync() {
	case firstSyncTransfer:
		if err := c.StartPhoneSync("login", nil); err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to resume phone history sync")
		}
	case firstSyncImport:
		c.watchImport()
	}
}

func (c *ZaloClient) runFirstSync(ctx context.Context, session phoneSyncSession, reply func(string)) {
	err := retryFirstSync(ctx, func() error { return c.runPhoneSync(ctx, session, reply, "login", "") })
	switch {
	case err == nil:
		c.setFirstSync(ctx, firstSyncImport)
		c.watchImport()
	case c.login.Bridge.BackgroundCtx.Err() != nil:
		// The bridge is stopping. The saved stage resumes the sync later.
	case errors.Is(err, context.Canceled):
		c.setFirstSync(context.WithoutCancel(ctx), "")
		reply("Phone sync cancelled.")
	default:
		c.setFirstSync(context.WithoutCancel(ctx), "")
		reply("⚠️ Your message history could not be synced: " + userFacingSyncError(err) + " New messages still arrive. Send `sync-phone` to try again.")
	}
}

// retryFirstSync repeats a transfer unless the user declined or cancelled it.
func retryFirstSync(ctx context.Context, run func() error) error {
	for attempt := 1; ; attempt++ {
		err := run()
		if err == nil || attempt == firstSyncAttempts || ctx.Err() != nil ||
			errors.Is(err, phonesync.ErrRejected) || errors.Is(err, phonesync.ErrV2Unavailable) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(firstSyncRetryDelay):
		}
	}
}

// importStatus counts what is left between the stored history and Beeper.
type importStatus struct {
	tasks    int // chats whose older pages are not finished
	rooms    int // stored chats that have no room yet
	messages int // bridged messages, which only shows that work continues
}

func (h *historyStore) importStatus(ctx context.Context, bridgeID, loginID string) (s importStatus, err error) {
	err = h.db.QueryRow(ctx, `SELECT
		(SELECT COUNT(*) FROM backfill_task WHERE bridge_id=$1 AND user_login_id=$2 AND is_done=false),
		(SELECT COUNT(DISTINCT chat_id) FROM zalo_phone_history h WHERE login_id=$2 AND NOT EXISTS (
			SELECT 1 FROM portal p WHERE p.bridge_id=$1 AND p.id=h.chat_id AND p.receiver=h.login_id AND p.mxid IS NOT NULL AND p.mxid<>'')),
		(SELECT COUNT(*) FROM message WHERE bridge_id=$1 AND room_receiver=$2)`, bridgeID, loginID).Scan(&s.tasks, &s.rooms, &s.messages)
	return
}

// waitForImport returns when everything is bridged or nothing moves anymore.
// complete must hold twice, because a new room briefly has no backfill task.
func waitForImport(ctx context.Context, check func() (importStatus, bool, error)) (last importStatus, ok bool) {
	changed, finished := time.Now(), false
	for {
		select {
		case <-ctx.Done():
			return last, false
		case <-time.After(importCheckInterval):
		}
		now, active, err := check()
		if !active {
			return last, false
		} else if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to check history import progress")
			continue
		}
		if now != last {
			last, changed = now, time.Now()
		}
		complete := now.tasks == 0 && now.rooms == 0
		if complete && finished {
			return last, true
		}
		finished = complete
		idle := time.Since(changed)
		if idle >= importStallLimit || now.tasks == 0 && now.rooms > 0 && idle >= importRoomLimit {
			return last, true
		}
	}
}

func (c *ZaloClient) watchImport() {
	c.phoneSync.mu.Lock()
	if c.phoneSync.watching {
		c.phoneSync.mu.Unlock()
		return
	}
	c.phoneSync.watching = true
	c.phoneSync.mu.Unlock()
	log := c.login.Log.With().Str("action", "first sync import").Logger()
	ctx := log.WithContext(c.login.Bridge.BackgroundCtx)
	go func() {
		defer func() {
			c.phoneSync.mu.Lock()
			c.phoneSync.watching = false
			c.phoneSync.mu.Unlock()
		}()
		if !c.login.Bridge.Config.Backfill.Queue.Enabled {
			c.setFirstSync(ctx, "")
			c.notify(ctx, "✅ Your chats are ready. Older messages load when you scroll up.")
			return
		}
		status, ok := waitForImport(ctx, func() (importStatus, bool, error) {
			if c.firstSync() != firstSyncImport || !c.IsLoggedIn() {
				return importStatus{}, false, nil
			}
			s, err := c.history().importStatus(ctx, string(c.login.Bridge.ID), c.loginID())
			return s, true, err
		})
		if !ok {
			return
		}
		c.setFirstSync(ctx, "")
		c.notify(ctx, importDoneText(status))
		log.Info().Int("open_tasks", status.tasks).Int("missing_rooms", status.rooms).Int("messages", status.messages).Msg("First sync finished")
	}()
}

func importDoneText(s importStatus) string {
	text := fmt.Sprintf("✅ Sync done. %d messages are in Beeper.", s.messages)
	if s.tasks > 0 {
		text = fmt.Sprintf("⚠️ The sync stopped making progress. %d messages are in Beeper, and %d chats are still missing older ones.", s.messages, s.tasks)
	}
	if s.rooms > 0 {
		text += fmt.Sprintf(" %d stored chats could not be opened as rooms.", s.rooms)
	}
	return text
}
