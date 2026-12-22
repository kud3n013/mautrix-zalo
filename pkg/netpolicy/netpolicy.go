// SPDX-License-Identifier: Apache-2.0

// Package netpolicy is the only package in the bridge that opens network
// connections. It provides the HTTP client (Client, Do) and the WebSocket
// client (DialWebSocket) used by the rest of the bridge.
//
// The zero Policy dials nothing. There are two opt-ins:
//
//   - AllowLoopback permits numeric loopback only (127.0.0.1 and ::1), which is
//     what httptest and the package tests use.
//   - AllowZalo permits HTTPS and WSS on port 443 to official Zalo-owned domains
//     (zalo.me, zaloapp.com, zdn.vn, zadn.vn), dialed over IPv4.
//   - AllowZaloFiles permits anonymous HTTPS downloads on dlfl.vn, flchat.vn, dlmd.me
//     and numbered video-stal and hot-f*-zvc hosts on mdchat.me.
//
// Other names, metadata addresses, proxies, URL userinfo, and other schemes
// are rejected before any dial. There is no general "allow the public
// internet" switch.
package netpolicy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// ErrDisabled is returned when a dial or request is not on the allow list.
var ErrDisabled = errors.New("outbound network is disabled")

// ErrURLRejected is returned for schemes, userinfo, or hosts the policy refuses
// before a dial.
var ErrURLRejected = errors.New("url rejected by network policy")

// DialFunc is a dialer used only after the policy has allowed the address.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Policy controls outbound dials. The zero value denies every dial.
type Policy struct {
	// AllowLoopback permits TCP to 127.0.0.1 and ::1 only.
	AllowLoopback bool
	// AllowZalo permits HTTPS requests to official Zalo-owned domains only.
	// It is disabled by default; the live connector opts in explicitly.
	AllowZalo bool
	// AllowZaloFiles enables anonymous GETs from the dedicated file CDN.
	// Keep it separate from authenticated API and WebSocket hosts.
	AllowZaloFiles bool
	// Dial, when set, is called only after an address is allowed. Tests use it
	// to prove forbidden addresses never reach a real dial.
	Dial DialFunc
	// Timeout is the overall HTTP request timeout used by Client and Do,
	// including reading the response body. Zero or negative means the
	// default of 10 seconds (DefaultTimeout).
	Timeout time.Duration
	// MaxBodyBytes caps how many response body bytes Do reads; anything past
	// the cap is silently dropped. Zero or negative means the default of
	// 32 MiB (DefaultMaxBodyBytes).
	MaxBodyBytes int64
}

// Defaults used when the corresponding Policy field is zero.
const (
	DefaultTimeout      = 10 * time.Second
	DefaultMaxBodyBytes = 32 << 20
)

func (p Policy) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return DefaultTimeout
}

func (p Policy) maxBodyBytes() int64 {
	if p.MaxBodyBytes > 0 {
		return p.MaxBodyBytes
	}
	return DefaultMaxBodyBytes
}

// DialContext dials if the policy allows addr. Forbidden addresses return
// before Dial or the standard library dialer is called.
func (p Policy) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if !p.AllowLoopback && !p.AllowZalo {
		return nil, ErrDisabled
	}
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("%w: %s is not tcp", ErrDisabled, network)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrURLRejected, err)
	}
	if port == "" {
		return nil, fmt.Errorf("%w: missing port", ErrURLRejected)
	}
	loopbackAllowed := p.AllowLoopback && exactLoopback(host)
	zaloAllowed := (p.AllowZalo && trustedZaloHost(host) || p.AllowZaloFiles && IsZaloFileHost(host)) && port == "443"
	if !loopbackAllowed && !zaloAllowed {
		return nil, fmt.Errorf("%w: %s", ErrDisabled, host)
	}
	if zaloAllowed {
		// The host has both A and AAAA records, but this machine's IPv6 path
		// intermittently resets Zalo TLS connections. Prefer the stable IPv4
		// path for the live bridge; loopback tests retain their requested network.
		network = "tcp4"
	}
	if p.Dial != nil {
		return p.Dial(ctx, network, addr)
	}
	var d net.Dialer
	d.Timeout = 5 * time.Second
	return d.DialContext(ctx, network, net.JoinHostPort(host, port))
}

// referenceHost is a Zalo service that every working session needs.
const referenceHost = "chat.zalo.me"

