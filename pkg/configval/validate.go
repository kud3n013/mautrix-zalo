// SPDX-License-Identifier: Apache-2.0

// Package configval checks the Zalo bridge's rendered YAML before it is used.
//
// The network fragment is the two keys from the integration plan
// (displayname_template, poll_interval_seconds). Protocol URLs, cookies, and
// tokens are rejected instead of being interpreted. Framework sections are
// checked only for operational hazards: weak pickle_key, world-reachable
// appservice address, public media, database URI userinfo, and path escape.
package configval

import (
	"fmt"
	"net/url"
	"strings"
	"text/template"
	"time"
	"unicode/utf8"

	"go.mau.fi/mautrix-zalo/pkg/redact"
)

const (
	// MinPollSeconds is the shortest interval that can be saved. There is no
	// poller yet; the floor exists so a tight loop cannot be configured by mistake.
	MinPollSeconds = 5
	// MaxPollSeconds matches the operator checker in packaging/contract.py.
	// There is still no poller. Larger values are treated as typos.
	MaxPollSeconds   = 60 * 60
	maxTemplateBytes = 256
	maxConfigBytes   = 1 << 20
)

// ExampleNetwork is the v1 network fragment. It is not a live transport config.
const ExampleNetwork = `# Displayname template for Zalo users. Available variables:
#   .DisplayName - remote display name. May be empty.
#   .UserID - opaque remote user id. Do not assume it is numeric.
# poll_interval_seconds is retained for a future poller. It is not a live
# transport. Values below 5 are rejected so a tight loop cannot be saved
# while no protocol client exists.
displayname_template: '{{or .DisplayName .UserID}} (Zalo)'
poll_interval_seconds: 5
`

// DisplaynameParams are the only fields a network displayname template may read.
type DisplaynameParams struct {
	DisplayName string
	UserID      string
}

// Network is the validated network section.
type Network struct {
	DisplaynameTemplate string
	PollIntervalSeconds int
	// PhoneSyncOnLogin is nil when the key is absent (default on).
	PhoneSyncOnLogin *bool
	// CallStartNotices is nil when the key is absent (default on).
	CallStartNotices *bool
	// SendReadReceipts is nil when the key is absent (default off).
	SendReadReceipts *bool
	// SendTyping is nil when the key is absent (default off).
	SendTyping *bool
}

// PollInterval returns the configured interval. It does not start a poller.
func (n Network) PollInterval() time.Duration {
	return time.Duration(n.PollIntervalSeconds) * time.Second
}

// FormatDisplayname renders the template. It returns an error instead of panicking.
func (n Network) FormatDisplayname(displayName, userID string) (string, error) {
	tmpl, err := parseDisplayname(n.DisplaynameTemplate)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	err = tmpl.Execute(&b, DisplaynameParams{DisplayName: displayName, UserID: userID})
	if err != nil {
		return "", err
	}
	return b.String(), nil
}

// Options selects bridge-level rules.
type Options struct {
	// RequireNetwork rejects a full bridge file that has no network section.
	// Leave false for a fresh bbctl file; the framework upgrader may insert it.
	RequireNetwork bool
	// ExtraNetworkKeys are additional network keys a later milestone may own.
	// They are accepted and ignored. They cannot override forbidden keys.
	ExtraNetworkKeys []string
}

// ValidateNetwork parses a network fragment or a `network:` block and returns
// the checked values. The input must not contain framework sections.
func ValidateNetwork(data []byte, opt Options) (Network, error) {
	doc, err := classify(data)
	if err != nil {
		return Network{}, err
	}
	switch doc.kind {
	case kindFragment, kindWrapped:
		return validateNetworkMap(doc.network, opt)
	default:
		return Network{}, fmt.Errorf("%w: use ValidateBridge for a full config", ErrSyntax)
	}
}

// ValidateBridge checks a rendered bridgev2 config (or a network fragment).
// Expected appservice tokens may be present. Session cookies, weak pickle_key,
// public appservice addresses, and database credentials in the URI may not.
func ValidateBridge(data []byte, opt Options) error {
	if err := rejectClassA(data); err != nil {
		return err
	}
	doc, err := classify(data)
	if err != nil {
		return err
	}
	switch doc.kind {
	case kindFragment, kindWrapped:
		_, err = validateNetworkMap(doc.network, opt)
		return err
	case kindBridge:
		if doc.network == nil {
			if opt.RequireNetwork {
				return fmt.Errorf("%w: network section is missing", ErrNetwork)
			}
		} else if _, err = validateNetworkMap(doc.network, opt); err != nil {
			return err
		}
		return doc.bridgeErr
	default:
		return fmt.Errorf("%w: empty config", ErrSyntax)
	}
}

