// SPDX-License-Identifier: Apache-2.0

package netpolicy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	GuardStdlib()
	os.Exit(m.Run())
}

func TestDefaultDoesNotDial(t *testing.T) {
	called := false
	p := Policy{Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		called = true
		t.Fatalf("dial %s %s", network, addr)
		return nil, errors.New("unreachable")
	}}
	for _, addr := range []string{
		"example.com:80",
		"127.0.0.1:80",
		"[::1]:80",
		"169.254.169.254:80",
		"10.1.2.3:443",
		"0.0.0.0:80",
	} {
		_, err := p.DialContext(context.Background(), "tcp", addr)
		if !errors.Is(err, ErrDisabled) {
			t.Fatalf("Dial %s: %v", addr, err)
		}
	}
	if called {
		t.Fatal("dial hook was called")
	}
}

func TestLoopbackNamesAndMetadataRejected(t *testing.T) {
	called := false
	p := Policy{
		AllowLoopback: true,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			called = true
			t.Fatalf("dial %s", addr)
			return nil, errors.New("unreachable")
		},
	}
	for _, addr := range []string{
		"localhost:80",
		"example.com:80",
		"169.254.169.254:80",
		"10.0.0.1:80",
		"127.0.0.2:80",
		"[::ffff:127.0.0.1]:80",
		"0.0.0.0:80",
	} {
		_, err := p.DialContext(context.Background(), "tcp", addr)
		if err == nil || (!errors.Is(err, ErrDisabled) && !errors.Is(err, ErrURLRejected)) {
			t.Fatalf("Dial %s: %v", addr, err)
		}
	}
	if _, err := p.DialContext(context.Background(), "udp", "127.0.0.1:80"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("udp: %v", err)
	}
	if called {
		t.Fatal("dial hook was called")
	}
}

func TestZaloDialAllowedOnlyForTrustedHTTPS(t *testing.T) {
	var got string
	p := Policy{
		AllowZalo: true,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp4" {
				t.Fatalf("trusted Zalo dial network = %q, want tcp4", network)
			}
			got = addr
			return nil, errors.New("stopped after allow")
		},
	}
	_, err := p.DialContext(context.Background(), "tcp", "wpa.zaloapp.com:443")
	if err == nil || got != "wpa.zaloapp.com:443" {
		t.Fatalf("trusted host got %q err %v", got, err)
	}
	for _, addr := range []string{"wpa.zaloapp.com:80", "example.com:443", "127.0.0.1:80"} {
		got = ""
		_, err = p.DialContext(context.Background(), "tcp", addr)
		if err == nil || got != "" {
			t.Fatalf("unexpected allow for %s: got %q err %v", addr, got, err)
		}
	}
}

func TestLoopbackDialAllowed(t *testing.T) {
	var got string
	p := Policy{
		AllowLoopback: true,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			got = addr
			return nil, errors.New("stopped after allow")
		},
	}
	_, err := p.DialContext(context.Background(), "tcp", "127.0.0.1:9")
	if err == nil || got != "127.0.0.1:9" {
		t.Fatalf("got %q err %v", got, err)
	}
	got = ""
	_, err = p.DialContext(context.Background(), "tcp", "[::1]:9")
	if err == nil || got != "[::1]:9" {
		t.Fatalf("ipv6 got %q err %v", got, err)
	}
}

func TestDefaultClientMissesLoopbackServer(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	resp, err := Policy{}.Client().Get(srv.URL)
	DrainAndClose(resp)
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("error %v", err)
	}
	if hit {
		t.Fatal("handler ran")
	}
}

func TestLoopbackClientReachesHttptest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	resp, err := (Policy{AllowLoopback: true}).Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	DrainAndClose(resp)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestRedirectToPublicIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/secret", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	dialedPublic := false
	p := Policy{
		AllowLoopback: true,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			if !exactLoopback(host) {
				dialedPublic = true
				t.Fatalf("dialed %s", addr)
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	resp, err := p.Client().Get(srv.URL)
	DrainAndClose(resp)
	if err == nil {
		t.Fatal("expected redirect refusal")
	}
	if !errors.Is(err, ErrDisabled) && !errors.Is(err, ErrURLRejected) {
		t.Fatalf("error %v", err)
	}
	if dialedPublic {
		t.Fatal("public dial")
	}
}

func TestProxyEnvIsIgnored(t *testing.T) {
	hit := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	resp, err := Policy{}.Client().Get("http://example.com/")
	DrainAndClose(resp)
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("error %v", err)
	}
	if hit {
		t.Fatal("proxy was contacted")
	}
}

func TestRejectsUserinfoAndFileScheme(t *testing.T) {
	p := Policy{AllowLoopback: true}
	for _, raw := range []string{
		"http://user:sek-SENTINEL@127.0.0.1/",
		"file:///etc/passwd",
		"ftp://127.0.0.1/",
	} {
		resp, err := p.Client().Get(raw)
		DrainAndClose(resp)
		if !errors.Is(err, ErrURLRejected) {
			t.Fatalf("%s: %v", raw, err)
		}
	}
}

func TestHostHeaderMismatch(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
	}))
	t.Cleanup(srv.Close)
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "example.com"
	resp, err := (Policy{AllowLoopback: true}).Client().Do(req)
	DrainAndClose(resp)
	if !errors.Is(err, ErrURLRejected) {
		t.Fatalf("error %v", err)
	}
	if hit {
		t.Fatal("handler ran")
	}
}

