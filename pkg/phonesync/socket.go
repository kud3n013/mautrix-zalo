// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// WebSocket commands used by the control socket (zpw_ws). The framing and
// encryption follow ctdozlite src/socket.rs, decoded from Zalo PC.
const (
	CmdAuthen         uint16 = 1
	CmdPing           uint16 = 2
	CmdHasMsg         uint16 = 533
	CmdGetMsg         uint16 = 570
	CmdSyncRequest    uint16 = 590
	CmdSyncAckDelete  uint16 = 591
	CmdSyncWakeUp     uint16 = 592
	CmdCtrlPush       uint16 = 601
	CmdCtrlAction     uint16 = 602
	CmdCtrlPull       uint16 = 603
	CmdCtrlPullVoIP   uint16 = 604
	subKeepConnection uint8  = 1

	pingInterval      = 15 * time.Second
	maxInflateBytes   = 16 << 20
	initialBackoff    = time.Second
	maxBackoff        = 30 * time.Second
	healthyConnection = 10 * time.Second
)

// DisposeReason values for cmd 591. They must be integers on the wire.
const (
	DisposeUserCancel = 0
	DisposeSuccess    = 1
	DisposeError      = 2
	DisposeOutdated   = 3
)

// WSConn is the minimal message-oriented WebSocket the control socket needs.
// netpolicy.WebSocket implements it.
type WSConn interface {
	ReadMessage(ctx context.Context) (opcode int, data []byte, err error)
	WriteMessage(ctx context.Context, opcode int, data []byte) error
	Close() error
}

// Dialer opens a WebSocket to a fully built URL.
type Dialer func(ctx context.Context, rawURL string, headers map[string]string) (WSConn, error)

const wsOpBinary = 2

// Event is one decrypted socket frame. Payload is the decrypted JSON body
// when the frame was encrypted, otherwise the raw envelope.
type Event struct {
	Cmd     uint16
	SubCmd  uint8
	Payload map[string]any
}

// Ack is the server acknowledgement of a 590/591/592 request.
type Ack struct {
	Cmd       uint16
	ReqID     string
	ErrorCode int64
	Message   string
	Data      map[string]any
}

var (
	ErrNotConnected = errors.New("zalo socket is not connected")
	ErrSocketClosed = errors.New("zalo socket closed while awaiting ack")
)

// ServerError is a non-zero error_code in a sync ack.
type ServerError struct {
	Cmd     uint16
	Code    int64
	Message string
}

func (e *ServerError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("zalo ws cmd %d rejected with error_code=%d", e.Cmd, e.Code)
	}
	return fmt.Sprintf("zalo ws cmd %d rejected with error_code=%d: %s", e.Cmd, e.Code, e.Message)
}

type ackWaiter struct {
	connID uint64
	ch     chan ackResult
}

type ackResult struct {
	ack Ack
	err error
}

type queueKey struct {
	cmd uint16
	sub uint8
}

// Socket is the Zalo control WebSocket. It authenticates with the zpw_sek
// cookie, pulls the control queues the server lists, keeps the connection
// alive with pings, and reconnects with capped backoff.
type Socket struct {
	dial      Dialer
	urls      []string
	query     string
	headers   map[string]string
	log       zerolog.Logger
	onEvent   func(Event)
	chatUID   string
	saveChat  ChatSink
	saveReact ReactionSink

	// OnChatRecovery runs synchronously on the socket loop. Set it before Run.
	// A true value means pages may still contain older messages. The false
	// transition follows a successful commit of the final pending chat page.
	OnChatRecovery func(bool)

	mu        sync.Mutex
	conn      WSConn
	connID    uint64
	authed    bool
	connected chan struct{}
	waiters   map[string]ackWaiter
	cursors   map[queueKey]any

	reqSeq  atomic.Uint64
	connSeq atomic.Uint64
}

// NewSocket builds a control socket. urls are the zpw_ws base URLs, query is
// the common zpw_ver/zpw_type query string, and onEvent is called from the
// read loop for every decoded frame; it must not block.
func NewSocket(dial Dialer, urls []string, query string, headers map[string]string, log zerolog.Logger, onEvent func(Event)) *Socket {
	return &Socket{
		dial:      dial,
		urls:      append([]string(nil), urls...),
		query:     query,
		headers:   headers,
		log:       log,
		onEvent:   onEvent,
		connected: make(chan struct{}),
		waiters:   make(map[string]ackWaiter),
		cursors:   make(map[queueKey]any),
	}
}

