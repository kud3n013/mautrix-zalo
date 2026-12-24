// SPDX-License-Identifier: Apache-2.0

package netpolicy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- tiny RFC 6455 test server -------------------------------------------

type wsServerOpts struct {
	status      int    // 0 means 101
	accept      string // non-empty overrides the computed accept key
	noUpgrade   bool   // omit the Upgrade header
	extension   string // Sec-WebSocket-Extensions to send back
	after101    []byte // bytes written in the same Write as the 101 response
	checkHeader func(t *testing.T, r *http.Request)
}

type wsServerConn struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
	req  *http.Request
}

type wsFrame struct {
	fin     bool
	rsv     byte
	op      int
	masked  bool
	mask    [4]byte
	payload []byte
}

// startWSServer accepts one loopback connection, performs the server side of
// the handshake, and then runs fn. It returns the ws:// base URL.
func startWSServer(t *testing.T, opts wsServerOpts, fn func(s *wsServerConn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = ln.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("test server goroutine did not finish")
		}
	})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			t.Errorf("server read request: %v", err)
			return
		}
		if opts.checkHeader != nil {
			opts.checkHeader(t, req)
		}
		status := opts.status
		if status == 0 {
			status = http.StatusSwitchingProtocols
		}
		accept := opts.accept
		if accept == "" {
			accept = wsAcceptKey(req.Header.Get("Sec-WebSocket-Key"))
		}
		var b bytes.Buffer
		fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
		if !opts.noUpgrade {
			b.WriteString("Upgrade: websocket\r\n")
		}
		b.WriteString("Connection: Upgrade\r\n")
		fmt.Fprintf(&b, "Sec-WebSocket-Accept: %s\r\n", accept)
		if opts.extension != "" {
			fmt.Fprintf(&b, "Sec-WebSocket-Extensions: %s\r\n", opts.extension)
		}
		if status != http.StatusSwitchingProtocols {
			b.WriteString("Content-Length: 0\r\n")
		}
		b.WriteString("\r\n")
		b.Write(opts.after101)
		if _, err := conn.Write(b.Bytes()); err != nil {
			t.Errorf("server write response: %v", err)
			return
		}
		if fn != nil {
			fn(&wsServerConn{t: t, conn: conn, br: br, req: req})
		}
	}()
	return "ws://" + ln.Addr().String()
}

// rawFrame encodes a frame as a server would; set masked to break the rules.
func rawFrame(f wsFrame) []byte {
	out := []byte{f.rsv<<4 | byte(f.op)}
	if f.fin {
		out[0] |= 0x80
	}
	var maskBit byte
	if f.masked {
		maskBit = 0x80
	}
	n := len(f.payload)
	switch {
	case n <= 125:
		out = append(out, maskBit|byte(n))
	case n <= 0xFFFF:
		out = append(out, maskBit|126)
		out = binary.BigEndian.AppendUint16(out, uint16(n))
	default:
		out = append(out, maskBit|127)
		out = binary.BigEndian.AppendUint64(out, uint64(n))
	}
	payload := append([]byte(nil), f.payload...)
	if f.masked {
		out = append(out, f.mask[:]...)
		for i := range payload {
			payload[i] ^= f.mask[i&3]
		}
	}
	return append(out, payload...)
}

func frame(op int, payload []byte) []byte {
	return rawFrame(wsFrame{fin: true, op: op, payload: payload})
}

func (s *wsServerConn) write(chunks ...[]byte) {
	if _, err := s.conn.Write(bytes.Join(chunks, nil)); err != nil {
		s.t.Errorf("server write: %v", err)
	}
}

// readFrame reads one client frame and unmasks it.
func (s *wsServerConn) readFrame() (wsFrame, error) {
	var f wsFrame
	var hdr [8]byte
	if _, err := io.ReadFull(s.br, hdr[:2]); err != nil {
		return f, err
	}
	f.fin = hdr[0]&0x80 != 0
	f.rsv = (hdr[0] >> 4) & 0x7
	f.op = int(hdr[0] & 0x0F)
	f.masked = hdr[1]&0x80 != 0
	n := uint64(hdr[1] & 0x7F)
	switch n {
	case 126:
		if _, err := io.ReadFull(s.br, hdr[:2]); err != nil {
			return f, err
		}
		n = uint64(binary.BigEndian.Uint16(hdr[:2]))
	case 127:
		if _, err := io.ReadFull(s.br, hdr[:8]); err != nil {
			return f, err
		}
		n = binary.BigEndian.Uint64(hdr[:8])
	}
	if f.masked {
		if _, err := io.ReadFull(s.br, f.mask[:]); err != nil {
			return f, err
		}
	}
	f.payload = make([]byte, n)
	if _, err := io.ReadFull(s.br, f.payload); err != nil {
		return f, err
	}
	if f.masked {
		for i := range f.payload {
			f.payload[i] ^= f.mask[i&3]
		}
	}
	return f, nil
}