func TestStdlibDefaultIsGuarded(t *testing.T) {
	resp, err := http.Get("http://example.com/")
	DrainAndClose(resp)
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("http.Get error %v", err)
	}
}

func TestZaloFileCDNIsAnonymousAndDownloadOnly(t *testing.T) {
	policy := Policy{AllowZaloFiles: true}
	for _, tc := range []struct {
		method, url, header string
		ok                  bool
	}{
		{"GET", "https://f.dlfl.vn/doc", "", true},
		{"GET", "https://video-stal-25.mdchat.me/clip", "", true},
		{"GET", "https://video-stal-25-te-can-ovh-1.mdchat.me/clip", "", true},
		{"GET", "https://hot-f105-zvc.mdchat.me/clip", "", true},
		{"GET", "https://hot-f105-zvc.mdchat.me/clip", "Cookie", false},
		{"GET", "https://hot-f-zvc.mdchat.me/clip", "", false},
		{"GET", "https://x.hot-f105-zvc.mdchat.me/clip", "", false},
		{"GET", "https://video-stal-25-.mdchat.me/clip", "", false},
		{"GET", "https://video-stal-25.mdchat.me/clip", "Cookie", false},
		{"POST", "https://video-stal-25.mdchat.me/clip", "", false},
		{"GET", "https://video-stal-25.mdchat.me.invalid/clip", "", false},
		{"GET", "https://video-stal-25.other.mdchat.me/clip", "", false},
		{"GET", "https://video-stal-.mdchat.me/clip", "", false},
		{"GET", "https://other.mdchat.me/clip", "", false},
		{"GET", "https://f.flchat.vn/doc", "", true},
		{"GET", "https://f.flchat.vn/doc", "Cookie", false},
		{"GET", "https://f.flchat.vn.invalid/doc", "", false},
		{"POST", "https://f.dlfl.vn/doc", "", false},
		{"GET", "http://f.dlfl.vn/doc", "", false},
		{"GET", "https://f.dlfl.vn:444/doc", "", false},
		{"GET", "https://f.dlfl.vn.evil.example/doc", "", false},
		{"GET", "https://f.dlfl.vn/doc", "Cookie", false},
		{"GET", "https://f.dlfl.vn/doc", "Authorization", false},
		{"GET", "https://f.dlfl.vn/doc", "X-Session", false},
	} {
		req, err := http.NewRequest(tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.header != "" {
			req.Header.Set(tc.header, "test")
		}
		if err := (Policy{AllowZalo: true}).checkRequest(req); err == nil {
			t.Fatal("normal API policy admitted file CDN")
		}
		if err := policy.checkRequest(req); (err == nil) != tc.ok {
			t.Fatal(tc, err)
		}
	}
}

func TestGroupFileRedirects(t *testing.T) {
	client := Policy{AllowZalo: true, AllowZaloFiles: true}.Client()
	var via []*http.Request
	for _, host := range []string{"files.dlfl.vn", "download.flchat.vn", "files.dlmd.me"} {
		r, err := http.NewRequest(http.MethodGet, "https://"+host+"/sample", nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(via) > 0 {
			r.Header.Set("Referer", "https://files.dlfl.vn/previous")
			if err = client.CheckRedirect(r, via); err != nil || r.Header.Get("Referer") != "" {
				t.Fatal("failed anonymous redirect", err)
			}
		}
		via = append(via, r)
	}
	edge, _ := http.NewRequest(http.MethodGet, "https://video-stal-25.mdchat.me/sample", nil)
	edge.Header.Set("Referer", "https://files.dlmd.me/private")
	if err := client.CheckRedirect(edge, via); err != nil || edge.Header.Get("Referer") != "" {
		t.Fatal("blocked anonymous video redirect or leaked referer", err)
	}
	for _, raw := range []string{"http://f.dlmd.me/test", "https://f.dlmd.me.example.org/test", "https://f.dlmd.me:8080/test"} {
		r, _ := http.NewRequest(http.MethodGet, raw, nil)
		if client.CheckRedirect(r, via) == nil {
			t.Fatal("allowed unexpected redirect", raw)
		}
	}
	if client.CheckRedirect(via[0], append(via, via[0])) == nil {
		t.Fatal("unbounded redirects")
	}
}

func TestHostNotFoundExcludesOutages(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&net.DNSError{IsNotFound: true}, true},
		{fmt.Errorf("get: %w", &net.OpError{Op: "dial", Err: &net.DNSError{IsNotFound: true}}), true},
		{&net.DNSError{IsTimeout: true}, false},
		{&net.DNSError{IsTemporary: true}, false},
		{io.EOF, false},
		{nil, false},
	} {
		if got := HostNotFound(tc.err); got != tc.want {
			t.Fatal(tc, got)
		}
	}
	down := Policy{AllowZalo: true, Dial: func(context.Context, string, string) (net.Conn, error) { return nil, io.EOF }}
	if down.Reachable(t.Context()) {
		t.Fatal("reported an outage as reachable")
	}
	up := Policy{AllowZalo: true, Dial: func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr != "chat.zalo.me:443" {
			t.Fatal(addr)
		}
		a, b := net.Pipe()
		_ = b.Close()
		return a, nil
	}}
	if !up.Reachable(t.Context()) {
		t.Fatal("reported a working connection as an outage")
	}
}
