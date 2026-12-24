// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2/simplevent"
)

// Empty payloads are receipts, not pending work. Keep only the identity once
// the framework has written a Matrix mapping, or for the first snapshot.
type deliveryStore struct {
	db     *dbutil.Database
	opened time.Time
}

func newDeliveryStore(ctx context.Context, db *dbutil.Database) (*deliveryStore, error) {
	for _, ddl := range []string{
		"CREATE TABLE IF NOT EXISTS zalo_resume (login_id TEXT PRIMARY KEY, checkpoint TEXT NOT NULL DEFAULT '', initialized BOOLEAN NOT NULL DEFAULT false)",
		"CREATE TABLE IF NOT EXISTS zalo_inbox (login_id TEXT NOT NULL, chat TEXT NOT NULL, mid TEXT NOT NULL, ts BIGINT NOT NULL, payload TEXT NOT NULL, retry BIGINT NOT NULL DEFAULT 0, PRIMARY KEY(login_id,chat,mid))",
		"CREATE INDEX IF NOT EXISTS zalo_pending ON zalo_inbox(login_id,retry,ts) WHERE payload<>''",
		outboxSchema, aliasSchema, recallSchema, historySchema, pollSchema, pollSendSchema, pollSettingsSchema, seenSchema, seenGeneralSchema,
		"CREATE INDEX IF NOT EXISTS zalo_outbox_retry ON zalo_outbox(login_id,client_id) WHERE state IN ('queued','accepted')",
	} {
		if _, err := db.Exec(ctx, ddl); err != nil {
			return nil, fmt.Errorf("initialize delivery store: %w", err)
		}
	}
	for _, column := range []string{"quote", "mentions"} {
		if exists, err := db.ColumnExists(ctx, "zalo_outbox", column); err != nil {
			return nil, fmt.Errorf("inspect outbox: %w", err)
		} else if !exists {
			if _, err = db.Exec(ctx, "ALTER TABLE zalo_outbox ADD COLUMN "+column+" TEXT NOT NULL DEFAULT ''"); err != nil {
				return nil, fmt.Errorf("add outbox %s: %w", column, err)
			}
		}
	}
	if exists, err := db.ColumnExists(ctx, "zalo_inbox", "hold"); err != nil {
		return nil, fmt.Errorf("inspect inbox: %w", err)
	} else if !exists {
		if _, err = db.Exec(ctx, "ALTER TABLE zalo_inbox ADD COLUMN hold BIGINT NOT NULL DEFAULT 0"); err != nil {
			return nil, fmt.Errorf("add inbox hold: %w", err)
		}
	}
	if exists, err := db.ColumnExists(ctx, "zalo_outbox", "told"); err != nil {
		return nil, fmt.Errorf("inspect outbox: %w", err)
	} else if !exists {
		err = db.DoTxn(ctx, nil, func(ctx context.Context) error {
			if _, err := db.Exec(ctx, "ALTER TABLE zalo_outbox ADD COLUMN told BIGINT NOT NULL DEFAULT 0"); err != nil {
				return err
			}
			// Don't report every unconfirmed message of the past, only one that
			// this update may have cut off.
			_, err := db.Exec(ctx, "UPDATE zalo_outbox SET told=1 WHERE state='uncertain' AND client_id<$1", time.Now().Add(-time.Hour).UnixMilli())
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("add outbox told: %w", err)
		}
	}
	if exists, err := db.ColumnExists(ctx, "zalo_seen_choice", "shown_ts"); err != nil {
		return nil, fmt.Errorf("inspect seen choices: %w", err)
	} else if !exists {
		if _, err = db.Exec(ctx, "ALTER TABLE zalo_seen_choice ADD COLUMN shown_ts BIGINT NOT NULL DEFAULT 0"); err != nil {
			return nil, fmt.Errorf("add seen choice time: %w", err)
		}
	}
	for _, column := range []struct{ table, name, kind string }{
		{"zalo_poll", "expires", "BIGINT NOT NULL DEFAULT 0"},
		{"zalo_poll_send", "settings", "TEXT NOT NULL DEFAULT ''"},
	} {
		if exists, err := db.ColumnExists(ctx, column.table, column.name); err != nil {
			return nil, fmt.Errorf("inspect polls: %w", err)
		} else if !exists {
			if _, err = db.Exec(ctx, "ALTER TABLE "+column.table+" ADD COLUMN "+column.name+" "+column.kind); err != nil {
				return nil, fmt.Errorf("add poll %s: %w", column.name, err)
			}
		}
	}
	if _, err := db.Exec(ctx, "CREATE INDEX IF NOT EXISTS zalo_untold ON zalo_outbox(login_id,client_id) WHERE state='uncertain' AND told=0"); err != nil {
		return nil, fmt.Errorf("index outbox: %w", err)
	}
	if _, err := db.Exec(ctx, "CREATE INDEX IF NOT EXISTS zalo_held ON zalo_inbox(login_id,chat,ts) WHERE hold>0"); err != nil {
		return nil, fmt.Errorf("index inbox: %w", err)
	}
	var highest int64
	if err := db.QueryRow(ctx, "SELECT COALESCE(MAX(client_id),0) FROM zalo_outbox").Scan(&highest); err != nil {
		return nil, fmt.Errorf("restore client ID: %w", err)
	}
	for prev := lastClientID.Load(); highest > prev; prev = lastClientID.Load() {
		if lastClientID.CompareAndSwap(prev, highest) {
			break
		}
	}
	return &deliveryStore{db: db, opened: time.Now()}, nil
}

func (s *deliveryStore) resume(ctx context.Context, login string) (string, bool, error) {
	var cursor string
	var ready bool
	err := s.db.QueryRow(ctx, "SELECT checkpoint,initialized FROM zalo_resume WHERE login_id=$1", login).Scan(&cursor, &ready)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return cursor, ready, err
}

// A nil cursor marks an HTTP snapshot. It may never change the stream position.
// A failed write must leave both the old cursor and all pending rows intact.
func (s *deliveryStore) save(ctx context.Context, login string, msgs []zalolib.LiveMessage, cursor *string, started int64) (bool, error) {
	baseline := false
	err := s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		if _, err := s.db.Exec(ctx, "INSERT INTO zalo_resume(login_id) VALUES($1) ON CONFLICT DO NOTHING", login); err != nil {
			return err
		}
		if cursor == nil {
			_, ready, err := s.resume(ctx, login)
			if err != nil {
				return err
			}
			baseline = !ready
		}
		for _, m := range msgs {
			// The parser removes the person behind a vote.
			nameless := m.Poll != nil && !m.Poll.NamesSender()
			if !validOpaqueID(m.ConversationID) || !validOpaqueID(m.ID()) || (!m.FromSelf && !nameless && !validOpaqueID(m.SenderUID)) {
				return ErrInvalidID
			}
			if m.Kind != zalolib.LiveKindReaction && m.Kind != zalolib.LiveKindRecall {
				mid, err := canonicalMessageID(ctx, s.db, login, m.ConversationID, m.SenderUID, m.CliMsgID, m.ID())
				if err != nil {
					return err
				}
				if mid != m.ID() {
					m.CanonicalID = mid
				}
			}
			payload := ""
			pending := !baseline || (started > 0 && m.TimestampMillis >= started)
			if m.Kind == zalolib.LiveKindRecall {
				// A recall in the first snapshot can concern imported history.
				pending = m.Recall != nil
			}
			if pending {
				raw, err := json.Marshal(m)
				if err != nil {
					return err
				}
				payload = string(raw)
			}
			res, err := s.db.Exec(ctx, "INSERT INTO zalo_inbox(login_id,chat,mid,ts,payload) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING", login, m.ConversationID, m.ID(), m.TimestampMillis, payload)
			if err != nil {
				return err
			}
			if m.Recall == nil {
				continue
			}
			// Commit both together. Messages are checked against zalo_recall
			// even when they are dispatched before the recall itself.
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n > 0 {
				if err = saveRecall(ctx, s.db, login, m.ConversationID, *m.Recall, false); err != nil {
					return err
				}
			}
		}
		if cursor != nil {
			_, err := s.db.Exec(ctx, "UPDATE zalo_resume SET checkpoint=$2 WHERE login_id=$1", login, *cursor)
			return err
		}
		_, err := s.db.Exec(ctx, "UPDATE zalo_resume SET initialized=true WHERE login_id=$1", login)
		return err
	})
	return baseline, err
}

