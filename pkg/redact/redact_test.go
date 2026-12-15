// SPDX-License-Identifier: AGPL-3.0-or-later

package redact

import (
	"strings"
	"testing"
)

const sentinel = "sek-SENTINEL-9f3a"

func TestSensitiveKeys(t *testing.T) {
	sensitive := []string{
		"zpw_sek", "ZPW_SEK", "zpw-sek", "ZpwSek",
		"zpw_s\u0435k", // cyrillic e
		"zpw_\u200bsek",
		"decryptKey", "decrypt_key",
		"cookie", "cookies", "cookie_jar",
		"password", "password_hash", "passphrase",
		"as_token", "hs_token", "shared_secret", "pickle_key",
		"access_token", "refresh_token", "login_token",
		"my_token", "session", "session_id", "sessionKey",
		"uid", "uin", "account_id", "clientId",
		"authorization", "srtpKey", "signing_key", "payload", "key",
	}
	for _, key := range sensitive {
		if !IsSensitiveKey(key) {
			t.Errorf("IsSensitiveKey(%q) = false, want true", key)
		}
	}
	safe := []string{
		"displayname_template", "poll_interval_seconds", "token_count",
		"keyboard", "type", "uri", "address", "software", "domain",
		"user_id_template", "bridge", "network",
	}
	for _, key := range safe {
		if IsSensitiveKey(key) {
			t.Errorf("IsSensitiveKey(%q) = true, want false", key)
		}
	}
}

func TestTextRemovesSentinel(t *testing.T) {
	cases := []string{
		"zpw_sek: " + sentinel,
		"zpw_sek=" + sentinel,
		`{"zpw_sek":"` + sentinel + `"}`,
		"'decryptKey': '" + sentinel + "'",
		"Authorization: Bearer " + sentinel,
		"cookie: " + sentinel + "; Path=/",
		"note zpw_sek=" + sentinel + " trailing",
		`beeper.local: "as_token:` + sentinel + `"`,
		"postgres://bridge:" + sentinel + "@db.example/zalo",
		"pickle_key: " + sentinel,
		"password_hash: " + sentinel,
	}
	for _, in := range cases {
		out := Text(in)
		if strings.Contains(out, sentinel) {
			t.Errorf("sentinel survived %q -> %q", in, out)
		}
		if strings.Contains(out, "zpw_sek") && strings.Contains(in, "zpw_sek") && !strings.Contains(out, "[REDACTED]") {
			t.Errorf("expected redaction marker in %q", out)
		}
	}
}

func TestTextKeepsNonSecrets(t *testing.T) {
	in := "displayname_template: '{{or .DisplayName .UserID}} (Zalo)'\npoll_interval_seconds: 5\ntoken_count: 3\n"
	out := Text(in)
	if out != in {
		t.Fatalf("non-secret config changed:\n got %q\nwant %q", out, in)
	}
}

func TestValueNested(t *testing.T) {
	in := map[string]any{
		"displayname_template": "Ada (Zalo)",
		"outer": map[string]any{
			"zpw_sek": sentinel,
			"items": []any{
				map[string]any{"cookie": sentinel, "keep": "visible"},
			},
		},
		"note": "prefix zpw_sek=" + sentinel + " suffix",
	}
	out := Value(in).(map[string]any)
	flat := flatten(out)
	if strings.Contains(flat, sentinel) {
		t.Fatalf("sentinel in structured redact: %s", flat)
	}
	if out["displayname_template"] != "Ada (Zalo)" {
		t.Fatalf("template lost: %#v", out["displayname_template"])
	}
	items := out["outer"].(map[string]any)["items"].([]any)
	item := items[0].(map[string]any)
	if item["keep"] != "visible" {
		t.Fatalf("non-secret child lost: %#v", item)
	}
}

func TestValueDepthCapped(t *testing.T) {
	var cur any = "leaf"
	for i := 0; i < 40; i++ {
		cur = map[string]any{"child": cur}
	}
	got := Value(cur)
	flat := flatten(got)
	if !strings.Contains(flat, "[REDACTED]") {
		t.Fatalf("expected depth cap, got %s", flat)
	}
}

func flatten(v any) string {
	var b strings.Builder
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, child := range t {
				b.WriteString(k)
				b.WriteByte('=')
				walk(child)
			}
		case []any:
			for _, child := range t {
				walk(child)
			}
		default:
			b.WriteString(strings.TrimSpace(strings.ReplaceAll(
				strings.ReplaceAll(toString(t), "\n", " "), "\r", " ")))
		}
	}
	walk(v)
	return b.String()
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