// Reachable reports whether Zalo can be dialed right now. It separates one
// broken CDN host from an outage on this machine.
func (p Policy) Reachable(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := p.DialContext(ctx, "tcp", net.JoinHostPort(referenceHost, "443"))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// HostNotFound reports whether err says that a host name does not exist, as
// opposed to a resolver timeout or a server failure.
func HostNotFound(err error) bool {
	var dns *net.DNSError
	return errors.As(err, &dns) && dns.IsNotFound && !dns.IsTimeout
}

func exactLoopback(host string) bool {
	// Compare the literal text. net.ParseIP accepts IPv4-mapped forms such as
	// ::ffff:127.0.0.1, and those must not count as loopback.
	if host != "127.0.0.1" && host != "::1" {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.Equal(net.IPv4(127, 0, 0, 1))
	}
	return ip.Equal(net.IPv6loopback)
}

// Client returns an HTTP client that ignores proxy environment variables and
// follows redirects only when the next hop is still allowed. Its timeout is
// p.Timeout, or DefaultTimeout when unset.
func (p Policy) Client() *http.Client {
	base := &http.Transport{
		Proxy:               nil,
		DialContext:         p.DialContext,
		DisableKeepAlives:   true,
		ForceAttemptHTTP2:   false,
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     time.Second,
	}
	return &http.Client{
		Transport: policyTransport{p: p, base: base},
		Timeout:   p.timeout(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// Group files and videos can redirect through multiple CDN hosts.
			// Each hop must still pass the anonymous download policy.
			limit := 2
			if p.AllowZaloFiles && IsZaloFileHost(req.URL.Hostname()) {
				limit = 4
			}
			if len(via) >= limit {
				return fmt.Errorf("%w: too many redirects", ErrURLRejected)
			}
			return p.checkRequest(req)
		},
	}
}

type policyTransport struct {
	p    Policy
	base http.RoundTripper
}

func (t policyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := t.p.checkRequest(r); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(r)
}

func (p Policy) checkRequest(r *http.Request) error {
	if r == nil || r.URL == nil {
		return fmt.Errorf("%w: missing url", ErrURLRejected)
	}
	if r.URL.Scheme != "http" && r.URL.Scheme != "https" {
		return fmt.Errorf("%w: scheme %q", ErrURLRejected, r.URL.Scheme)
	}
	if r.URL.User != nil {
		return fmt.Errorf("%w: userinfo", ErrURLRejected)
	}
	host := r.URL.Hostname()
	if h := r.Host; h != "" {
		if name, _, err := net.SplitHostPort(h); err == nil {
			host = name
		} else {
			host = h
		}
		if urlHost := r.URL.Hostname(); urlHost != "" && !hostsEqual(urlHost, host) {
			return fmt.Errorf("%w: host header %q does not match url %q", ErrURLRejected, host, urlHost)
		}
		host = r.URL.Hostname()
	}
	if p.AllowLoopback && exactLoopback(host) {
		return nil
	}
	fileCDN := p.AllowZaloFiles && IsZaloFileHost(host)
	if fileCDN {
		if r.Method != http.MethodGet || r.Body != nil && r.Body != http.NoBody {
			return fmt.Errorf("%w: file CDN requires a GET", ErrURLRejected)
		}
		for k := range r.Header {
			if !strings.EqualFold(k, "Referer") && !strings.EqualFold(k, "User-Agent") {
				return fmt.Errorf("%w: unexpected header for anonymous CDN", ErrURLRejected)
			}
		}
		r.Header.Del("Referer")
	}
	if fileCDN || p.AllowZalo && trustedZaloHost(host) {
		if r.URL.Scheme != "https" {
			return fmt.Errorf("%w: Zalo requires HTTPS", ErrURLRejected)
		}
		if port := r.URL.Port(); port != "" && port != "443" {
			return fmt.Errorf("%w: Zalo port %q", ErrURLRejected, port)
		}
		return nil
	}
	if host == "" {
		return fmt.Errorf("%w: missing host", ErrURLRejected)
	}
	return fmt.Errorf("%w: %s", ErrDisabled, host)
}

// Group videos redirect to a numbered host and sometimes a second
// regional edge, e.g. video-stal-25-te-can-ovh-1.mdchat.me. Popular videos
// go from dlmd.me through hot-f105-zvc.mdchat.me and back to dlmd.me.
var videoEdge = regexp.MustCompile(`^(video-stal-[0-9]+(-[a-z0-9]+)*|hot-f[0-9]+-zvc)[.]mdchat[.]me$`)

// IsZaloFileHost identifies Zalo's file service as observed on upload
// completion and in the desktop file client. Old history links on dlfl.me are
// left out: sampled files were all gone and its servers mostly time out.
func IsZaloFileHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if strings.HasSuffix(host, ".mdchat.me") {
		return videoEdge.MatchString(host)
	}
	return !strings.Contains(host, "..") && !strings.HasPrefix(host, ".") && (host == "dlfl.vn" || strings.HasSuffix(host, ".dlfl.vn") ||
		host == "flchat.vn" || strings.HasSuffix(host, ".flchat.vn") ||
		host == "dlmd.me" || strings.HasSuffix(host, ".dlmd.me"))
}

func trustedZaloHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || net.ParseIP(host) != nil || strings.Contains(host, "..") {
		return false
	}
	for _, suffix := range []string{"zalo.me", "zaloapp.com", "zdn.vn", "zadn.vn"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

// Request is the transport-neutral request accepted by Do. It keeps live
// connector packages from importing net/http directly, preserving the default
// network guard for the rest of the bridge.
type Request struct {
	Method  string
	URL     string
	Headers map[string]string
	Body    []byte
}

type Response struct {
	StatusCode int
	Headers    map[string][]string
	Body       []byte
}

func (p Policy) Do(ctx context.Context, req Request) (Response, error) {
	if ctx == nil {
		return Response{}, fmt.Errorf("%w: nil context", ErrURLRejected)
	}
	r, err := http.NewRequestWithContext(ctx, req.Method, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return Response{}, err
	}
	for key, value := range req.Headers {
		r.Header.Set(key, value)
	}
	resp, err := p.Client().Do(r)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, p.maxBodyBytes()))
	if readErr != nil {
		return Response{}, readErr
	}
	headers := make(map[string][]string, len(resp.Header))
	for key, values := range resp.Header {
		headers[key] = append([]string(nil), values...)
	}
	return Response{StatusCode: resp.StatusCode, Headers: headers, Body: body}, nil
}

func hostsEqual(a, b string) bool {
	ipA := net.ParseIP(a)
	ipB := net.ParseIP(b)
	if ipA != nil && ipB != nil {
		return ipA.Equal(ipB)
	}
	return stringsEqualFoldASCII(a, b)
}

func stringsEqualFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// GuardStdlib replaces the process-wide default client and transport with a
// deny-all policy. Tests call it from TestMain so a stray http.Get cannot
// leave the machine.
func GuardStdlib() {
	c := Policy{}.Client()
	http.DefaultClient = c
	http.DefaultTransport = c.Transport
}

// DrainAndClose reads and closes resp so a test server can shut down.
func DrainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}