const inboxPageSize = 256

// due skips everything behind a message that holds its chat.
func (s *deliveryStore) due(ctx context.Context, login string, now int64) ([]zalolib.LiveMessage, error) {
	rows, err := s.db.Query(ctx, "SELECT payload FROM zalo_inbox AS i WHERE login_id=$1 AND payload<>'' AND retry<=$2 AND NOT "+earlierHold+" ORDER BY ts, length(mid), mid LIMIT $3", login, now, inboxPageSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []zalolib.LiveMessage
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var msg zalolib.LiveMessage
		if err = json.Unmarshal([]byte(raw), &msg); err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}

func (s *deliveryStore) complete(ctx context.Context, login string, m zalolib.LiveMessage) error {
	_, err := s.db.Exec(ctx, "UPDATE zalo_inbox SET payload='',hold=0 WHERE login_id=$1 AND chat=$2 AND mid=$3", login, m.ConversationID, m.ID())
	return err
}

func (c *ZaloClient) ingest(ctx context.Context, b zalolib.LastMsgsBatch, cursor *string, wake chan<- struct{}, started int64) (bool, error) {
	s := c.connector.delivery
	base, err := s.save(ctx, string(c.login.ID), b.Messages, cursor, started)
	if err != nil {
		return false, err
	}
	if cursor == nil && chatStreamEnabled() {
		c.echoes.caughtUp(echoWaitAlone)
	} else {
		c.echoes.caughtUp(echoWait)
	}
	c.indexLiveBatch(b)
	for _, m := range b.Messages {
		if m.Kind == zalolib.LiveKindRecall && m.Recall == nil {
			c.login.Log.Debug().Str("recall_id", m.ID()).Bool("from_self", m.FromSelf).Str("reason", m.Unsupported).Msg("Zalo removal changes nothing")
		}
	}
	select {
	case wake <- struct{}{}:
	default:
	}
	// Receipts are transient state. Do not replay old read positions on login.
	if !base {
		c.queueReceipts(b.Receipts)
	}
	return base, nil
}

func (c *ZaloClient) queueReceipts(receipts []zalolib.ReceiptEntry) {
	for _, r := range receipts {
		for _, evt := range c.liveReceiptEvents(r, false) {
			c.login.QueueRemoteEvent(evt)
		}
	}
}

// Keep the initial snapshot and the replayed stream pages in the durable
// inbox until they can be sorted together. Cap the wait so a broken stream
// cannot indefinitely block snapshot delivery. Repeated dials do not reset it.
type recoveryGate struct {
	until atomic.Pointer[time.Time]
	wake  chan<- struct{}
}

func (g *recoveryGate) set(active bool) {
	if active {
		deadline := time.Now().Add(15 * time.Second)
		g.until.CompareAndSwap(nil, &deadline)
	} else if g.until.Swap(nil) != nil {
		g.signal()
	}
}

func (g *recoveryGate) signal() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

func (g *recoveryGate) waiting() bool {
	until := g.until.Load()
	return until != nil && time.Now().Before(*until)
}

func (c *ZaloClient) drainInbox(ctx context.Context, gate *recoveryGate) error {
	if gate.waiting() {
		return nil
	}
	s := c.connector.delivery
	login := string(c.login.ID)
	now := time.Now().Unix()
	msgs, err := s.due(ctx, login, now)
	if err != nil {
		return err
	}
	c.indexLiveBatch(zalolib.LastMsgsBatch{Messages: msgs})
	for _, m := range msgs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if gate.waiting() {
			return nil
		}
		// Bound retries even when a portal can't be created or its queue is full.
		lease := now + 30
		// A media GET can take two minutes and be retried once. Avoid
		// piling duplicate tasks into the portal while a transfer is active.
		if m.Kind.IsMedia() || m.Kind == zalolib.LiveKindSticker {
			lease = now + 300
		}
		query := "UPDATE zalo_inbox AS i SET retry=$4 WHERE login_id=$1 AND chat=$2 AND mid=$3 AND retry<=$5 AND payload<>''"
		if m.Kind == zalolib.LiveKindReaction || m.Kind == zalolib.LiveKindRecall || m.Poll != nil {
			// These look for a message on Matrix. A page can hold both, so wait
			// until the messages queued just now have been handled. Messages
			// are queued together, and check their turn when they are reached.
			query += " AND NOT " + earlierHold
		}
		res, err := s.db.Exec(ctx, query, login, m.ConversationID, m.ID(), lease, now)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		if err = c.dispatchLive(ctx, m, inboxTurn{lease, gate.signal}); err != nil {
			c.login.Log.Warn().Str("wire_type", m.WireType).Msg("Zalo delivery deferred")
		}
	}
	// A coalesced wake can represent more than one page. Drain the next
	// page immediately instead of waiting for the retry ticker.
	if len(msgs) == inboxPageSize {
		gate.signal()
	}
	return nil
}