// Finding is one reason a file must not be committed.
type Finding struct {
	Line   int
	Key    string
	Reason string
}

// UnsafeToCommit reports credential material that would be exposed if the file
// were checked in. Placeholder values (generate, disable, example-token, null)
// are ignored. The weak pickle default "bbctl" is always reported.
func UnsafeToCommit(data []byte) []Finding {
	var out []Finding
	for _, f := range scanAssignments(data) {
		if redact.IsSensitiveKey(f.key) && !isPlaceholder(f.value) {
			out = append(out, Finding{Line: f.line, Key: f.key, Reason: "secret value"})
			continue
		}
		if strings.EqualFold(f.key, "pickle_key") && strings.Trim(f.value, `"'`) == "bbctl" {
			out = append(out, Finding{Line: f.line, Key: f.key, Reason: "weak default"})
		}
	}
	for _, f := range scanUserinfo(data) {
		out = append(out, f)
	}
	return out
}

// Sentinel errors. Callers should use errors.Is.
var (
	ErrSyntax           = fmt.Errorf("config syntax")
	ErrNetwork          = fmt.Errorf("network config")
	ErrSecretInConfig   = fmt.Errorf("secret in config")
	ErrWeakPickleKey    = fmt.Errorf("weak pickle_key")
	ErrPublicAppservice = fmt.Errorf("public appservice address")
	ErrPublicMedia      = fmt.Errorf("public media is not enabled")
	ErrDatabase         = fmt.Errorf("database config")
)

var frameworkKeys = map[string]struct{}{
	"bridge": {}, "database": {}, "homeserver": {}, "appservice": {},
	"matrix": {}, "provisioning": {}, "public_media": {}, "direct_media": {},
	"backfill": {}, "double_puppet": {}, "encryption": {}, "logging": {},
}

var defaultNetworkKeys = map[string]struct{}{
	"displayname_template":  {},
	"poll_interval_seconds": {},
	"phone_sync_on_login":   {},
	"call_start_notices":    {},
	"send_read_receipts":    {},
	"send_typing":           {},
}

// forbiddenNetworkKeys are rejected even if a caller allow-lists them.
var forbiddenNetworkKeys = map[string]string{
	"base_url":      "protocol endpoint is not defined",
	"api_url":       "protocol endpoint is not defined",
	"endpoint":      "protocol endpoint is not defined",
	"websocket_url": "protocol endpoint is not defined",
	"cookie":        "session material does not belong in config",
	"cookies":       "session material does not belong in config",
	"cookie_jar":    "session material does not belong in config",
	"zpw_sek":       "session material does not belong in config",
	"decrypt_key":   "session material does not belong in config",
	"decryptkey":    "session material does not belong in config",
	"token":         "session material does not belong in config",
	"password":      "session material does not belong in config",
	"passphrase":    "session material does not belong in config",
}

type kind int

const (
	kindEmpty kind = iota
	kindFragment
	kindWrapped
	kindBridge
)

type document struct {
	kind      kind
	network   map[string]any
	bridgeErr error
}