// expectClose reads one client frame and checks it is a masked close with code.
func (s *wsServerConn) expectClose(code int) {
	f, err := s.readFrame()
	if err != nil {
		s.t.Errorf("server: reading close frame: %v", err)
		return
	}
	if f.op != wsOpClose || !f.masked {
		s.t.Errorf("server: got op %d masked=%v, want masked close", f.op, f.masked)
		return
	}
	got := -1
	if len(f.payload) >= 2 {
		got = int(binary.BigEndian.Uint16(f.payload))
	}
	if got != code {
		s.t.Errorf("server: close code %d, want %d", got, code)
	}
}

func dialLoopback(t *testing.T, url string, headers map[string]string) *WebSocket {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, err := Policy{AllowLoopback: true}.DialWebSocket(ctx, url, headers)
	if err != nil {
		t.Fatalf("DialWebSocket: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return ws
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// ---- handshake ------------------------------------------------------------

func TestWebSocketHandshakeRequest(t *testing.T) {
	url := startWSServer(t, wsServerOpts{checkHeader: func(t *testing.T, r *http.Request) {
		if r.Method != http.MethodGet || r.Proto != "HTTP/1.1" {
			t.Errorf("request line %s %s", r.Method, r.Proto)
		}
		if r.RequestURI != "/ws?zpw_ver=671&zpw_type=30&t=%2Fa%2B" {
			t.Errorf("request target %q", r.RequestURI)
		}
		if !strings.HasPrefix(r.Host, "127.0.0.1:") {
			t.Errorf("host %q", r.Host)
		}
		want := map[string]string{
			"Upgrade":               "websocket",
			"Connection":            "Upgrade",
			"Sec-Websocket-Version": "13",
			"Cookie":                "zpsid=abc; zpw_sek=def",
			"Origin":                "https://chat.zalo.me",
			"User-Agent":            "test-agent/1.0",
		}
		for k, v := range want {
			if got := r.Header.Get(k); got != v {
				t.Errorf("header %s = %q, want %q", k, got, v)
			}
		}
		key, err := base64.StdEncoding.DecodeString(r.Header.Get("Sec-WebSocket-Key"))
		if err != nil || len(key) != 16 {
			t.Errorf("Sec-WebSocket-Key %q: %d bytes, %v", r.Header.Get("Sec-WebSocket-Key"), len(key), err)
		}
	}}, func(s *wsServerConn) { s.expectClose(1000) })
	ws := dialLoopback(t, url+"/ws?zpw_ver=671&zpw_type=30&t=%2Fa%2B", map[string]string{
		"Cookie":     "zpsid=abc; zpw_sek=def",
		"Origin":     "https://chat.zalo.me",
		"User-Agent": "test-agent/1.0",
	})
	if err := ws.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestWebSocketEmptyPathBecomesSlash(t *testing.T) {
	for suffix, want := range map[string]string{"": "/", "?a=1&b=%20": "/?a=1&b=%20"} {
		url := startWSServer(t, wsServerOpts{checkHeader: func(t *testing.T, r *http.Request) {
			if r.RequestURI != want {
				t.Errorf("request target %q, want %q", r.RequestURI, want)
			}
		}}, nil)
		dialLoopback(t, url+suffix, nil)
	}
}

func TestWebSocketHandshakeFailures(t *testing.T) {
	cases := map[string]wsServerOpts{
		"bad accept":       {accept: base64.StdEncoding.EncodeToString(make([]byte, 20))},
		"status 200":       {status: http.StatusOK},
		"status 501":       {status: http.StatusNotImplemented},
		"missing upgrade":  {noUpgrade: true},
		"extension chosen": {extension: "permessage-deflate"},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			url := startWSServer(t, opts, nil)
			ws, err := Policy{AllowLoopback: true}.DialWebSocket(testCtx(t), url+"/", nil)
			if err == nil {
				_ = ws.Close()
				t.Fatal("handshake accepted")
			}
		})
	}
}

func TestWebSocketReservedHeaderRejectedBeforeDial(t *testing.T) {
	p := Policy{AllowLoopback: true, Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		t.Fatalf("dialed %s", addr)
		return nil, errors.New("unreachable")
	}}
	for _, h := range []map[string]string{
		{"sec-websocket-key": "x"},
		{"Host": "example.com"},
		{"Sec-WebSocket-Extensions": "permessage-deflate"},
		{"Bad Name": "x"},
		{"Cookie": "a\r\nInjected: 1"},
	} {
		if _, err := p.DialWebSocket(testCtx(t), "ws://127.0.0.1:1/", h); err == nil {
			t.Fatalf("headers %v accepted", h)
		}
	}
}

func TestWebSocketHandshakeTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn) // never answer
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = Policy{AllowLoopback: true}.DialWebSocket(ctx, "ws://"+ln.Addr().String()+"/", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v, want deadline exceeded", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("handshake ignored ctx deadline")
	}
}

