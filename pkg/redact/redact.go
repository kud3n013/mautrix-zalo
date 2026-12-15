// SPDX-License-Identifier: AGPL-3.0-or-later

// Package redact removes credential material from text and structured values
// before they are logged or committed.
//
// Key names come from the bridge study notes (zpw_sek, decryptKey, as_token,
// hs_token, pickle_key, shared_secret, session ids, account ids, raw payloads).
// This package does not know how those values are obtained.
package redact

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const redacted = "[REDACTED]"

// exact sensitive keys after normalizeKey. Short names are exact so that
// unrelated words (displayname_template, token_count, keyboard) survive.
var exactKeys = map[string]struct{}{
	"zpwsek": {}, "decryptkey": {}, "cookie": {}, "cookies": {}, "cookiejar": {},
	"password": {}, "passwd": {}, "passphrase": {}, "passwordhash": {},
	"token": {}, "tokens": {}, "accesstoken": {}, "refreshtoken": {},
	"astoken": {}, "hstoken": {}, "logintoken": {}, "bearertoken": {},
	"secret": {}, "sharedsecret": {}, "apisecret": {}, "clientsecret": {},
	"picklekey": {}, "authorization": {}, "proxyauthorization": {},
	"session": {}, "sessionid": {}, "sessionkey": {},
	"accountid": {}, "uid": {}, "uin": {}, "clientid": {},
	"srtpkey": {}, "masterkey": {}, "transportkey": {}, "apikey": {}, "apihash": {},
	"signingkey": {}, "payload": {}, "raw": {}, "rawpayload": {}, "key": {},
}

// IsSensitiveKey reports whether a YAML/JSON object key should have its value removed.
func IsSensitiveKey(key string) bool {
	norm := normalizeKey(key)
	if norm == "" {
		return false
	}
	if _, ok := exactKeys[norm]; ok {
		return true
	}
	switch {
	case strings.HasSuffix(norm, "token"),
		strings.HasSuffix(norm, "secret"),
		strings.HasSuffix(norm, "password"),
		strings.HasSuffix(norm, "passwd"),
		strings.HasSuffix(norm, "cookie"),
		strings.HasSuffix(norm, "cookies"):
		return true
	}
	for _, piece := range []string{"zpwsek", "decryptkey", "picklekey", "password", "passphrase", "astoken", "hstoken", "sharedsecret"} {
		if strings.Contains(norm, piece) {
			return true
		}
	}
	return false
}

func normalizeKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		switch r {
		case '_', '-', ' ', '.', '\u200b', '\u200c', '\u200d', '\ufeff':
			continue
		}
		if mapped, ok := confusables[r]; ok {
			r = mapped
		}
		b.WriteRune(r)
	}
	return b.String()
}

// confusables are letters that look like ASCII in logs and config keys.
var confusables = map[rune]rune{
	'а': 'a', 'е': 'e', 'о': 'o', 'р': 'p', 'с': 'c', 'у': 'y', 'х': 'x',
	'і': 'i', 'ѕ': 's', 'һ': 'h', 'ј': 'j', 'к': 'k', 'м': 'm', 'т': 't',
	'А': 'a', 'Е': 'e', 'О': 'o', 'Р': 'p', 'С': 'c', 'Х': 'x', 'І': 'i',
	'Ｋ': 'k',
}

// Text redacts assignments, bearer tokens, and URL userinfo. The key names stay
// so an operator can see which field was removed.
func Text(s string) string {
	if s == "" {
		return s
	}
	s = redactBearer(s)
	s = redactUserinfo(s)
	return redactAssignments(s)
}

// Value returns a deep copy of v with sensitive map keys and embedded secrets removed.
// Depth is capped so a cyclic structure cannot hang a log line.
func Value(v any) any {
	return valueAt(v, 0)
}

func valueAt(v any, depth int) any {
	if depth > 32 {
		return redacted
	}
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, child := range t {
			if IsSensitiveKey(k) {
				out[k] = marker(child)
				continue
			}
			out[k] = valueAt(child, depth+1)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, child := range t {
			out[i] = valueAt(child, depth+1)
		}
		return out
	case string:
		return Text(t)
	default:
		return v
	}
}

func marker(v any) string {
	return fmt.Sprintf("%s len=%d", redacted, valueLen(v))
}

func valueLen(v any) int {
	switch t := v.(type) {
	case nil:
		return 0
	case string:
		return utf8.RuneCountInString(t)
	case []byte:
		return len(t)
	case []any:
		return len(t)
	case map[string]any:
		return len(t)
	default:
		return utf8.RuneCountInString(fmt.Sprint(t))
	}
}

func redactBearer(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	rest := s
	for {
		idx := strings.Index(strings.ToLower(rest), "bearer ")
		if idx < 0 {
			b.WriteString(rest)
			return b.String()
		}
		// Require a boundary so "notbearer token" is left alone.
		if idx > 0 {
			r, _ := utf8.DecodeLastRuneInString(rest[:idx])
			if isIdentRune(r) {
				b.WriteString(rest[:idx+len("bearer ")])
				rest = rest[idx+len("bearer "):]
				continue
			}
		}
		b.WriteString(rest[:idx])
		rest = rest[idx+len("bearer "):]
		n := 0
		for n < len(rest) {
			r, size := utf8.DecodeRuneInString(rest[n:])
			if unicode.IsSpace(r) || r == ',' || r == ';' || r == '"' || r == '\'' {
				break
			}
			n += size
		}
		if n == 0 {
			b.WriteString("Bearer ")
			continue
		}
		b.WriteString("Bearer ")
		b.WriteString(redacted)
		rest = rest[n:]
	}
}

