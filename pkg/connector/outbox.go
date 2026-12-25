// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/fnv"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Zalo uses a millisecond client ID. A burst can include several calls in
// one millisecond, including uploads and texts in different conversations.
var lastClientID atomic.Int64

func nextClientID() string {
	for {
		prev := lastClientID.Load()
		n := max(time.Now().UnixMilli(), prev+1)
		if lastClientID.CompareAndSwap(prev, n) {
			return strconv.FormatInt(n, 10)
		}
	}
}

const outboxSchema = `CREATE TABLE IF NOT EXISTS zalo_outbox (
 login_id TEXT NOT NULL, mxid TEXT NOT NULL, chat TEXT NOT NULL,
 room TEXT NOT NULL, sender TEXT NOT NULL, txn TEXT NOT NULL, client_id BIGINT NOT NULL,
 kind TEXT NOT NULL, body TEXT NOT NULL, state TEXT NOT NULL, remote_id TEXT NOT NULL DEFAULT '',
 ts BIGINT NOT NULL DEFAULT 0, quote TEXT NOT NULL DEFAULT '', mentions TEXT NOT NULL DEFAULT '', PRIMARY KEY(login_id,mxid), UNIQUE(login_id,client_id))`

type outgoingJob struct {
	login, mxid, chat, room, sender, txn, clientID, kind, body, state, remote, quote, mentions string
	ts                                                                                         int64
}

const sendColumns = "login_id,mxid,chat,room,sender,txn,client_id,kind,body,state,remote_id,ts,quote,mentions"

func (j *outgoingJob) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&j.login, &j.mxid, &j.chat, &j.room, &j.sender, &j.txn, &j.clientID, &j.kind, &j.body, &j.state, &j.remote, &j.ts, &j.quote, &j.mentions)
}

type identifiedTextSender interface {
	sendTextID(context.Context, string, string, string) (RemoteMessage, error)
}

var (
	errChunkRejected  = errors.New("zalo: chunk rejected")
	errUploadRejected = bridgev2.WrapErrorInStatus(errors.New("Attachment transfer failed. No message was sent.")).WithStatus(event.MessageStatusFail).WithIsCertain(true).WithErrorAsMessage()
	errUploadOffline  = errors.New("zalo: upload unavailable before delivery")
	errSendPending    = bridgev2.WrapErrorInStatus(errors.New("Zalo message queued for retry")).WithStatus(event.MessageStatusPending).WithErrorAsMessage()
	errSendChecking   = bridgev2.WrapErrorInStatus(errors.New("Checking whether Zalo received this message")).WithStatus(event.MessageStatusPending).WithErrorAsMessage()
	errSendUnknown    = bridgev2.WrapErrorInStatus(errors.New("Zalo delivery unconfirmed. Check the conversation before resending.")).WithStatus(event.MessageStatusFail).WithIsCertain(false).WithErrorAsMessage()
)

// Keep concurrent uploads in one chat from stalling unrelated recipients.
func (c *ZaloClient) outgoingLock(chat string) *sync.Mutex {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(chat))
	return &c.outboxMu[hash.Sum32()%uint32(len(c.outboxMu))]
}