// expiredConn fails every read as a socket does once its deadline has passed.
type expiredConn struct{ net.Conn }

func (expiredConn) Read([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

// The socket deadline can fire before the context's timer. The caller must
// still see context.DeadlineExceeded.
func TestWebSocketHandshakeSocketDeadlineFirst(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() { _ = server.Close() })
	go func() { _, _ = io.Copy(io.Discard, server) }()
	p := Policy{AllowLoopback: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return expiredConn{client}, nil
	}}
	ctx := testCtx(t)
	_, err := p.DialWebSocket(ctx, "ws://127.0.0.1:1/", nil)
	if ctx.Err() != nil {
		t.Fatalf("context ended first: %v", ctx.Err())
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v, want deadline exceeded", err)
	}
}

func TestWebSocketFramesRightAfter101(t *testing.T) {
	early := append(frame(WSOpText, []byte("early")), frame(WSOpBinary, []byte{1, 2})...)
	url := startWSServer(t, wsServerOpts{after101: early}, nil)
	ws := dialLoopback(t, url+"/", nil)
	op, data, err := ws.ReadMessage(testCtx(t))
	if err != nil || op != WSOpText || string(data) != "early" {
		t.Fatalf("first: %d %q %v", op, data, err)
	}
	op, data, err = ws.ReadMessage(testCtx(t))
	if err != nil || op != WSOpBinary || !bytes.Equal(data, []byte{1, 2}) {
		t.Fatalf("second: %d %v %v", op, data, err)
	}
}

// ---- data frames ----------------------------------------------------------

func TestWebSocketEchoRoundTrip(t *testing.T) {
	payloads := []struct {
		op   int
		data []byte
	}{
		{WSOpText, []byte("hello")},
		{WSOpBinary, nil},
		{WSOpBinary, bytes.Repeat([]byte{0xAB}, 125)},
		{WSOpBinary, makeBytes(300)},   // 16-bit length
		{WSOpText, makeBytes(65535)},   // largest 16-bit length
		{WSOpBinary, makeBytes(70000)}, // 64-bit length
	}
	var masksMu sync.Mutex
	var masks [][4]byte
	url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
		for range payloads {
			f, err := s.readFrame()
			if err != nil {
				s.t.Errorf("server read: %v", err)
				return
			}
			if !f.masked || !f.fin || f.rsv != 0 {
				s.t.Errorf("client frame masked=%v fin=%v rsv=%d", f.masked, f.fin, f.rsv)
			}
			masksMu.Lock()
			masks = append(masks, f.mask)
			masksMu.Unlock()
			s.write(frame(f.op, f.payload))
		}
		s.expectClose(1000)
	})
	ws := dialLoopback(t, url+"/", nil)
	for _, p := range payloads {
		if err := ws.WriteMessage(testCtx(t), p.op, p.data); err != nil {
			t.Fatalf("write %d bytes: %v", len(p.data), err)
		}
		op, data, err := ws.ReadMessage(testCtx(t))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if op != p.op || !bytes.Equal(data, p.data) {
			t.Fatalf("echo mismatch for %d bytes: op %d len %d", len(p.data), op, len(data))
		}
	}
	if err := ws.Close(); err != nil {
		t.Fatal(err)
	}
	masksMu.Lock()
	defer masksMu.Unlock()
	distinct := map[[4]byte]bool{}
	for _, m := range masks {
		distinct[m] = true
	}
	if len(distinct) < 2 {
		t.Fatalf("masks are not random per frame: %v", masks)
	}
}

