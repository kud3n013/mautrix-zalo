// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"

	"go.mau.fi/mautrix-zalo/pkg/phonesync"
)

// historyStore keeps messages imported from the phone so the bridge can
// backfill them in pages (forward on room creation, backward through the
// backfill queue) without asking the phone again.
type historyStore struct {
	db *dbutil.Database
}

// historyRow is one stored phone message.
type historyRow struct {
	ChatID    string
	MsgID     string
	SenderID  string
	FromSelf  bool
	Timestamp int64
	Kind      string
	Text      string
	MediaURL  string
	FileName  string
	// ThumbURL, MediaMissing and the sticker ids come from phone sync for
	// media rows without an href; the backfill falls back on them.
	ThumbURL     string
	MediaMissing bool
	StickerCatID int64
	StickerID    int64
	// ReplyTo is the server id of the quoted message.
	ReplyTo   string
	ReplyText string
	// Mentions is a JSON list of zalolib.Mention.
	Mentions string
}

const historySchema = `
CREATE TABLE IF NOT EXISTS zalo_phone_history (
	login_id  TEXT    NOT NULL,
	chat_id   TEXT    NOT NULL,
	msg_id    TEXT    NOT NULL,
	sender_id TEXT    NOT NULL,
	from_self BOOLEAN NOT NULL,
	ts        BIGINT  NOT NULL,
	kind      TEXT    NOT NULL,
	text      TEXT    NOT NULL,
	media_url TEXT    NOT NULL,
	file_name TEXT    NOT NULL,
	thumb_url      TEXT    NOT NULL DEFAULT '',
	media_missing  BOOLEAN NOT NULL DEFAULT false,
	sticker_cat_id BIGINT  NOT NULL DEFAULT 0,
	sticker_id     BIGINT  NOT NULL DEFAULT 0,
	reply_to       TEXT    NOT NULL DEFAULT '',
	reply_text     TEXT    NOT NULL DEFAULT '',
	mentions       TEXT    NOT NULL DEFAULT '',
	PRIMARY KEY (login_id, chat_id, msg_id)
)`

// historyAddedColumns are added to tables created by earlier builds.
var historyAddedColumns = []struct{ name, def string }{
	{"thumb_url", "TEXT NOT NULL DEFAULT ''"},
	{"media_missing", "BOOLEAN NOT NULL DEFAULT false"},
	{"sticker_cat_id", "BIGINT NOT NULL DEFAULT 0"},
	{"sticker_id", "BIGINT NOT NULL DEFAULT 0"},
	{"reply_to", "TEXT NOT NULL DEFAULT ''"},
	{"reply_text", "TEXT NOT NULL DEFAULT ''"},
	{"mentions", "TEXT NOT NULL DEFAULT ''"},
}

const historyColumns = `chat_id, msg_id, sender_id, from_self, ts, kind, text, media_url, file_name, thumb_url, media_missing, sticker_cat_id, sticker_id, reply_to, reply_text, mentions`

const historyIndex = `CREATE INDEX IF NOT EXISTS zalo_phone_history_ts_idx ON zalo_phone_history (login_id, chat_id, ts)`

