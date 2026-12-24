// SPDX-License-Identifier: Apache-2.0

package netpolicy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// WebSocket message opcodes accepted by WriteMessage and returned by
// ReadMessage (RFC 6455 section 5.2).
const (
	WSOpText   = 1
	WSOpBinary = 2
)

const (
	wsOpContinuation = 0x0
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA

	// wsHandshakeTimeout bounds TCP dial, TLS and the HTTP upgrade together.
	wsHandshakeTimeout = 10 * time.Second
	// wsCloseWriteTimeout bounds the best-effort close frame we send.
	wsCloseWriteTimeout = time.Second
	// wsGUID is the fixed key suffix from RFC 6455 section 1.3.
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

// MaxMessageBytes is the default cap on one reassembled incoming message.
// ReadMessage fails (and closes with 1009) when a message would exceed it.
const MaxMessageBytes = 64 << 20

// ErrWebSocketProtocol is returned when the peer violates RFC 6455 framing.
var ErrWebSocketProtocol = errors.New("websocket protocol error")

// ErrMessageTooLarge is returned when an incoming message exceeds the cap.
var ErrMessageTooLarge = errors.New("websocket message too large")

// CloseError is returned by ReadMessage after the peer sent a close frame.
// It wraps io.EOF so callers can treat it as a normal end of stream.
type CloseError struct {
	// Code is the peer's close status, or 1005 when the frame had none.
	Code   int
	Reason string
}

func (e *CloseError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("websocket closed by peer (code %d)", e.Code)
	}
	return fmt.Sprintf("websocket closed by peer (code %d: %q)", e.Code, e.Reason)
}

// Unwrap makes errors.Is(err, io.EOF) true.
func (e *CloseError) Unwrap() error { return io.EOF }

// WebSocket is a minimal RFC 6455 client connection (no extensions). One
// goroutine may call ReadMessage at a time; WriteMessage and Close are safe
// for concurrent use.
type WebSocket struct {
	conn net.Conn
	br   *bufio.Reader

	readMu     sync.Mutex
	readErr    error // terminal read error, guarded by readMu
	maxMessage int64

	writeMu sync.Mutex

	closed    atomic.Bool
	closeOnce sync.Once
}

// DialWebSocket opens a client WebSocket.
//
// Allowed URLs are wss:// to a trusted Zalo host on port 443 when AllowZalo is
// set (TLS 1.2+, verified against the host name), and ws:// or wss:// to
// exact numeric loopback when AllowLoopback is set. Everything else returns
// ErrURLRejected or ErrDisabled before any dial. headers are added to the
// upgrade request (for example Cookie, Origin, User-Agent); the handshake
// headers themselves are reserved. The handshake is bounded by ctx and a
// 10 second deadline.
func (p Policy) DialWebSocket(ctx context.Context, rawURL string, headers map[string]string) (*WebSocket, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrURLRejected)
	}
	target, err := p.checkWebSocketURL(rawURL)
	if err != nil {
		return nil, err
	}
	reqBytes, key, err := buildUpgradeRequest(target.u, headers)
	if err != nil {
		return nil, err
	}

	hctx, cancel := context.WithTimeout(ctx, wsHandshakeTimeout)
	defer cancel()

	conn, err := p.DialContext(hctx, "tcp", target.addr)
	if err != nil {
		return nil, err
	}
	stopWatch := context.AfterFunc(hctx, func() { _ = conn.Close() })
	fail := func(err error) (*WebSocket, error) {
		stopWatch()
		_ = conn.Close()
		if ctxErr := hctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("websocket handshake: %w (%v)", ctxErr, err)
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			// The socket deadline is hctx's own deadline, and its timer can fire
			// just before the context's.
			return nil, fmt.Errorf("websocket handshake: %w (%v)", context.DeadlineExceeded, err)
		}
		return nil, fmt.Errorf("websocket handshake: %w", err)
	}
	if dl, ok := hctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	if target.tls {
		tc := tls.Client(conn, &tls.Config{
			ServerName: target.serverName,
			MinVersion: tls.VersionTLS12,
			NextProtos: []string{"http/1.1"},
		})
		if err := tc.HandshakeContext(hctx); err != nil {
			return fail(err)
		}
		conn = tc
	}

	if _, err := conn.Write(reqBytes); err != nil {
		return fail(err)
	}
	br := bufio.NewReaderSize(conn, 32<<10)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return fail(err)
	}
	// A 101 response has no body; ReadResponse leaves any frames the server
	// sent right after the headers buffered in br, which we keep using.
	if err := checkUpgradeResponse(resp, key); err != nil {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		return fail(err)
	}

	if !stopWatch() {
		// The context fired and closed conn after the handshake completed.
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake: %w", hctx.Err())
	}
	_ = conn.SetDeadline(time.Time{})
	return &WebSocket{conn: conn, br: br, maxMessage: MaxMessageBytes}, nil
}

