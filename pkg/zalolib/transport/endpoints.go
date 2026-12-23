// Copyright (c) 2026 ctdoteam1110 / thanhdo1110
// SPDX-License-Identifier: Apache-2.0
//
// The trusted-host check and service table are adapted from ctdozlite
// (https://github.com/ctdoteam1110/ctdozlite) src/endpoints.rs, licensed
// under MIT OR Apache-2.0. See NOTICE for the preserved MIT notice.

package transport

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"unicode"
)

const MaxTrustedRedirects = 5

var (
	ErrTooManyRedirects  = errors.New("zalo: too many redirects")
	ErrUntrustedRedirect = errors.New("zalo: redirect to untrusted host blocked")
)

func TrustedRedirect(previous int, next string) error {
	if previous >= MaxTrustedRedirects {
		return ErrTooManyRedirects
	}
	if !TrustedZaloDownloadURL(next) {
		return ErrUntrustedRedirect
	}
	return nil
}

var trustedZaloSuffixes = []string{"zalo.me", "zdn.vn", "zadn.vn", "zaloapp.com"}

func TrustedZaloDownloadURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasControl(trimmed) {
		return false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil || !strings.EqualFold(parsed.Scheme, "https") {
		return false
	}
	if parsed.User != nil {
		if parsed.User.Username() != "" {
			return false
		}
		if _, hasPassword := parsed.User.Password(); hasPassword {
			return false
		}
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return false
	}
	host := parsed.Hostname()
	if host == "" || net.ParseIP(strings.Trim(host, "[]")) != nil {
		return false
	}
	host = strings.ToLower(host)
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	for _, suffix := range trustedZaloSuffixes {
		if host == suffix || (len(host) > len(suffix)+1 && strings.HasSuffix(host, "."+suffix)) {
			return true
		}
	}
	return false
}