// Run connects and reconnects until ctx is cancelled.
func (s *Socket) Run(ctx context.Context) {
	backoff := initialBackoff
	endpoint := 0
	for ctx.Err() == nil {
		start := time.Now()
		authedFor, err := s.runOnce(ctx, endpoint)
		if ctx.Err() != nil {
			return
		}
		if authedFor >= healthyConnection {
			backoff = initialBackoff
		}
		s.log.Debug().Err(stripQuery(err)).Dur("connected_for", time.Since(start)).Dur("retry_in", backoff).Msg("Zalo control socket disconnected")
		// 3002 NOT_FOUND_WORKER means this shard does not host the session.
		endpoint++
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// IsConnected reports whether the socket is authenticated.
func (s *Socket) IsConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authed
}

// WaitConnected blocks until the socket is authenticated or ctx ends.
func (s *Socket) WaitConnected(ctx context.Context) error {
	for {
		s.mu.Lock()
		authed, ch := s.authed, s.connected
		s.mu.Unlock()
		if authed {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func (s *Socket) buildURL(endpoint int) string {
	base := "wss://ws1-msg.chat.zalo.me"
	if len(s.urls) > 0 {
		base = s.urls[endpoint%len(s.urls)]
	}
	host, existing, _ := strings.Cut(base, "?")
	afterScheme := host
	if _, rest, ok := strings.Cut(host, "://"); ok {
		afterScheme = rest
	}
	if !strings.Contains(afterScheme, "/") {
		host += "/"
	}
	q := s.query + "&t=" + strconv.FormatInt(time.Now().UnixMilli(), 10)
	if existing != "" {
		q = existing + "&" + q
	}
	return host + "?" + q
}

func (s *Socket) runOnce(ctx context.Context, endpoint int) (time.Duration, error) {
	pending := make(map[queueKey]bool)
	missing := 0
	recovering := true
	report := func(active bool) {
		if s.OnChatRecovery != nil && s.saveChat != nil {
			s.OnChatRecovery(active)
			if !active {
				s.log.Debug().Msg("Zalo chat recovery pages committed")
			}
		}
		recovering = active
	}
	report(true)
	defer report(true)
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, err := s.dial(connCtx, s.buildURL(endpoint), s.headers)
	if err != nil {
		return 0, fmt.Errorf("dial: %w", stripQuery(err))
	}
	connID := s.connSeq.Add(1)
	s.mu.Lock()
	s.conn = conn
	s.connID = connID
	s.mu.Unlock()
	var authedAt time.Time
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		if s.connID == connID {
			s.conn = nil
			if s.authed {
				s.authed = false
				s.connected = make(chan struct{})
			}
		}
		var failed []ackWaiter
		for id, w := range s.waiters {
			if w.connID == connID {
				failed = append(failed, w)
				delete(s.waiters, id)
			}
		}
		s.mu.Unlock()
		for _, w := range failed {
			w.ch <- ackResult{err: ErrSocketClosed}
		}
	}()

	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				if s.IsConnected() {
					_ = s.write(connCtx, conn, CmdPing, subKeepConnection, map[string]any{"eventId": time.Now().UnixMilli()})
				}
			}
		}
	}()

	var cipherKey []byte
	pullSeq := 0
	nextPullID := func() string {
		pullSeq++
		return "req_" + strconv.Itoa(pullSeq)
	}
	for {
		readCtx, stopRead := context.WithTimeout(connCtx, 4*pingInterval)
		_, raw, err := conn.ReadMessage(readCtx)
		stopRead()
		if err != nil {
			if !authedAt.IsZero() {
				return time.Since(authedAt), err
			}
			return 0, err
		}
		frame, err := zalolib.DecodeFrame(raw)
		if err != nil {
			if s.saveChat != nil {
				return 0, err
			}
			continue
		}
		isChat := s.saveChat != nil && zalolib.RouteEvent(frame.Cmd) == zalolib.EventChat
		isReact := s.saveReact != nil && zalolib.RouteEvent(frame.Cmd) == zalolib.EventReaction
		var envelope map[string]any
		if err := decodeJSON(frame.Payload, &envelope); err != nil || envelope == nil {
			if isChat {
				return 0, errors.New("invalid socket chat envelope")
			}
			continue
		}
		encrypt, _ := i64(envelope["encrypt"])
		if frame.Cmd == CmdAuthen {
			if !authedAt.IsZero() {
				return 0, errors.New("unexpected second authentication frame")
			}
			if key := str(envelope["key"]); key != "" {
				if cipherKey, err = base64.StdEncoding.DecodeString(key); err != nil {
					return 0, fmt.Errorf("decode socket cipher key: %w", err)
				}
			}
			plain, err := decryptPayload(cipherKey, int(encrypt), str(envelope["data"]))
			if err != nil {
				return 0, fmt.Errorf("decrypt auth frame: %w", err)
			}
			var auth map[string]any
			if err := decodeJSON(plain, &auth); err != nil {
				return 0, fmt.Errorf("decode auth frame: %w", err)
			}
			if code, ok := i64(auth["error_code"]); !ok || code != 0 {
				return 0, fmt.Errorf("socket auth rejected with error_code=%d", code)
			}
			authedAt = time.Now()
			s.mu.Lock()
			s.authed = true
			close(s.connected)
			cursors := make(map[queueKey]any, len(s.cursors))
			for k, v := range s.cursors {
				cursors[k] = v
			}
			s.mu.Unlock()
			queues := socketQueues(auth, s.saveChat != nil)
			cmds := make([]uint16, len(queues))
			for i, q := range queues {
				cmds[i] = q.cmd
			}
			s.log.Debug().Uints16("queues", cmds).Msg("Zalo control socket authenticated")
			for _, q := range queues {
				if zalolib.RouteEvent(q.cmd) == zalolib.EventChat {
					pending[q] = true
				}
			}
			if len(pending) == 0 {
				report(false)
			}
			for _, q := range queues {
				if s.saveReact == nil && zalolib.RouteEvent(q.cmd) == zalolib.EventReaction {
					continue
				}
				data := map[string]any{"first": true, "reqId": nextPullID(), "lastId": 1, "preIds": []any{}}
				if cursor, ok := cursors[q]; ok {
					data["first"] = false
					if page, ok := cursor.(chatContinuation); ok {
						data["lastId"], data["preIds"] = page.LastID, page.PreIDs
					} else {
						data["lastId"] = cursor
					}
				}
				if err := s.write(connCtx, conn, q.cmd, q.sub, data); err != nil {
					return time.Since(authedAt), err
				}
			}
			continue
		}
		payload := envelope
		if encrypt != 0 {
			plain, err := decryptPayload(cipherKey, int(encrypt), str(envelope["data"]))
			var decoded map[string]any
			if err == nil && decodeJSON(plain, &decoded) == nil && decoded != nil {
				payload = decoded
			} else if isChat {
				return 0, errors.New("cannot decode encrypted chat frame")
			}
		}
		key := queueKey{frame.Cmd, frame.SubCmd}
		if isChat {
			if authedAt.IsZero() {
				return 0, errors.New("chat frame before authentication")
			}
			payload, err = chatPayload(payload)
			if err != nil {
				return 0, err
			}
			if frame.Cmd == CmdHasMsg {
				// ctdozlite socket.rs: 533 announces missing IDs; 570 retrieves them.
				data := payload["data"].(map[string]any)
				if data["queueId"] == nil || data["ids"] == nil {
					return 0, errors.New("invalid missing-message announcement")
				}
				missing++
				if !recovering {
					report(true)
				}
				req := map[string]any{"queueId": data["queueId"], "ids": data["ids"], "lastId": "1", "reqId": nextPullID()}
				if err := s.write(connCtx, conn, CmdGetMsg, 0, req); err != nil {
					return 0, err
				}
				continue
			}
		}
		if isReact {
			if payload, err = chatPayload(payload); err == nil {
				err = s.commitReactions(connCtx, payload)
			}
			if err != nil {
				// Without a cursor the next connection asks for this page again.
				s.log.Warn().Str("error_type", fmt.Sprintf("%T", err)).Msg("Zalo reaction page was not saved")
				continue
			}
		}
		cursor := queueCursor(key, payload)
		if isChat {
			data, _ := payload["data"].(map[string]any)
			more, _ := i64(data["more"])
			if more == 1 {
				if ids := queuePreIDs(data, key); cursor != nil && len(ids) > 0 {
					cursor = chatContinuation{cursor, ids}
				}
				pending[key] = true
				if !recovering {
					report(true)
				}
			}
			if err := s.commitChat(connCtx, key, payload, cursor); err != nil {
				return 0, err
			}
			if more != 1 {
				delete(pending, key)
				if frame.Cmd == CmdGetMsg && missing > 0 {
					missing--
				}
			}
			if recovering && missing == 0 && len(pending) == 0 {
				report(false)
			}
		}
		if cursor != nil && (isChat || isReact || isControlCmd(frame.Cmd)) {
			s.mu.Lock()
			s.cursors[key] = cursor
			s.mu.Unlock()
		}
		if data, ok := payload["data"].(map[string]any); ok {
			if more, _ := i64(data["more"]); more == 1 && (isChat || isReact || isControlCmd(frame.Cmd)) {
				lastID := first(data, "lastActionId")
				var preIDs any = []any{}
				if qs, ok := data["queueStatus"].(map[string]any); ok {
					if st, ok := qs[fmt.Sprintf("%d_%d", frame.Cmd, frame.SubCmd)].(map[string]any); ok {
						if lastID == nil {
							lastID = st["lastId"]
						}
						if ids, ok := st["ids"]; ok {
							preIDs = ids
						}
					}
				}
				if lastID == nil {
					lastID = 1
				}
				if err := s.write(connCtx, conn, frame.Cmd, frame.SubCmd, map[string]any{"first": false, "reqId": nextPullID(), "lastId": lastID, "preIds": preIDs}); err != nil {
					return 0, err
				}
			}
		}
		if frame.Cmd == CmdSyncRequest || frame.Cmd == CmdSyncAckDelete || frame.Cmd == CmdSyncWakeUp {
			s.completeAck(frame.Cmd, payload)
		}
		if s.onEvent != nil {
			s.onEvent(Event{Cmd: frame.Cmd, SubCmd: frame.SubCmd, Payload: payload})
		}
	}
}

