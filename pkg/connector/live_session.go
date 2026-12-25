// mautrix-zalo - A Matrix-Zalo puppeting bridge.
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

const zaloUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) ZaloPC/26.12.10 Chrome/122.0.0.0 Electron/29.0.0 Safari/537.36"

const (
	liveHTTPTimeout = 15 * time.Second
	longPollTimeout = 12 * time.Second

	defaultFriendServiceHost  = "https://tt-friend-wpa.chat.zalo.me"
	defaultProfileServiceHost = "https://tt-profile-wpa.chat.zalo.me"
)

type liveDoFunc func(context.Context, netpolicy.Request) (netpolicy.Response, error)

// liveSession owns one authenticated Zalo PC session and its service map.
type liveSession struct {
	uploads       mediaCompletions
	mu            sync.RWMutex
	do            liveDoFunc
	avatarDo      liveDoFunc
	cookies       map[string]string
	meta          SessionMetadata
	account       RemoteAccount
	secret        []byte
	users         map[string]RemoteUser
	profile       zalolib.Profile
	profiles      map[string]zalolib.Profile
	avatarURLs    map[string]string
	profileMisses map[string]time.Time
	avatarBytes   []byte
	avatarMIME    string
	avatarURL     string
	imei          string
	computerName  string
	pollState     longPollState
	pollThreads   []string

	// Distinct chat IDs from the latest successful snapshot.
	receiptThreads []string
}

type longPollQueue struct {
	LastID string   `json:"lastId"`
	IDs    []string `json:"ids"`
}

type longPollState struct {
	LastActionID      string                   `json:"-"`
	LastActionIDOther string                   `json:"-"`
	Queues            map[string]longPollQueue `json:"-"`
}

func newLongPollState() longPollState {
	queues := make(map[string]longPollQueue, 3)
	for _, id := range []string{"1", "2", "3"} {
		queues[id] = longPollQueue{LastID: "1", IDs: []string{}}
	}
	return longPollState{LastActionID: "1", LastActionIDOther: "1", Queues: queues}
}

func (s longPollState) clone() longPollState {
	out := s
	out.Queues = make(map[string]longPollQueue, len(s.Queues))
	for id, queue := range s.Queues {
		queue.IDs = append([]string(nil), queue.IDs...)
		out.Queues[id] = queue
	}
	return out
}

func (s longPollState) encode() string {
	if s.LastActionID == "" {
		s = newLongPollState()
	}
	queues := s.Queues
	if queues == nil {
		queues = newLongPollState().Queues
	}
	raw, _ := json.Marshal(queues)
	other := s.LastActionIDOther
	if other == "" {
		other = "1"
	}
	return s.LastActionID + "," + other + "," + base64.StdEncoding.EncodeToString(raw) + ",1"
}

func (s *longPollState) update(response map[string]any) {
	data := responseData(response)
	if nested, ok := data["data"].(map[string]any); ok {
		data = nested
	}
	if reset := firstString(data, "resetLastActionId"); reset != "" && reset != "0" && numberString(reset) > 0 {
		s.LastActionID = reset
		s.LastActionIDOther = "1"
		for id, queue := range s.Queues {
			queue.LastID = reset
			queue.IDs = []string{}
			s.Queues[id] = queue
		}
		return
	} else {
		if action := firstString(data, "lastActionId"); action != "" && action != "0" {
			s.LastActionID = maxNumericID(s.LastActionID, action)
		}
		if action := firstString(data, "lastActionIdOther"); action != "" && action != "0" {
			s.LastActionIDOther = maxNumericID(s.LastActionIDOther, action)
		}
	}
	if status, ok := data["queueStatus"].(map[string]any); ok {
		for id, raw := range status {
			queue, exists := s.Queues[id]
			if !exists {
				continue
			}
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if lastID := firstString(entry, "lastId"); lastID != "" && lastID != "0" {
				queue.LastID = maxNumericID(queue.LastID, lastID)
			}
			if ids, ok := entry["ids"].([]any); ok {
				newIDs := make([]string, 0, len(ids))
				for _, id := range ids {
					value := ""
					switch typed := id.(type) {
					case string:
						value = typed
					case json.Number:
						value = typed.String()
					case float64:
						value = strconv.FormatUint(uint64(typed), 10)
					case int:
						value = strconv.Itoa(typed)
					case int64:
						value = strconv.FormatInt(typed, 10)
					}
					if value != "" && numberString(value) <= numberString(queue.LastID) {
						newIDs = append(newIDs, value)
					}
				}
				if len(newIDs) > 0 {
					sort.Slice(newIDs, func(i, j int) bool {
						return numberString(newIDs[i]) > numberString(newIDs[j])
					})
					newIDs = dedupeStrings(newIDs)
					if len(newIDs) > 10 {
						newIDs = newIDs[:10]
					}
					sort.Slice(newIDs, func(i, j int) bool {
						return numberString(newIDs[i]) < numberString(newIDs[j])
					})
					queue.IDs = newIDs
				}
			}
			s.Queues[id] = queue
		}
	}
}

func dedupeStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := values[:0]
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func maxNumericID(current, next string) string {
	if next == "" {
		return current
	}
	currentNumber, nextNumber := numberString(current), numberString(next)
	if nextNumber >= currentNumber {
		return next
	}
	return current
}

func numberString(value string) uint64 {
	n, _ := strconv.ParseUint(value, 10, 64)
	return n
}

var _ Session = (*liveSession)(nil)
var _ interface{ SessionMetadata() SessionMetadata } = (*liveSession)(nil)
var _ interface {
	Poll(context.Context) ([]RemoteMessage, error)
} = (*liveSession)(nil)

// OpenLiveSession turns stored Zalo session metadata into an authenticated
// session. It reuses the IMEI that was issued during QR login.
func OpenLiveSession(ctx context.Context, metadata *SessionMetadata) (Session, error) {
	if metadata == nil {
		return nil, fmt.Errorf("zalo: missing session metadata")
	}
	sek := strings.TrimSpace(metadata.ZpwSek)
	if sek == "" {
		return nil, fmt.Errorf("zalo: missing %s", SessionCookieName)
	}
	imei := metadata.IMEI
	if imei == "" {
		var err error
		imei, err = newIMEI()
		if err != nil {
			return nil, err
		}
	}
	computerName := metadata.ComputerName
	if computerName == "" {
		computerName = "DESKTOP"
	}
	session, err := openLiveSession(ctx, map[string]string{SessionCookieName: sek}, imei, computerName)
	if err != nil {
		return nil, err
	}
	if live, ok := session.(*liveSession); ok && metadata.Profile != (zalolib.Profile{}) {
		live.mu.Lock()
		live.profile = metadata.Profile
		live.meta.Profile = metadata.Profile
		if live.profiles == nil {
			live.profiles = make(map[string]zalolib.Profile)
		}
		if live.avatarURLs == nil {
			live.avatarURLs = make(map[string]string)
		}
		live.profiles[metadata.UIN] = metadata.Profile
		live.avatarURL = metadata.Profile.AvatarURL
		if metadata.Profile.AvatarURL != "" {
			live.avatarURLs[metadata.UIN] = metadata.Profile.AvatarURL
		}
		live.mu.Unlock()
	}
	return session, nil
}

