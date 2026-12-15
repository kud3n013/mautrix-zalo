package zalolib

import (
	"bytes"
	"encoding/json"
)

// ErrorClass is how renderer.ts treats a failed login attempt.
type ErrorClass string

const (
	// ErrorClassSessionRejected clears the cache. Codes are 102, 600, 210, 212.
	ErrorClassSessionRejected ErrorClass = "session_rejected"
	// ErrorClassServer is any other payload that carries error_code. The
	// desktop does not replace it with the cached login, including unknown
	// codes such as 999.
	ErrorClassServer ErrorClass = "server"
	// ErrorClassNetwork may fall back to the cached login blob.
	ErrorClassNetwork ErrorClass = "network"
	// ErrorClassOther must not fall back to the cache. OFFLINE_CANCELLED is here.
	ErrorClassOther ErrorClass = "other"
)

const (
	// CodeSessionTimeout is the comment's ERR_SESSION_TIMEOUT.
	CodeSessionTimeout = 102
	// CodeKickOut is the comment's ERR_KICK_OUT.
	CodeKickOut = 600
	// CodeInvalidAccount1 and CodeInvalidAccount2 are fatal in
	// sessionRejected. The source does not name them beyond "invalid-account".
	CodeInvalidAccount1 = 210
	CodeInvalidAccount2 = 212
)

// Network failure codes copied from renderer.ts networkError. A bridge must
// not treat any other string as retryable transport loss.
var networkCodes = map[string]struct{}{
	"ERR_NO_NETWORK":                {},
	"ERR_INTERNET_DISCONNECTED":     {},
	"ERR_NAME_NOT_RESOLVED":         {},
	"ERR_CONNECTION_TIMED_OUT":      {},
	"ERR_CONNECTION_TIMED_OUT_SENT": {},
	"ERR_CONNECTION_RESET":          {},
	"ERR_CONNECTION_REFUSED":        {},
	"ERR_NETWORK_CHANGED":           {},
	"OFFLINE_STARTUP_TIMEOUT":       {},
}

// RemoteError is the object shape renderer.ts inspects. Fields stay raw so
// JSON strings and numbers keep JavaScript's strict equality.
type RemoteError struct {
	ErrorCode json.RawMessage `json:"error_code,omitempty"`
	Code      json.RawMessage `json:"code,omitempty"`
	Status    json.RawMessage `json:"status,omitempty"`
	Data      *RemoteError    `json:"data,omitempty"`
}

// ClassifyRaw classifies a JSON error. A JSON string is treated as the
// desktop's `code = error.code || error` branch, which is how a bare
// "ERR_NO_NETWORK" is recognized. Objects use RemoteError.Class.
func ClassifyRaw(raw json.RawMessage) (ErrorClass, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ErrorClassOther, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return ErrorClassOther, invalidf("error string: %v", err)
		}
		if _, ok := networkCodes[s]; ok {
			return ErrorClassNetwork, nil
		}
		return ErrorClassOther, nil
	}
	if raw[0] != '{' {
		return ErrorClassOther, invalidf("error must be a string or object")
	}
	var e RemoteError
	if err := json.Unmarshal(raw, &e); err != nil {
		return ErrorClassOther, invalidf("error object: %v", err)
	}
	return e.Class(), nil
}

// Class implements networkError and sessionRejected. error_code != null blocks
// the network fallback even when the code is 0. Session rejection uses
// JavaScript truthiness: data.error_code, else error_code, else code, and
// only exact numbers 102, 600, 210, and 212.
func (e RemoteError) Class() ErrorClass {
	if e.SessionRejected() {
		return ErrorClassSessionRejected
	}
	if e.hasNonNullErrorCode() {
		return ErrorClassServer
	}
	if e.networkCode() || e.statusZero() {
		return ErrorClassNetwork
	}
	return ErrorClassOther
}

// MayUseCachedSession is true only for a network failure. Auth failures and
// any error_code, known or not, must not be papered over with the cache.
func (e RemoteError) MayUseCachedSession() bool {
	return e.Class() == ErrorClassNetwork
}

// SessionRejected reports the four fatal codes.
func (e RemoteError) SessionRejected() bool {
	n, ok := e.sessionCode()
	if !ok {
		return false
	}
	switch n {
	case CodeSessionTimeout, CodeKickOut, CodeInvalidAccount1, CodeInvalidAccount2:
		return true
	default:
		return false
	}
}

func (e RemoteError) hasNonNullErrorCode() bool {
	if e.Data != nil && rawNonNull(e.Data.ErrorCode) {
		return true
	}
	return rawNonNull(e.ErrorCode)
}

// sessionCode is the first truthy value among data.error_code, error_code,
// and code, when that value is an integer. A truthy non-integer stops the
// chain, matching ||.
func (e RemoteError) sessionCode() (int64, bool) {
	var parts []json.RawMessage
	if e.Data != nil {
		parts = append(parts, e.Data.ErrorCode)
	}
	parts = append(parts, e.ErrorCode, e.Code)
	for _, raw := range parts {
		if jsonFalsy(raw) {
			continue
		}
		n, ok := jsonInteger(raw)
		if !ok {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

func (e RemoteError) networkCode() bool {
	if jsonFalsy(e.Code) {
		return false
	}
	raw := bytes.TrimSpace(e.Code)
	if len(raw) == 0 || raw[0] != '"' {
		return false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return false
	}
	_, ok := networkCodes[s]
	return ok
}

func (e RemoteError) statusZero() bool {
	n, ok := jsonInteger(e.Status)
	return ok && n == 0
}
