// mautrix-zalo - A Matrix-Zalo puppeting bridge.
// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

var ErrIncompleteSession = fmt.Errorf("zalo: incomplete session")

type SessionMetadata struct {
	ZpwSek       string          `json:"zpw_sek,omitempty"`
	ZpwEnk       string          `json:"zpw_enk,omitempty"`
	SecretKeyB64 string          `json:"secret_key_b64,omitempty"`
	IMEI         string          `json:"imei,omitempty"`
	ComputerName string          `json:"computer_name,omitempty"`
	UIN          string          `json:"uin,omitempty"`
	Profile      zalolib.Profile `json:"profile,omitempty"`
	ServiceMap   ServiceMap      `json:"service_map,omitempty"`
}

type ServiceMap struct {
	Chat         []string `json:"chat,omitempty"`
	Friend       []string `json:"friend,omitempty"`
	Conversation []string `json:"conversation,omitempty"`
	Profile      []string `json:"profile,omitempty"`
	Group        []string `json:"group,omitempty"`
	File         []string `json:"file,omitempty"`
	Sticker      []string `json:"sticker,omitempty"`
	Label        []string `json:"label,omitempty"`
	VoiceCall    []string `json:"voice_call,omitempty"`
	CloudMessage []string `json:"group_cloud_message,omitempty"`
	GroupPoll    []string `json:"group_poll,omitempty"`
	GroupBoard   []string `json:"group_board,omitempty"`
	ZWID         []string `json:"zwid,omitempty"`
	SyncAction   []string `json:"sync_action,omitempty"`
	Reaction     []string `json:"reaction,omitempty"`
	Auth         []string `json:"auth,omitempty"`
	WPAChat      []string `json:"wpa_chat,omitempty"`
	LPChat       []string `json:"lp_chat,omitempty"`
	WS           []string `json:"ws,omitempty"`
}

var imeiPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}-[0-9a-f]{32}$`)

func (m SessionMetadata) Validate() error {
	if m.ZpwSek == "" || strings.TrimSpace(m.ZpwSek) != m.ZpwSek || len(m.ZpwSek) > 8192 {
		return fmt.Errorf("%w: zpw_sek", ErrIncompleteSession)
	}
	for _, r := range m.ZpwSek {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: zpw_sek", ErrIncompleteSession)
		}
	}
	key, err := parseSessionKey(m.ZpwEnk, m.SecretKeyB64)
	if err != nil || len(key) == 0 {
		return fmt.Errorf("%w: secret key", ErrIncompleteSession)
	}
	if !imeiPattern.MatchString(m.IMEI) {
		return fmt.Errorf("%w: imei", ErrIncompleteSession)
	}
	if m.ComputerName == "" || strings.TrimSpace(m.ComputerName) != m.ComputerName || utf8.RuneCountInString(m.ComputerName) > 128 {
		return fmt.Errorf("%w: computer name", ErrIncompleteSession)
	}
	for _, r := range m.ComputerName {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: computer name", ErrIncompleteSession)
		}
	}
	if !validOpaqueID(m.UIN) || m.UIN == "0" {
		return fmt.Errorf("%w: uin", ErrIncompleteSession)
	}
	return m.ServiceMap.Validate()
}

func (m ServiceMap) Validate() error {
	required := []struct {
		name string
		urls []string
	}{
		{"chat", m.Chat}, {"friend", m.Friend}, {"conversation", m.Conversation}, {"profile", m.Profile}, {"group", m.Group},
	}
	for _, slot := range required {
		if len(slot.urls) == 0 || validateServiceURLs(slot.urls, false) != nil {
			return fmt.Errorf("%w: service map %s", ErrIncompleteSession, slot.name)
		}
	}
	optional := []struct {
		name string
		urls []string
		ws   bool
	}{
		{"file", m.File, false}, {"sticker", m.Sticker, false}, {"label", m.Label, false}, {"voice_call", m.VoiceCall, false}, {"group_cloud_message", m.CloudMessage, false}, {"group_poll", m.GroupPoll, false}, {"group_board", m.GroupBoard, false}, {"zwid", m.ZWID, false}, {"sync_action", m.SyncAction, false}, {"reaction", m.Reaction, false}, {"auth", m.Auth, false}, {"wpa_chat", m.WPAChat, false}, {"ws", m.WS, true},
		{"lp_chat", m.LPChat, false},
	}
	for _, slot := range optional {
		if len(slot.urls) > 0 && validateServiceURLs(slot.urls, slot.ws) != nil {
			return fmt.Errorf("%w: service map %s", ErrIncompleteSession, slot.name)
		}
	}
	return nil
}

func parseSessionKey(zpwEnk, secretB64 string) ([]byte, error) {
	var first []byte
	if zpwEnk != "" {
		s := strings.TrimSpace(zpwEnk)
		if s != zpwEnk {
			return nil, fmt.Errorf("invalid key")
		}
		if len(s) == 16 || len(s) == 32 {
			first = []byte(s)
		} else if raw, e := base64.StdEncoding.DecodeString(s); e == nil && (len(raw) == 16 || len(raw) == 32) {
			first = raw
		} else {
			return nil, fmt.Errorf("invalid key")
		}
	}
	var second []byte
	if secretB64 != "" {
		raw, e := base64.StdEncoding.DecodeString(secretB64)
		if e != nil || (len(raw) != 16 && len(raw) != 32) {
			return nil, fmt.Errorf("invalid key")
		}
		second = raw
	}
	if first == nil && second == nil {
		return nil, fmt.Errorf("missing key")
	}
	if first != nil && second != nil && string(first) != string(second) {
		return nil, fmt.Errorf("key mismatch")
	}
	if first != nil {
		return first, nil
	}
	return second, nil
}

func validateServiceURLs(urls []string, allowWS bool) error {
	for _, raw := range urls {
		u, e := url.Parse(raw)
		if e != nil || u.Host == "" || u.User != nil {
			return fmt.Errorf("invalid service URL")
		}
		if u.Scheme == "https" {
			if !transport.TrustedZaloDownloadURL(raw) {
				return fmt.Errorf("untrusted service URL")
			}
		} else if allowWS && (u.Scheme == "wss" || u.Scheme == "ws") {
			if net.ParseIP(u.Hostname()) != nil || !strings.HasSuffix(strings.ToLower(u.Hostname()), ".chat.zalo.me") {
				return fmt.Errorf("untrusted websocket URL")
			}
		} else {
			return fmt.Errorf("invalid service scheme")
		}
		if p := u.Port(); p != "" && p != "443" {
			return fmt.Errorf("invalid service port")
		}
	}
	return nil
}

func (m SessionMetadata) clone() SessionMetadata {
	out := m
	out.ServiceMap = m.ServiceMap.clone()
	return out
}
func (m ServiceMap) clone() ServiceMap {
	out := m
	out.Chat = cloneStrings(m.Chat)
	out.Friend = cloneStrings(m.Friend)
	out.Conversation = cloneStrings(m.Conversation)
	out.Profile = cloneStrings(m.Profile)
	out.Group = cloneStrings(m.Group)
	out.File = cloneStrings(m.File)
	out.Sticker = cloneStrings(m.Sticker)
	out.Label = cloneStrings(m.Label)
	out.VoiceCall = cloneStrings(m.VoiceCall)
	out.CloudMessage = cloneStrings(m.CloudMessage)
	out.GroupPoll = cloneStrings(m.GroupPoll)
	out.GroupBoard = cloneStrings(m.GroupBoard)
	out.ZWID = cloneStrings(m.ZWID)
	out.SyncAction = cloneStrings(m.SyncAction)
	out.Reaction = cloneStrings(m.Reaction)
	out.Auth = cloneStrings(m.Auth)
	out.WPAChat = cloneStrings(m.WPAChat)
	out.LPChat = cloneStrings(m.LPChat)
	out.WS = cloneStrings(m.WS)
	return out
}
func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}