// OpenLiveSessionWithDevice is used by QR login before metadata exists.
func OpenLiveSessionWithDevice(ctx context.Context, cookies map[string]string, imei, computerName string) (Session, error) {
	return openLiveSession(ctx, cookies, imei, computerName)
}

func liveHTTPDo(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
	return (netpolicy.Policy{AllowZalo: true, Timeout: liveHTTPTimeout}).Do(ctx, req)
}

func liveAvatarHTTPDo(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
	return (netpolicy.Policy{AllowZalo: true, Timeout: 10 * time.Second, MaxBodyBytes: 5<<20 + 1}).Do(ctx, req)
}

func openLiveSession(ctx context.Context, cookies map[string]string, imei, computerName string) (Session, error) {
	sek := strings.TrimSpace(cookies[SessionCookieName])
	if sek == "" {
		return nil, fmt.Errorf("zalo: missing %s", SessionCookieName)
	}
	s := &liveSession{
		do:           liveHTTPDo,
		avatarDo:     liveAvatarHTTPDo,
		cookies:      cloneCookies(cookies),
		users:        make(map[string]RemoteUser),
		profiles:     make(map[string]zalolib.Profile),
		avatarURLs:   make(map[string]string),
		imei:         imei,
		computerName: computerName,
		pollState:    newLongPollState(),
	}
	if err := s.bootstrap(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func newLiveSession(do liveDoFunc, cookies map[string]string) *liveSession {
	imei, _ := newIMEI()
	return &liveSession{do: do, avatarDo: do, cookies: cloneCookies(cookies), users: make(map[string]RemoteUser), profiles: make(map[string]zalolib.Profile), avatarURLs: make(map[string]string), imei: imei, computerName: "DESKTOP", pollState: newLongPollState()}
}

func (s *liveSession) SessionMetadata() SessionMetadata {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.meta.clone()
}

func (s *liveSession) Account(context.Context) (RemoteAccount, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.account.UserID == "" {
		return RemoteAccount{}, errors.New("zalo: session has no account")
	}
	return s.account, nil
}

// DownloadAvatar fetches the authenticated account avatar from a trusted Zalo CDN.
func (s *liveSession) DownloadAvatar(ctx context.Context, rawURL string) ([]byte, string, error) {
	if !transport.TrustedZaloDownloadURL(rawURL) {
		return nil, "", errors.New("zalo: refusing to download avatar from an untrusted URL")
	}
	do := liveAvatarHTTPDo
	if s != nil {
		if s.avatarDo != nil {
			do = s.avatarDo
		} else if s.do != nil {
			do = s.do
		}
	}
	resp, err := do(ctx, netpolicy.Request{
		Method: "GET",
		URL:    rawURL,
	})
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("zalo: avatar download returned HTTP %d", resp.StatusCode)
	}
	if len(resp.Body) > 5<<20 {
		return nil, "", errors.New("zalo: avatar exceeds the 5 MiB limit")
	}
	contentType := "image/jpeg"
	if values := resp.Headers["Content-Type"]; len(values) > 0 {
		if parsed, _, parseErr := mime.ParseMediaType(values[0]); parseErr == nil {
			contentType = parsed
		}
	}
	if !strings.HasPrefix(contentType, "image/") {
		return nil, "", fmt.Errorf("zalo: avatar content type %q is not an image", contentType)
	}
	return resp.Body, contentType, nil
}

func (s *liveSession) bootstrap(ctx context.Context) error {
	if s.do == nil {
		return errors.New("zalo: live session has no transport")
	}
	computerName := s.computerName
	if computerName == "" {
		computerName = "DESKTOP"
	}
	ts := time.Now().Unix()
	imei := s.imei
	if imei == "" {
		return errors.New("zalo: live session has no imei")
	}
	cipher, err := zalolib.NewParamCipher(transport.ZPWType, imei, ts)
	if err != nil {
		return err
	}
	payload := zalolib.NewGetLoginInfoRequest(imei, computerName, ts)
	body, err := cipher.BuildBody(transport.ZPWType, transport.ZPWVer, payload, "getlogininfo")
	if err != nil {
		return err
	}
	query := url.Values{}
	query.Set("zcid", body.ZCID)
	query.Set("zcid_ext", body.ZCIDExt)
	query.Set("enc_ver", body.EncVer)
	query.Set("params", body.Params)
	query.Set("type", body.Type)
	query.Set("client_version", body.ClientVersion)
	query.Set("signkey", body.SignKey)
	query.Set("nretry", "0")

	var response map[string]any
	var lastErr error
	for _, host := range []string{transport.AuthHost, transport.WPAChatHost} {
		raw, err := s.request(ctx, "GET", host+"/api/login/getLoginInfo?"+query.Encode(), nil, []byte(cipher.EncryptKey))
		if err != nil {
			lastErr = err
			continue
		}
		if code := responseCode(raw); code != 0 {
			lastErr = fmt.Errorf("zalo: getLoginInfo error %d: %s", code, responseMessage(raw))
			continue
		}
		response = raw
		break
	}
	if response == nil {
		if lastErr == nil {
			lastErr = errors.New("zalo: getLoginInfo returned no response")
		}
		return lastErr
	}
	data := responseData(response)
	uid := firstString(data, "uid", "userId", "dkey")
	if uid == "" {
		if account, ok := data["account"].(map[string]any); ok {
			uid = firstString(account, "uid", "userId", "dkey")
		}
	}
	if uid == "" {
		return errors.New("zalo: getLoginInfo did not return a user id")
	}
	zpwEnk := firstString(data, "zpw_enk", "decryptKey")
	if zpwEnk == "" {
		return errors.New("zalo: getLoginInfo did not return zpw_enk")
	}
	secret, err := zalolib.ParseSecretKey(zpwEnk)
	if err != nil {
		return err
	}
	serviceMap := serviceMapFrom(data)
	meta := SessionMetadata{
		ZpwSek:       s.cookies[SessionCookieName],
		ZpwEnk:       zpwEnk,
		SecretKeyB64: base64.StdEncoding.EncodeToString(secret),
		IMEI:         imei,
		ComputerName: computerName,
		UIN:          uid,
		ServiceMap:   serviceMap,
	}
	if err := meta.Validate(); err != nil {
		return fmt.Errorf("zalo: invalid getLoginInfo session: %w", err)
	}
	name := firstProfileString(data, "display_name", "displayName", "zaloName", "name")
	avatarURL := firstProfileString(data, "avatar", "avt", "avatarUrl", "fullAvt", "avatar_url")
	phone := displayPhone(firstProfileString(data, "phoneNumber", "phone_number", "phone", "phoneNum"))
	if avatarURL == "" {
		avatarURL, err = s.fetchOwnAvatarURL(ctx, uid, secret, serviceMap)
		if err != nil {
			zerolog.Ctx(ctx).Debug().Err(err).Msg("Zalo account avatar URL unavailable")
			avatarURL = ""
		}
	}
	s.mu.Lock()
	s.meta = meta
	s.secret = append([]byte(nil), secret...)
	s.account = RemoteAccount{UserID: uid, DisplayName: name, Phone: phone, AvatarURL: avatarURL}
	s.mu.Unlock()
	// getLoginInfo is only the session bootstrap. The social profile is the
	// authoritative source for the account name and avatar.
	_ = s.loadOwnProfile(ctx)
	return nil
}

func (s *liveSession) fetchOwnAvatarURL(ctx context.Context, userID string, secret []byte, serviceMap ServiceMap) (string, error) {
	host := firstOr(serviceMap.Profile, defaultProfileServiceHost)
	payload := map[string]any{
		"friend_ids":  []string{userID},
		"avatar_size": 240,
		"srcReq":      -1,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encoded, err := zalolib.EncodeAES(secret, string(raw))
	if err != nil {
		return "", err
	}
	query := url.Values{}
	query.Set("zpw_ver", transport.ZPWVer)
	query.Set("zpw_type", transport.ZPWType)
	query.Set("params", encoded)
	response, err := s.request(ctx, "GET", strings.TrimRight(host, "/")+"/api/social/profile/avatar-url?"+query.Encode(), nil, secret)
	if err != nil {
		return "", err
	}
	if code := responseCode(response); code != 0 {
		return "", fmt.Errorf("avatar URL request returned error %d: %s", code, responseMessage(response))
	}
	data := responseData(response)
	for _, key := range []string{userID, userID + "_0"} {
		if profile, ok := data[key].(map[string]any); ok {
			if avatar := firstString(profile, "avatar", "avt", "avatarUrl", "avatar_url"); avatar != "" {
				return avatar, nil
			}
		}
	}
	if avatar := firstProfileString(data, "avatar", "avt", "avatarUrl", "avatar_url"); avatar != "" {
		return avatar, nil
	}
	return "", errors.New("zalo: avatar URL response did not contain the account avatar")
}

func firstProfileString(data map[string]any, keys ...string) string {
	if value := firstString(data, keys...); value != "" {
		return value
	}
	for _, container := range []string{"profile", "account", "user", "info"} {
		if account, ok := data[container].(map[string]any); ok {
			if value := firstString(account, keys...); value != "" {
				return value
			}
		}
	}
	return ""
}

func displayPhone(raw string) string {
	trimmed := strings.TrimSpace(raw)
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, trimmed)
	if digits == "" {
		return ""
	}
	if strings.HasPrefix(digits, "84") && len(digits) >= 11 && len(digits) <= 12 {
		return "0" + digits[2:]
	}
	if strings.HasPrefix(trimmed, "+") {
		return "+" + digits
	}
	return digits
}

func (s *liveSession) loadOwnProfile(ctx context.Context) error {
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.Profile, defaultProfileServiceHost)
	imei := s.meta.IMEI
	s.mu.RUnlock()
	payload := zalolib.OwnProfileRequest{AvatarSize: 240, IMEI: imei}
	response, err := s.encryptedRequest(ctx, "GET", host, "/api/social/profile/me-v2", payload)
	if err != nil {
		return err
	}
	if code := responseCode(response); code != 0 {
		return fmt.Errorf("zalo: profile me error %d: %s", code, responseMessage(response))
	}
	profile, ok := zalolib.ParseProfile(response)
	if !ok {
		return errors.New("zalo: profile me returned no profile")
	}
	if profile.AvatarURL == "" {
		profile.AvatarURL = profile.Avatar
	}
	if profile.AvatarURL == "" {
		for _, path := range []string{"/api/social/profile/avatar-url", "/api/social/profile/avatar"} {
			candidateResponse, candidateSecret, candidateErr := s.encryptedRawRequest(ctx, "GET", host, path, payload)
			if candidateErr != nil {
				continue
			}
			contentType := headerValue(candidateResponse.Headers, "Content-Type")
			if path == "/api/social/profile/avatar" && strings.HasPrefix(strings.ToLower(contentType), "image/") && len(candidateResponse.Body) > 0 {
				s.mu.Lock()
				s.avatarBytes = append([]byte(nil), candidateResponse.Body...)
				s.avatarMIME = contentType
				s.mu.Unlock()
				break
			}
			candidate, decodeErr := decodeEnvelope(candidateResponse.Body, candidateSecret)
			if decodeErr != nil {
				continue
			}
			if candidateProfile, found := zalolib.ParseProfile(candidate); found {
				if candidateProfile.AvatarURL != "" {
					profile.AvatarURL = candidateProfile.AvatarURL
				} else {
					profile.AvatarURL = candidateProfile.Avatar
				}
				if profile.AvatarURL != "" {
					break
				}
			}
		}
	}
	name := profile.DisplayName
	if name == "" {
		name = profile.ZaloName
	}
	s.mu.Lock()
	if s.profiles == nil {
		s.profiles = make(map[string]zalolib.Profile)
	}
	if s.avatarURLs == nil {
		s.avatarURLs = make(map[string]string)
	}
	if name != "" {
		s.account.DisplayName = name
	}
	if profile.UID == "" || profile.UID == "0" {
		profile.UID = s.account.UserID
	}
	s.profile = profile
	s.profiles[profile.UID] = profile
	if profile.AvatarURL != "" {
		s.avatarURL = profile.AvatarURL
		s.avatarURLs[profile.UID] = profile.AvatarURL
		s.account.AvatarURL = profile.AvatarURL
	}
	s.meta.Profile = profile
	s.mu.Unlock()
	return nil
}

