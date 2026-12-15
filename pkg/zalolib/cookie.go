package zalolib

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"slices"
	"strings"
)

// CookieName is the only session cookie the open tree names.
// plugins/offline/store.ts keeps cookies whose name is exactly this, and
// only when they are httpOnly and secure.
const CookieName = "zpw_sek"

// httpsPrefix is the only URL literal in this package. The recall hook keeps
// media links that start with this exact prefix and drops every other scheme.
const httpsPrefix = "https://"

// Cookie is one jar entry. Value is secret. String, GoString, Format, and
// LogValue redact it. json.Marshal does not, so stores can persist the cookie.
type Cookie struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Domain   string `json:"domain"`
	Path     string `json:"path,omitempty"`
	HTTPOnly bool   `json:"httpOnly"`
	Secure   bool   `json:"secure"`
}

// Validate applies the sessionKey filter as a hard requirement. Other cookie
// names are not evidenced and are rejected rather than stored.
func (c Cookie) Validate() error {
	if c.Name != CookieName {
		return invalidf("cookie name %q is not %s", c.Name, CookieName)
	}
	if c.Value == "" {
		return invalidf("empty %s value", CookieName)
	}
	if !c.HTTPOnly || !c.Secure {
		return invalidf("%s must be httpOnly and secure", CookieName)
	}
	if c.Domain == "" || strings.ContainsAny(c.Domain, " \t\r\n") {
		return invalidf("%s domain is empty or contains whitespace", CookieName)
	}
	return nil
}

// SessionMaterial reports whether sessionKey would include this cookie.
func (c Cookie) SessionMaterial() bool {
	return c.Name == CookieName && c.Value != "" && c.HTTPOnly && c.Secure
}

func (c Cookie) String() string { return c.redacted() }

func (c Cookie) GoString() string { return c.redacted() }

// Format redacts Value for every verb, including %+v and %#v.
func (c Cookie) Format(s fmt.State, verb rune) {
	_, _ = ioWriteString(s, c.redacted())
}

func (c Cookie) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("name", c.Name),
		slog.String("domain", c.Domain),
		slog.Bool("httpOnly", c.HTTPOnly),
		slog.Bool("secure", c.Secure),
		slog.String("value", RedactedMarker),
	)
}

func (c Cookie) redacted() string {
	return fmt.Sprintf("Cookie{name:%s domain:%s httpOnly:%t secure:%t value:%s}",
		c.Name, c.Domain, c.HTTPOnly, c.Secure, RedactedMarker)
}

// Redacted returns a copy safe to marshal for logs. The persisted form is
// json.Marshal of the original cookie, not of this copy.
func (c Cookie) Redacted() Cookie {
	c.Value = RedactedMarker
	return c
}

// ValidateSessionCookies requires at least one usable zpw_sek cookie and
// rejects any entry that would not pass Cookie.Validate. The desktop ignores
// other cookies; this package refuses to persist them.
func ValidateSessionCookies(cookies []Cookie) error {
	if len(cookies) == 0 {
		return invalidf("no %s cookie", CookieName)
	}
	for i, c := range cookies {
		if err := c.Validate(); err != nil {
			return invalidf("cookie %d: %v", i, err)
		}
	}
	return nil
}

// SessionKey is plugins/offline/store.ts sessionKey.
//
// It keeps cookies named zpw_sek with a non-empty value, httpOnly, and
// secure. The key is SHA-256 of JSON.stringify of the sorted "domain:value"
// strings. Sort order is UTF-16 code unit order, matching Array.prototype.sort.
// The digest is 32 bytes. A nil digest and ErrInvalid are returned when no
// cookie qualifies; the desktop returns null in that case.
//
// The digest is the desktop offline-cache key. Bridge persistence must use a
// different key. See ErrCookieDerivedKey.
func SessionKey(cookies []Cookie) ([]byte, error) {
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		if c.SessionMaterial() {
			parts = append(parts, c.Domain+":"+c.Value)
		}
	}
	if len(parts) == 0 {
		return nil, invalidf("no %s cookie for session key", CookieName)
	}
	slices.SortFunc(parts, func(a, b string) int {
		if utf16Less(a, b) {
			return -1
		}
		if utf16Less(b, a) {
			return 1
		}
		return 0
	})
	sum := sha256.Sum256([]byte(jsStringifyStrings(parts)))
	out := make([]byte, len(sum))
	copy(out, sum[:])
	return out, nil
}

// SameKey reports whether two 32-byte keys are equal, in constant time.
// A length mismatch is not equal.
func SameKey(a, b []byte) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare(a, b) == 1
}

func ioWriteString(s fmt.State, text string) (int, error) {
	return s.Write([]byte(text))
}