func TestWebSocketWireIsMasked(t *testing.T) {
	plain := []byte("secret-plaintext-secret-plaintext")
	got := make(chan []byte, 1)
	url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
		raw := make([]byte, 2+4+len(plain))
		if _, err := io.ReadFull(s.br, raw); err != nil {
			s.t.Errorf("server read: %v", err)
		}
		got <- raw
	})
	ws := dialLoopback(t, url+"/", nil)
	if err := ws.WriteMessage(testCtx(t), WSOpText, plain); err != nil {
		t.Fatal(err)
	}
	raw := <-got
	if raw[0] != 0x81 || raw[1] != 0x80|byte(len(plain)) {
		t.Fatalf("header % x", raw[:2])
	}
	mask := raw[2:6]
	body := raw[6:]
	if bytes.Contains(raw, plain) {
		t.Fatal("plaintext on the wire")
	}
	for i := range body {
		body[i] ^= mask[i&3]
	}
	if !bytes.Equal(body, plain) {
		t.Fatalf("unmasked %q", body)
	}
}

func TestWebSocketServerLengths(t *testing.T) {
	sizes := []int{0, 1, 125, 126, 200, 65535, 65536, 70000}
	url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
		for _, n := range sizes {
			s.write(frame(WSOpBinary, makeBytes(n)))
		}
	})
	ws := dialLoopback(t, url+"/", nil)
	for _, n := range sizes {
		op, data, err := ws.ReadMessage(testCtx(t))
		if err != nil || op != WSOpBinary || !bytes.Equal(data, makeBytes(n)) {
			t.Fatalf("size %d: op %d len %d err %v", n, op, len(data), err)
		}
	}
}

func TestWebSocketPingPong(t *testing.T) {
	url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
		s.write(
			frame(wsOpPing, []byte("p1")),
			frame(wsOpPong, []byte("unsolicited")),
			frame(WSOpText, []byte("after")),
		)
		f, err := s.readFrame()
		if err != nil {
			s.t.Errorf("server read pong: %v", err)
			return
		}
		if f.op != wsOpPong || !f.masked || string(f.payload) != "p1" {
			s.t.Errorf("pong: op %d masked %v payload %q", f.op, f.masked, f.payload)
		}
	})
	ws := dialLoopback(t, url+"/", nil)
	op, data, err := ws.ReadMessage(testCtx(t))
	if err != nil || op != WSOpText || string(data) != "after" {
		t.Fatalf("got %d %q %v", op, data, err)
	}
}

func TestWebSocketFragmentedMessage(t *testing.T) {
	url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
		s.write(
			rawFrame(wsFrame{op: WSOpText, payload: []byte("hel")}),
			frame(wsOpPing, []byte("mid")), // control frames may interleave
			rawFrame(wsFrame{op: wsOpContinuation, payload: []byte("lo ")}),
			rawFrame(wsFrame{fin: true, op: wsOpContinuation, payload: []byte("world")}),
			rawFrame(wsFrame{op: WSOpBinary, payload: makeBytes(70000)}),
			rawFrame(wsFrame{fin: true, op: wsOpContinuation, payload: makeBytes(300)}),
		)
		f, err := s.readFrame()
		if err != nil || f.op != wsOpPong || string(f.payload) != "mid" {
			s.t.Errorf("pong: %+v %v", f, err)
		}
	})
	ws := dialLoopback(t, url+"/", nil)
	op, data, err := ws.ReadMessage(testCtx(t))
	if err != nil || op != WSOpText || string(data) != "hello world" {
		t.Fatalf("got %d %q %v", op, data, err)
	}
	op, data, err = ws.ReadMessage(testCtx(t))
	want := append(makeBytes(70000), makeBytes(300)...)
	if err != nil || op != WSOpBinary || !bytes.Equal(data, want) {
		t.Fatalf("binary: op %d len %d err %v", op, len(data), err)
	}
}