func classify(data []byte) (document, error) {
	if len(data) > maxConfigBytes {
		return document{}, fmt.Errorf("%w: config exceeds %d bytes", ErrSyntax, maxConfigBytes)
	}
	if !utf8.Valid(data) {
		return document{}, fmt.Errorf("%w: config is not utf-8", ErrSyntax)
	}
	text := string(data)
	if strings.ContainsRune(text, 0) {
		return document{}, fmt.Errorf("%w: config contains NUL", ErrSyntax)
	}
	text = strings.TrimPrefix(text, "\uFEFF")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if strings.Contains(text, "\t") {
		return document{}, fmt.Errorf("%w: tabs are not allowed; use spaces", ErrSyntax)
	}

	roots, err := rootKeys(text)
	if err != nil {
		return document{}, err
	}
	if len(roots) == 0 {
		return document{kind: kindEmpty}, nil
	}
	_, hasNetwork := roots["network"]
	framework := false
	for k := range roots {
		if _, ok := frameworkKeys[k]; ok {
			framework = true
		}
	}
	if framework {
		for k := range roots {
			if _, ok := frameworkKeys[k]; ok || k == "network" {
				continue
			}
			return document{}, fmt.Errorf("%w: unknown top-level key %q", ErrSyntax, k)
		}
		var net map[string]any
		if hasNetwork {
			block, err := extractBlock(text, "network")
			if err != nil {
				return document{}, err
			}
			net, err = parseMap(block)
			if err != nil {
				return document{}, err
			}
		}
		return document{kind: kindBridge, network: net, bridgeErr: checkBridge(text)}, nil
	}
	if hasNetwork && len(roots) == 1 {
		block, err := extractBlock(text, "network")
		if err != nil {
			return document{}, err
		}
		net, err := parseMap(block)
		if err != nil {
			return document{}, err
		}
		return document{kind: kindWrapped, network: net}, nil
	}
	if hasNetwork {
		return document{}, fmt.Errorf("%w: network: mixed with non-framework keys", ErrSyntax)
	}
	net, err := parseMap(text)
	if err != nil {
		return document{}, err
	}
	return document{kind: kindFragment, network: net}, nil
}

func validateNetworkMap(m map[string]any, opt Options) (Network, error) {
	if m == nil {
		return Network{}, fmt.Errorf("%w: network section is empty", ErrNetwork)
	}
	allowed := map[string]struct{}{}
	for k := range defaultNetworkKeys {
		allowed[k] = struct{}{}
	}
	for _, k := range opt.ExtraNetworkKeys {
		if _, bad := forbiddenNetworkKeys[k]; bad || redact.IsSensitiveKey(k) {
			return Network{}, fmt.Errorf("%w: %q cannot be allow-listed", ErrNetwork, k)
		}
		allowed[k] = struct{}{}
	}
	var net Network
	seenDisplay, seenPoll := false, false
	for k, v := range m {
		if why, forbidden := forbiddenNetworkKeys[k]; forbidden {
			errKind := ErrNetwork
			if redact.IsSensitiveKey(k) || strings.Contains(why, "session") {
				errKind = ErrSecretInConfig
			}
			return Network{}, fmt.Errorf("%w: %s (%s)", errKind, k, why)
		}
		if redact.IsSensitiveKey(k) {
			return Network{}, fmt.Errorf("%w: %s (session material does not belong in config)", ErrSecretInConfig, k)
		}
		if _, ok := allowed[k]; !ok {
			return Network{}, fmt.Errorf("%w: unknown network key %q", ErrNetwork, k)
		}
		switch k {
		case "displayname_template":
			s, ok := v.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return Network{}, fmt.Errorf("%w: displayname_template must be a string", ErrNetwork)
			}
			if len(s) > maxTemplateBytes {
				return Network{}, fmt.Errorf("%w: displayname_template is too long", ErrNetwork)
			}
			if err := checkTemplate(s); err != nil {
				return Network{}, err
			}
			net.DisplaynameTemplate = s
			seenDisplay = true
		case "poll_interval_seconds":
			n, ok := v.(int)
			if !ok {
				return Network{}, fmt.Errorf("%w: poll_interval_seconds must be an integer", ErrNetwork)
			}
			if n < MinPollSeconds || n > MaxPollSeconds {
				return Network{}, fmt.Errorf("%w: poll_interval_seconds must be %d..%d, got %d", ErrNetwork, MinPollSeconds, MaxPollSeconds, n)
			}
			net.PollIntervalSeconds = n
			seenPoll = true
		case "phone_sync_on_login":
			b, ok := v.(bool)
			if !ok {
				return Network{}, fmt.Errorf("%w: phone_sync_on_login must be a boolean", ErrNetwork)
			}
			net.PhoneSyncOnLogin = &b
		case "call_start_notices":
			b, ok := v.(bool)
			if !ok {
				return Network{}, fmt.Errorf("%w: call_start_notices must be a boolean", ErrNetwork)
			}
			net.CallStartNotices = &b
		case "send_read_receipts":
			b, ok := v.(bool)
			if !ok {
				return Network{}, fmt.Errorf("%w: send_read_receipts must be a boolean", ErrNetwork)
			}
			net.SendReadReceipts = &b
		case "send_typing":
			b, ok := v.(bool)
			if !ok {
				return Network{}, fmt.Errorf("%w: send_typing must be a boolean", ErrNetwork)
			}
			net.SendTyping = &b
		}
	}
	if !seenDisplay || !seenPoll {
		return Network{}, fmt.Errorf("%w: displayname_template and poll_interval_seconds are required", ErrNetwork)
	}
	return net, nil
}