type wsTarget struct {
	u          *url.URL
	addr       string
	serverName string
	tls        bool
}

func (p Policy) checkWebSocketURL(rawURL string) (wsTarget, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return wsTarget{}, fmt.Errorf("%w: %v", ErrURLRejected, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "ws" && scheme != "wss" {
		return wsTarget{}, fmt.Errorf("%w: scheme %q", ErrURLRejected, u.Scheme)
	}
	if u.User != nil {
		return wsTarget{}, fmt.Errorf("%w: userinfo", ErrURLRejected)
	}
	if u.Opaque != "" {
		return wsTarget{}, fmt.Errorf("%w: opaque url", ErrURLRejected)
	}
	if !p.AllowLoopback && !p.AllowZalo {
		return wsTarget{}, ErrDisabled
	}
	host := u.Hostname()
	port := u.Port()
	if host == "" {
		return wsTarget{}, fmt.Errorf("%w: missing host", ErrURLRejected)
	}
	switch {
	case p.AllowZalo && trustedZaloHost(host):
		if scheme != "wss" {
			return wsTarget{}, fmt.Errorf("%w: Zalo requires wss", ErrURLRejected)
		}
		if port != "" && port != "443" {
			return wsTarget{}, fmt.Errorf("%w: Zalo port %q", ErrURLRejected, port)
		}
		return wsTarget{
			u:          u,
			addr:       net.JoinHostPort(host, "443"),
			serverName: strings.TrimSuffix(host, "."),
			tls:        true,
		}, nil
	case p.AllowLoopback && exactLoopback(host):
		if port == "" {
			port = "80"
			if scheme == "wss" {
				port = "443"
			}
		}
		return wsTarget{
			u:          u,
			addr:       net.JoinHostPort(host, port),
			serverName: host,
			tls:        scheme == "wss",
		}, nil
	default:
		return wsTarget{}, fmt.Errorf("%w: %s", ErrDisabled, host)
	}
}

// reservedWSHeaders are set by DialWebSocket itself. Extensions are refused
// because this client cannot decode compressed (RSV1) frames.
var reservedWSHeaders = []string{
	"Host", "Upgrade", "Connection", "Sec-Websocket-Key", "Sec-Websocket-Version",
	"Sec-Websocket-Accept", "Sec-Websocket-Extensions", "Content-Length", "Transfer-Encoding",
}

func buildUpgradeRequest(u *url.URL, headers map[string]string) ([]byte, string, error) {
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	key := base64.StdEncoding.EncodeToString(nonce[:])

	path := u.EscapedPath()
	if path == "" {
		// Zalo answers 501 to an empty request target.
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}

	var b bytes.Buffer
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&b, "Host: %s\r\n", u.Host)
	b.WriteString("Upgrade: websocket\r\n")
	b.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&b, "Sec-WebSocket-Key: %s\r\n", key)
	b.WriteString("Sec-WebSocket-Version: 13\r\n")

	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		value := headers[name]
		if !validHeaderName(name) {
			return nil, "", fmt.Errorf("websocket: invalid header name %q", name)
		}
		if strings.ContainsAny(value, "\r\n\x00") {
			return nil, "", fmt.Errorf("websocket: invalid value for header %q", name)
		}
		canon := textproto.CanonicalMIMEHeaderKey(name)
		if slices.Contains(reservedWSHeaders, canon) {
			return nil, "", fmt.Errorf("websocket: header %q is set by the client", canon)
		}
		fmt.Fprintf(&b, "%s: %s\r\n", name, value)
	}
	b.WriteString("\r\n")
	return b.Bytes(), key, nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

func wsAcceptKey(key string) string {
	sum := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func checkUpgradeResponse(resp *http.Response, key string) error {
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Upgrade")), "websocket") {
		return fmt.Errorf("missing Upgrade: websocket")
	}
	if !headerHasToken(resp.Header, "Connection", "upgrade") {
		return fmt.Errorf("missing Connection: Upgrade")
	}
	if got := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")); got != wsAcceptKey(key) {
		return fmt.Errorf("bad Sec-WebSocket-Accept")
	}
	if ext := resp.Header.Get("Sec-WebSocket-Extensions"); ext != "" {
		return fmt.Errorf("server selected unsupported extension %q", ext)
	}
	return nil
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// ReadMessage returns the next complete text or binary message. Fragmented
// messages are reassembled, pings are answered with pongs and pongs are
// ignored. A close frame from the peer is echoed (best effort) and reported as
// a *CloseError wrapping io.EOF. Any read error is terminal: the connection is
// closed and later calls return the same error. Cancelling ctx closes the
// connection.
func (ws *WebSocket) ReadMessage(ctx context.Context) (opcode int, data []byte, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ws.readMu.Lock()
	defer ws.readMu.Unlock()
	if ws.readErr != nil {
		return 0, nil, ws.readErr
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	dl, _ := ctx.Deadline()
	_ = ws.conn.SetReadDeadline(dl)
	stop := afterFuncWait(ctx, func() { _ = ws.shutdown(0, "") })
	opcode, data, err = ws.readMessage(ctx)
	stop()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = fmt.Errorf("websocket read: %w", ctxErr)
		} else if errors.Is(err, os.ErrDeadlineExceeded) && !dl.IsZero() {
			err = fmt.Errorf("websocket read: %w", context.DeadlineExceeded)
		}
		ws.readErr = err
		_ = ws.shutdown(0, "")
		return 0, nil, err
	}
	return opcode, data, nil
}