func TestWebSocketConcurrentWrites(t *testing.T) {
	const writers, each = 8, 50
	url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
		seen := map[string]bool{}
		for range writers * each {
			f, err := s.readFrame()
			if err != nil {
				s.t.Errorf("server read: %v", err)
				return
			}
			if !f.masked || f.op != WSOpText {
				s.t.Errorf("frame op %d masked %v", f.op, f.masked)
			}
			seen[string(f.payload)] = true
		}
		if len(seen) != writers*each {
			s.t.Errorf("got %d distinct messages", len(seen))
		}
	})
	ws := dialLoopback(t, url+"/", nil)
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				msg := fmt.Sprintf("w%d-m%d-%s", w, i, strings.Repeat("x", (w*31+i)%300))
				if err := ws.WriteMessage(testCtx(t), WSOpText, []byte(msg)); err != nil {
					t.Errorf("write: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// ---- close, limits, protocol errors ----------------------------------------

func TestWebSocketPeerClose(t *testing.T) {
	url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
		s.write(frame(wsOpClose, append(binary.BigEndian.AppendUint16(nil, 1001), "bye"...)))
		s.expectClose(1001)
	})
	ws := dialLoopback(t, url+"/", nil)
	_, _, err := ws.ReadMessage(testCtx(t))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err %v, want io.EOF", err)
	}
	var ce *CloseError
	if !errors.As(err, &ce) || ce.Code != 1001 || ce.Reason != "bye" {
		t.Fatalf("close error %#v", err)
	}
	if _, _, err2 := ws.ReadMessage(testCtx(t)); !errors.Is(err2, io.EOF) {
		t.Fatalf("second read: %v", err2)
	}
	if err := ws.WriteMessage(testCtx(t), WSOpText, []byte("x")); err == nil {
		t.Fatal("write after close succeeded")
	}
	if err := ws.Close(); err != nil {
		t.Fatalf("Close after peer close: %v", err)
	}
}

func TestWebSocketPeerCloseWithoutCode(t *testing.T) {
	url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
		s.write(frame(wsOpClose, nil))
		s.expectClose(-1) // empty close payload echoed
	})
	ws := dialLoopback(t, url+"/", nil)
	_, _, err := ws.ReadMessage(testCtx(t))
	var ce *CloseError
	if !errors.As(err, &ce) || ce.Code != 1005 || !errors.Is(err, io.EOF) {
		t.Fatalf("err %v", err)
	}
}

func TestWebSocketCloseIsIdempotent(t *testing.T) {
	url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
		s.expectClose(1000)
		if _, err := s.readFrame(); err == nil {
			s.t.Error("second close frame sent")
		}
	})
	ws := dialLoopback(t, url+"/", nil)
	for range 3 {
		if err := ws.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	if _, _, err := ws.ReadMessage(testCtx(t)); err == nil {
		t.Fatal("read after Close succeeded")
	}
}

func TestWebSocketOversizeRejected(t *testing.T) {
	cases := map[string][][]byte{
		"single frame": {frame(WSOpBinary, makeBytes(2000))},
		"fragments": {
			rawFrame(wsFrame{op: WSOpBinary, payload: makeBytes(600)}),
			rawFrame(wsFrame{fin: true, op: wsOpContinuation, payload: makeBytes(600)}),
		},
		"huge declared length": {{0x82, 127, 0, 0, 0x10, 0, 0, 0, 0, 0}},
	}
	for name, frames := range cases {
		t.Run(name, func(t *testing.T) {
			url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
				s.write(frames...)
				s.expectClose(1009)
			})
			ws := dialLoopback(t, url+"/", nil)
			ws.maxMessage = 1024
			_, _, err := ws.ReadMessage(testCtx(t))
			if !errors.Is(err, ErrMessageTooLarge) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestWebSocketDefaultMaxMessage(t *testing.T) {
	url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
		// Declare a 64 MiB + 1 frame; the client must refuse before reading it.
		hdr := []byte{0x82, 127}
		s.write(binary.BigEndian.AppendUint64(hdr, MaxMessageBytes+1))
		s.expectClose(1009)
	})
	ws := dialLoopback(t, url+"/", nil)
	if ws.maxMessage != MaxMessageBytes {
		t.Fatalf("default max %d", ws.maxMessage)
	}
	if _, _, err := ws.ReadMessage(testCtx(t)); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("err %v", err)
	}
}

