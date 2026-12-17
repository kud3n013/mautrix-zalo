// Copyright (c) 2026 ctdoteam1110 / thanhdo1110
// SPDX-License-Identifier: Apache-2.0
//
// Domain healing is adapted from ctdozlite src/session.rs (MIT OR Apache-2.0).
// See NOTICE.

package transport

import (
	"encoding/json"
	"net/url"
	"strings"
)

// Domains is an endpoint table. It only stores and validates values; it does
// not dial Zalo.
type Domains struct {
	Auth         string
	WPAChat      string
	Chat         string
	Conversation string
	LPChat       string
	LPControl    string
	Friend       string
	ConversAPI   string
	Profile      string
	Group        string
	File         string
	CloudMsg     string
	VoiceCall    string
	Sticker      string
	Label        string
	ZWID         string
	SyncAction   string
	WS           []string

	ServiceMapCandidates map[string][]string
	SavedCandidates      map[string]string
	Preferred            map[string]string
}

func DefaultDomains() Domains {
	sticker, _ := Service("sticker")
	label, _ := Service("label")
	zwid, _ := Service("zwid")
	syncAction, _ := Service("sync_action")
	voice, _ := Service("voice_call")
	domains := Domains{
		Auth:                 AuthHost,
		WPAChat:              WPAChatHost,
		Chat:                 MsgChatSeed,
		Conversation:         ConversCtlSeed,
		LPChat:               DefaultLPChat,
		LPControl:            DefaultLPControl,
		Friend:               "https://tt-friend-wpa.chat.zalo.me",
		ConversAPI:           "https://tt-convers-wpa.chat.zalo.me",
		Profile:              "https://tt-profile-wpa.chat.zalo.me",
		Group:                "https://tt-group-wpa.zaloapp.com",
		File:                 "https://tt-files-wpa.zaloapp.com",
		CloudMsg:             "https://tt-group-cm.api.zaloapp.com",
		VoiceCall:            voice,
		Sticker:              sticker,
		Label:                label,
		ZWID:                 zwid,
		SyncAction:           syncAction,
		WS:                   DefaultWebsocketHosts(),
		ServiceMapCandidates: map[string][]string{},
		SavedCandidates:      map[string]string{},
		Preferred:            map[string]string{},
	}
	domains.HealFromVerified()
	return domains
}

func (d *Domains) HealFromVerified() {
	if d.SavedCandidates == nil {
		d.SavedCandidates = map[string]string{}
	}
	if verified, ok := Service("chat"); ok {
		previous := trimSlash(d.Chat)
		if previous != "" && !strings.Contains(previous, "-msg-chat.") {
			d.SavedCandidates["chat"] = previous
		}
		d.Chat = verified
	}
	if verified, ok := Service("conversation"); ok {
		previous := trimSlash(d.ConversAPI)
		if previous != "" && !strings.Contains(previous, "-ctl-chat.") {
			d.SavedCandidates["conversation"] = previous
		}
		d.Conversation = verified
		d.ConversAPI = verified
	}
	for _, slot := range []struct {
		key   string
		value *string
	}{
		{"friend", &d.Friend}, {"profile", &d.Profile}, {"group", &d.Group},
		{"file", &d.File}, {"voice_call", &d.VoiceCall}, {"sticker", &d.Sticker},
		{"label", &d.Label}, {"zwid", &d.ZWID},
	} {
		verified, ok := Service(slot.key)
		if !ok {
			continue
		}
		previous := trimSlash(*slot.value)
		if previous != "" && (slot.key != "label" || validLabelHost(previous)) &&
			(slot.key != "zwid" || TrustedZaloDownloadURL(previous)) {
			d.SavedCandidates[slot.key] = previous
		}
		*slot.value = verified
	}
	if !TrustedZaloDownloadURL(d.SyncAction) {
		if verified, ok := Service("sync_action"); ok {
			d.SyncAction = verified
		}
	}
}