func isControlCmd(cmd uint16) bool {
	return cmd == CmdCtrlPush || cmd == CmdCtrlAction || cmd == CmdCtrlPull || cmd == CmdCtrlPullVoIP
}

// controlQueues returns the control queues the auth payload lists. Pulling a
// queue the worker does not own closes the socket with 3002, so only listed
// queues are pulled. Chat queues are left alone: the bridge reads chats over
// HTTP and pulling them here could consume offline-message state.
func controlQueues(auth map[string]any) []queueKey {
	return socketQueues(auth, false)
}

func socketQueues(auth map[string]any, chat bool) []queueKey {
	data, _ := auth["data"].(map[string]any)
	if data == nil {
		return nil
	}
	var out []queueKey
	seen := map[queueKey]bool{}
	for _, name := range []string{"ctrl_qCmds", "qCmds"} {
		arr, _ := data[name].([]any)
		for _, item := range arr {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			cmd, ok := i64(m["cmd"])
			if !ok || cmd <= 0 || cmd > 0xffff {
				continue
			}
			route := zalolib.RouteEvent(uint16(cmd))
			if !isControlCmd(uint16(cmd)) && (!chat || (route != zalolib.EventChat && route != zalolib.EventReaction)) {
				continue
			}
			sub, ok := i64(m["subCmd"])
			if (m["subCmd"] != nil && !ok) || sub < 0 || sub > 255 {
				continue
			}
			k := queueKey{uint16(cmd), uint8(sub)}
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
}

func validQueueID(v any) bool {
	switch v := v.(type) {
	case json.Number:
		n, err := strconv.ParseUint(v.String(), 10, 64)
		return err == nil && n > 1
	case string:
		return v != "" && v != "0" && v != "1"
	}
	return false
}

// queueCursor extracts the newest queue position so reconnects do not replay
// old controls from lastId 1.
func queueCursor(k queueKey, payload map[string]any) any {
	data, _ := payload["data"].(map[string]any)
	if data == nil {
		return nil
	}
	if v := data["lastActionId"]; validQueueID(v) {
		return v
	}
	if qs, ok := data["queueStatus"].(map[string]any); ok {
		if st, ok := qs[fmt.Sprintf("%d_%d", k.cmd, k.sub)].(map[string]any); ok && validQueueID(st["lastId"]) {
			return st["lastId"]
		}
	}
	controls, _ := data["controls"].([]any)
	var best uint64
	var bestText string
	for _, c := range controls {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		var n uint64
		var text string
		switch v := m["actionId"].(type) {
		case string:
			parsed, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				continue
			}
			n, text = parsed, v
		case json.Number:
			parsed, err := strconv.ParseUint(v.String(), 10, 64)
			if err != nil {
				continue
			}
			n, text = parsed, v.String()
		default:
			continue
		}
		if n > best {
			best, bestText = n, text
		}
	}
	if bestText == "" {
		return nil
	}
	return bestText
}

func (s *Socket) write(ctx context.Context, conn WSConn, cmd uint16, sub uint8, body any) error {
	frame, err := zalolib.EncodeFrame(cmd, sub, 1, body)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.WriteMessage(wctx, wsOpBinary, frame)
}

// NextReqID returns a collision-free request id for a sync command.
func (s *Socket) NextReqID(cmd uint16) string {
	return fmt.Sprintf("req_%d_%d_%d", cmd, time.Now().UnixMilli(), s.reqSeq.Add(1))
}

// Request sends a sync command and waits for its correlated ack.
func (s *Socket) Request(ctx context.Context, cmd uint16, reqID string, body map[string]any, timeout time.Duration) (Ack, error) {
	s.mu.Lock()
	conn, connID, authed := s.conn, s.connID, s.authed
	if conn == nil || !authed {
		s.mu.Unlock()
		return Ack{}, ErrNotConnected
	}
	ch := make(chan ackResult, 1)
	s.waiters[reqID] = ackWaiter{connID: connID, ch: ch}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiters, reqID)
		s.mu.Unlock()
	}()
	if err := s.write(ctx, conn, cmd, 0, body); err != nil {
		return Ack{}, fmt.Errorf("%w: %v", ErrNotConnected, err)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return Ack{}, ctx.Err()
	case <-timer.C:
		return Ack{}, fmt.Errorf("zalo ws cmd %d ack timed out after %s", cmd, timeout)
	case res := <-ch:
		return res.ack, res.err
	}
}