func checkTemplate(s string) error {
	for _, banned := range []string{"{{define", "{{template", "{{block", "{{/*"} {
		if strings.Contains(s, banned) {
			return fmt.Errorf("%w: displayname_template contains %s", ErrNetwork, banned)
		}
	}
	if !strings.Contains(s, ".DisplayName") && !strings.Contains(s, ".UserID") {
		return fmt.Errorf("%w: displayname_template must reference .DisplayName or .UserID", ErrNetwork)
	}
	tmpl, err := parseDisplayname(s)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNetwork, err)
	}
	var b strings.Builder
	if err := tmpl.Execute(&b, DisplaynameParams{DisplayName: "A", UserID: "u"}); err != nil {
		return fmt.Errorf("%w: displayname_template: %v", ErrNetwork, err)
	}
	return nil
}

func parseDisplayname(s string) (*template.Template, error) {
	return template.New("displayname").Option("missingkey=error").Parse(s)
}

func checkBridge(text string) error {
	st := &bridgeState{}
	if err := walk(text, st); err != nil {
		return err
	}
	if !st.database || !st.dbType || !st.dbURI {
		return fmt.Errorf("%w: database.type and database.uri are required", ErrDatabase)
	}
	if !st.pickle {
		return fmt.Errorf("%w: encryption.pickle_key is required", ErrWeakPickleKey)
	}
	if st.publicEnabled {
		return fmt.Errorf("%w: public_media.enabled must be false", ErrPublicMedia)
	}
	return nil
}

type bridgeState struct {
	database      bool
	dbType        bool
	dbURI         bool
	pickle        bool
	publicEnabled bool
}

func walk(text string, st *bridgeState) error {
	lines := strings.Split(text, "\n")
	type frame struct {
		indent int
		key    string
	}
	var stack []frame
	path := func() []string {
		var p []string
		for _, f := range stack {
			if f.key != "" && f.key != "__item__" {
				p = append(p, f.key)
			}
		}
		return p
	}
	popTo := func(indent int) {
		for len(stack) > 0 && indent <= stack[len(stack)-1].indent {
			stack = stack[:len(stack)-1]
		}
	}
	for i, line := range lines {
		indent, content, err := stripLine(line, i+1)
		if err != nil {
			return err
		}
		if content == "" {
			continue
		}
		popTo(indent)
		isSeq, key, value, hasColon, err := classifyLine(content)
		if err != nil {
			return fmt.Errorf("%w: line %d: %v", ErrSyntax, i+1, err)
		}
		parents := path()
		if isSeq {
			if key != "" && hasColon {
				if err := assign(parents, key, value, st); err != nil {
					return err
				}
			}
			stack = append(stack, frame{indent: indent, key: "__item__"})
			continue
		}
		if !hasColon {
			return fmt.Errorf("%w: line %d: expected key", ErrSyntax, i+1)
		}
		if len(parents) == 0 {
			if _, ok := frameworkKeys[key]; !ok && key != "network" {
				return fmt.Errorf("%w: unknown top-level key %q", ErrSyntax, key)
			}
		}
		if value != "" {
			if err := assign(parents, key, value, st); err != nil {
				return err
			}
			continue
		}
		// key: with no scalar. Null if there is no child; either way, record the section.
		if err := assign(parents, key, "", st); err != nil {
			return err
		}
		stack = append(stack, frame{indent: indent, key: key})
	}
	return nil
}