func (c *ZaloClient) sendQueuedMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (RemoteMessage, error) {
	chat := string(msg.Portal.ID)
	sender, ok := c.session.(identifiedTextSender)
	if !ok || c.connector == nil || c.connector.delivery == nil {
		if msg.Content.MsgType != event.MsgText {
			if request, err := matrixMediaRequest(msg.Content, chat); err != nil {
				return RemoteMessage{}, err
			} else if separateCaption(msg.Content, request.Kind) != "" {
				return RemoteMessage{}, bridgev2.ErrCaptionsNotAllowed
			}
			return c.sendAttachment(ctx, msg.Content, chat, nextClientID(), nil)
		}
		return c.session.SendText(ctx, chat, msg.Content.Body)
	}
	if msg.Event == nil || msg.Event.ID == "" || msg.Event.RoomID == "" || c.login == nil || msg.Portal.MXID != msg.Event.RoomID {
		return RemoteMessage{}, errors.New("zalo: missing outgoing event identity")
	}
	lock := c.outgoingLock(chat)
	lock.Lock()
	defer lock.Unlock()
	payload, mentions := c.outgoingMentions(ctx, msg)
	var caption *outgoingJob
	if msg.Content.MsgType != event.MsgText {
		caption = c.captionJob(ctx, msg)
		raw, err := json.Marshal(msg.Content)
		if err != nil {
			return RemoteMessage{}, err
		}
		payload = string(raw)
	}
	quote := ""
	if msg.ReplyTo != nil {
		quote = c.encodeOutgoingQuote(ctx, msg)
	}
	s := c.connector.delivery
	login := string(c.login.ID)
	// Never replace a job on Matrix redelivery, even after a crash.
	err := s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		res, err := s.db.Exec(ctx, `INSERT INTO zalo_outbox(login_id,mxid,chat,room,sender,txn,client_id,kind,body,state,quote,mentions)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'queued',$10,$11) ON CONFLICT(login_id,mxid) DO NOTHING`, login, msg.Event.ID, chat, msg.Event.RoomID, msg.Event.Sender, msg.InputTransactionID, nextClientID(), msg.Content.MsgType, payload, quote, encodeMentions(mentions))
		if err != nil || caption == nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return err
		}
		return s.holdCaption(ctx, caption)
	})
	if err != nil {
		return RemoteMessage{}, err
	}
	var j outgoingJob
	if err = j.scan(s.db.QueryRow(ctx, "SELECT "+sendColumns+" FROM zalo_outbox WHERE login_id=$1 AND mxid=$2", login, msg.Event.ID)); err != nil {
		return RemoteMessage{}, err
	}
	if j.chat != chat || j.room != string(msg.Event.RoomID) || j.sender != string(msg.Event.Sender) {
		return RemoteMessage{}, errors.New("zalo: outgoing identity mismatch")
	}
	if j.state == "uncertain" {
		// Beeper repeats an event whose send was cut off. The echo may still come.
		if told, err := s.wasTold(ctx, &j); err != nil {
			return RemoteMessage{}, err
		} else if !told {
			return RemoteMessage{}, errSendChecking
		}
	}
	sent, err := c.submit(ctx, sender, &j)
	if errors.Is(err, errSendUnknown) {
		c.reported(ctx, &j)
	}
	if err == nil && caption != nil {
		c.submitCaption(ctx, sender, caption.mxid)
	}
	return sent, err
}

// The write-ahead 'uncertain' state is essential: a restart between POST
// and receipt must not silently submit the same text twice.
func (c *ZaloClient) submit(ctx context.Context, sender identifiedTextSender, j *outgoingJob) (RemoteMessage, error) {
	s := c.connector.delivery
	if j.remote != "" {
		return RemoteMessage{ChatID: j.chat, ID: j.remote, TimestampUnixMillis: j.ts}, nil
	}
	if j.state == "rejected" && j.kind == string(event.MsgText) {
		return RemoteMessage{}, sendRefused{}.status()
	} else if j.state == "rejected" {
		return RemoteMessage{}, errUploadRejected
	}
	if j.state != "queued" {
		return RemoteMessage{}, errSendUnknown
	}
	if j.kind != string(event.MsgText) {
		return c.submitMedia(ctx, j)
	}
	if err := s.beginPublish(ctx, j, j.body); err != nil {
		return RemoteMessage{}, err
	}
	sent, err := sendJobText(ctx, sender, j)
	if err != nil {
		var dial *net.OpError
		if errors.As(err, &dial) && dial.Op == "dial" && s.restoreQueued(ctx, j) == nil {
			return RemoteMessage{}, errSendPending
		}
		var refused sendRefused
		if errors.As(err, &refused) {
			if rejectErr := s.reject(ctx, j); rejectErr == nil {
				return RemoteMessage{}, refused.status()
			}
		}
		c.login.Log.Warn().Str("error", stripQuery(err.Error())).Msg("Zalo did not confirm a message")
		return RemoteMessage{}, errSendUnknown
	}
	return s.confirmSend(ctx, j, sent)
}

// Commit before the message POST. A stale worker or repeated Matrix event
// cannot publish once a different attempt owns this client ID.
func (s *deliveryStore) beginPublish(ctx context.Context, j *outgoingJob, body string) error {
	res, err := s.db.Exec(ctx, `UPDATE zalo_outbox SET state='uncertain',body=$5
 WHERE login_id=$1 AND mxid=$2 AND state='queued' AND chat=$3 AND client_id=$4 AND NOT EXISTS
 (SELECT 1 FROM zalo_outbox WHERE login_id=$1 AND chat=$3 AND client_id<$4 AND state='queued')`, j.login, j.mxid, j.chat, j.clientID, body)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errSendPending
	}
	j.state = "uncertain"
	return nil
}

