// mautrix-zalo - A Matrix-Zalo puppeting bridge.
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

const zaloUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) ZaloPC/26.12.10 Chrome/122.0.0.0 Electron/29.0.0 Safari/537.36"

const (
	defaultFriendServiceHost  = "https://tt-friend-wpa.chat.zalo.me"
	defaultProfileServiceHost = "https://tt-profile-wpa.chat.zalo.me"
)

type liveDoFunc func(context.Context, netpolicy.Request) (netpolicy.Response, error)

// liveSession is the smallest useful Zalo PC client: it bootstraps a cookie
// into a full session, lists direct chats, sends text, and polls recent
// messages. It deliberately does not implement groups, media, or the binary
// sync-v2 worker until those wire contracts are needed by the bridge.
type liveSession struct {
	mu           sync.RWMutex
	do           liveDoFunc
	cookies      map[string]string
	meta         SessionMetadata
	account      RemoteAccount
	secret       []byte
	users        map[string]RemoteUser
	imei         string
	computerName string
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
	return openLiveSession(ctx, map[string]string{SessionCookieName: sek}, imei, computerName)
}

// OpenLiveSessionWithDevice is used by QR login before metadata exists.
func OpenLiveSessionWithDevice(ctx context.Context, cookies map[string]string, imei, computerName string) (Session, error) {
	return openLiveSession(ctx, cookies, imei, computerName)
}

