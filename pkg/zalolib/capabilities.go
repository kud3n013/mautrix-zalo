package zalolib

// Availability says whether this package can perform a capability.
type Availability string

const (
	// AvailabilityImplemented means the behavior is local and covered by tests.
	AvailabilityImplemented Availability = "implemented"
	// AvailabilityUnavailable means a bridge needs it, but the open tree has
	// no wire format. The matching error is ErrProtocolUnavailable.
	AvailabilityUnavailable Availability = "protocol_unavailable"
	// AvailabilityUnsupported means this package will not perform it.
	// The matching error is ErrUnsupported.
	AvailabilityUnsupported Availability = "unsupported"
)

const (
	CapSessionValidation = "session_validation"
	CapSessionCookie     = "session_cookie"
	CapOfflineCache      = "offline_cache_codec"
	CapServerClock       = "server_clock_rebase"
	CapSessionErrors     = "session_error_classification"
	CapMessageIdentity   = "message_identity"
	CapSecretRedaction   = "secret_redaction"
	CapLocalLogout       = "local_logout"
	CapChatSocket        = "chat_socket"
	CapSyncV2            = "sync_v2"
	CapSendText          = "send_text"
	CapHistory           = "history_fetch"
	CapLogin             = "login"
	CapCookieMint        = "cookie_mint"
	CapLongPollSync      = "long_poll_sync"
	CapMediaDownload     = "media_download"
	CapCalls             = "calls"
	CapMediaUpload       = "media_upload"
	CapRecallRetention   = "recall_retention"
	CapUserscripts       = "userscripts"
	CapBinNetDecode      = "binnet_decode"
	CapBinNetEncode      = "binnet_encode"
	CapPlatformSpoof     = "platform_spoof"
)

// Capability is one row of the boundary. Evidence names a file in
// zalo-for-linux. It is not a claim that this package speaks that protocol.
type Capability struct {
	Name         string       `json:"name"`
	Availability Availability `json:"availability"`
	Evidence     string       `json:"evidence"`
	Detail       string       `json:"detail"`
}

// Err is nil for implemented capabilities, ErrProtocolUnavailable for
// unavailable ones, and ErrUnsupported for refused ones.
func (c Capability) Err() error {
	switch c.Availability {
	case AvailabilityImplemented:
		return nil
	case AvailabilityUnavailable:
		return protocolUnavailable(c.Name)
	case AvailabilityUnsupported:
		return unsupported(c.Name)
	default:
		return protocolUnavailable(c.Name)
	}
}

// Capabilities is the fixed boundary. The slice is a copy.
func Capabilities() []Capability {
	out := make([]Capability, len(capabilityTable))
	copy(out, capabilityTable)
	return out
}

// CapabilityByName returns the row and true when name is known.
func CapabilityByName(name string) (Capability, bool) {
	for _, c := range capabilityTable {
		if c.Name == name {
			return c, true
		}
	}
	return Capability{}, false
}

var capabilityTable = []Capability{
	{CapSessionValidation, AvailabilityImplemented, "plugins/offline/store.ts validRecord", "version, clientId, uid, features, UIN, decryptKey"},
	{CapSessionCookie, AvailabilityImplemented, "plugins/offline/store.ts sessionKey", "zpw_sek httpOnly secure cookies; SHA-256 of sorted domain:value"},
	{CapOfflineCache, AvailabilityImplemented, "plugins/offline/store.ts createStore", "AES-256-GCM desktop cache codec; not the bridge store"},
	{CapServerClock, AvailabilityImplemented, "plugins/offline/renderer.ts fetchLoginInfo", "rebase current_time from requestStartTime; does not write the file"},
	{CapSessionErrors, AvailabilityImplemented, "plugins/offline/renderer.ts sessionRejected", "102, 600, 210, 212 clear the session; any error_code blocks the cache"},
	{CapMessageIdentity, AvailabilityImplemented, "plugins/recalled-messages/log.ts", "string ids; conversationId is separate from fromUid/toUid"},
	{CapSecretRedaction, AvailabilityImplemented, "native/engines/zcall/src/logging.rs", "cookie values, decryptKey, and session-key encodings are redacted"},
	{CapLocalLogout, AvailabilityImplemented, "plugins/offline/README.md", "delete local cookies and the login record; no remote logout request exists"},
	{CapChatSocket, AvailabilityUnavailable, "scripts/patches/patch-network-and-sync-fix.ts", "Sync V2 frames travel only on the chat socket; the frame format is absent"},
	{CapSyncV2, AvailabilityUnavailable, "scripts/patches/patch-network-and-sync-fix.ts", "feature flag only; no cursor, ack, or event enum"},
	{CapSendText, AvailabilityUnavailable, "native/addons/db-cross-v4", "parseBinNet is decode-only; no send request is in the tree"},
	{CapHistory, AvailabilityUnavailable, "plugins/offline/README.md", "offline mode reads Zalo's own database; this package does not"},
	{CapLogin, AvailabilityUnavailable, "plugins/offline/README.md", "no QR, password, or cookie-mint flow; the operator must supply zpw_sek"},
	{CapCookieMint, AvailabilityUnavailable, "plugins/offline/store.ts", "the tree cannot create zpw_sek"},
	{CapLongPollSync, AvailabilityUnavailable, "scripts/patches/patch-network-and-sync-fix.ts", "long-poll cannot carry Sync V2 query frames"},
	{CapMediaDownload, AvailabilityUnavailable, "scripts/patches/patch-download-idle-timeout.ts", "https links are recognized; the download URL builder is not in the tree"},
	{CapCalls, AvailabilityUnsupported, "native/engines/zcall", "separate media plane; a text bridge does not ship it"},
	{CapMediaUpload, AvailabilityUnsupported, "plugins/recalled-messages/log.ts", "media objects exist; no upload endpoint is named"},
	{CapRecallRetention, AvailabilityUnsupported, "plugins/recalled-messages/log.ts", "the desktop keeps recalled bodies; the bridge must not do that by default"},
	{CapUserscripts, AvailabilityUnsupported, "plugins/userscripts/index.ts", "page scripts can read the session; not part of the bridge"},
	{CapBinNetDecode, AvailabilityUnsupported, "native/addons/db-cross-v4/src/binnet.rs", "tag numbers are recorded; a float-free decoder is not implemented"},
	{CapBinNetEncode, AvailabilityUnsupported, "native/addons/db-cross-v4/src/binnet.rs", "the addon does not serialize a message to send"},
	{CapPlatformSpoof, AvailabilityUnsupported, "scripts/patches/patch-platform-id.ts", "Linux call id 25 rewritten to macOS 23; not a login contract"},
}