// AvatarURL returns the last authenticated avatar URL for a remote user.
// The bridge-facing profile refresh uses the own-user value; sender values are
// kept here so callers never need to substitute the literal self id "0".
func (s *liveSession) AvatarURL(userID string) string {
	if userID == "0" {
		s.mu.RLock()
		userID = s.account.UserID
		s.mu.RUnlock()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.avatarURLs[userID]
}

func (s *liveSession) avatarForUpload(ctx context.Context) ([]byte, string, string, error) {
	s.mu.RLock()
	data := append([]byte(nil), s.avatarBytes...)
	mimeType := s.avatarMIME
	rawURL := s.avatarURL
	s.mu.RUnlock()
	if len(data) == 0 && rawURL == "" {
		return nil, "", "", nil
	}
	if len(data) == 0 {
		// CDN fetch: DownloadAvatar enforces the trusted host, status, size
		// and image MIME, and never attaches the session cookie.
		var err error
		data, mimeType, err = s.DownloadAvatar(ctx, rawURL)
		if err != nil {
			return nil, "", "", err
		}
		if len(data) == 0 {
			return nil, "", "", nil
		}
	}
	if len(data) > 10<<20 {
		return nil, "", "", errors.New("zalo: profile avatar is too large")
	}
	if mimeType == "" {
		mimeType = sniffImageMIME(data)
	}
	if !strings.HasPrefix(strings.ToLower(mimeType), "image/") {
		return nil, "", "", fmt.Errorf("zalo: profile avatar is not an image (%s)", mimeType)
	}
	ext := ".bin"
	switch strings.ToLower(mimeType) {
	case "image/jpeg":
		ext = ".jpg"
	case "image/png":
		ext = ".png"
	case "image/gif":
		ext = ".gif"
	case "image/webp":
		ext = ".webp"
	}
	return data, mimeType, "avatar" + ext, nil
}

func sniffImageMIME(data []byte) string {
	switch {
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8:
		return "image/jpeg"
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	default:
		return "application/octet-stream"
	}
}

func headerValue(headers map[string][]string, key string) string {
	for name, values := range headers {
		if strings.EqualFold(name, key) && len(values) > 0 {
			return strings.TrimSpace(strings.Split(values[0], ";")[0])
		}
	}
	return ""
}

func newIMEI() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("zalo: generate imei: %w", err)
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	uuid := hex.EncodeToString(raw[:4]) + "-" + hex.EncodeToString(raw[4:6]) + "-" + hex.EncodeToString(raw[6:8]) + "-" + hex.EncodeToString(raw[8:10]) + "-" + hex.EncodeToString(raw[10:])
	sum := md5.Sum([]byte(zaloUserAgent))
	return uuid + "-" + hex.EncodeToString(sum[:]), nil
}