func openLiveSession(ctx context.Context, cookies map[string]string, imei, computerName string) (Session, error) {
	sek := strings.TrimSpace(cookies[SessionCookieName])
	if sek == "" {
		return nil, fmt.Errorf("zalo: missing %s", SessionCookieName)
	}
	s := &liveSession{
		do:           netpolicy.Policy{AllowZalo: true}.Do,
		cookies:      cloneCookies(cookies),
		users:        make(map[string]RemoteUser),
		imei:         imei,
		computerName: computerName,
	}
	if err := s.bootstrap(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func newLiveSession(do liveDoFunc, cookies map[string]string) *liveSession {
	imei, _ := newIMEI()
	return &liveSession{do: do, cookies: cloneCookies(cookies), users: make(map[string]RemoteUser), imei: imei, computerName: "DESKTOP"}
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
	name := firstString(data, "display_name", "displayName", "zaloName", "name")
	if account, ok := data["account"].(map[string]any); ok && name == "" {
		name = firstString(account, "display_name", "displayName", "zaloName", "name")
	}
	s.mu.Lock()
	s.meta = meta
	s.secret = append([]byte(nil), secret...)
	s.account = RemoteAccount{UserID: uid, DisplayName: name}
	s.mu.Unlock()
	return nil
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
	var body []byte
	headers := map[string]string{
		"User-Agent": zaloUserAgent,
		"Origin":     "https://chat.zalo.me",
		"Referer":    "https://chat.zalo.me/",
		"Accept":     "application/json, text/plain, */*",
	}
	if sek := s.cookies[SessionCookieName]; sek != "" {
		headers["Cookie"] = SessionCookieName + "=" + sek
		headers[SessionCookieName] = sek
	}
	if form != nil {
		body = []byte(form.Encode())
		headers["Content-Type"] = "application/x-www-form-urlencoded; charset=UTF-8"
	}
	resp, err := s.do(ctx, netpolicy.Request{Method: method, URL: rawURL, Headers: headers, Body: body})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("zalo: HTTP %d from %s", resp.StatusCode, rawURL)
	}
	return decodeEnvelope(resp.Body, decryptKey)
}

func decodeEnvelope(raw []byte, decryptKey []byte) (map[string]any, error) {
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		if len(decryptKey) == 0 {
			return nil, fmt.Errorf("zalo: invalid JSON response: %w", err)
		}
		plain, decErr := zalolib.DecodeAES(decryptKey, strings.TrimSpace(string(raw)))
		if decErr != nil {
			return nil, fmt.Errorf("zalo: decode response: %w", err)
		}
		if json.Unmarshal([]byte(plain), &envelope) != nil {
			return nil, errors.New("zalo: decrypted response is not JSON")
		}
	}
	if value, ok := envelope["data"].(string); ok && value != "" && len(decryptKey) > 0 {
		if plain, err := zalolib.DecodeAES(decryptKey, value); err == nil {
			var inner map[string]any
			if json.Unmarshal([]byte(plain), &inner) == nil {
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

func (s *liveSession) encryptedRequest(ctx context.Context, method, host, path string, payload map[string]any) (map[string]any, error) {
	s.mu.RLock()
	secret := append([]byte(nil), s.secret...)
	s.mu.RUnlock()
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	encoded, err := zalolib.EncodeAES(secret, string(raw))
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	query.Set("zpw_ver", transport.ZPWVer)
	query.Set("zpw_type", transport.ZPWType)
	if method == "GET" {
		query.Set("params", encoded)
		return s.request(ctx, method, strings.TrimRight(host, "/")+path+"?"+query.Encode(), nil, secret)
	}
	form := url.Values{"params": []string{encoded}}
	return s.request(ctx, method, strings.TrimRight(host, "/")+path+"?"+query.Encode(), form, secret)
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
	chats := make([]RemoteChat, 0, len(items))
	for _, item := range items {
		id := firstString(item, "userId", "uid", "id", "friendId", "globalId", "groupId")
		if id == "" {
			continue
		}
		name := firstString(item, "displayName", "zaloName", "display_name", "name")
		isGroup := boolValue(item["isGroup"]) || boolValue(item["is_group"]) || firstString(item, "groupId") != ""
		kind := ChatKindDM
		if isGroup {
			kind = ChatKindGroup
		}
		member := RemoteUser{ID: id, DisplayName: name}
		s.mu.Lock()
		s.users[id] = member
		s.mu.Unlock()
		members := []RemoteUser{member}
		if self.UserID != "" {
			members = append(members, RemoteUser{ID: self.UserID, DisplayName: self.DisplayName})
		}
		chats = append(chats, RemoteChat{ID: id, Title: name, Kind: kind, Members: members})
	}
	return chats, nil
}

func (s *liveSession) GetChat(ctx context.Context, chatID string) (RemoteChat, error) {
	chats, err := s.ListChats(ctx)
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
	s.mu.RLock()
	user, ok := s.users[userID]
	s.mu.RUnlock()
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
	return RemoteUser{}, fmt.Errorf("zalo: user %s not found", userID)
}

func (s *liveSession) SendText(ctx context.Context, chatID, text string) (RemoteMessage, error) {
	if strings.TrimSpace(chatID) == "" || strings.TrimSpace(text) == "" {
		return RemoteMessage{}, errors.New("zalo: chat id and text are required")
	}
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.Chat, transport.SMSStaleHost)
	payload := map[string]any{"toid": chatID, "message": text, "clientId": uint64(time.Now().UnixMilli()), "imei": s.meta.IMEI}
	self := s.account.UserID
	s.mu.RUnlock()
	response, err := s.encryptedRequest(ctx, "POST", host, "/api/message/sms", payload)
	if err != nil {
		return RemoteMessage{}, err
	}
	if code := responseCode(response); code != 0 {
		return RemoteMessage{}, fmt.Errorf("zalo: send error %d: %s", code, responseMessage(response))
	}
	data := responseData(response)
	id := firstString(data, "msgId", "globalMsgId", "cliMsgId", "id")
	if nested, ok := data["msg"].(map[string]any); ok && id == "" {
		id = firstString(nested, "msgId", "globalMsgId", "cliMsgId", "id")
	}
	if id == "" {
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
		out = append(out, RemoteMessage{ChatID: chatID, ID: id, SenderID: senderID, Text: text, TimestampUnixMillis: ts})
	}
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

func (s *liveSession) MarkRead(context.Context, string, string) error {
	return ErrNotImplemented
}

func (s *liveSession) Logout(context.Context) error { return nil }

func (s *liveSession) Poll(ctx context.Context) ([]RemoteMessage, error) {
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

func serviceMapFrom(data map[string]any) ServiceMap {
	result := ServiceMap{
		Chat: []string{"https://tt-chat3-wpa.chat.zalo.me"}, Friend: []string{defaultFriendServiceHost}, Conversation: []string{"https://tt-convers-wpa.chat.zalo.me"}, Profile: []string{defaultProfileServiceHost}, Group: []string{"https://tt-group-wpa.chat.zalo.me"},
		File: []string{"https://tt-files-wpa.chat.zalo.me"}, Sticker: []string{"https://tt-sticker-wpa.chat.zalo.me"}, Label: []string{"https://label-wpa.chat.zalo.me"}, VoiceCall: []string{"https://voicecall-wpa.chat.zalo.me"}, ZWID: []string{"https://zwid.api.zalo.me"}, SyncAction: []string{"https://syncaction-wpa.chat.zalo.me"}, Auth: []string{transport.AuthHost}, WPAChat: []string{transport.WPAChatHost}, WS: transport.DefaultWebsocketHosts(),
	}
	mapValue, ok := data["zpw_service_map_v3"].(map[string]any)
	if !ok {
		mapValue, _ = data["zpw_service_map_new"].(map[string]any)
	}
	if mapValue == nil {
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
	set(&result.ZWID, "zwid")
	set(&result.SyncAction, "sync_action")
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