func redactUserinfo(s string) string {
	// Fast path.
	if !strings.Contains(s, "://") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		j := strings.Index(s[i:], "://")
		if j < 0 {
			b.WriteString(s[i:])
			break
		}
		j += i
		start := j
		for start > i {
			r, size := utf8.DecodeLastRuneInString(s[:start])
			if !isSchemeRune(r) {
				break
			}
			start -= size
		}
		// Scheme must be at least one letter and end at "://".
		if start == j || !unicode.IsLetter(rune(s[start])) {
			b.WriteString(s[i : j+3])
			i = j + 3
			continue
		}
		end := j + 3
		for end < len(s) {
			r, size := utf8.DecodeRuneInString(s[end:])
			if unicode.IsSpace(r) || strings.ContainsRune(",;\"'<>)", r) {
				break
			}
			end += size
		}
		raw := s[start:end]
		b.WriteString(s[i:start])
		b.WriteString(redactOneURL(raw))
		i = end
	}
	return b.String()
}

func isSchemeRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '+' || r == '-' || r == '.'
}

func redactOneURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || u.Host == "" {
		return raw
	}
	user := u.User.Username()
	if _, has := u.User.Password(); has {
		u.User = url.UserPassword(user, redacted)
	} else {
		u.User = url.User(redacted)
	}
	return u.String()
}

func redactAssignments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		if consumed, next, ok := tryAssignment(s, i); ok {
			b.WriteString(consumed)
			i = next
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += size
	}
	return b.String()
}

// tryAssignment redacts one key/value at i. consumed is the replacement text
// starting at i; next is the index after the original value.
func tryAssignment(s string, i int) (consumed string, next int, ok bool) {
	start := i
	if s[i] == '"' || s[i] == '\'' {
		// Quoted key.
		q := s[i]
		j := i + 1
		for j < len(s) && s[j] != q {
			if s[j] == '\\' && q == '"' && j+1 < len(s) {
				j += 2
				continue
			}
			j++
		}
		if j >= len(s) {
			return "", 0, false
		}
		key := s[i+1 : j]
		if !IsSensitiveKey(key) {
			return "", 0, false
		}
		j++ // closing quote
		j = skipSpace(s, j)
		if j >= len(s) || (s[j] != ':' && s[j] != '=') {
			return "", 0, false
		}
		j++
		j = skipSpace(s, j)
		valStart, valEnd := readValue(s, j)
		if valStart < 0 {
			return "", 0, false
		}
		var b strings.Builder
		b.WriteString(s[start:j])
		writeRedactedValue(&b, s[valStart:valEnd])
		return b.String(), valEnd, true
	}
	r, size := utf8.DecodeRuneInString(s[i:])
	if !isIdentStart(r) {
		return "", 0, false
	}
	// Boundary: previous rune must not be an ident rune.
	if i > 0 {
		prev, _ := utf8.DecodeLastRuneInString(s[:i])
		if isIdentRune(prev) {
			return "", 0, false
		}
	}
	j := i + size
	for j < len(s) {
		r, size = utf8.DecodeRuneInString(s[j:])
		if !isIdentRune(r) {
			break
		}
		j += size
	}
	key := s[i:j]
	if !IsSensitiveKey(key) {
		return "", 0, false
	}
	k := skipSpace(s, j)
	if k >= len(s) || (s[k] != ':' && s[k] != '=') {
		return "", 0, false
	}
	k++
	k = skipSpace(s, k)
	valStart, valEnd := readValue(s, k)
	if valStart < 0 {
		return "", 0, false
	}
	var b strings.Builder
	b.WriteString(s[start:k])
	writeRedactedValue(&b, s[valStart:valEnd])
	return b.String(), valEnd, true
}

func skipSpace(s string, i int) int {
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r != ' ' && r != '\t' {
			break
		}
		i += size
	}
	return i
}

func readValue(s string, i int) (start, end int) {
	if i >= len(s) {
		return -1, -1
	}
	if s[i] == '"' || s[i] == '\'' {
		q := s[i]
		j := i + 1
		for j < len(s) {
			if s[j] == '\\' && q == '"' && j+1 < len(s) {
				j += 2
				continue
			}
			if s[j] == q {
				return i, j + 1
			}
			j++
		}
		return i, len(s)
	}
	j := i
	for j < len(s) {
		r, size := utf8.DecodeRuneInString(s[j:])
		if unicode.IsSpace(r) || r == ',' || r == ';' || r == '&' || r == '#' {
			break
		}
		j += size
	}
	if j == i {
		return -1, -1
	}
	return i, j
}

func writeRedactedValue(b *strings.Builder, raw string) {
	if len(raw) >= 2 {
		q := raw[0]
		if (q == '"' || q == '\'') && raw[len(raw)-1] == q {
			inner := raw[1 : len(raw)-1]
			fmt.Fprintf(b, "%c%s len=%d%c", q, redacted, utf8.RuneCountInString(inner), q)
			return
		}
	}
	fmt.Fprintf(b, "%s len=%d", redacted, utf8.RuneCountInString(raw))
}

func isIdentStart(r rune) bool {
	return isIdentRune(r)
}

func isIdentRune(r rune) bool {
	if r == '_' || r == '-' || r == '.' {
		return true
	}
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		return true
	}
	if _, ok := confusables[r]; ok {
		return true
	}
	return false
}