func (s *liveSession) request(ctx context.Context, method, rawURL string, form url.Values, decryptKey []byte) (map[string]any, error) {
	resp, err := s.requestRaw(ctx, method, rawURL, form)
	if err != nil {
		return nil, err
	}
	return decodeEnvelope(resp.Body, decryptKey)
}

func (s *liveSession) requestRaw(ctx context.Context, method, rawURL string, form url.Values) (netpolicy.Response, error) {
	var body []byte
	headers := map[string]string{
		"User-Agent": zaloUserAgent,
		"Origin":     "https://chat.zalo.me",
		"Referer":    "https://chat.zalo.me/",
		"Accept":     "application/json, text/plain, */*",
	}
	if sek := s.cookies[SessionCookieName]; sek != "" {
		headers["Cookie"] = SessionCookieName + "=" + sek + "; _zlang=vi"
		headers[SessionCookieName] = sek
	}
	if form != nil {
		body = []byte(form.Encode())
		headers["Content-Type"] = "application/x-www-form-urlencoded; charset=UTF-8"
	}
	resp, err := s.do(ctx, netpolicy.Request{Method: method, URL: rawURL, Headers: headers, Body: body})
	if err != nil {
		return netpolicy.Response{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return netpolicy.Response{}, fmt.Errorf("zalo: HTTP %d from %s", resp.StatusCode, rawURL)
	}
	return resp, nil
}

func decodeJSON(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(target)
}

func decodeEnvelope(raw []byte, decryptKey []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{"error_code": json.Number("0"), "data": map[string]any{}}, nil
	}
	var envelope map[string]any
	if err := decodeJSON(raw, &envelope); err != nil {
		if len(decryptKey) == 0 {
			return nil, fmt.Errorf("zalo: invalid JSON response: %w", err)
		}
		plain, decErr := zalolib.DecodeAES(decryptKey, strings.TrimSpace(string(raw)))
		if decErr != nil {
			return nil, fmt.Errorf("zalo: decode response: %w", err)
		}
		if decodeJSON([]byte(plain), &envelope) != nil {
			return nil, errors.New("zalo: decrypted response is not JSON")
		}
	}
	if value, ok := envelope["data"].(string); ok && value != "" && len(decryptKey) > 0 {
		if plain, err := zalolib.DecodeAES(decryptKey, value); err == nil {
			var inner map[string]any
			if decodeJSON([]byte(plain), &inner) == nil {
				return inner, nil
			}
		}
	}
	return envelope, nil
}

func responseCode(v map[string]any) int64 {
	return number(v["error_code"])
}

func responseMessage(v map[string]any) string {
	return firstString(v, "error_message", "message")
}

func responseData(v map[string]any) map[string]any {
	data, _ := v["data"].(map[string]any)
	if data != nil {
		return data
	}
	return v
}

func (s *liveSession) encryptedRequest(ctx context.Context, method, host, path string, payload any) (map[string]any, error) {
	resp, secret, err := s.encryptedRawRequest(ctx, method, host, path, payload)
	if err != nil {
		return nil, err
	}
	return decodeEnvelope(resp.Body, secret)
}

func (s *liveSession) encryptedRawRequest(ctx context.Context, method, host, path string, payload any) (netpolicy.Response, []byte, error) {
	s.mu.RLock()
	secret := append([]byte(nil), s.secret...)
	s.mu.RUnlock()
	raw, err := json.Marshal(payload)
	if err != nil {
		return netpolicy.Response{}, nil, err
	}
	encoded, err := zalolib.EncodeAES(secret, string(raw))
	if err != nil {
		return netpolicy.Response{}, nil, err
	}
	query := url.Values{}
	query.Set("zpw_ver", transport.ZPWVer)
	query.Set("zpw_type", transport.ZPWType)
	rawURL := strings.TrimRight(host, "/") + path + "?" + query.Encode()
	if method == "GET" {
		query.Set("params", encoded)
		rawURL = strings.TrimRight(host, "/") + path + "?" + query.Encode()
		resp, requestErr := s.requestRaw(ctx, method, rawURL, nil)
		return resp, secret, requestErr
	}
	form := url.Values{"params": []string{encoded}}
	resp, requestErr := s.requestRaw(ctx, method, rawURL, form)
	return resp, secret, requestErr
}