func TestWebSocketProtocolErrors(t *testing.T) {
	cases := map[string][]byte{
		"masked server frame": rawFrame(wsFrame{fin: true, op: WSOpText, masked: true, mask: [4]byte{1, 2, 3, 4}, payload: []byte("x")}),
		"rsv1":                rawFrame(wsFrame{fin: true, rsv: 4, op: WSOpText, payload: []byte("x")}),
		"rsv3":                rawFrame(wsFrame{fin: true, rsv: 1, op: WSOpBinary, payload: []byte("x")}),
		"control over 125":    frame(wsOpPing, makeBytes(126)),
		"fragmented control":  rawFrame(wsFrame{op: wsOpPing, payload: []byte("x")}),
		"orphan continuation": frame(wsOpContinuation, []byte("x")),
		"reserved opcode":     frame(3, []byte("x")),
		"one byte close":      frame(wsOpClose, []byte{3}),
		"data inside fragmented": append(
			rawFrame(wsFrame{op: WSOpText, payload: []byte("a")}),
			frame(WSOpText, []byte("b"))...),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
				s.write(raw)
				s.expectClose(1002)
			})
			ws := dialLoopback(t, url+"/", nil)
			_, _, err := ws.ReadMessage(testCtx(t))
			if !errors.Is(err, ErrWebSocketProtocol) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestWebSocketReadHonorsContext(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
			_, _ = io.Copy(io.Discard, s.br) // silent until the client closes
		})
		ws := dialLoopback(t, url+"/", nil)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, _, err := ws.ReadMessage(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err %v", err)
		}
		if time.Since(start) > 3*time.Second {
			t.Fatal("read ignored deadline")
		}
		if _, _, err := ws.ReadMessage(testCtx(t)); err == nil {
			t.Fatal("read after failed read succeeded")
		}
	})
	t.Run("cancel", func(t *testing.T) {
		url := startWSServer(t, wsServerOpts{}, func(s *wsServerConn) {
			_, _ = io.Copy(io.Discard, s.br)
		})
		ws := dialLoopback(t, url+"/", nil)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)
		_, _, err := ws.ReadMessage(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err %v", err)
		}
	})
}

func TestWebSocketWriteRejectsControlOpcodes(t *testing.T) {
	url := startWSServer(t, wsServerOpts{}, nil)
	ws := dialLoopback(t, url+"/", nil)
	for _, op := range []int{0, wsOpClose, wsOpPing, wsOpPong, 3} {
		if err := ws.WriteMessage(testCtx(t), op, nil); err == nil {
			t.Fatalf("opcode %d accepted", op)
		}
	}
}

// ---- URL policy -----------------------------------------------------------

func TestWebSocketURLPolicyRejectsWithoutDial(t *testing.T) {
	noDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		t.Fatalf("dialed %s %s", network, addr)
		return nil, errors.New("unreachable")
	}
	zalo := Policy{AllowZalo: true, Dial: noDial}
	loop := Policy{AllowLoopback: true, Dial: noDial}
	cases := []struct {
		p    Policy
		url  string
		want error
	}{
		{zalo, "wss://example.com/", ErrDisabled},
		{zalo, "wss://zalo.me.example.com/", ErrDisabled},
		{zalo, "wss://evilzalo.me/", ErrDisabled},
		{zalo, "ws://ws1.chat.zalo.me/", ErrURLRejected},
		{zalo, "wss://user:pw@ws1.chat.zalo.me/", ErrURLRejected},
		{zalo, "wss://user@ws1.chat.zalo.me/", ErrURLRejected},
		{zalo, "wss://ws1.chat.zalo.me:8443/", ErrURLRejected},
		{zalo, "wss://ws1.chat.zalo.me:80/", ErrURLRejected},
		{zalo, "https://ws1.chat.zalo.me/", ErrURLRejected},
		{zalo, "http://ws1.chat.zalo.me/", ErrURLRejected},
		{zalo, "wss://127.0.0.1/", ErrDisabled},
		{zalo, "wss:///path", ErrURLRejected},
		{zalo, "wss:ws1.chat.zalo.me", ErrURLRejected},
		{Policy{Dial: noDial}, "wss://ws1.chat.zalo.me/", ErrDisabled},
		{Policy{Dial: noDial}, "ws://127.0.0.1:9/", ErrDisabled},
		{loop, "wss://ws1.chat.zalo.me/", ErrDisabled},
		{loop, "ws://localhost:9/", ErrDisabled},
		{loop, "ws://[::ffff:127.0.0.1]:9/", ErrDisabled},
		{loop, "ws://127.0.0.2:9/", ErrDisabled},
		{loop, "ws://169.254.169.254/", ErrDisabled},
		{loop, "http://127.0.0.1:9/", ErrURLRejected},
		{loop, "ws://u:p@127.0.0.1:9/", ErrURLRejected},
	}
	for _, c := range cases {
		_, err := c.p.DialWebSocket(context.Background(), c.url, nil)
		if !errors.Is(err, c.want) {
			t.Errorf("%s (zalo=%v loopback=%v): err %v, want %v", c.url, c.p.AllowZalo, c.p.AllowLoopback, err, c.want)
		}
	}
	if _, err := zalo.DialWebSocket(nil, "wss://ws1.chat.zalo.me/", nil); !errors.Is(err, ErrURLRejected) { //nolint:staticcheck // nil ctx on purpose
		t.Errorf("nil ctx: %v", err)
	}
}