func (c *ZaloClient) dispatchLive(ctx context.Context, m zalolib.LiveMessage, turn inboxTurn) error {
	s := c.connector.delivery
	login := string(c.login.ID)
	if m.Kind == zalolib.LiveKindReaction {
		if err := c.dispatchReaction(ctx, m); err != nil {
			return err
		}
		return s.complete(ctx, login, m)
	}
	if m.Kind == zalolib.LiveKindRecall {
		return c.dispatchRecall(ctx, m)
	}
	if m.Poll != nil {
		if handled, err := c.dispatchPoll(ctx, m, turn); handled || err != nil {
			return err
		}
	}
	evt, err := c.liveMessageEvent(m)
	if err != nil {
		return err
	}
	done := func() error {
		err := s.complete(ctx, login, m)
		if err == nil {
			turn.wake() // The chat may have been waiting for this message.
		}
		return err
	}
	if m.FromSelf && m.CliMsgID != "" {
		if matched, err := c.reconcileEcho(ctx, m); err != nil {
			return err
		} else if matched {
			return done()
		}
	}
	if part, err := c.bridgedPart(ctx, m.ConversationID, m.ID()); err != nil {
		return err
	} else if part != nil {
		return done()
	}
	if state, err := recalled(ctx, s.db, login, liveIdentity(m)); err != nil {
		return err
	} else if state.found {
		return done()
	}
	msg := evt.(*simplevent.Message[*zalolib.LiveMessage])
	convert := msg.ConvertMessageFunc
	if m.Kind.IsMedia() || m.Kind == zalolib.LiveKindSticker {
		convert = c.convertQueuedMessage
	}
	msg.ConvertMessageFunc, msg.PostHandleFunc = inTurn(c, m, turn, remoteSend{msg.ID, msg.Sender, msg.Timestamp}, convert)
	if err = s.hold(ctx, login, m); err != nil {
		return err
	}
	if r := c.login.QueueRemoteEvent(evt); !r.Success || r.Ignored {
		return errors.New("message rejected")
	}
	return nil
}