func (s *liveSession) ListChats(ctx context.Context) ([]RemoteChat, error) {
	s.mu.RLock()
	hosts := append([]string(nil), s.meta.ServiceMap.Friend...)
	self := s.account
	s.mu.RUnlock()
	if len(hosts) == 0 {
		hosts = []string{defaultFriendServiceHost}
	} else if !containsString(hosts, defaultFriendServiceHost) {
		hosts = append(hosts, defaultFriendServiceHost)
	}
	payload := map[string]any{"incInvalid": 1, "page": 1, "count": 20000, "avatar_size": 160, "actiontime": 0}
	s.mu.RLock()
	payload["imei"] = s.meta.IMEI
	s.mu.RUnlock()
	var response map[string]any
	var lastErr error
	for _, host := range hosts {
		candidateResponse, err := s.encryptedRequest(ctx, "GET", host, "/api/social/friend/getfriends", payload)
		if err == nil {
			response = candidateResponse
			break
		}
		lastErr = err
		if !strings.Contains(err.Error(), "HTTP 404") {
			break
		}
	}
	if response == nil {
		return nil, lastErr
	}
	if code := responseCode(response); code != 0 {
		return nil, fmt.Errorf("zalo: getfriends error %d: %s", code, responseMessage(response))
	}
	items := responseItems(responseData(response), "friends", "data")
	profileIDs := make([]string, 0, len(items))
	for _, item := range items {
		if boolValue(item["isGroup"]) || boolValue(item["is_group"]) || firstString(item, "groupId") != "" {
			continue
		}
		if id := firstString(item, "userId", "uid", "id", "friendId", "globalId"); id != "" {
			profileIDs = append(profileIDs, id)
		}
	}
	// The friend list carries names but not a reliable avatar for every sender.
	// Resolve all returned users in one profile request before building chats.
	_ = s.loadFriendProfiles(ctx, profileIDs)
	chats := make([]RemoteChat, 0, len(items))
	for _, item := range items {
		id := firstString(item, "userId", "uid", "id", "friendId", "globalId", "groupId")
		if id == "" {
			continue
		}
		name := firstString(item, "displayName", "zaloName", "display_name", "name")
		s.mu.RLock()
		if profile, ok := s.profiles[id]; ok {
			if profile.DisplayName != "" {
				name = profile.DisplayName
			} else if profile.ZaloName != "" {
				name = profile.ZaloName
			}
		}
		s.mu.RUnlock()
		isGroup := boolValue(item["isGroup"]) || boolValue(item["is_group"]) || firstString(item, "groupId") != ""
		kind := ChatKindDM
		if isGroup {
			kind = ChatKindGroup
		}
		member := RemoteUser{ID: id, DisplayName: name, AvatarURL: s.userAvatarURL(id)}
		s.mu.Lock()
		s.users[id] = member
		s.mu.Unlock()
		members := []RemoteUser{member}
		if self.UserID != "" {
			members = append(members, RemoteUser{ID: self.UserID, DisplayName: self.DisplayName, AvatarURL: s.userAvatarURL(self.UserID)})
		}
		chats = append(chats, RemoteChat{ID: id, Title: name, Kind: kind, Members: members})
	}
	// Cache the seed list. Recent messages are account-wide, and refreshing
	// all friends and their profiles before every poll can stall delivery.
	ids := make([]string, 0, maxLastMsgsThreads)
	for _, chat := range chats {
		if chat.Kind == ChatKindDM && len(ids) < maxLastMsgsThreads {
			ids = append(ids, chat.ID)
		}
	}
	s.mu.Lock()
	s.pollThreads = ids
	s.mu.Unlock()
	return chats, nil
}

func (s *liveSession) loadFriendProfiles(ctx context.Context, userIDs []string) error {
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.Profile, defaultProfileServiceHost)
	selfID := s.account.UserID
	imei := s.meta.IMEI
	s.mu.RUnlock()
	seen := make(map[string]struct{}, len(userIDs))
	ids := make([]string, 0, len(userIDs))
	for _, userID := range userIDs {
		if userID == "0" {
			userID = selfID
		}
		userID = strings.TrimSpace(userID)
		if userID == "" || userID == "0" {
			continue
		}
		if _, ok := seen[userID]; ok {
			continue
		}
		seen[userID] = struct{}{}
		ids = append(ids, userID)
	}
	if len(ids) == 0 {
		return nil
	}
	pversionMap := make([]string, 0, len(ids))
	for _, userID := range ids {
		pversionMap = append(pversionMap, userID+"_0")
	}
	payload := zalolib.FriendProfilesRequest{
		PhonebookVersion:  0,
		FriendPVersionMap: pversionMap,
		AvatarSize:        240,
		Language:          "vi",
		ShowOnlineStatus:  1,
		IMEI:              imei,
	}
	response, err := s.encryptedRequest(ctx, "POST", host, "/api/social/friend/getprofiles/v2", payload)
	if err != nil {
		return err
	}
	if code := responseCode(response); code != 0 {
		return fmt.Errorf("zalo: friend profiles error %d: %s", code, responseMessage(response))
	}
	profiles := zalolib.ParseProfiles(response)
	s.mu.Lock()
	if s.profiles == nil {
		s.profiles = make(map[string]zalolib.Profile)
	}
	if s.avatarURLs == nil {
		s.avatarURLs = make(map[string]string)
	}
	if s.users == nil {
		s.users = make(map[string]RemoteUser)
	}
	for userID, profile := range profiles {
		if profile.AvatarURL == "" {
			profile.AvatarURL = profile.Avatar
		}
		s.profiles[userID] = profile
		if profile.AvatarURL != "" {
			s.avatarURLs[userID] = profile.AvatarURL
		}
		user := s.users[userID]
		user.ID = userID
		if profile.DisplayName != "" {
			user.DisplayName = profile.DisplayName
		} else if profile.ZaloName != "" {
			user.DisplayName = profile.ZaloName
		}
		if profile.AvatarURL != "" {
			user.AvatarURL = profile.AvatarURL
		}
		s.users[userID] = user
	}
	if s.profileMisses == nil {
		s.profileMisses = make(map[string]time.Time)
	}
	for _, id := range ids {
		if _, known := s.users[id]; known {
			delete(s.profileMisses, id)
		} else {
			s.profileMisses[id] = time.Now()
		}
	}
	s.mu.Unlock()
	return nil
}