func (ws *WebSocket) readMessage(ctx context.Context) (int, []byte, error) {
	msgOp := 0
	var msg []byte
	for {
		fin, op, payload, err := ws.readFrame(int64(len(msg)), msgOp != 0)
		if err != nil {
			return 0, nil, err
		}
		switch op {
		case wsOpPing:
			if err := ws.writeControl(ctx, wsOpPong, payload); err != nil {
				return 0, nil, fmt.Errorf("websocket pong: %w", err)
			}
		case wsOpPong:
			// Unsolicited or keepalive pong; nothing to do.
		case wsOpClose:
			return 0, nil, ws.handlePeerClose(payload)
		case wsOpContinuation:
			msg = append(msg, payload...)
			if fin {
				return msgOp, msg, nil
			}
		case WSOpText, WSOpBinary:
			msgOp, msg = op, payload
			if fin {
				return msgOp, msg, nil
			}
		}
	}
}

// readFrame reads one frame. have is the size of the message assembled so
// far and inMessage says whether a fragmented message is in progress.
func (ws *WebSocket) readFrame(have int64, inMessage bool) (fin bool, op int, payload []byte, err error) {
	var hdr [8]byte
	if _, err := io.ReadFull(ws.br, hdr[:2]); err != nil {
		return false, 0, nil, err
	}
	fin = hdr[0]&0x80 != 0
	op = int(hdr[0] & 0x0F)
	if hdr[0]&0x70 != 0 {
		return false, 0, nil, ws.protocolError("reserved bits set")
	}
	if hdr[1]&0x80 != 0 {
		return false, 0, nil, ws.protocolError("masked server frame")
	}
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		if _, err := io.ReadFull(ws.br, hdr[:2]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(hdr[:2]))
	case 127:
		if _, err := io.ReadFull(ws.br, hdr[:8]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(hdr[:8])
		if length>>63 != 0 {
			return false, 0, nil, ws.protocolError("64-bit length has high bit set")
		}
	}

	switch op {
	case wsOpClose, wsOpPing, wsOpPong:
		if !fin {
			return false, 0, nil, ws.protocolError("fragmented control frame")
		}
		if length > 125 {
			return false, 0, nil, ws.protocolError("control frame larger than 125 bytes")
		}
	case wsOpContinuation:
		if !inMessage {
			return false, 0, nil, ws.protocolError("continuation without a message")
		}
	case WSOpText, WSOpBinary:
		if inMessage {
			return false, 0, nil, ws.protocolError("new message inside a fragmented message")
		}
	default:
		return false, 0, nil, ws.protocolError(fmt.Sprintf("unknown opcode %d", op))
	}
	if op < wsOpClose {
		limit := ws.maxMessage
		if limit <= 0 {
			limit = MaxMessageBytes
		}
		if length > uint64(limit) || uint64(have)+length > uint64(limit) {
			_ = ws.shutdown(1009, "message too large")
			return false, 0, nil, fmt.Errorf("%w: more than %d bytes", ErrMessageTooLarge, limit)
		}
	}
	payload = make([]byte, int(length))
	if _, err := io.ReadFull(ws.br, payload); err != nil {
		return false, 0, nil, err
	}
	return fin, op, payload, nil
}

func (ws *WebSocket) protocolError(msg string) error {
	_ = ws.shutdown(1002, "")
	return fmt.Errorf("%w: %s", ErrWebSocketProtocol, msg)
}

func (ws *WebSocket) handlePeerClose(payload []byte) error {
	switch len(payload) {
	case 0:
		_ = ws.closeConn(true, nil)
		return &CloseError{Code: 1005}
	case 1:
		return ws.protocolError("close frame with 1-byte payload")
	}
	code := int(binary.BigEndian.Uint16(payload[:2]))
	if sendableCloseCode(code) {
		_ = ws.closeConn(true, payload[:2])
	} else {
		_ = ws.closeConn(true, nil)
	}
	return &CloseError{Code: code, Reason: string(payload[2:])}
}