func assign(parents []string, key, raw string, st *bridgeState) error {
	parent := ""
	if len(parents) > 0 {
		parent = parents[len(parents)-1]
	}
	// Secrets under any path are rejected here when the key itself is class A.
	// Class B tokens are allowed outside the network section.
	if parent == "network" || containsStr(parents, "network") {
		return nil
	}
	switch {
	case parent == "database" && key == "type":
		st.database = true
		st.dbType = true
		scalar, err := parseScalar(raw)
		if err != nil {
			return err
		}
		s, ok := scalar.(string)
		if !ok {
			return fmt.Errorf("%w: database.type must be a string", ErrDatabase)
		}
		switch s {
		case "sqlite3-fk-wal", "sqlite3", "postgres":
		default:
			return fmt.Errorf("%w: unsupported database.type %q", ErrDatabase, s)
		}
	case parent == "database" && key == "uri":
		st.database = true
		st.dbURI = true
		scalar, err := parseScalar(raw)
		if err != nil {
			return err
		}
		s, ok := scalar.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return fmt.Errorf("%w: database.uri must be a string", ErrDatabase)
		}
		if err := validateDBURI(s); err != nil {
			return err
		}
	case key == "database" && raw == "":
		st.database = true
	case parent == "encryption" && key == "pickle_key":
		scalar, err := parseScalar(raw)
		if err != nil {
			return err
		}
		s, ok := scalar.(string)
		if !ok {
			return fmt.Errorf("%w: pickle_key must be a string", ErrWeakPickleKey)
		}
		switch s {
		case "", "bbctl", "null", "~":
			return fmt.Errorf("%w: got %q", ErrWeakPickleKey, s)
		case "generate":
			st.pickle = true
		default:
			st.pickle = true
		}
	case parent == "appservice" && (key == "address" || key == "public_address"):
		scalar, err := parseScalar(raw)
		if err != nil {
			return err
		}
		s := ""
		switch v := scalar.(type) {
		case nil:
			s = ""
		case string:
			s = v
		default:
			return fmt.Errorf("%w: appservice.%s must be a string", ErrPublicAppservice, key)
		}
		if err := validateAppserviceAddress(s); err != nil {
			return err
		}
	case parent == "public_media" && key == "enabled":
		scalar, err := parseScalar(raw)
		if err != nil {
			return err
		}
		on, ok := scalar.(bool)
		if !ok {
			return fmt.Errorf("%w: public_media.enabled must be a boolean", ErrPublicMedia)
		}
		st.publicEnabled = on
	}
	return nil
}

func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func validateDBURI(raw string) error {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		return fmt.Errorf("%w: database.uri contains userinfo", ErrDatabase)
	}
	path := raw
	if strings.HasPrefix(raw, "file:") {
		path = strings.TrimPrefix(raw, "file:")
		path, _, _ = strings.Cut(path, "?")
	} else if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil {
			path = u.Path
		}
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: database.uri path escapes its directory", ErrDatabase)
		}
	}
	return nil
}

func validateAppserviceAddress(raw string) error {
	s := strings.TrimSpace(raw)
	switch s {
	case "", "irrelevant", "websocket", "null", "~":
		return nil
	}
	if !strings.Contains(s, "://") {
		return fmt.Errorf("%w: %q", ErrPublicAppservice, s)
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil {
		return fmt.Errorf("%w: %q", ErrPublicAppservice, s)
	}
	switch strings.ToLower(u.Hostname()) {
	case "localhost", "127.0.0.1", "::1", "0.0.0.0":
		return nil
	default:
		return fmt.Errorf("%w: %q", ErrPublicAppservice, u.Hostname())
	}
}

func rejectClassA(data []byte) error {
	for _, f := range scanAssignments(data) {
		if isClassA(f.key) && !isEmptyValue(f.value) {
			return fmt.Errorf("%w: %s on line %d", ErrSecretInConfig, f.key, f.line)
		}
	}
	return nil
}

func isClassA(key string) bool {
	if !redact.IsSensitiveKey(key) {
		return false
	}
	n := stripKey(key)
	switch {
	case strings.Contains(n, "zpwsek"),
		strings.Contains(n, "decryptkey"),
		strings.Contains(n, "password"),
		strings.Contains(n, "passwd"),
		strings.Contains(n, "passphrase"),
		strings.Contains(n, "cookie"):
		return true
	default:
		return false
	}
}

func stripKey(key string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		switch r {
		case '_', '-', ' ', '.', '\u200b', '\u200c', '\u200d', '\ufeff':
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isEmptyValue(v string) bool {
	s := strings.TrimSpace(v)
	s = strings.Trim(s, `"'`)
	switch strings.ToLower(s) {
	case "", "null", "~":
		return true
	default:
		return false
	}
}

func isPlaceholder(v string) bool {
	s := strings.TrimSpace(v)
	s = strings.Trim(s, `"'`)
	switch strings.ToLower(s) {
	case "", "null", "~", "example", "changeme", "example-token", "your-token-here", "***", "[redacted]", "generate", "disable":
		return true
	default:
		return false
	}
}

type assignment struct {
	line  int
	key   string
	value string
}

func scanAssignments(data []byte) []assignment {
	var out []assignment
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	for i, line := range strings.Split(text, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			// Still scan comments so a credential hidden after # is found.
		}
		key, value, ok := roughAssign(trim)
		if !ok {
			continue
		}
		out = append(out, assignment{line: i + 1, key: key, value: value})
	}
	return out
}

func roughAssign(line string) (key, value string, ok bool) {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "- ")
	s = strings.TrimPrefix(s, "#")
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", false
	}
	q := byte(0)
	if s[0] == '"' || s[0] == '\'' {
		q = s[0]
		end := strings.IndexByte(s[1:], q)
		if end < 0 {
			return "", "", false
		}
		key = s[1 : 1+end]
		rest := strings.TrimSpace(s[1+end+1:])
		if !strings.HasPrefix(rest, ":") && !strings.HasPrefix(rest, "=") {
			return "", "", false
		}
		value = strings.TrimSpace(rest[1:])
		return key, value, true
	}
	idx := strings.IndexAny(s, ":=")
	if idx <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(s[:idx])
	if strings.ContainsAny(key, " \t") {
		return "", "", false
	}
	value = strings.TrimSpace(s[idx+1:])
	return key, value, true
}