func (s *deliveryStore) restoreQueued(ctx context.Context, j *outgoingJob) error {
	res, err := s.db.Exec(context.WithoutCancel(ctx), "UPDATE zalo_outbox SET state='queued',body=$3 WHERE login_id=$1 AND mxid=$2 AND state='uncertain'", j.login, j.mxid, j.body)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errSendUnknown
	}
	j.state = "queued"
	return nil
}

func (c *ZaloClient) submitMedia(ctx context.Context, j *outgoingJob) (RemoteMessage, error) {
	s := c.connector.delivery
	// Keep the encrypted Matrix reference durable during preparation. Uploading
	// chunks alone never posts a chat message. Check ordering before doing I/O.
	var ready bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM zalo_outbox WHERE login_id=$1 AND chat=$2 AND state='queued' AND mxid=$3
 AND client_id=(SELECT MIN(client_id) FROM zalo_outbox WHERE login_id=$1 AND chat=$2 AND state='queued'))`, j.login, j.chat, j.mxid).Scan(&ready)
	if err != nil {
		return RemoteMessage{}, err
	}
	if !ready {
		return RemoteMessage{}, errSendPending
	}
	publish := func(kind zalolib.SendKind) error {
		if kind == "" {
			return s.restoreQueued(ctx, j)
		}
		// Drop the attachment keys before POST. The actual wire kind includes
		// fallbacks (e.g. a video sent as a file). Legacy uncertain rows contain
		// JSON instead, and must never be resubmitted or inferred from a filename.
		if err := s.beginPublish(ctx, j, "media:"+string(kind)); err != nil {
			return errSendPending
		}
		return nil
	}
	var content event.MessageEventContent
	var sent RemoteMessage
	if err = json.Unmarshal([]byte(j.body), &content); err == nil {
		sent, err = c.sendAttachment(ctx, &content, j.chat, j.clientID, publish)
	}
	if err == nil {
		return s.confirmSend(ctx, j, sent)
	}
	if errors.Is(err, errUploadOffline) {
		if j.state == "uncertain" && s.restoreQueued(ctx, j) != nil {
			return RemoteMessage{}, errSendUnknown
		}
		return RemoteMessage{}, errSendPending
	}
	if j.state == "uncertain" && !errors.Is(err, errMediaRejected) {
		return RemoteMessage{}, errSendUnknown
	}
	if j.state == "queued" && (errors.Is(err, errSendPending) || temporaryMediaError(err) || ctx.Err() != nil) {
		return RemoteMessage{}, errSendPending
	}
	// A permanent preparation failure or explicit refusal cannot be recovered
	// by retrying. Release later jobs and clear the Matrix decryption metadata.
	if err = s.reject(ctx, j); err != nil {
		return RemoteMessage{}, err
	}
	return RemoteMessage{}, errUploadRejected
}

func (s *deliveryStore) confirmSend(ctx context.Context, j *outgoingJob, sent RemoteMessage) (RemoteMessage, error) {
	if !validOpaqueID(sent.ID) || sent.ID == "0" || sent.ID == "-1" || sent.TimestampUnixMillis <= 0 {
		return RemoteMessage{}, errSendUnknown
	}
	if err := s.accept(context.WithoutCancel(ctx), j, sent.ID, sent.TimestampUnixMillis); err != nil {
		return RemoteMessage{}, errSendUnknown
	}
	return sent, nil
}

func (s *deliveryStore) accept(ctx context.Context, j *outgoingJob, mid string, ts int64) error {
	err := s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		_, err := s.db.Exec(ctx, "UPDATE zalo_outbox SET state='accepted',remote_id=$3,ts=$4,body='',quote='',mentions='' WHERE login_id=$1 AND mxid=$2", j.login, j.mxid, mid, ts)
		if err != nil || j.kind == string(event.MsgText) {
			return err
		}
		return s.releaseCaption(ctx, j.login, j.mxid)
	})
	if err == nil {
		j.state = "accepted"
		j.remote = mid
		j.ts = ts
		j.body, j.quote, j.mentions = "", "", ""
	}
	return err
}

// Resolve only a self echo with the original client ID in the same login
// and conversation. Never equate two independent sends by matching text.
func (c *ZaloClient) reconcileEcho(ctx context.Context, m zalolib.LiveMessage) (bool, error) {
	if !m.FromSelf || m.CliMsgID == "" || m.MsgID == "" {
		return false, nil
	}
	if _, err := strconv.ParseInt(m.CliMsgID, 10, 64); err != nil {
		return false, nil
	}
	lock := c.outgoingLock(m.ConversationID)
	lock.Lock()
	defer lock.Unlock()
	s := c.connector.delivery
	var j outgoingJob
	err := j.scan(s.db.QueryRow(ctx, "SELECT "+sendColumns+" FROM zalo_outbox WHERE login_id=$1 AND chat=$2 AND client_id=$3 AND state IN ('uncertain','accepted','done')", c.login.ID, m.ConversationID, m.CliMsgID))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if j.remote != "" && j.remote != m.MsgID {
		return false, nil
	}
	if j.state == "uncertain" {
		if j.clientID != m.CliMsgID || !validOpaqueID(m.MsgID) || m.MsgID == "0" || m.MsgID == "-1" || m.MsgID == m.CliMsgID || m.TimestampMillis <= 0 {
			return false, nil
		}
		if j.kind == string(event.MsgText) {
			if m.Kind != zalolib.LiveKindText || j.body != m.Text {
				return false, nil
			}
		} else if m.SenderUID != string(c.remoteUserID) || m.SenderUID == "" || (!m.Kind.IsMedia() && m.Kind != zalolib.LiveKindSticker) || j.body != "media:"+string(m.Kind) {
			return false, nil
		}
		if err = s.accept(ctx, &j, m.MsgID, m.TimestampMillis); err != nil {
			return false, err
		}
	}
	if j.state == "accepted" && time.Since(time.UnixMilli(j.ts)) < 5*time.Second {
		// Allow the ordinary bridgev2 response to create the mapping first.
		return true, nil
	}
	if j.state != "done" {
		return true, c.finishSend(ctx, &j)
	}
	return true, nil
}

// Normally bridgev2 writes the mapping after HandleMatrixMessage returns.
// A deferred send or a process crash can leave that step unfinished.
func (c *ZaloClient) finishSend(ctx context.Context, j *outgoingJob) error {
	br := c.login.Bridge
	mid, err := MakeMessageID(networkid.PortalID(j.chat), j.remote)
	if err != nil {
		return err
	}
	part, err := br.DB.Message.GetFirstPartByID(ctx, c.login.ID, mid)
	if err != nil {
		return err
	}
	if part == nil {
		// A recalled message has no mapping any more. Don't add it again. If
		// the recall is still waiting, it needs the mapping to do its work.
		state, err := recalled(ctx, c.connector.delivery.db, j.login, recallIdentity{j.chat, string(c.remoteUserID), j.clientID, j.remote})
		if err != nil {
			return err
		}
		if state.applied {
			return c.connector.delivery.closeJob(ctx, j)
		}
		key, err := c.portalKey(j.chat)
		if err != nil {
			return err
		}
		portal, err := br.GetExistingPortalByKey(ctx, key)
		if err != nil {
			return err
		}
		if portal == nil || portal.MXID != id.RoomID(j.room) {
			return errors.New("zalo: pending room changed")
		}
		if _, err = br.GetGhostByID(ctx, c.remoteUserID); err != nil {
			return err
		}
		part = &database.Message{ID: mid, MXID: id.EventID(j.mxid), Room: key, SenderMXID: id.UserID(j.sender), SenderID: c.remoteUserID, Timestamp: time.UnixMilli(j.ts), SendTxnID: networkid.RawTransactionID(j.txn), Metadata: &MessageMetadata{RemoteID: j.remote}}
		if j.isCaption() {
			// The event belongs to the file. This row keeps the phone history
			// from adding the text to Beeper a second time.
			part.SetFakeMXID()
		}
		if err = br.DB.Message.Insert(ctx, part); err != nil {
			return err
		}
		if !j.isCaption() {
			c.sendJobStatus(ctx, j, bridgev2.MessageStatus{Status: event.MessageStatusSuccess})
		} else if told, err := c.connector.delivery.wasTold(ctx, j); err == nil && told {
			c.captionNotice(ctx, j, captionConfirmed)
		}
	}
	if part.Room.ID != networkid.PortalID(j.chat) || part.Room.Receiver != c.login.ID || (part.MXID != id.EventID(j.mxid) && !(j.isCaption() && part.HasFakeMXID())) || part.SenderID != c.remoteUserID {
		return errors.New("zalo: delivery mapping mismatch")
	}
	return c.connector.delivery.closeJob(ctx, j)
}

func (s *deliveryStore) closeJob(ctx context.Context, j *outgoingJob) error {
	_, err := s.db.Exec(ctx, "UPDATE zalo_outbox SET state='done' WHERE login_id=$1 AND mxid=$2", j.login, j.mxid)
	return err
}

func (c *ZaloClient) sendJobStatus(ctx context.Context, j *outgoingJob, status bridgev2.MessageStatus) {
	c.login.Bridge.Matrix.SendMessageStatus(ctx, &status, &bridgev2.MessageStatusEventInfo{RoomID: id.RoomID(j.room), SourceEventID: id.EventID(j.mxid), Sender: id.UserID(j.sender), EventType: event.EventMessage, MessageType: event.MessageType(j.kind), StreamOrder: j.ts})
}

func (c *ZaloClient) runOutbox(ctx context.Context) {
	sender, ok := c.session.(identifiedTextSender)
	if !ok {
		return
	}
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		if err := c.retryMessages(ctx, sender); err != nil && ctx.Err() == nil {
			c.login.Log.Warn().Msg("Zalo message queue recovery deferred")
		}
		if err := c.tellUnconfirmed(ctx); err != nil && ctx.Err() == nil {
			c.login.Log.Err(err).Msg("Failed to report unconfirmed Zalo messages")
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

const retryPageSize = 100

// Use a fixed upper bound and page past unavailable rooms. Otherwise a
// backlog of 100 jobs in one room can starve every subsequent conversation.
func (s *deliveryStore) pendingPage(ctx context.Context, login string, after, before int64) ([]outgoingJob, error) {
	rows, err := s.db.Query(ctx, "SELECT "+sendColumns+` FROM zalo_outbox
 WHERE login_id=$1 AND state IN ('queued','accepted') AND client_id>$2 AND client_id<$3
 ORDER BY client_id LIMIT $4`, login, after, before, retryPageSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []outgoingJob
	for rows.Next() {
		var j outgoingJob
		if err = j.scan(rows); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func (c *ZaloClient) retryMessages(ctx context.Context, sender identifiedTextSender) error {
	// Give the normal bridgev2 save path time to finish before reconciliation.
	before := time.Now().Add(-5 * time.Second).UnixMilli()
	var after int64
	var firstErr error
	blocked := make(map[string]bool)
	for {
		jobs, err := c.connector.delivery.pendingPage(ctx, c.loginID(), after, before)
		if err != nil {
			return err
		}
		for i := range jobs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			j := &jobs[i]
			if blocked[j.chat] {
				continue
			}
			err = c.retryJob(ctx, sender, j)
			if err != nil {
				blocked[j.chat] = true
				if firstErr == nil && !errors.Is(err, errSendPending) && !errors.Is(err, errSendUnknown) {
					firstErr = err
				}
			}
		}
		if len(jobs) < retryPageSize {
			return firstErr
		}
		after, err = strconv.ParseInt(jobs[len(jobs)-1].clientID, 10, 64)
		if err != nil {
			return err
		}
	}
}

func (c *ZaloClient) retryJob(ctx context.Context, sender identifiedTextSender, j *outgoingJob) error {
	key, err := c.portalKey(j.chat)
	if err != nil {
		return err
	}
	p, err := c.login.Bridge.GetExistingPortalByKey(ctx, key)
	if err != nil {
		return err
	}
	if p == nil || p.MXID != id.RoomID(j.room) || j.sender != string(c.login.UserMXID) {
		return nil
	}
	lock := c.outgoingLock(j.chat)
	lock.Lock()
	defer lock.Unlock()
	if j.state == "queued" {
		_, err = c.submit(ctx, sender, j)
		if errors.Is(err, errUploadRejected) {
			c.sendJobStatus(ctx, j, errUploadRejected)
			return nil
		}
		if c.tellRefused(ctx, j, err) {
			return nil
		}
		if errors.Is(err, errSendUnknown) && j.isCaption() {
			c.captionUnknown(ctx, j)
		} else if errors.Is(err, errSendUnknown) {
			c.sendJobStatus(ctx, j, errSendUnknown)
			c.reported(ctx, j)
		}
		if err != nil {
			return err
		}
	}
	if j.state == "accepted" {
		return c.finishSend(ctx, j)
	}
	return nil
}