func hasControl(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

const (
	ZPWVer = "699"
	// LPZPWVer is the protocol version used by Zalo's native HTTP message
	// long-poll endpoint. It is independent of the REST endpoint version.
	LPZPWVer = "697"
	ZPWType  = "30"

	CommonParams = "zpw_ver=" + ZPWVer + "&zpw_type=" + ZPWType

	AuthHost    = "https://wpa.zaloapp.com"
	WPAChatHost = "https://wpa.chat.zalo.me"

	VoiceCallFallback = "https://voicecall-wpa.zaloapp.com"
	DefaultLPChat     = "https://p4-msg-chat.zaloapp.com"
	DefaultLPControl  = "https://p4-ctl-chat.zaloapp.com"
	MsgChatSeed       = "https://p5-msg-chat.zaloapp.com"
	ConversCtlSeed    = "https://p5-ctl-chat.zaloapp.com"
	SMSStaleHost      = "https://tt-chat3-wpa.api.zaloapp.com"
)

type ServiceEntry struct {
	Key string
	URL string
}

// Command IDs and paths used by the outbound and status APIs. Keep these
// separate from the desktop message enums and Sync V2 protobuf values.
const (
	CmdMessageText        = 11151
	CmdMessageSticker     = 11154
	CmdGroupSticker       = 11165
	CmdMessagePhoto       = 11152
	CmdGroupPhoto         = 11830
	CmdMessageShareFile   = 11146
	CmdGroupShareFile     = 11191
	CmdMessageVoiceUpload = 12060
	CmdGroupVoiceUpload   = 12063
	CmdMessageVoiceMP3    = 11148
	CmdGroupSendMP3       = 11169
	CmdMessageRenewLink   = 12094
	CmdCloudDownload      = 12509
	CmdStickerDetail      = 11279
	CmdGetLastSeen        = 12009
	CmdMessageDeliveredV2 = 12117
	CmdMessageSeenV2      = 12118
	CmdGroupDeliveredV2   = 0
	CmdGroupSeenV2        = 12124
)

// Endpoint describes one command in Zalo's HTTP API.
type Endpoint struct {
	Domain    string
	Path      string
	CommandID int
}

var endpointMap = map[string]Endpoint{
	"message_text":           {Domain: "chat", Path: "/api/message/sms", CommandID: CmdMessageText},
	"message_sticker":        {Domain: "chat", Path: "/api/message/sticker", CommandID: CmdMessageSticker},
	"group_sticker":          {Domain: "group", Path: "/api/group/sticker", CommandID: CmdGroupSticker},
	"message_photo":          {Domain: "chat", Path: "/api/message/photo", CommandID: CmdMessagePhoto},
	"group_photo":            {Domain: "group", Path: "/api/group/photo_url", CommandID: CmdGroupPhoto},
	"message_sharefile_full": {Domain: "chat", Path: "/api/message/sharefile_full", CommandID: CmdMessageShareFile},
	"group_sharefile_full":   {Domain: "group", Path: "/api/group/sharefile_full", CommandID: CmdGroupShareFile},
	"message_voice_upload":   {Domain: "file", Path: "/api/message/voice/upload", CommandID: CmdMessageVoiceUpload},
	"group_voice_upload":     {Domain: "file", Path: "/api/group/voice/upload", CommandID: CmdGroupVoiceUpload},
	"message_voicemp3":       {Domain: "file", Path: "/api/message/voicemp3", CommandID: CmdMessageVoiceMP3},
	"group_sendmp3":          {Domain: "file", Path: "/api/group/sendmp3", CommandID: CmdGroupSendMP3},
	"sticker_detail":         {Domain: "sticker", Path: "/api/message/sticker/sticker_detail", CommandID: CmdStickerDetail},
	"message_renewlink":      {Domain: "chat", Path: "/api/message/renewlink", CommandID: CmdMessageRenewLink},
	"cloud_download":         {Domain: "zcloud", Path: "/api/cm/pc/dl", CommandID: CmdCloudDownload},
	"get_last_seen":          {Domain: "chat", Path: "/api/preloadconvers/get-last-seen", CommandID: CmdGetLastSeen},
	"message_deliveredv2":    {Domain: "chat", Path: "/api/message/deliveredv2", CommandID: CmdMessageDeliveredV2},
	"message_seenv2":         {Domain: "chat", Path: "/api/message/seenv2", CommandID: CmdMessageSeenV2},
	"group_deliveredv2":      {Domain: "group", Path: "/api/group/deliveredv2", CommandID: CmdGroupDeliveredV2},
	"group_seenv2":           {Domain: "group", Path: "/api/group/seenv2", CommandID: CmdGroupSeenV2},
}

// EndpointByName returns a copy of the named protocol endpoint.
func EndpointByName(name string) (Endpoint, bool) {
	endpoint, ok := endpointMap[name]
	return endpoint, ok
}

var serviceMapV3 = []ServiceEntry{
	{Key: "profile", URL: "https://tt-profile-wpa.chat.zalo.me"},
	{Key: "friend", URL: "https://tt-friend-wpa.chat.zalo.me"},
	{Key: "conversation", URL: "https://tt-convers-wpa.chat.zalo.me"},
	{Key: "chat", URL: "https://tt-chat3-wpa.chat.zalo.me"},
	{Key: "group", URL: "https://tt-group-wpa.chat.zalo.me"},
	{Key: "sticker", URL: "https://tt-sticker-wpa.chat.zalo.me"},
	{Key: "alias", URL: "https://tt-alias-wpa.chat.zalo.me"},
	{Key: "label", URL: "https://label-wpa.chat.zalo.me"},
	{Key: "reaction", URL: "https://reaction.chat.zalo.me"},
	{Key: "emoji_status", URL: "https://emoji-status.chat.zalo.me"},
	{Key: "zcloud", URL: "https://zcld.chat.zalo.me"},
	{Key: "file", URL: "https://tt-files-wpa.chat.zalo.me"},
	{Key: "voice_call", URL: "https://voicecall-wpa.chat.zalo.me"},
	{Key: "zwid", URL: "https://zwid.api.zalo.me"},
	{Key: "sync_action", URL: "https://syncaction-wpa.chat.zalo.me"},
}

func ServiceMap() []ServiceEntry {
	out := make([]ServiceEntry, len(serviceMapV3))
	copy(out, serviceMapV3)
	return out
}

func Service(key string) (string, bool) {
	for _, entry := range serviceMapV3 {
		if entry.Key == key {
			return entry.URL, true
		}
	}
	return "", false
}

func DefaultWebsocketHosts() []string {
	out := make([]string, 8)
	for i := range out {
		out[i] = fmt.Sprintf("wss://ws%d-msg.chat.zalo.me", i+1)
	}
	return out
}