func TestWebSocketZaloUsesTLSOverIPv4(t *testing.T) {
	type hello struct {
		sni      string
		versions []uint16
	}
	hellos := make(chan hello, 1)
	var dialNet, dialAddr string
	p := Policy{AllowZalo: true, Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialNet, dialAddr = network, addr
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			srv := tls.Server(server, &tls.Config{
				GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
					hellos <- hello{chi.ServerName, chi.SupportedVersions}
					return nil, errors.New("test stops after ClientHello")
				},
			})
			_ = srv.Handshake()
		}()
		return client, nil
	}}
	for _, url := range []string{"wss://ws1.chat.zalo.me", "wss://WS1.chat.zalo.me:443/?zpw_ver=1"} {
		_, err := p.DialWebSocket(testCtx(t), url, nil)
		if err == nil {
			t.Fatal("handshake unexpectedly succeeded")
		}
		if dialNet != "tcp4" || !strings.EqualFold(dialAddr, "ws1.chat.zalo.me:443") {
			t.Fatalf("dial %s %s", dialNet, dialAddr)
		}
		h := <-hellos
		if !strings.EqualFold(h.sni, "ws1.chat.zalo.me") {
			t.Fatalf("SNI %q", h.sni)
		}
		for _, v := range h.versions {
			if v < tls.VersionTLS12 {
				t.Fatalf("client offered TLS version %#x", v)
			}
		}
	}
}

// ---- Policy.Timeout / MaxBodyBytes -----------------------------------------

func TestPolicyTimeoutDefaultAndOverride(t *testing.T) {
	if got := (Policy{}).Client().Timeout; got != 10*time.Second {
		t.Fatalf("default timeout %v", got)
	}
	if got := (Policy{Timeout: 42 * time.Second}).Client().Timeout; got != 42*time.Second {
		t.Fatalf("override timeout %v", got)
	}
	if got := (Policy{Timeout: -1}).Client().Timeout; got != DefaultTimeout {
		t.Fatalf("negative timeout %v", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	start := time.Now()
	_, err := Policy{AllowLoopback: true, Timeout: 100 * time.Millisecond}.Do(context.Background(), Request{Method: http.MethodGet, URL: srv.URL})
	if err == nil {
		t.Fatal("expected timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Do took %v despite 100ms timeout", elapsed)
	}
}

func TestPolicyMaxBodyBytes(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789"), 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	req := Request{Method: http.MethodGet, URL: srv.URL}

	resp, err := Policy{AllowLoopback: true, MaxBodyBytes: 15}.Do(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Body) != string(body[:15]) {
		t.Fatalf("capped body %q", resp.Body)
	}
	resp, err = Policy{AllowLoopback: true}.Do(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(resp.Body, body) || resp.StatusCode != http.StatusOK {
		t.Fatalf("default body %d bytes status %d", len(resp.Body), resp.StatusCode)
	}
	if (Policy{}).maxBodyBytes() != 32<<20 || DefaultMaxBodyBytes != 32<<20 {
		t.Fatal("default body cap changed")
	}
}

func makeBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i>>8)
	}
	return b
}