// Send writes a command without waiting for an ack (best effort).
func (s *Socket) Send(ctx context.Context, cmd uint16, body map[string]any) error {
	s.mu.Lock()
	conn, authed := s.conn, s.authed
	s.mu.Unlock()
	if conn == nil || !authed {
		return ErrNotConnected
	}
	return s.write(ctx, conn, cmd, 0, body)
}

func (s *Socket) completeAck(cmd uint16, payload map[string]any) {
	dataNode := payload
	switch d := payload["data"].(type) {
	case string:
		var inner map[string]any
		if decodeJSON([]byte(d), &inner) == nil && inner != nil {
			dataNode = inner
		}
	case map[string]any:
		dataNode = d
	}
	reqID := str(payload["reqId"])
	if reqID == "" {
		reqID = str(dataNode["reqId"])
	}
	nested, _ := dataNode["data"].(map[string]any)
	if reqID == "" && nested != nil {
		reqID = str(nested["reqId"])
	}
	if reqID == "" {
		return
	}
	var code int64
	if c, ok := i64(first(payload, "error_code", "errorCode")); ok && c != 0 {
		code = c
	} else {
		for _, m := range []map[string]any{nested, dataNode} {
			if m == nil {
				continue
			}
			if c, ok := i64(first(m, "error_code", "errorCode", "err")); ok && c != 0 {
				code = c
				break
			}
		}
	}
	message := str(first(payload, "error_message", "errorMessage"))
	if message == "" {
		for _, m := range []map[string]any{nested, dataNode} {
			if m != nil {
				if message = str(first(m, "error_message", "errorMessage")); message != "" {
					break
				}
			}
		}
	}
	s.mu.Lock()
	w, ok := s.waiters[reqID]
	delete(s.waiters, reqID)
	s.mu.Unlock()
	if !ok {
		return
	}
	if code != 0 {
		w.ch <- ackResult{err: &ServerError{Cmd: cmd, Code: code, Message: message}}
		return
	}
	w.ch <- ackResult{ack: Ack{Cmd: cmd, ReqID: reqID, Message: message, Data: dataNode}}
}

