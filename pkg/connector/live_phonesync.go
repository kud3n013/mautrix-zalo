// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/phonesync"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

// phoneSyncSession is implemented by sessions that can run the phone
// history sync (Sync V2).
type phoneSyncSession interface {
	phoneSyncParams() phoneSyncParams
	phonesync.API
}

type phoneSyncParams struct {
	WS           []string
	Sek          string
	UIN          string
	ComputerName string
}

var _ phoneSyncSession = (*liveSession)(nil)

const (
	syncDownloadTimeout = 60 * time.Second
	syncDownloadMax     = 64 << 20
	syncDownloadRetries = 3
)

func (s *liveSession) phoneSyncParams() phoneSyncParams {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ws := append([]string(nil), s.meta.ServiceMap.WS...)
	if len(ws) == 0 {
		ws = transport.DefaultWebsocketHosts()
	}
	return phoneSyncParams{WS: ws, Sek: s.cookies[SessionCookieName], UIN: s.account.UserID, ComputerName: s.computerName}
}

// DecryptGlobalIDs resolves Sync V2 global noised ids to numeric ids through
// GET /api/gid/decrypt on the profile service.
func (s *liveSession) DecryptGlobalIDs(ctx context.Context, ids []string) (map[string]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	hosts := append([]string(nil), s.meta.ServiceMap.Profile...)
	s.mu.RUnlock()
	if !containsString(hosts, defaultProfileServiceHost) {
		hosts = append(hosts, defaultProfileServiceHost)
	}
	var response map[string]any
	var lastErr error
	for _, host := range hosts {
		response, lastErr = s.encryptedRequest(ctx, "GET", host, "/api/gid/decrypt", map[string]any{"globalUids": string(raw)})
		if lastErr == nil || !strings.Contains(lastErr.Error(), "HTTP 404") {
			break
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	if code := responseCode(response); code != 0 {
		return nil, fmt.Errorf("zalo: gid/decrypt error %d: %s", code, responseMessage(response))
	}
	return globalIDMappings(response, ids)
}

// The profile service can wrap the ID map in a second data envelope.
// Only consume requested keys, never status fields from either envelope.
func globalIDMappings(response map[string]any, ids []string) (map[string]string, error) {
	data := responseData(response)
	if code := responseCode(data); code != 0 {
		return nil, fmt.Errorf("zalo: gid/decrypt error %d", code)
	}
	data = responseData(data)
	out := make(map[string]string, len(ids))
	for _, global := range ids {
		value := data[global]
		local := ""
		switch v := value.(type) {
		case string:
			local = strings.TrimSpace(v)
		case float64:
			local = fmt.Sprintf("%.0f", v)
		case json.Number:
			local = v.String()
		}
		if global = strings.TrimSpace(global); global != "" && local != "" && local != "0" {
			out[global] = local
		}
	}
	return out, nil
}

// Download fetches one encrypted Sync V2 batch. Only HTTPS URLs on Zalo
// domains are fetched, and the session cookie is attached only to those.
func (s *liveSession) Download(ctx context.Context, rawURL string) ([]byte, error) {
	if !transport.TrustedZaloDownloadURL(rawURL) {
		return nil, errors.New("zalo: refusing to download sync batch from an untrusted URL")
	}
	s.mu.RLock()
	sek := s.cookies[SessionCookieName]
	uin := s.account.UserID
	s.mu.RUnlock()
	policy := netpolicy.Policy{AllowZalo: true, Timeout: syncDownloadTimeout, MaxBodyBytes: syncDownloadMax + 1}
	headers := map[string]string{
		"User-Agent": zaloUserAgent,
		"Cookie":     SessionCookieName + "=" + sek + "; zpw_uin=" + uin,
		"Origin":     "https://chat.zalo.me",
	}
	var lastErr error
	for attempt := 0; attempt < syncDownloadRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
		}
		resp, err := policy.Do(ctx, netpolicy.Request{Method: "GET", URL: rawURL, Headers: headers})
		if err != nil {
			lastErr = stripURLQuery(err)
			continue
		}
		if resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("zalo: sync batch download returned HTTP %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("zalo: sync batch download returned HTTP %d", resp.StatusCode)
		}
		if len(resp.Body) > syncDownloadMax {
			return nil, errors.New("zalo: sync batch exceeds the 64 MiB limit")
		}
		return resp.Body, nil
	}
	return nil, lastErr
}

func stripURLQuery(err error) error {
	msg := err.Error()
	if i := strings.IndexByte(msg, '?'); i >= 0 {
		rest := msg[i:]
		if end := strings.IndexAny(rest, " \"'"); end >= 0 {
			msg = msg[:i] + rest[end:]
		} else {
			msg = msg[:i]
		}
	}
	return errors.New(msg)
}