// ApplyServiceMap accepts the JSON object returned as zpw_service_map_v3.
// Verified primaries win; unverified candidates are retained for failover.
func (d *Domains) ApplyServiceMap(raw []byte) error {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return err
	}
	if d.ServiceMapCandidates == nil {
		d.ServiceMapCandidates = map[string][]string{}
	}
	for _, key := range []string{"chat", "friend", "conversation", "profile", "group", "file", "group_cloud_message", "voice_call", "sticker", "label", "zwid", "sync_action"} {
		urls := allURLs(values[key])
		if key == "label" {
			urls = filterURLs(urls, validLabelHost)
		} else if key == "zwid" || key == "sync_action" {
			urls = filterURLs(urls, TrustedZaloDownloadURL)
		}
		if len(urls) > 0 {
			d.ServiceMapCandidates[key] = urls
		}
		if len(urls) == 0 {
			continue
		}
		if key == "group_cloud_message" {
			d.CloudMsg = urls[0]
			continue
		}
		if key == "sync_action" {
			d.SyncAction = urls[0]
			continue
		}
		if _, verified := Service(key); verified {
			continue
		}
		d.setSlot(key, urls[0])
	}
	poll := allURLs(values["group_poll"])
	if len(poll) > 0 {
		d.ServiceMapCandidates["group_poll"] = poll
	}
	return nil
}

func allURLs(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var values []string
	if raw[0] == '[' {
		_ = json.Unmarshal(raw, &values)
	} else {
		var value string
		if json.Unmarshal(raw, &value) == nil {
			values = []string{value}
		}
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = trimSlash(value)
		if value != "" && !containsString(out, value) {
			out = append(out, value)
		}
	}
	return out
}

func filterURLs(values []string, keep func(string) bool) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if keep(value) {
			out = append(out, value)
		}
	}
	return out
}

func (d *Domains) setSlot(key, value string) {
	switch key {
	case "chat":
		d.Chat = value
	case "friend":
		d.Friend = value
	case "conversation":
		d.Conversation, d.ConversAPI = value, value
	case "profile":
		d.Profile = value
	case "group":
		d.Group = value
	case "file":
		d.File = value
	case "voice_call":
		d.VoiceCall = value
	case "sticker":
		d.Sticker = value
	case "label":
		d.Label = value
	case "zwid":
		d.ZWID = value
	}
}

func (d *Domains) Candidates(endpoint string) []string {
	canonical := endpoint
	if canonical == "convers_api" {
		canonical = "conversation"
	}
	if canonical == "cloud_msg" {
		canonical = "group_cloud_message"
	}
	out := []string{}
	push := func(value string) {
		value = trimSlash(value)
		if value != "" && !containsString(out, value) {
			out = append(out, value)
		}
	}
	if d.Preferred != nil {
		push(d.Preferred[canonical])
	}
	push(d.slot(canonical))
	if verified, ok := Service(canonical); ok {
		push(verified)
	}
	for _, value := range d.ServiceMapCandidates[canonical] {
		push(value)
	}
	push(d.SavedCandidates[canonical])
	if canonical == "group_cloud_message" {
		push("https://tt-group-cm.chat.zalo.me")
		push("https://tt-group-cm.api.zaloapp.com")
	}
	if canonical == "friend" {
		push(d.Profile)
	}
	return out
}

func (d *Domains) slot(key string) string {
	switch key {
	case "chat":
		return d.Chat
	case "friend":
		return d.Friend
	case "conversation":
		return d.ConversAPI
	case "profile":
		return d.Profile
	case "group":
		return d.Group
	case "file":
		return d.File
	case "group_cloud_message":
		return d.CloudMsg
	case "voice_call":
		return d.VoiceCall
	case "sticker":
		return d.Sticker
	case "label":
		return d.Label
	case "zwid":
		return d.ZWID
	case "sync_action":
		return d.SyncAction
	case "auth":
		return d.Auth
	case "wpa_chat":
		return d.WPAChat
	default:
		return ""
	}
}

func trimSlash(value string) string { return strings.TrimRight(strings.TrimSpace(value), "/") }

func validLabelHost(raw string) bool {
	if raw == "" || hasControl(raw) {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.User != nil && parsed.User.Username() != "" {
		return false
	}
	if parsed.Port() != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "" && parsed.Path != "/" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return strings.HasSuffix(host, ".chat.zalo.me") && len(host) > len(".chat.zalo.me") ||
		strings.HasSuffix(host, ".zaloapp.com") && len(host) > len(".zaloapp.com")
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
