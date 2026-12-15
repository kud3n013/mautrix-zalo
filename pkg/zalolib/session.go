package zalolib

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"
)

// SessionVersion is the only login-record version validRecord accepts.
const SessionVersion = 1

// JSONString is an id the desktop treats as truthy and later stringifies.
// A JSON number is kept on marshal so the original token type survives a
// round trip. Fractional numbers and exponents are rejected.
type JSONString struct {
	raw string
	val string
	ok  bool
}

// NewJSONString builds a string-typed id. An empty string is not truthy.
func NewJSONString(s string) JSONString {
	raw, err := json.Marshal(s)
	if err != nil {
		return JSONString{}
	}
	return JSONString{raw: string(raw), val: s, ok: s != ""}
}

func (j JSONString) String() string { return j.val }

// Truthy reports the JavaScript truthiness of the original token.
// Numeric 0 is not truthy. The string "0" is truthy.
func (j JSONString) Truthy() bool {
	if j.val == "" {
		return false
	}
	if j.raw == "" {
		return true
	}
	return j.ok
}

func (j JSONString) MarshalJSON() ([]byte, error) {
	if j.raw != "" {
		return []byte(j.raw), nil
	}
	return json.Marshal(j.val)
}

func (j *JSONString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*j = JSONString{}
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return invalidf("id string: %v", err)
		}
		*j = JSONString{raw: string(b), val: s, ok: s != ""}
		return nil
	}
	i, ok := jsonInteger(b)
	if !ok {
		return invalidf("id must be a string or integer")
	}
	canon := strconv.FormatInt(i, 10)
	literal := string(bytes.TrimSpace(b))
	if literal != canon {
		return invalidf("id %s is not a canonical integer", literal)
	}
	*j = JSONString{raw: literal, val: canon, ok: i != 0}
	return nil
}

func (j JSONString) clone() JSONString {
	return j
}

// LoginSettings holds the settings object. Features is the raw JSON value
// because validRecord only checks that it is truthy. Known flags are read
// with helpers; unknown flags are preserved inside this blob and are not
// interpreted.
type LoginSettings struct {
	Features json.RawMessage `json:"features"`
}

// LoginConfig is info.config. UID is required. CurrentTime is the server
// clock in seconds; it is absent until the desktop has seen it.
type LoginConfig struct {
	UID         JSONString    `json:"uid"`
	CurrentTime *float64      `json:"current_time,omitempty"`
	Settings    LoginSettings `json:"settings"`
}

// LoginInfo is the info object cached after a live login. DecryptKey is
// required and secret. This package does not use it to open a database;
// db-cross-v4 never reads this field.
type LoginInfo struct {
	Config           LoginConfig `json:"config"`
	UIN              JSONString  `json:"UIN"`
	DecryptKey       string      `json:"decryptKey"`
	RequestStartTime *int64      `json:"requestStartTime,omitempty"`
}

// SessionRecord is the version-1 object validRecord accepts:
//
//	{ version, clientId, info: { config: { uid, settings: { features } }, UIN, decryptKey } }
//
// requestStartTime and current_time are not required by validRecord. They are
// required by RebaseServerClock, which is the offline clock adjustment in
// renderer.ts fetchLoginInfo.
type SessionRecord struct {
	Version  int       `json:"version"`
	ClientID string    `json:"clientId"`
	Info     LoginInfo `json:"info"`
}

// Validate applies validRecord. Features may be any truthy JSON value. An
// empty object and an empty array are truthy. null, false, 0, and "" are not.
// clientId must be a non-empty string. Numeric 0 is not a valid uid or UIN.
func (r SessionRecord) Validate() error {
	if r.Version != SessionVersion {
		return invalidf("version %d", r.Version)
	}
	if r.ClientID == "" {
		return invalidf("clientId is empty")
	}
	if !r.Info.Config.UID.Truthy() {
		return invalidf("config.uid is empty")
	}
	if !r.Info.Config.Settings.truthyFeatures() {
		return invalidf("config.settings.features is missing or not truthy")
	}
	if !r.Info.UIN.Truthy() {
		return invalidf("UIN is empty")
	}
	if r.Info.DecryptKey == "" {
		return invalidf("decryptKey is empty")
	}
	return nil
}

