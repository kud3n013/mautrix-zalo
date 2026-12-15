package zalolib

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSessionKeyMatchesDesktop(t *testing.T) {
	cases := []struct {
		name    string
		cookies []Cookie
		hex     string
	}{
		{
			name: "single",
			cookies: []Cookie{
				{Name: CookieName, Value: "secret-val-1", Domain: "zalo.me", HTTPOnly: true, Secure: true},
				{Name: "other_cookie", Value: "ignore", Domain: "zalo.me"},
			},
			hex: "0981c7d32ba6b265f2757502db62c16ccec02f7a23eb5269c5272ebdd0ba19c4",
		},
		{
			name: "sorted-domains",
			cookies: []Cookie{
				{Name: CookieName, Value: "b", Domain: "b.zalo.me", HTTPOnly: true, Secure: true},
				{Name: CookieName, Value: "a", Domain: "a.zalo.me", HTTPOnly: true, Secure: true},
				{Name: CookieName, Value: "skip", Domain: "zalo.me", HTTPOnly: true, Secure: false},
				{Name: CookieName, Value: "", Domain: "zalo.me", HTTPOnly: true, Secure: true},
			},
			hex: "1bcb4bef78ee0f6517f467bd7a2b7730100ef6b29327e0048fbafc2f76aebabc",
		},
		{
			name: "escapes",
			cookies: []Cookie{
				{Name: CookieName, Value: "a\"b\\c", Domain: "zalo.me", HTTPOnly: true, Secure: true},
			},
			hex: "4ddbb1b8e3ba65aa2cb56ee22e7ce09034863028be91ffdcaac397a3b4fbbec9",
		},
		{
			name: "unicode",
			cookies: []Cookie{
				{Name: CookieName, Value: "café", Domain: "zalo.me", HTTPOnly: true, Secure: true},
			},
			hex: "81e17d1db27556e0b283322889ea7e8c58a485522a0357c3d2f19c9011d875b1",
		},
		{
			name: "no-html-escape",
			cookies: []Cookie{
				{Name: CookieName, Value: "a&b<c>", Domain: "zalo.me", HTTPOnly: true, Secure: true},
			},
			hex: "b425b83dd846d8396130e21da26cb86d310bb1f2afce1484a615e7582d1c76db",
		},
		{
			name: "line-separator",
			cookies: []Cookie{
				{Name: CookieName, Value: "line\u2028sep", Domain: "zalo.me", HTTPOnly: true, Secure: true},
			},
			hex: "c988d1a178dc58aca13efeba3ae0aab7046cf7ed8f3bed569e34652624924791",
		},
		{
			name: "control",
			cookies: []Cookie{
				{Name: CookieName, Value: "sl\x01ash", Domain: "zalo.me", HTTPOnly: true, Secure: true},
			},
			hex: "713e936b68cdac73a9e94476ee772c6b3a49fbc5f72af1de28cab757e820bb03",
		},
		{
			name: "utf16-order",
			cookies: []Cookie{
				{Name: CookieName, Value: "a", Domain: "\uE000", HTTPOnly: true, Secure: true},
				{Name: CookieName, Value: "b", Domain: "\U00010000", HTTPOnly: true, Secure: true},
			},
			hex: "fb62f71b886d560fc29fb9ad8c3151a2f0403d4232a8fd19e14c74411cae92a6",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SessionKey(tc.cookies)
			if err != nil {
				t.Fatal(err)
			}
			if hex.EncodeToString(got) != tc.hex {
				t.Fatalf("key %s", hex.EncodeToString(got))
			}
			if len(got) != sha256.Size {
				t.Fatalf("len %d", len(got))
			}
		})
	}
}

func TestSessionKeyRejectsEmpty(t *testing.T) {
	if _, err := SessionKey(nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("got %v", err)
	}
}

func TestCookieValidationAndRedaction(t *testing.T) {
	good := Cookie{Name: CookieName, Value: "secret-val-1", Domain: "zalo.me", HTTPOnly: true, Secure: true}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Cookie{
		{Name: "other", Value: "x", Domain: "zalo.me", HTTPOnly: true, Secure: true},
		{Name: CookieName, Value: "", Domain: "zalo.me", HTTPOnly: true, Secure: true},
		{Name: CookieName, Value: "x", Domain: "zalo.me", HTTPOnly: false, Secure: true},
		{Name: CookieName, Value: "x", Domain: "", HTTPOnly: true, Secure: true},
	} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", bad.Name, err)
		}
	}
	rendered := fmt.Sprintf("%v %+v %#v", good, good, good)
	if strings.Contains(rendered, good.Value) {
		t.Fatalf("format leaked secret: %s", rendered)
	}
	if !strings.Contains(rendered, RedactedMarker) {
		t.Fatalf("format missing marker: %s", rendered)
	}
	body, err := json.Marshal(good)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), good.Value) {
		t.Fatal("persisted cookie dropped the value")
	}
	redacted, err := json.Marshal(good.Redacted())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(redacted), good.Value) {
		t.Fatal("redacted json leaked")
	}
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("cookie", "c", good)
	if strings.Contains(buf.String(), good.Value) {
		t.Fatalf("slog leaked: %s", buf.String())
	}
}

func TestRedactDeterministic(t *testing.T) {
	cookies := []Cookie{{Name: CookieName, Value: "secret-val-1", Domain: "zalo.me", HTTPOnly: true, Secure: true}}
	rec := sampleRecord("secret-val-1-key")
	secrets := SecretValues(&rec, cookies)
	key, err := SessionKey(cookies)
	if err != nil {
		t.Fatal(err)
	}
	line := "key=" + hex.EncodeToString(key) + " cookie=secret-val-1 decrypt=" + rec.Info.DecryptKey
	got := Redact(line, secrets...)
	again := Redact(line, append([]string{rec.Info.DecryptKey}, secrets...)...)
	if got != again {
		t.Fatalf("not deterministic\n%s\n%s", got, again)
	}
	if strings.Contains(got, "secret-val-1") || strings.Contains(got, hex.EncodeToString(key)) || strings.Contains(got, rec.Info.DecryptKey) {
		t.Fatalf("secret remained: %s", got)
	}
	shortFirst := Redact("abcdef", "abc", "abcdef")
	if shortFirst != RedactedMarker {
		t.Fatalf("short secret split the long one: %s", shortFirst)
	}
}