func scanUserinfo(data []byte) []Finding {
	var out []Finding
	text := string(data)
	for i, line := range strings.Split(text, "\n") {
		if !strings.Contains(line, "://") {
			continue
		}
		fields := strings.Fields(line)
		for _, f := range fields {
			f = strings.Trim(f, `"'`)
			u, err := url.Parse(f)
			if err != nil || u.User == nil || u.Host == "" {
				continue
			}
			out = append(out, Finding{Line: i + 1, Key: "url", Reason: "uri userinfo"})
		}
	}
	return out
}

func rootKeys(text string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	for i, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] == ' ' {
			continue
		}
		content, err := stripComment(line)
		if err != nil {
			return nil, err
		}
		content = strings.TrimSpace(content)
		if content == "" || strings.HasPrefix(content, "#") {
			continue
		}
		if strings.HasPrefix(content, "-") {
			return nil, fmt.Errorf("%w: line %d: root sequence is not allowed", ErrSyntax, i+1)
		}
		if strings.HasPrefix(content, "---") || strings.HasPrefix(content, "%YAML") || strings.HasPrefix(content, "...") {
			return nil, fmt.Errorf("%w: line %d: unsupported document marker", ErrSyntax, i+1)
		}
		key, _, has, err := splitKeyVal(content)
		if err != nil {
			return nil, fmt.Errorf("%w: line %d: %v", ErrSyntax, i+1, err)
		}
		if !has {
			return nil, fmt.Errorf("%w: line %d: expected key", ErrSyntax, i+1)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("%w: duplicate key %q", ErrSyntax, key)
		}
		out[key] = struct{}{}
	}
	return out, nil
}

func extractBlock(text, key string) (string, error) {
	lines := strings.Split(text, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if len(line) > 0 && line[0] == ' ' {
			continue
		}
		content, err := stripComment(line)
		if err != nil {
			return "", err
		}
		k, v, has, err := splitKeyVal(strings.TrimSpace(content))
		if err != nil || !has || k != key {
			continue
		}
		if strings.TrimSpace(v) != "" {
			return "", fmt.Errorf("%w: %s must be a block, not an inline value", ErrSyntax, key)
		}
		start = i
		break
	}
	if start < 0 {
		return "", fmt.Errorf("%w: missing %s block", ErrSyntax, key)
	}
	var b strings.Builder
	for _, line := range lines[start+1:] {
		if strings.TrimSpace(line) == "" {
			b.WriteByte('\n')
			continue
		}
		if line[0] != ' ' {
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return dedent(b.String()), nil
}

func dedent(s string) string {
	min := -1
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		n := 0
		for n < len(line) && line[n] == ' ' {
			n++
		}
		if min < 0 || n < min {
			min = n
		}
	}
	if min <= 0 {
		return s
	}
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) == "" {
			b.WriteByte('\n')
			continue
		}
		b.WriteString(line[min:])
		b.WriteByte('\n')
	}
	return b.String()
}