func (c *ZaloClient) runDelivery(ctx context.Context, wake <-chan struct{}, gate *recoveryGate) {
	if err := c.connector.delivery.releaseLeases(ctx, c.loginID()); err != nil && ctx.Err() == nil {
		c.login.Log.Err(err).Msg("Failed to release interrupted Zalo messages")
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := c.drainInbox(ctx, gate); err != nil && ctx.Err() == nil {
			c.login.Log.Warn().Msg("Zalo inbox processing failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-ticker.C:
		}
	}
}

func (c *ZaloClient) streamLoop(ctx context.Context, wake chan<- struct{}, gate *recoveryGate) {
	for delay := time.Second; ctx.Err() == nil; delay = min(delay*2, time.Minute) {
		cursor, ready, err := c.connector.delivery.resume(ctx, string(c.login.ID))
		// On the first login, wait for the snapshot to commit before pulling
		// a page that could otherwise duplicate its existing conversations.
		// Reconnects resume immediately even if the snapshot API is down.
		if err == nil && !ready {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
				continue
			}
		}
		if err == nil {
			err = c.runChatStream(ctx, cursor, gate, func(ctx context.Context, b zalolib.LastMsgsBatch, next string) error {
				_, err := c.ingest(ctx, b, &next, wake, 0)
				if err == nil {
					c.login.Log.Debug().Int("messages", len(b.Messages)).Int("receipts", len(b.Receipts)).Msg("Zalo stream page saved")
				}
				return err
			})
		}
		if ctx.Err() != nil {
			return
		}
		c.login.Log.Warn().Dur("delay", delay).Str("error_type", fmt.Sprintf("%T", err)).Msg("Zalo stream stopped, retrying")
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