func decodeJSON(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(out)
}

// decryptPayload applies the envelope's encrypt scheme: 0 plain,
// 1 base64+deflate, 2 AES-GCM+deflate, 3 AES-GCM.
func decryptPayload(key []byte, encrypt int, data string) ([]byte, error) {
	switch encrypt {
	case 0:
		return []byte(data), nil
	case 1:
		raw, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, err
		}
		return inflate(raw)
	case 2, 3:
		if len(key) == 0 {
			return nil, errors.New("no socket cipher key")
		}
		raw, err := base64.StdEncoding.DecodeString(percentDecode(data))
		if err != nil {
			return nil, err
		}
		plain, err := gcmDecrypt(key, raw)
		if err != nil {
			return nil, err
		}
		if encrypt == 2 {
			return inflate(plain)
		}
		return plain, nil
	default:
		return nil, fmt.Errorf("unsupported encrypt type %d", encrypt)
	}
}

// percentDecode is decodeURIComponent that leaves raw base64 '+', '/', '='
// and malformed escapes untouched.
func percentDecode(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	unhex := func(c byte) (byte, bool) {
		switch {
		case c >= '0' && c <= '9':
			return c - '0', true
		case c >= 'a' && c <= 'f':
			return c - 'a' + 10, true
		case c >= 'A' && c <= 'F':
			return c - 'A' + 10, true
		}
		return 0, false
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := unhex(s[i+1])
			lo, ok2 := unhex(s[i+2])
			if ok1 && ok2 {
				out = append(out, hi<<4|lo)
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

// gcmDecrypt decrypts iv(16) | aad(16) | ciphertext||tag with a 16-byte nonce.
func gcmDecrypt(key, blob []byte) ([]byte, error) {
	if len(blob) < 48 {
		return nil, fmt.Errorf("aes-gcm blob too short (%d)", len(blob))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, 16)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, blob[:16], blob[32:], blob[16:32])
}

// inflate tries gzip (by magic), zlib, then raw deflate.
func inflate(buf []byte) ([]byte, error) {
	readAll := func(r io.Reader) ([]byte, error) {
		out, err := io.ReadAll(io.LimitReader(r, maxInflateBytes+1))
		if err != nil {
			return nil, err
		}
		if len(out) > maxInflateBytes {
			return nil, errors.New("inflated socket payload is too large")
		}
		if len(out) == 0 {
			return nil, errors.New("empty inflate output")
		}
		return out, nil
	}
	tryGzip := func() ([]byte, error) {
		r, err := gzip.NewReader(bytes.NewReader(buf))
		if err != nil {
			return nil, err
		}
		return readAll(r)
	}
	tryZlib := func() ([]byte, error) {
		r, err := zlib.NewReader(bytes.NewReader(buf))
		if err != nil {
			return nil, err
		}
		return readAll(r)
	}
	order := []func() ([]byte, error){tryZlib, tryGzip}
	if len(buf) >= 2 && buf[0] == 0x1f && buf[1] == 0x8b {
		order = []func() ([]byte, error){tryGzip, tryZlib}
	}
	var lastErr error
	for _, f := range order {
		out, err := f()
		if err == nil {
			return out, nil
		}
		lastErr = err
	}
	out, err := readAll(flate.NewReader(bytes.NewReader(buf)))
	if err != nil {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, err
	}
	return out, nil
}

// stripQuery removes query strings (session parameters) from error text.
func stripQuery(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if i := strings.IndexByte(msg, '?'); i >= 0 {
		end := strings.IndexAny(msg[i:], " \"'")
		if end < 0 {
			msg = msg[:i]
		} else {
			msg = msg[:i] + msg[i+end:]
		}
	}
	return errors.New(msg)
}
