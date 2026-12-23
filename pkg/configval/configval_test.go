// SPDX-License-Identifier: Apache-2.0

package configval

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestExampleNetwork(t *testing.T) {
	net, err := ValidateNetwork([]byte(ExampleNetwork), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if net.PollInterval() != 5*time.Second {
		t.Fatalf("interval %s", net.PollInterval())
	}
	got, err := net.FormatDisplayname("", "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if got != "user-1 (Zalo)" {
		t.Fatalf("empty display name: %q", got)
	}
	got, err = net.FormatDisplayname("Ada", "user-1")
	if err != nil || got != "Ada (Zalo)" {
		t.Fatalf("display name: %q %v", got, err)
	}
	if findings := UnsafeToCommit([]byte(ExampleNetwork)); len(findings) != 0 {
		t.Fatalf("example is not safe to commit: %+v", findings)
	}
}

func TestNetworkRejects(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want error
	}{
		{"zero poll", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 0\n", ErrNetwork},
		{"fast poll", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 4\n", ErrNetwork},
		{"negative", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: -1\n", ErrNetwork},
		{"too slow", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 86401\n", ErrNetwork},
		{"string poll", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: \"5\"\n", ErrNetwork},
		{"float poll", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 5.0\n", ErrNetwork},
		{"bool poll", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: true\n", ErrNetwork},
		{"leading zero", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 05\n", ErrSyntax},
		{"missing poll", "displayname_template: '{{.UserID}}'\n", ErrNetwork},
		{"constant template", "displayname_template: 'Zalo'\npoll_interval_seconds: 5\n", ErrNetwork},
		{"bluesky field", "displayname_template: '{{.Handle}}'\npoll_interval_seconds: 5\n", ErrNetwork},
		{"define", "displayname_template: '{{define \"x\"}}{{end}}{{.UserID}}'\npoll_interval_seconds: 5\n", ErrNetwork},
		{"unknown", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 5\nsync_page_size: 20\n", ErrNetwork},
		{"call notices", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 5\ncall_start_notices: 1\n", ErrNetwork},
		{"read receipts", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 5\nsend_read_receipts: 1\n", ErrNetwork},
		{"typing", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 5\nsend_typing: 1\n", ErrNetwork},
		{"endpoint", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 5\nbase_url: https://public.example.test\n", ErrNetwork},
		{"cookie", "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 5\nzpw_sek: sek-SENTINEL-9f3a\n", ErrSecretInConfig},
		{"tab", "displayname_template:\t'{{.UserID}}'\npoll_interval_seconds: 5\n", ErrSyntax},
		{"anchor", "displayname_template: &a '{{.UserID}}'\npoll_interval_seconds: 5\n", ErrSyntax},
		{"dup", "displayname_template: '{{.UserID}}'\ndisplayname_template: '{{.UserID}}'\npoll_interval_seconds: 5\n", ErrSyntax},
		{"unquoted braces", "displayname_template: {{.UserID}}\npoll_interval_seconds: 5\n", ErrSyntax},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateNetwork([]byte(tc.yaml), Options{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if strings.Contains(tc.yaml, "sek-SENTINEL-9f3a") && strings.Contains(err.Error(), "sek-SENTINEL-9f3a") {
				t.Fatalf("error leaked secret: %v", err)
			}
		})
	}
}

func TestExtraKeyAllowListCannotOverrideForbidden(t *testing.T) {
	yaml := "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 5\npage_size: 20\n"
	if _, err := ValidateNetwork([]byte(yaml), Options{}); !errors.Is(err, ErrNetwork) {
		t.Fatalf("default: %v", err)
	}
	net, err := ValidateNetwork([]byte(yaml), Options{ExtraNetworkKeys: []string{"page_size"}})
	if err != nil {
		t.Fatal(err)
	}
	if net.PollIntervalSeconds != 5 {
		t.Fatalf("%d", net.PollIntervalSeconds)
	}
	bad := "displayname_template: '{{.UserID}}'\npoll_interval_seconds: 5\nbase_url: https://public.example.test\n"
	_, err = ValidateNetwork([]byte(bad), Options{ExtraNetworkKeys: []string{"base_url"}})
	if !errors.Is(err, ErrNetwork) {
		t.Fatalf("allow-listed endpoint: %v", err)
	}
}

func TestWrappedNetwork(t *testing.T) {
	yaml := "network:\n    displayname_template: '{{.UserID}}'\n    poll_interval_seconds: 30\n"
	net, err := ValidateNetwork([]byte(yaml), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if net.PollIntervalSeconds != 30 {
		t.Fatalf("%d", net.PollIntervalSeconds)
	}
}

func TestBridgeAcceptsOperationalFile(t *testing.T) {
	err := ValidateBridge([]byte(bridgeFixture(false, false)), Options{})
	if err != nil {
		t.Fatal(err)
	}
	findings := UnsafeToCommit([]byte(bridgeFixture(false, false)))
	if len(findings) != 0 {
		t.Fatalf("placeholders flagged: %+v", findings)
	}
}

func TestBridgeRejectsHazards(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want error
	}{
		{"weak pickle", replacePickle(bridgeFixture(false, false), "bbctl"), ErrWeakPickleKey},
		{"public appservice", strings.Replace(bridgeFixture(false, false), "address: irrelevant", "address: https://public.example.test", 1), ErrPublicAppservice},
		{"zalo host", strings.Replace(bridgeFixture(false, false), "address: irrelevant", "address: https://chat.zalo.me", 1), ErrPublicAppservice},
		{"public media", strings.Replace(bridgeFixture(false, false), "enabled: false", "enabled: true", 1), ErrPublicMedia},
		{"mysql", strings.Replace(bridgeFixture(false, false), "type: sqlite3-fk-wal", "type: mysql", 1), ErrDatabase},
		{"uri escape", strings.Replace(bridgeFixture(false, false), "file:sh-zalo.db?_txlock=immediate", "file:../sh-zalo.db", 1), ErrDatabase},
		{"uri userinfo", strings.Replace(bridgeFixture(false, false), "file:sh-zalo.db?_txlock=immediate", "postgres://bridge:sek-SENTINEL-9f3a@db.example/zalo", 1), ErrDatabase},
		{"cookie", bridgeFixture(false, false) + "zpw_sek: sek-SENTINEL-9f3a\n", ErrSecretInConfig},
		{"comment cookie", bridgeFixture(false, false) + "# zpw_sek: sek-SENTINEL-9f3a\n", ErrSecretInConfig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateBridge([]byte(tc.yaml), Options{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), "sek-SENTINEL-9f3a") {
				t.Fatalf("leaked secret in error: %v", err)
			}
		})
	}
}

func TestCommitSafetySeparatesExpectedTokens(t *testing.T) {
	live := bridgeFixture(true, false)
	if err := ValidateBridge([]byte(live), Options{}); err != nil {
		t.Fatal(err)
	}
	findings := UnsafeToCommit([]byte(live))
	if len(findings) == 0 {
		t.Fatal("expected commit findings")
	}
	blob := findingsText(findings)
	if !strings.Contains(blob, "as_token") || !strings.Contains(blob, "pickle_key") {
		t.Fatalf("findings: %+v", findings)
	}
	if strings.Contains(blob, "sek-SENTINEL") && strings.Contains(live, "sek-SENTINEL") {
		// finding reasons must not echo the secret
		for _, f := range findings {
			if strings.Contains(f.Reason, "sek-SENTINEL") || strings.Contains(f.Key, "sek-SENTINEL") {
				t.Fatalf("finding leaked secret: %+v", f)
			}
		}
	}
}

func TestMissingNetworkAllowedUntilRequired(t *testing.T) {
	yaml := strings.Replace(bridgeFixture(false, false), "network:\n    displayname_template: '{{or .DisplayName .UserID}} (Zalo)'\n    poll_interval_seconds: 5\n", "", 1)
	if err := ValidateBridge([]byte(yaml), Options{}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateBridge([]byte(yaml), Options{RequireNetwork: true}); !errors.Is(err, ErrNetwork) {
		t.Fatalf("got %v", err)
	}
}

func TestLoggingListDoesNotConfuseDatabaseType(t *testing.T) {
	yaml := bridgeFixture(false, false) + `
logging:
    writers:
        - type: stdout
          format: pretty
        - type: file
          format: json
`
	if err := ValidateBridge([]byte(yaml), Options{}); err != nil {
		t.Fatal(err)
	}
}

func bridgeFixture(liveTokens, weakPickle bool) string {
	token := "example-token"
	pickle := "generate"
	if liveTokens {
		token = "sek-SENTINEL-9f3a"
		pickle = "sek-SENTINEL-9f3a-pickle"
	}
	if weakPickle {
		pickle = "bbctl"
	}
	return `network:
    displayname_template: '{{or .DisplayName .UserID}} (Zalo)'
    poll_interval_seconds: 5
database:
    type: sqlite3-fk-wal
    uri: file:sh-zalo.db?_txlock=immediate
    max_open_conns: 5
homeserver:
    address: https://matrix.example.test/_hungryserv/user
    domain: beeper.local
    software: hungry
    websocket: true
appservice:
    address: irrelevant
    public_address:
    hostname: 127.0.0.1
    port: 4000
    id: sh-zalo
    as_token: ` + token + `
    hs_token: ` + token + `
encryption:
    allow: true
    pickle_key: ` + pickle + `
provisioning:
    shared_secret: generate
public_media:
    enabled: false
    signing_key: generate
`
}

func replacePickle(yaml, pickle string) string {
	return strings.Replace(yaml, "pickle_key: generate", "pickle_key: "+pickle, 1)
}

func findingsText(fs []Finding) string {
	var b strings.Builder
	for _, f := range fs {
		b.WriteString(f.Key)
		b.WriteByte(' ')
		b.WriteString(f.Reason)
		b.WriteByte('\n')
	}
	return b.String()
}