const (
	profileBatchSize = 50
	profileMissTTL   = 10 * time.Minute
)

func (s *liveSession) profileMissedRecently(userID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	at, ok := s.profileMisses[userID]
	return ok && time.Since(at) < profileMissTTL
}

// LoadUsers fetches unknown profiles together. Importing a group otherwise
// asks for its members one at a time, and Zalo answers with error 221 (too
// many requests), which leaves them without names.
func (s *liveSession) LoadUsers(ctx context.Context, userIDs []string) error {
	var missing []string
	s.mu.RLock()
	for _, id := range userIDs {
		at, missed := s.profileMisses[id]
		if _, known := s.users[id]; !known && (!missed || time.Since(at) >= profileMissTTL) {
			missing = append(missing, id)
		}
	}
	s.mu.RUnlock()
	for batch := range slices.Chunk(missing, profileBatchSize) {
		if err := s.loadFriendProfiles(ctx, batch); err != nil {
			return err
		}
	}
	return nil
}

func (s *liveSession) userAvatarURL(userID string) string {
	return s.AvatarURL(userID)
}

func (s *liveSession) GetChat(ctx context.Context, chatID string) (RemoteChat, error) {
	var chats []RemoteChat
	var err error
	if zalolib.IsGroupConversationID(chatID) {
		chats, err = s.ListGroups(ctx)
	} else {
		chats, err = s.ListChats(ctx)
	}
	if err != nil {
		return RemoteChat{}, err
	}
	for _, chat := range chats {
		if chat.ID == chatID {
			return chat, nil
		}
	}
	return RemoteChat{}, fmt.Errorf("zalo: chat %s not found", chatID)
}

func (s *liveSession) GetUser(ctx context.Context, userID string) (RemoteUser, error) {
	if userID == "0" {
		s.mu.RLock()
		userID = s.account.UserID
		s.mu.RUnlock()
	}
	s.mu.RLock()
	user, ok := s.users[userID]
	s.mu.RUnlock()
	if !ok && s.profileMissedRecently(userID) {
		return RemoteUser{}, fmt.Errorf("%w: %s", errUserNotFound, userID)
	}
	if !ok {
		if err := s.loadFriendProfiles(ctx, []string{userID}); err != nil {
			return RemoteUser{}, err
		}
		s.mu.RLock()
		user, ok = s.users[userID]
		s.mu.RUnlock()
	}
	if ok {
		return user, nil
	}
	chats, err := s.ListChats(ctx)
	if err != nil {
		return RemoteUser{}, err
	}
	for _, chat := range chats {
		for _, member := range chat.Members {
			if member.ID == userID {
				return member, nil
			}
		}
	}
	return RemoteUser{}, fmt.Errorf("%w: %s", errUserNotFound, userID)
}

func (s *liveSession) SendText(ctx context.Context, chatID, text string) (RemoteMessage, error) {
	return s.sendTextID(ctx, chatID, text, nextClientID())
}

func (s *liveSession) sendTextID(ctx context.Context, chatID, text, clientID string) (RemoteMessage, error) {
	return s.sendRichTextID(ctx, chatID, text, clientID, nil, nil)
}

func (s *liveSession) sendRichTextID(ctx context.Context, chatID, text, clientID string, quote *outgoingQuote, mentions []zalolib.Mention) (RemoteMessage, error) {
	if strings.TrimSpace(chatID) == "" || strings.TrimSpace(text) == "" {
		return RemoteMessage{}, errors.New("zalo: chat id and text are required")
	}
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.Chat, transport.SMSStaleHost)
	path := "/api/message/sms"
	payload := map[string]any{"toid": chatID, "message": text, "clientId": json.Number(clientID), "imei": s.meta.IMEI}
	if zalolib.IsGroupConversationID(chatID) {
		host = firstOr(s.meta.ServiceMap.Group, "")
		if host == "" {
			s.mu.RUnlock()
			return RemoteMessage{}, errors.New("zalo: group service unavailable")
		}
		path = "/api/group/sendmsg"
		delete(payload, "toid")
		payload["grid"] = strings.TrimPrefix(chatID, "g")
		payload["visibility"] = 0
	}
	if quote != nil {
		path = quote.apply(payload, zalolib.IsGroupConversationID(chatID))
	}
	if len(mentions) > 0 && zalolib.IsGroupConversationID(chatID) {
		payload["mentionInfo"] = encodeMentions(mentions)
		if quote == nil {
			path = mentionRequest(payload)
		}
	}
	self := s.account.UserID
	s.mu.RUnlock()
	response, err := s.encryptedRequest(ctx, "POST", host, path, payload)
	if err != nil {
		return RemoteMessage{}, err
	}
	data := responseData(response)
	id := firstString(data, "msgId", "globalMsgId", "id")
	if nested, ok := data["msg"].(map[string]any); ok && id == "" {
		id = firstString(nested, "msgId", "globalMsgId", "id")
	}
	// The same rule as for attachments: 1 and an answer with an ID are unclear.
	if code := responseCode(response); code != 0 {
		if code != 1 && id == "" {
			return RemoteMessage{}, sendRefused{code}
		}
		return RemoteMessage{}, fmt.Errorf("zalo: unclear send error %d", code)
	}
	if !validOpaqueID(id) || id == "0" || id == "-1" {
		return RemoteMessage{}, errors.New("zalo: send response has no message id")
	}
	return RemoteMessage{ChatID: chatID, ID: id, SenderID: self, Text: text, TimestampUnixMillis: time.Now().UnixMilli()}, nil
}

// maxLastMsgsThreads matches the desktop client's batch size for the
// threadIdLocalMsgId cursor.
const maxLastMsgsThreads = 25

