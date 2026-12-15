package zalolib

import (
	"encoding/base64"
	"encoding/hex"
	"sort"
	"strings"
)

// RedactedMarker replaces a secret in log text. It is not a credential.
const RedactedMarker = "[redacted]"

// Redact replaces each secret with RedactedMarker. Longer secrets are
// replaced first so a short secret cannot split a longer one and leave a
// tail. Equal lengths are replaced in lexicographic order. Empty secrets
// are ignored. The result is deterministic.
func Redact(text string, secrets ...string) string {
	seen := make(map[string]struct{}, len(secrets))
	uniq := make([]string, 0, len(secrets))
	for _, s := range secrets {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		uniq = append(uniq, s)
	}
	sort.Slice(uniq, func(i, j int) bool {
		if len(uniq[i]) != len(uniq[j]) {
			return len(uniq[i]) > len(uniq[j])
		}
		return uniq[i] < uniq[j]
	})
	for _, s := range uniq {
		text = strings.ReplaceAll(text, s, RedactedMarker)
	}
	return text
}

// SecretValues lists credential material that must not appear in logs:
// decryptKey, cookie values, and the desktop session key as hex and base64.
// Account uid is not included; it is the bridge's account key.
func SecretValues(rec *SessionRecord, cookies []Cookie) []string {
	var out []string
	if rec != nil && rec.Info.DecryptKey != "" {
		out = append(out, rec.Info.DecryptKey)
	}
	for _, c := range cookies {
		if c.Value != "" {
			out = append(out, c.Value)
		}
	}
	if key, err := SessionKey(cookies); err == nil {
		out = append(out,
			hex.EncodeToString(key),
			base64.StdEncoding.EncodeToString(key),
			base64.RawStdEncoding.EncodeToString(key),
		)
	}
	return out
}