// sendableCloseCode reports whether code may appear on the wire (RFC 6455
// section 7.4); 1005, 1006 and 1015 are reserved for local use.
func sendableCloseCode(code int) bool {
	switch {
	case code >= 1000 && code <= 1003, code >= 1007 && code <= 1014:
		return true
	case code >= 3000 && code <= 4999:
		return true
	}
	return false
}

// WriteMessage sends data as one unfragmented, masked frame. opcode must be
// WSOpText or WSOpBinary. It is safe for concurrent use; ctx bounds the write
// and a failed or interrupted write closes the connection.
func (ws *WebSocket) WriteMessage(ctx context.Context, opcode int, data []byte) error {
	if opcode != WSOpText && opcode != WSOpBinary {
		return fmt.Errorf("websocket: invalid message opcode %d", opcode)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ws.closed.Load() {
		return fmt.Errorf("websocket write: %w", net.ErrClosed)
	}
	ws.writeMu.Lock()
	defer ws.writeMu.Unlock()
	dl, _ := ctx.Deadline()
	_ = ws.conn.SetWriteDeadline(dl)
	stop := afterFuncWait(ctx, func() { _ = ws.conn.SetWriteDeadline(time.Unix(1, 0)) })
	err := ws.writeFrameLocked(opcode, data)
	stop()
	if err != nil {
		// A partial frame leaves the stream unusable.
		_ = ws.shutdown(0, "")
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("websocket write: %w", ctxErr)
		}
		return fmt.Errorf("websocket write: %w", err)
	}
	return nil
}

func (ws *WebSocket) writeControl(ctx context.Context, op int, payload []byte) error {
	ws.writeMu.Lock()
	defer ws.writeMu.Unlock()
	dl, _ := ctx.Deadline()
	_ = ws.conn.SetWriteDeadline(dl)
	return ws.writeFrameLocked(op, payload)
}

// writeFrameLocked writes one final frame with a fresh random mask. The
// caller holds writeMu.
func (ws *WebSocket) writeFrameLocked(op int, payload []byte) error {
	n := len(payload)
	frame := make([]byte, 0, 14+n)
	frame = append(frame, 0x80|byte(op))
	switch {
	case n <= 125:
		frame = append(frame, 0x80|byte(n))
	case n <= 0xFFFF:
		frame = append(frame, 0x80|126)
		frame = binary.BigEndian.AppendUint16(frame, uint16(n))
	default:
		frame = append(frame, 0x80|127)
		frame = binary.BigEndian.AppendUint64(frame, uint64(n))
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	frame = append(frame, mask[:]...)
	start := len(frame)
	frame = append(frame, payload...)
	for i := range n {
		frame[start+i] ^= mask[i&3]
	}
	_, err := ws.conn.Write(frame)
	return err
}

// Close sends a 1000 close frame (best effort, bounded to one second) and
// closes the connection. It is idempotent; later calls return nil.
func (ws *WebSocket) Close() error {
	return ws.shutdown(1000, "")
}

// shutdown closes the connection once. A non-zero code first sends a close
// frame with that status (best effort); code 0 closes without a frame.
func (ws *WebSocket) shutdown(code int, reason string) error {
	if code == 0 {
		return ws.closeConn(false, nil)
	}
	payload := binary.BigEndian.AppendUint16(nil, uint16(code))
	payload = append(payload, reason...)
	return ws.closeConn(true, payload)
}

// closeConn closes the connection exactly once, optionally sending a close
// frame carrying payload (which may be empty) first. Only the first call
// reports the error from closing the socket; later calls return nil.
func (ws *WebSocket) closeConn(sendFrame bool, payload []byte) error {
	var err error
	ws.closeOnce.Do(func() {
		ws.closed.Store(true)
		if sendFrame {
			// The deadline also unblocks a writer stuck on a dead peer, so
			// taking writeMu waits at most about a second.
			_ = ws.conn.SetWriteDeadline(time.Now().Add(wsCloseWriteTimeout))
			ws.writeMu.Lock()
			_ = ws.conn.SetWriteDeadline(time.Now().Add(wsCloseWriteTimeout))
			_ = ws.writeFrameLocked(wsOpClose, payload)
			ws.writeMu.Unlock()
		}
		err = ws.conn.Close()
	})
	return err
}

// afterFuncWait is context.AfterFunc whose stop function also waits for f to
// finish if it already started, so f cannot race with the caller's next step.
func afterFuncWait(ctx context.Context, f func()) (stop func()) {
	done := make(chan struct{})
	s := context.AfterFunc(ctx, func() {
		defer close(done)
		f()
	})
	return func() {
		if !s() {
			<-done
		}
	}
}