// ListMessages returns the recent messages that belong to chatID. The
// get-last-msgs endpoint returns the account's latest messages across all
// chats, so results are filtered by each message's own participants.
func (s *liveSession) ListMessages(ctx context.Context, chatID string, limit int) ([]RemoteMessage, error) {
	if limit <= 0 {
		limit = 20
	}
	all, err := s.lastMessages(ctx, []string{chatID})
	if err != nil {
		return nil, err
	}
	out := make([]RemoteMessage, 0, len(all))
	for _, msg := range all {
		if msg.ChatID == chatID {
			out = append(out, msg)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// lastMessages fetches the account's recent direct messages. Every returned
// message is routed by its uidFrom/idTo pair, never by the requested thread:
// the server does not scope its answer to the cursor. Messages whose chat
// cannot be determined are dropped rather than guessed.
func (s *liveSession) lastMessages(ctx context.Context, chatIDs []string) ([]RemoteMessage, error) {
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.Conversation, "https://tt-convers-wpa.chat.zalo.me")
	imei := s.meta.IMEI
	selfID := s.account.UserID
	s.mu.RUnlock()
	if len(chatIDs) > maxLastMsgsThreads {
		chatIDs = chatIDs[:maxLastMsgsThreads]
	}
	cursor := make(map[string]string, len(chatIDs))
	for _, chatID := range chatIDs {
		cursor[chatID+"_0"] = "1"
	}
	cursorRaw, _ := json.Marshal(cursor)
	payload := map[string]any{"threadIdLocalMsgId": string(cursorRaw), "imei": imei}
	response, err := s.encryptedRequest(ctx, "GET", host, "/api/preloadconvers/get-last-msgs", payload)
	if err != nil {
		return nil, err
	}
	if code := responseCode(response); code != 0 {
		return nil, fmt.Errorf("zalo: get-last-msgs error %d: %s", code, responseMessage(response))
	}
	// Direct messages only: groupMsgs need group portals, which are unsupported.
	items := responseItems(responseData(response), "msgs", "messages")
	out := make([]RemoteMessage, 0, len(items))
	senderIDs := make([]string, 0, len(items))
	for _, item := range items {
		id := firstString(item, "msgId", "globalMsgId", "cliMsgId", "id")
		text := messageText(item)
		if id == "" || text == "" {
			continue
		}
		fromID := rawID(item, "uidFrom", "fromUid", "senderId", "ownerId", "fromid")
		toID := rawID(item, "idTo", "toUid", "receiverId", "toid")
		chatID, senderID, ok := routeDirectMessage(selfID, fromID, toID)
		if !ok {
			continue
		}
		ts := number(item["ts"])
		if ts == 0 {
			ts = number(item["timestamp"])
		}
		if ts == 0 {
			ts = number(item["time"])
		}
		if ts > 0 && ts < 100000000000 {
			ts *= 1000
		}
		if ts == 0 {
			ts = time.Now().UnixMilli()
		}
		senderIDs = append(senderIDs, senderID)
		out = append(out, RemoteMessage{ChatID: chatID, ID: id, SenderID: senderID, Text: text, TimestampUnixMillis: ts})
	}
	_ = s.loadFriendProfiles(ctx, senderIDs)
	return out, nil
}

// rawID returns the first present id field as a string, keeping the literal
// "0" that Zalo uses for the logged-in user.
func rawID(item map[string]any, keys ...string) string {
	for _, key := range keys {
		switch value := item[key].(type) {
		case string:
			if value = strings.TrimSpace(value); value != "" {
				return value
			}
		case float64:
			return strconv.FormatInt(int64(value), 10)
		case json.Number:
			return value.String()
		}
	}
	return ""
}

// routeDirectMessage maps a DM's participants to (chat, sender). Zalo writes
// "0" for the logged-in user; the real UIN is accepted as well.
func routeDirectMessage(selfID, fromID, toID string) (chatID, senderID string, ok bool) {
	isSelf := func(id string) bool { return id == "0" || (selfID != "" && id == selfID) }
	switch {
	case fromID == "" || toID == "":
		return "", "", false
	case isSelf(fromID) && !isSelf(toID):
		return toID, selfID, selfID != ""
	case isSelf(toID) && !isSelf(fromID):
		return fromID, fromID, true
	default:
		return "", "", false
	}
}

func messageText(item map[string]any) string {
	for _, key := range []string{"message", "msg", "text", "content"} {
		if text := firstString(item, key); text != "" {
			return text
		}
		if nested, ok := item[key].(map[string]any); ok {
			if text := firstString(nested, "text", "content", "message"); text != "" {
				return text
			}
		}
	}
	return ""
}

func (s *liveSession) Logout(context.Context) error { return nil }

func (s *liveSession) Poll(ctx context.Context) ([]RemoteMessage, error) {
	if s.UsesLongPolling() {
		return s.pollLong(ctx)
	}
	chats, err := s.ListChats(ctx)
	if err != nil {
		return nil, err
	}
	chatIDs := make([]string, 0, maxLastMsgsThreads)
	for _, chat := range chats {
		if chat.Kind == ChatKindDM && len(chatIDs) < maxLastMsgsThreads {
			chatIDs = append(chatIDs, chat.ID)
		}
	}
	return s.lastMessages(ctx, chatIDs)
}

func (s *liveSession) UsesLongPolling() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.meta.ServiceMap.LPChat) > 0
}

func (s *liveSession) pollLong(ctx context.Context) ([]RemoteMessage, error) {
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.LPChat, transport.DefaultLPChat)
	secret := append([]byte(nil), s.secret...)
	state := s.pollState.clone()
	selfID := s.account.UserID
	s.mu.RUnlock()
	if state.LastActionID == "" {
		state = newLongPollState()
	}
	query := url.Values{}
	query.Set("zpw_ver", transport.LPZPWVer)
	query.Set("zpw_type", transport.ZPWType)
	query.Set("params", state.encode())
	query.Set("ts", strconv.FormatInt(time.Now().Unix(), 10))
	pollCtx, cancel := context.WithTimeout(ctx, longPollTimeout)
	defer cancel()
	response, err := s.request(pollCtx, "GET", strings.TrimRight(host, "/")+"/?"+query.Encode(), nil, secret)
	if err != nil {
		if errors.Is(pollCtx.Err(), context.DeadlineExceeded) {
			return nil, nil
		}
		return nil, err
	}
	if code := responseCode(response); code != 0 {
		return nil, fmt.Errorf("zalo: long-poll error %d: %s", code, responseMessage(response))
	}
	state.update(response)
	s.mu.Lock()
	s.pollState = state
	s.mu.Unlock()
	return remoteMessagesFromItems(messageItems(responseData(response)), selfID), nil
}

func messageItems(data map[string]any) []map[string]any {
	if items := responseItems(data, "msgs", "messages"); len(items) > 0 {
		return items
	}
	var out []map[string]any
	var walk func(any)
	walk = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			if firstString(value, "msgId", "globalMsgId", "cliMsgId", "id") != "" && rawID(value, "uidFrom", "fromUid", "senderId", "ownerId", "fromid") != "" && rawID(value, "idTo", "toUid", "receiverId", "toid") != "" {
				out = append(out, value)
				return
			}
			for _, child := range value {
				walk(child)
			}
		case []any:
			for _, child := range value {
				walk(child)
			}
		}
	}
	walk(data)
	return out
}

