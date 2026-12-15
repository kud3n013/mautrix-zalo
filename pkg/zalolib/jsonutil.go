package zalolib

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
)

// jsonInteger reports whether raw is a JSON number equal to an integer.
// 1.0 is accepted because the desktop uses JavaScript ===, where 1.0 === 1.
// Strings are rejected. Values above the exact float range must be canonical
// base-10 literals.
func jsonInteger(raw json.RawMessage) (int64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == '"' || raw[0] == '{' || raw[0] == '[' || raw[0] == 't' || raw[0] == 'f' || raw[0] == 'n' {
		return 0, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var n json.Number
	if err := dec.Decode(&n); err != nil {
		return 0, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return 0, false
	}
	if i, err := strconv.ParseInt(n.String(), 10, 64); err == nil && strconv.FormatInt(i, 10) == n.String() {
		return i, true
	}
	f, err := n.Float64()
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || math.Trunc(f) != f {
		return 0, false
	}
	if math.Abs(f) > 1<<53 {
		return 0, false
	}
	return int64(f), true
}

// jsonCanonicalID accepts a JSON string, or a base-10 integer literal with no
// fraction and no exponent. Message ids must not pass through float64.
func jsonCanonicalID(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", false
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil || s == "" {
			return "", false
		}
		if err := validateOpaqueID(s, true); err != nil {
			return "", false
		}
		return s, true
	}
	i, ok := jsonInteger(raw)
	if !ok || i == 0 {
		// Numeric 0 is falsy in the desktop's !msg.msgId check, and a
		// non-integer JSON number is not an exact id.
		return "", false
	}
	literal := bytes.TrimSpace(raw)
	canon := strconv.FormatInt(i, 10)
	if string(literal) != canon {
		return "", false
	}
	return canon, true
}

func jsonFalsy(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte("false")) {
		return true
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return true
		}
		return s == ""
	}
	if raw[0] == '{' || raw[0] == '[' {
		return !json.Valid(raw)
	}
	if bytes.Equal(raw, []byte("true")) {
		return false
	}
	f, ok := jsonNumber(raw)
	if !ok {
		return true
	}
	return f == 0
}

func jsonNumber(raw json.RawMessage) (float64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == '"' {
		return 0, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var n json.Number
	if err := dec.Decode(&n); err != nil {
		return 0, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return 0, false
	}
	f, err := n.Float64()
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}

func rawNonNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

// jsStringifyStrings matches JSON.stringify of a string array. Go's
// encoding/json escapes &, <, and >, which sessionKey must not do.
func jsStringifyStrings(vals []string) string {
	var b strings.Builder
	b.Grow(2 + 8*len(vals))
	b.WriteByte('[')
	for i, v := range vals {
		if i > 0 {
			b.WriteByte(',')
		}
		appendJSString(&b, v)
	}
	b.WriteByte(']')
	return b.String()
}

func appendJSString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(`\u`)
				const hex = "0123456789abcdef"
				b.WriteByte(hex[(r>>12)&0xF])
				b.WriteByte(hex[(r>>8)&0xF])
				b.WriteByte(hex[(r>>4)&0xF])
				b.WriteByte(hex[r&0xF])
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
}

// utf16Less is Array.prototype.sort's comparison: UTF-16 code units.
func utf16Less(a, b string) bool {
	ar := utf16.Encode([]rune(a))
	br := utf16.Encode([]rune(b))
	n := min(len(ar), len(br))
	for i := 0; i < n; i++ {
		if ar[i] != br[i] {
			return ar[i] < br[i]
		}
	}
	return len(ar) < len(br)
}

func clipUTF16(s string, units int) string {
	if units <= 0 {
		return ""
	}
	encoded := utf16.Encode([]rune(s))
	if len(encoded) <= units {
		return s
	}
	return string(utf16.Decode(encoded[:units]))
}