func (s LoginSettings) truthyFeatures() bool {
	if len(bytes.TrimSpace(s.Features)) == 0 {
		return false
	}
	if !json.Valid(s.Features) {
		return false
	}
	return !jsonFalsy(s.Features)
}

// ChatSocketEnabled reads features.socket.enable_chat_socket when that path
// is a JSON bool. The second result is false when the flag is absent or not
// a bool. The desktop patch forces this flag on because Sync V2 frames travel
// only on the chat socket; this package does not open that socket.
func (r SessionRecord) ChatSocketEnabled() (enabled bool, known bool) {
	var probe struct {
		Socket *struct {
			Enable *bool `json:"enable_chat_socket"`
		} `json:"socket"`
	}
	if err := json.Unmarshal(r.Info.Config.Settings.Features, &probe); err != nil {
		return false, false
	}
	if probe.Socket == nil || probe.Socket.Enable == nil {
		return false, false
	}
	return *probe.Socket.Enable, true
}

// Matches is the renderer.ts cache check: version 1, the same clientId, a
// non-empty user id, and String(config.uid) === String(userId).
func (r SessionRecord) Matches(clientID, userID string) bool {
	if r.Version != SessionVersion || clientID == "" || userID == "" || r.ClientID != clientID {
		return false
	}
	return r.Info.Config.UID.String() == userID
}

// MatchesUser compares String(config.uid) to the bridge account id.
func (r SessionRecord) MatchesUser(userID string) bool {
	return userID != "" && r.Info.Config.UID.String() == userID
}

// Clone copies pointer and raw-JSON fields so later edits do not alias.
func (r SessionRecord) Clone() SessionRecord {
	out := r
	out.Info.Config.UID = r.Info.Config.UID.clone()
	out.Info.UIN = r.Info.UIN.clone()
	if r.Info.Config.CurrentTime != nil {
		v := *r.Info.Config.CurrentTime
		out.Info.Config.CurrentTime = &v
	}
	if r.Info.RequestStartTime != nil {
		v := *r.Info.RequestStartTime
		out.Info.RequestStartTime = &v
	}
	if r.Info.Config.Settings.Features != nil {
		out.Info.Config.Settings.Features = append(json.RawMessage(nil), r.Info.Config.Settings.Features...)
	}
	return out
}

// RebaseServerClock applies the offline adjustment from renderer.ts:
//
//	current_time += (now - requestStartTime) / 1000
//	requestStartTime = now
//
// now and requestStartTime are milliseconds, matching Date.now. current_time
// is seconds. The stored record is not modified; the desktop leaves the file
// untouched and only adjusts the in-memory copy. Both clock fields must
// already be present. This does not invent history.
func (r SessionRecord) RebaseServerClock(now time.Time) (SessionRecord, error) {
	if err := r.Validate(); err != nil {
		return SessionRecord{}, err
	}
	if r.Info.Config.CurrentTime == nil || r.Info.RequestStartTime == nil {
		return SessionRecord{}, invalidf("server clock fields are absent")
	}
	out := r.Clone()
	ms := now.UnixMilli()
	delta := float64(ms-*r.Info.RequestStartTime) / 1000
	next := *r.Info.Config.CurrentTime + delta
	out.Info.Config.CurrentTime = &next
	out.Info.RequestStartTime = &ms
	return out, nil
}

func (r SessionRecord) String() string { return r.redacted() }

func (r SessionRecord) GoString() string { return r.redacted() }

// Format redacts decryptKey for every verb.
func (r SessionRecord) Format(s fmt.State, verb rune) {
	_, _ = ioWriteString(s, r.redacted())
}

func (r SessionRecord) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int("version", r.Version),
		slog.String("clientId", r.ClientID),
		slog.String("uid", r.Info.Config.UID.String()),
		slog.String("uin", RedactedMarker),
		slog.String("decryptKey", RedactedMarker),
	)
}