func remoteMessagesFromItems(items []map[string]any, selfID string) []RemoteMessage {
	out := make([]RemoteMessage, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		id := firstString(item, "msgId", "globalMsgId", "cliMsgId", "id")
		text := messageText(item)
		if id == "" || text == "" {
			continue
		}
		fromID := rawID(item, "uidFrom", "fromUid", "senderId", "ownerId", "fromid")
		toID := rawID(item, "idTo", "toUid", "receiverId", "toid")
		chatID, senderID, ok := routeDirectMessage(selfID, fromID, toID)
		if !ok {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ts := number(item["ts"])
		if ts == 0 {
			ts = number(item["timestamp"])
		}
		if ts == 0 {
			ts = number(item["time"])
		}
		if ts > 0 && ts < 100000000000 {
			ts *= 1000
		}
		if ts == 0 {
			ts = time.Now().UnixMilli()
		}
		out = append(out, RemoteMessage{ChatID: chatID, ID: id, SenderID: senderID, Text: text, TimestampUnixMillis: ts})
	}
	return out
}

func serviceMapFrom(data map[string]any) ServiceMap {
	result := ServiceMap{
		Chat: []string{"https://tt-chat3-wpa.chat.zalo.me"}, Friend: []string{defaultFriendServiceHost}, Conversation: []string{"https://tt-convers-wpa.chat.zalo.me"}, Profile: []string{defaultProfileServiceHost}, Group: []string{"https://tt-group-wpa.chat.zalo.me"}, LPChat: []string{transport.DefaultLPChat},
		File: []string{"https://tt-files-wpa.chat.zalo.me"}, Sticker: []string{"https://tt-sticker-wpa.chat.zalo.me"}, Label: []string{"https://label-wpa.chat.zalo.me"}, VoiceCall: []string{"https://voicecall-wpa.chat.zalo.me"}, ZWID: []string{"https://zwid.api.zalo.me"}, SyncAction: []string{"https://syncaction-wpa.chat.zalo.me"}, Auth: []string{transport.AuthHost}, WPAChat: []string{transport.WPAChatHost}, WS: transport.DefaultWebsocketHosts(),
	}
	mapValue, ok := data["zpw_service_map_v3"].(map[string]any)
	if !ok {
		mapValue, _ = data["zpw_service_map_new"].(map[string]any)
	}
	if mapValue == nil {
		if values := stringSlice(data["zpw_chts_new"]); len(values) > 0 {
			result.LPChat = values
		}
		return result
	}
	set := func(dst *[]string, key string) {
		for _, value := range stringSlice(mapValue[key]) {
			if !containsString(*dst, value) {
				*dst = append(*dst, value)
			}
		}
	}
	set(&result.Chat, "chat")
	set(&result.Friend, "friend")
	set(&result.Conversation, "conversation")
	set(&result.Profile, "profile")
	set(&result.Group, "group")
	set(&result.File, "file")
	set(&result.Sticker, "sticker")
	set(&result.Label, "label")
	set(&result.VoiceCall, "voice_call")
	set(&result.CloudMessage, "group_cloud_message")
	// Don't let an unknown host for polls or pins invalidate the whole session.
	set(&result.GroupPoll, "group_poll")
	if validateServiceURLs(result.GroupPoll, false) != nil {
		result.GroupPoll = nil
	}
	set(&result.GroupBoard, "group_board")
	if validateServiceURLs(result.GroupBoard, false) != nil {
		result.GroupBoard = nil
	}
	set(&result.ZWID, "zwid")
	set(&result.SyncAction, "sync_action")
	set(&result.Reaction, "reaction")
	if values := stringSlice(data["zpw_chts_new"]); len(values) > 0 {
		result.LPChat = values
	}
	if !containsString(result.Friend, defaultProfileServiceHost) {
		result.Friend = append(result.Friend, defaultProfileServiceHost)
	}
	// zpw_chts_new is the long-poll/websocket service, not the REST chat
	// endpoint. Keep result.Chat sourced from the service map's chat key.
	if values := stringSlice(data["zpw_ws"]); len(values) > 0 {
		result.WS = values
	}
	return result
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func responseItems(data map[string]any, keys ...string) []map[string]any {
	for _, key := range keys {
		if value, ok := data[key]; ok {
			if items := mapSlice(value); len(items) > 0 {
				return items
			}
		}
	}
	if len(data) > 0 {
		if items := mapSlice(data); len(items) > 0 {
			return items
		}
	}
	return nil
}

func mapSlice(value any) []map[string]any {
	array, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(array))
	for _, item := range array {
		if object, ok := item.(map[string]any); ok {
			out = append(out, object)
		}
	}
	return out
}

func stringSlice(value any) []string {
	switch value := value.(type) {
	case string:
		value = strings.TrimRight(value, "/")
		if value == "" {
			return nil
		}
		return []string{value}
	case []string:
		out := make([]string, 0, len(value))
		for _, item := range value {
			if item = strings.TrimRight(item, "/"); item != "" {
				out = append(out, item)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			if text, ok := item.(string); ok && text != "" {
				out = append(out, strings.TrimRight(text, "/"))
			}
		}
		return out
	default:
		return nil
	}
}

func mapKeys(value map[string]any) []string {
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func firstString(object map[string]any, keys ...string) string {
	for _, key := range keys {
		switch value := object[key].(type) {
		case string:
			if strings.TrimSpace(value) != "" {
				return value
			}
		case float64:
			if value != 0 {
				return strconv.FormatInt(int64(value), 10)
			}
		case json.Number:
			if value.String() != "0" {
				return value.String()
			}
		}
	}
	return ""
}

func number(value any) int64 {
	switch value := value.(type) {
	case float64:
		return int64(value)
	case int64:
		return value
	case json.Number:
		v, _ := value.Int64()
		return v
	case string:
		v, _ := strconv.ParseInt(value, 10, 64)
		return v
	default:
		return 0
	}
}

func boolValue(value any) bool {
	switch value := value.(type) {
	case bool:
		return value
	case float64:
		return value != 0
	case string:
		return value == "1" || strings.EqualFold(value, "true")
	default:
		return false
	}
}

func firstOr(values []string, fallback string) string {
	if len(values) > 0 && values[0] != "" {
		return values[0]
	}
	return fallback
}