func newHistoryStore(ctx context.Context, db *dbutil.Database) (*historyStore, error) {
	if db == nil {
		return nil, fmt.Errorf("zalo: no database for phone history")
	}
	for _, ddl := range []string{aliasSchema, recallSchema} {
		if _, err := db.Exec(ctx, ddl); err != nil {
			return nil, err
		}
	}
	if _, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS zalo_phone_progress (
		login_id TEXT NOT NULL, chat_id TEXT NOT NULL, completed_ts BIGINT NOT NULL,
		PRIMARY KEY(login_id,chat_id))`); err != nil {
		return nil, fmt.Errorf("zalo: initialize phone progress: %w", err)
	}
	if _, err := db.Exec(ctx, historySchema); err != nil {
		return nil, fmt.Errorf("zalo: create phone history table: %w", err)
	}
	for _, col := range historyAddedColumns {
		exists, err := db.ColumnExists(ctx, "zalo_phone_history", col.name)
		if err != nil {
			return nil, fmt.Errorf("zalo: inspect phone history table: %w", err)
		}
		if exists {
			continue
		}
		if _, err := db.Exec(ctx, "ALTER TABLE zalo_phone_history ADD COLUMN "+col.name+" "+col.def); err != nil {
			return nil, fmt.Errorf("zalo: add phone history column %s: %w", col.name, err)
		}
	}
	if _, err := db.Exec(ctx, historyIndex); err != nil {
		return nil, fmt.Errorf("zalo: create phone history index: %w", err)
	}
	return &historyStore{db: db}, nil
}

// Insert counts newly stored messages. A later sync can also recover an
// attachment or a sticker ID for the same message without replacing its text.
func (h *historyStore) Insert(ctx context.Context, loginID string, msgs []phonesync.SyncedMessage) (int, error) {
	return h.insertBatch(ctx, loginID, msgs, nil)
}

// During recovery, collect only chats with committed inserts. Duplicate rows
// may refresh attachment URLs but must not reopen an existing timeline.
func (h *historyStore) insertBatch(ctx context.Context, loginID string, msgs []phonesync.SyncedMessage, changed map[string]bool) (int, error) {
	if h == nil || len(msgs) == 0 {
		return 0, nil
	}
	added := 0
	inserted := make(map[string]bool)
	err := h.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		for _, m := range msgs {
			canonical, err := canonicalMessageID(ctx, h.db, loginID, m.ThreadID, m.SenderID, m.CliMsgID, m.MsgID)
			if err != nil {
				return err
			}
			// The phone can still hold a message that was recalled since.
			if state, err := recalled(ctx, h.db, loginID, recallIdentity{m.ThreadID, m.SenderID, m.CliMsgID, m.MsgID}); err != nil {
				return err
			} else if state.found {
				continue
			}
			m.MsgID = canonical
			res, err := h.db.Exec(ctx, `
				INSERT INTO zalo_phone_history (login_id, `+historyColumns+`)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
				ON CONFLICT (login_id, chat_id, msg_id) DO NOTHING`,
				loginID, m.ThreadID, m.MsgID, m.SenderID, m.FromSelf, m.Timestamp, m.Kind, m.Text, m.MediaURL, m.FileName,
				m.ThumbURL, m.MediaMissing, int64(m.StickerCatID), int64(m.StickerID), m.ReplyTo, m.ReplyText, encodeMentions(m.Mentions))
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				added += int(n)
				if changed != nil {
					inserted[m.ThreadID] = true
				}
				continue
			}
			if _, err := h.upgradeUnsupported(ctx, loginID, m); err != nil {
				return err
			}
			if err := h.refreshAttachment(ctx, loginID, m); err != nil {
				return err
			}
			if err := h.refreshQuote(ctx, loginID, m); err != nil {
				return err
			}
			if err := h.refreshMentions(ctx, loginID, m); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for chat := range inserted {
		changed[chat] = true
	}
	return added, nil
}

// Repair only the original placeholder. A duplicate must never overwrite
// rendered content or count as a new event for the backfill queue.
func (h *historyStore) upgradeUnsupported(ctx context.Context, loginID string, m phonesync.SyncedMessage) (bool, error) {
	if m.Text == "" || (m.Kind != "poll" && m.Kind != "system") {
		return false, nil
	}
	var placeholder string
	switch m.MsgType {
	case 26, 24, 53:
		placeholder = fmt.Sprintf("empty message type %d", m.MsgType)
	case 29, 32, 35:
		placeholder = fmt.Sprintf("message type %d", m.MsgType)
	default:
		return false, nil
	}
	res, err := h.db.Exec(ctx, `UPDATE zalo_phone_history SET kind=$1, text=$2
		WHERE login_id=$3 AND chat_id=$4 AND msg_id=$5 AND sender_id=$6
		AND from_self=$7 AND ts=$8 AND kind='unsupported' AND text=$9`,
		m.Kind, m.Text, loginID, m.ThreadID, m.MsgID, m.SenderID, m.FromSelf, m.Timestamp, placeholder)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Do not downgrade known metadata or reassign a message to another sender.
// A renewed signed link may replace an expired one from the same message.
func (h *historyStore) refreshAttachment(ctx context.Context, loginID string, m phonesync.SyncedMessage) error {
	if m.Kind == "sticker" && m.StickerID > 0 && m.StickerCatID >= 0 {
		_, err := h.db.Exec(ctx, `UPDATE zalo_phone_history SET sticker_cat_id=$1, sticker_id=$2
			WHERE login_id=$3 AND chat_id=$4 AND msg_id=$5 AND sender_id=$6 AND ts=$7
			AND kind='sticker' AND sticker_id=0`, m.StickerCatID, m.StickerID, loginID, m.ThreadID, m.MsgID, m.SenderID, m.Timestamp)
		return err
	}
	url, thumb := m.MediaURL, m.ThumbURL
	if !trustedAttachmentURL(url) {
		url = ""
	}
	if !trustedZaloHTTPS(thumb) {
		thumb = ""
	}
	if url == "" && thumb == "" {
		return nil
	}
	_, err := h.db.Exec(ctx, `UPDATE zalo_phone_history SET
		media_url=COALESCE(NULLIF($1, ''),media_url), thumb_url=COALESCE(NULLIF($2, ''),thumb_url),
		media_missing=CASE WHEN $1<>'' THEN false ELSE media_missing END
		WHERE login_id=$3 AND chat_id=$4 AND msg_id=$5 AND sender_id=$6 AND ts=$7 AND kind=$8`,
		url, thumb, loginID, m.ThreadID, m.MsgID, m.SenderID, m.Timestamp, m.Kind)
	return err
}

// refreshQuote adds the quoted message to a row that an earlier build stored
// without it.
func (h *historyStore) refreshQuote(ctx context.Context, loginID string, m phonesync.SyncedMessage) error {
	if m.ReplyTo == "" && m.ReplyText == "" {
		return nil
	}
	_, err := h.db.Exec(ctx, `UPDATE zalo_phone_history SET reply_to=$1, reply_text=$2
		WHERE login_id=$3 AND chat_id=$4 AND msg_id=$5 AND sender_id=$6 AND ts=$7 AND reply_to='' AND reply_text=''`,
		m.ReplyTo, m.ReplyText, loginID, m.ThreadID, m.MsgID, m.SenderID, m.Timestamp)
	return err
}

// refreshMentions does the same for mentions. Their offsets are only valid for
// the text they came with.
func (h *historyStore) refreshMentions(ctx context.Context, loginID string, m phonesync.SyncedMessage) error {
	if len(m.Mentions) == 0 {
		return nil
	}
	_, err := h.db.Exec(ctx, `UPDATE zalo_phone_history SET mentions=$1
		WHERE login_id=$2 AND chat_id=$3 AND msg_id=$4 AND sender_id=$5 AND ts=$6 AND text=$7 AND mentions=''`,
		encodeMentions(m.Mentions), loginID, m.ThreadID, m.MsgID, m.SenderID, m.Timestamp, m.Text)
	return err
}

// latestByChat includes inactive conversations absent from the live friends list.
func (h *historyStore) latestByChat(ctx context.Context, loginID string) (map[string]int64, error) {
	if h == nil || loginID == "" {
		return nil, nil
	}
	rows, err := h.db.Query(ctx, `SELECT chat_id, MAX(ts) FROM zalo_phone_history WHERE login_id=$1 GROUP BY chat_id`, loginID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]int64)
	for rows.Next() {
		var chatID string
		var ts int64
		if err := rows.Scan(&chatID, &ts); err != nil {
			return nil, err
		}
		result[chatID] = ts
	}
	return result, rows.Err()
}

// MaxTimestamp returns the newest stored timestamp for a chat, or 0.
func (h *historyStore) MaxTimestamp(ctx context.Context, loginID, chatID string) int64 {
	if h == nil {
		return 0
	}
	var ts *int64
	if err := h.db.QueryRow(ctx, `SELECT MAX(ts) FROM zalo_phone_history WHERE login_id=$1 AND chat_id=$2`, loginID, chatID).Scan(&ts); err != nil || ts == nil {
		return 0
	}
	return *ts
}

// Newer returns up to limit messages strictly newer than afterTS, oldest
// first. When more than limit exist, the newest ones are returned, matching
// forward backfill which should end at the present.
func (h *historyStore) Newer(ctx context.Context, loginID, chatID string, afterTS int64, limit int) ([]historyRow, error) {
	if h == nil {
		return nil, nil
	}
	rows, err := h.db.Query(ctx, `
		SELECT `+historyColumns+`
		FROM zalo_phone_history WHERE login_id=$1 AND chat_id=$2 AND ts > $3
		ORDER BY ts DESC, msg_id DESC LIMIT $4`, loginID, chatID, afterTS, limit)
	if err != nil {
		return nil, err
	}
	out, err := scanHistory(rows)
	if err != nil {
		return nil, err
	}
	reverse(out)
	return out, nil
}

// Older returns up to limit messages before the (ts, msgID) position,
// oldest first, and whether even older messages remain.
func (h *historyStore) Older(ctx context.Context, loginID, chatID string, beforeTS int64, beforeID string, limit int) ([]historyRow, bool, error) {
	if h == nil {
		return nil, false, nil
	}
	rows, err := h.db.Query(ctx, `
		SELECT `+historyColumns+`
		FROM zalo_phone_history WHERE login_id=$1 AND chat_id=$2 AND (ts < $3 OR (ts = $3 AND msg_id < $4))
		ORDER BY ts DESC, msg_id DESC LIMIT $5`, loginID, chatID, beforeTS, beforeID, limit+1)
	if err != nil {
		return nil, false, err
	}
	out, err := scanHistory(rows)
	if err != nil {
		return nil, false, err
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	reverse(out)
	return out, more, nil
}

// keepStored drops converted messages whose row was deleted meanwhile. Fetching
// the attachments of a page can take minutes, and a recall removes the row.
func (h *historyStore) keepStored(ctx context.Context, loginID string, msgs []*bridgev2.BackfillMessage) ([]*bridgev2.BackfillMessage, error) {
	kept := msgs[:0]
	for _, msg := range msgs {
		chat, id, err := ParseMessageID(msg.ID)
		if err != nil {
			return nil, err
		}
		var stored bool
		if err = h.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM zalo_phone_history WHERE login_id=$1 AND chat_id=$2 AND msg_id=$3)", loginID, string(chat), id).Scan(&stored); err != nil {
			return nil, err
		}
		if stored {
			kept = append(kept, msg)
		}
	}
	return kept, nil
}

// HasOlder reports whether any message older than ts is stored.
func (h *historyStore) HasOlder(ctx context.Context, loginID, chatID string, ts int64, msgID string) bool {
	_, more, err := h.Older(ctx, loginID, chatID, ts, msgID, 0)
	return err == nil && more
}

func scanHistory(rows dbutil.Rows) ([]historyRow, error) {
	defer rows.Close()
	var out []historyRow
	for rows.Next() {
		var r historyRow
		if err := rows.Scan(&r.ChatID, &r.MsgID, &r.SenderID, &r.FromSelf, &r.Timestamp, &r.Kind, &r.Text, &r.MediaURL, &r.FileName,
			&r.ThumbURL, &r.MediaMissing, &r.StickerCatID, &r.StickerID, &r.ReplyTo, &r.ReplyText, &r.Mentions); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func reverse[T any](s []T) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}

// historyCursor encodes a backward pagination position as "<ts>:<msgID>".
func historyCursor(ts int64, msgID string) string {
	return strconv.FormatInt(ts, 10) + ":" + msgID
}

func parseHistoryCursor(raw string) (int64, string, bool) {
	tsText, id, ok := strings.Cut(raw, ":")
	if !ok {
		return 0, "", false
	}
	ts, err := strconv.ParseInt(tsText, 10, 64)
	if err != nil || ts <= 0 {
		return 0, "", false
	}
	return ts, id, true
}

// A batch may start with the newest messages. Never resume from MAX(ts)
// after a timeout, a partial transfer or a crash between batches.
func (h *historyStore) completedThrough(ctx context.Context, login, chat string) int64 {
	var ts int64
	if err := h.db.QueryRow(ctx, "SELECT completed_ts FROM zalo_phone_progress WHERE login_id=$1 AND chat_id=$2", login, chat).Scan(&ts); err != nil {
		return 0
	}
	return ts
}

// totals counts the stored messages and the chats they belong to.
func (h *historyStore) totals(ctx context.Context, login string) (messages, chats int, err error) {
	err = h.db.QueryRow(ctx, "SELECT COUNT(*), COUNT(DISTINCT chat_id) FROM zalo_phone_history WHERE login_id=$1", login).Scan(&messages, &chats)
	return
}

func (h *historyStore) recordCompleted(ctx context.Context, login string, threads map[string]phoneSyncThread) error {
	return h.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		for chat, thread := range threads {
			if _, err := h.db.Exec(ctx, `INSERT INTO zalo_phone_progress(login_id,chat_id,completed_ts)
				VALUES($1,$2,$3) ON CONFLICT(login_id,chat_id) DO UPDATE SET completed_ts=excluded.completed_ts
				WHERE zalo_phone_progress.completed_ts<excluded.completed_ts`, login, chat, thread.newest); err != nil {
				return err
			}
		}
		return nil
	})
}

// catchup selects the earliest missing page at or after the last bridged
// millisecond. A newest-first limit here would strand the intervening rows
// behind the next Matrix anchor. Mappings also break ties across pages.
func (h *historyStore) catchup(ctx context.Context, bridgeID, loginID, chatID string, anchorTS int64, limit int) ([]historyRow, bool, error) {
	rows, err := h.db.Query(ctx, `
 SELECT `+historyColumns+`
 FROM zalo_phone_history h
 WHERE login_id=$1 AND chat_id=$2 AND ts >= $3
 AND NOT EXISTS (SELECT 1 FROM message m WHERE m.bridge_id=$4
 AND m.room_receiver=h.login_id AND m.id=h.chat_id || '/' || h.msg_id)
 ORDER BY ts, msg_id LIMIT $5`, loginID, chatID, anchorTS, bridgeID, limit+1)
	if err != nil {
		return nil, false, err
	}
	out, err := scanHistory(rows)
	if err != nil {
		return nil, false, err
	}
	return out[:min(limit, len(out))], len(out) > limit, nil
}