func (r SessionRecord) redacted() string {
	return fmt.Sprintf("SessionRecord{version:%d clientId:%s uid:%s uin:%s decryptKey:%s}",
		r.Version, r.ClientID, r.Info.Config.UID.String(), RedactedMarker, RedactedMarker)
}

// Redacted returns a copy whose decryptKey is the redaction marker. Do not
// persist that copy; Validate will still pass if the marker is non-empty,
// but it is not the real key.
func (r SessionRecord) Redacted() SessionRecord {
	out := r.Clone()
	out.Info.DecryptKey = RedactedMarker
	return out
}

func (r *SessionRecord) UnmarshalJSON(data []byte) error {
	var top struct {
		Version  json.RawMessage `json:"version"`
		ClientID json.RawMessage `json:"clientId"`
		Info     json.RawMessage `json:"info"`
	}
	if err := json.Unmarshal(data, &top); err != nil {
		return invalidf("session record: %v", err)
	}
	version, ok := jsonInteger(top.Version)
	if !ok {
		return invalidf("version is not an integer")
	}
	clientID, isString := jsonStringValue(top.ClientID)
	if !isString {
		return invalidf("clientId is not a string")
	}
	if len(bytes.TrimSpace(top.Info)) == 0 || bytes.Equal(bytes.TrimSpace(top.Info), []byte("null")) {
		*r = SessionRecord{Version: int(version), ClientID: clientID}
		return nil
	}
	var info struct {
		Config           json.RawMessage `json:"config"`
		UIN              json.RawMessage `json:"UIN"`
		DecryptKey       json.RawMessage `json:"decryptKey"`
		RequestStartTime json.RawMessage `json:"requestStartTime"`
	}
	if err := json.Unmarshal(top.Info, &info); err != nil {
		return invalidf("info: %v", err)
	}
	var cfg LoginConfig
	if rawPresent(info.Config) {
		var rawCfg struct {
			UID         json.RawMessage `json:"uid"`
			CurrentTime json.RawMessage `json:"current_time"`
			Settings    json.RawMessage `json:"settings"`
		}
		if err := json.Unmarshal(info.Config, &rawCfg); err != nil {
			return invalidf("config: %v", err)
		}
		if rawPresent(rawCfg.UID) {
			if err := cfg.UID.UnmarshalJSON(rawCfg.UID); err != nil {
				return err
			}
		}
		if rawPresent(rawCfg.CurrentTime) {
			f, ok := jsonNumber(rawCfg.CurrentTime)
			if !ok {
				return invalidf("current_time is not a number")
			}
			cfg.CurrentTime = &f
		}
		if rawPresent(rawCfg.Settings) {
			var st struct {
				Features json.RawMessage `json:"features"`
			}
			if err := json.Unmarshal(rawCfg.Settings, &st); err != nil {
				return invalidf("settings: %v", err)
			}
			if st.Features != nil {
				cfg.Settings.Features = append(json.RawMessage(nil), st.Features...)
			}
		}
	}
	var uin JSONString
	if rawPresent(info.UIN) {
		if err := uin.UnmarshalJSON(info.UIN); err != nil {
			return invalidf("UIN: %v", err)
		}
	}
	decrypt := ""
	if rawPresent(info.DecryptKey) {
		s, isString := jsonStringValue(info.DecryptKey)
		if !isString {
			return invalidf("decryptKey is not a string")
		}
		decrypt = s
	}
	var started *int64
	if rawPresent(info.RequestStartTime) {
		n, ok := jsonInteger(info.RequestStartTime)
		if !ok {
			return invalidf("requestStartTime is not an integer")
		}
		literal := string(bytes.TrimSpace(info.RequestStartTime))
		if literal != strconv.FormatInt(n, 10) {
			return invalidf("requestStartTime is not a canonical integer")
		}
		started = &n
	}
	*r = SessionRecord{
		Version:  int(version),
		ClientID: clientID,
		Info: LoginInfo{
			Config:           cfg,
			UIN:              uin,
			DecryptKey:       decrypt,
			RequestStartTime: started,
		},
	}
	return nil
}

func jsonStringValue(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func rawPresent(raw json.RawMessage) bool {
	return rawNonNull(raw)
}
