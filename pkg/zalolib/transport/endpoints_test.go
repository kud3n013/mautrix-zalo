// SPDX-License-Identifier: Apache-2.0

package transport

import "testing"

func TestServiceMapAndTrustedHosts(t *testing.T) {
	want := []struct{ key, url string }{
		{"profile", "https://tt-profile-wpa.chat.zalo.me"},
		{"friend", "https://tt-friend-wpa.chat.zalo.me"},
		{"conversation", "https://tt-convers-wpa.chat.zalo.me"},
		{"chat", "https://tt-chat3-wpa.chat.zalo.me"},
		{"group", "https://tt-group-wpa.chat.zalo.me"},
		{"sticker", "https://tt-sticker-wpa.chat.zalo.me"},
		{"alias", "https://tt-alias-wpa.chat.zalo.me"},
		{"label", "https://label-wpa.chat.zalo.me"},
		{"reaction", "https://reaction.chat.zalo.me"},
		{"emoji_status", "https://emoji-status.chat.zalo.me"},
		{"zcloud", "https://zcld.chat.zalo.me"},
		{"file", "https://tt-files-wpa.chat.zalo.me"},
		{"voice_call", "https://voicecall-wpa.chat.zalo.me"},
		{"zwid", "https://zwid.api.zalo.me"},
		{"sync_action", "https://syncaction-wpa.chat.zalo.me"},
	}
	got := ServiceMap()
	if len(got) != len(want) {
		t.Fatalf("service map len %d want %d", len(got), len(want))
	}
	for i, item := range want {
		if got[i].Key != item.key || got[i].URL != item.url {
			t.Fatalf("entry %d = %+v want %s %s", i, got[i], item.key, item.url)
		}
		if !TrustedZaloDownloadURL(item.url) {
			t.Fatalf("verified URL rejected: %s", item.url)
		}
	}
	for _, raw := range []string{
		"https://chat.zalo.me", "https://f.zdn.vn/photo.jpg", "https://avatar.zadn.vn/default",
		"https://wpa.zaloapp.com/api/login/getLoginInfo", "HTTPS://Chat.ZALO.me/path",
		"https://chat.zalo.me:443/a",
	} {
		if !TrustedZaloDownloadURL(raw) {
			t.Fatalf("trusted URL rejected: %q", raw)
		}
	}
	for _, raw := range []string{
		"http://chat.zalo.me/a", "https://evilzalo.me/a", "https://chat.zalo.me.evil.com/a",
		"https://user@chat.zalo.me/a", "https://chat.zalo.me:8443/a", "https://127.0.0.1/a",
		"https://chat..zalo.me/a", "https://chat.zalo.me/a\nb",
	} {
		if TrustedZaloDownloadURL(raw) {
			t.Fatalf("untrusted URL accepted: %q", raw)
		}
	}
}

func TestDomainsApplyServiceMapKeepsVerifiedPrimaries(t *testing.T) {
	d := DefaultDomains()
	raw := []byte(`{
		"friend": ["https://tt-friend-wpa.zaloapp.com/", "https://tt-friend-wpa.zaloapp.com", ""],
		"chat": "https://tt-chat2-wpa.zaloapp.com",
		"group_cloud_message": "https://tt-group-cm.chat.zalo.me/",
		"label": "http://label-wpa.chat.zalo.me",
		"zwid": "https://evil.example",
		"sync_action": "https://syncaction-wpa.chat.zalo.me/",
		"group_poll": ["https://poll.chat.zalo.me"]
	}`)
	if err := d.ApplyServiceMap(raw); err != nil {
		t.Fatal(err)
	}
	chat, _ := Service("chat")
	friend, _ := Service("friend")
	if d.Chat != chat || d.Friend != friend {
		t.Fatalf("verified primaries changed chat=%s friend=%s", d.Chat, d.Friend)
	}
	if d.CloudMsg != "https://tt-group-cm.chat.zalo.me" {
		t.Fatalf("cloud=%s", d.CloudMsg)
	}
	if got := d.ServiceMapCandidates["friend"]; len(got) != 1 || got[0] != "https://tt-friend-wpa.zaloapp.com" {
		t.Fatalf("friend candidates=%v", got)
	}
	if _, ok := d.ServiceMapCandidates["label"]; ok {
		t.Fatal("invalid label candidate recorded")
	}
	if _, ok := d.ServiceMapCandidates["zwid"]; ok {
		t.Fatal("untrusted zwid candidate recorded")
	}
	if d.ServiceMapCandidates["group_poll"][0] != "https://poll.chat.zalo.me" {
		t.Fatalf("group poll candidates=%v", d.ServiceMapCandidates["group_poll"])
	}
	candidates := d.Candidates("friend")
	if len(candidates) < 2 || candidates[0] != friend || candidates[len(candidates)-1] != d.Profile {
		t.Fatalf("candidate order=%v", candidates)
	}
}

func TestTrustedRedirectCap(t *testing.T) {
	for previous := 0; previous < MaxTrustedRedirects; previous++ {
		if err := TrustedRedirect(previous, "https://f.zdn.vn/a.jpg"); err != nil {
			t.Fatal(err)
		}
	}
	if err := TrustedRedirect(MaxTrustedRedirects, "https://f.zdn.vn/a.jpg"); err == nil {
		t.Fatal("redirect cap did not fail closed")
	}
}

func TestOutboundEndpointTable(t *testing.T) {
	want := map[string]struct {
		path string
		cmd  int
	}{
		"message_sticker":        {"/api/message/sticker", CmdMessageSticker},
		"group_sticker":          {"/api/group/sticker", CmdGroupSticker},
		"message_photo":          {"/api/message/photo", CmdMessagePhoto},
		"group_photo":            {"/api/group/photo_url", CmdGroupPhoto},
		"message_sharefile_full": {"/api/message/sharefile_full", CmdMessageShareFile},
		"group_sharefile_full":   {"/api/group/sharefile_full", CmdGroupShareFile},
		"message_voice_upload":   {"/api/message/voice/upload", CmdMessageVoiceUpload},
		"group_voice_upload":     {"/api/group/voice/upload", CmdGroupVoiceUpload},
		"message_voicemp3":       {"/api/message/voicemp3", CmdMessageVoiceMP3},
		"group_sendmp3":          {"/api/group/sendmp3", CmdGroupSendMP3},
		"sticker_detail":         {"/api/message/sticker/sticker_detail", CmdStickerDetail},
		"message_renewlink":      {"/api/message/renewlink", CmdMessageRenewLink},
		"cloud_download":         {"/api/cm/pc/dl", CmdCloudDownload},
		"get_last_seen":          {"/api/preloadconvers/get-last-seen", CmdGetLastSeen},
		"message_deliveredv2":    {"/api/message/deliveredv2", CmdMessageDeliveredV2},
		"message_seenv2":         {"/api/message/seenv2", CmdMessageSeenV2},
	}
	for name, expected := range want {
		got, ok := EndpointByName(name)
		if !ok || got.Path != expected.path || got.CommandID != expected.cmd {
			t.Fatalf("%s = %+v, want %s/%d", name, got, expected.path, expected.cmd)
		}
	}
}
