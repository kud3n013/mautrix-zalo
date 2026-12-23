package zalolib

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// Recall log limits from plugins/recalled-messages/log.ts. This package does
// not store recalled bodies. The limits describe the desktop log only.
const (
	MaxRecallItems     = 500
	MaxRecallTextUnits = 4000
)

// Recall placeholders. Storing them would treat the stand-in as original text.
const (
	PlaceholderRecalled = "[Tin nhắn đã được thu hồi]"
	PlaceholderDeleted  = "[Tin nhắn đã bị xóa]"
)

// MessageContent is the renderer message body. A text message is Text.
// Links, photos, and files use the object fields. Duration set means the
// desktop treats the object as video: oriUrl is the file and thumbUrl is
// the cover.
type MessageContent struct {
	Text        string   `json:"text,omitempty"`
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Href        string   `json:"href,omitempty"`
	Thumb       string   `json:"thumb,omitempty"`
	NormalURL   string   `json:"normalUrl,omitempty"`
	HDURL       string   `json:"hdUrl,omitempty"`
	OriURL      string   `json:"oriUrl,omitempty"`
	ThumbURL    string   `json:"thumbUrl,omitempty"`
	Duration    *float64 `json:"duration,omitempty"`
	CatID       *int32   `json:"catId,omitempty"`
	ID          *int32   `json:"id,omitempty"`
}

// IsRecallPlaceholder reports the two stand-ins alreadyRecalled() drops.
func (m MessageContent) IsRecallPlaceholder() bool {
	if m.Text == PlaceholderRecalled || m.Text == PlaceholderDeleted {
		return true
	}
	return m.CatID != nil && m.ID != nil && *m.CatID == 0 && *m.ID == 0
}

// Summary is the recall hook's display reduction. Image URLs are https only.
type Summary struct {
	Text      string `json:"text,omitempty"`
	Image     string `json:"image,omitempty"`
	ImageFull string `json:"imageFull,omitempty"`
	Video     string `json:"video,omitempty"`
}

// Summarize applies summarize() and media() from the recall log. Text is
// clipped to MaxRecallTextUnits UTF-16 code units, matching String.slice.
// Placeholders summarize to an empty value; callers should drop them.
func (m MessageContent) Summarize() Summary {
	if m.IsRecallPlaceholder() {
		return Summary{}
	}
	text := m.Text
	if text == "" {
		parts := make([]string, 0, 4)
		for _, s := range []string{m.Title, m.Description, m.Href, m.Thumb} {
			if s != "" {
				parts = append(parts, s)
			}
		}
		text = strings.Join(parts, "\n")
	}
	text = clipUTF16(text, MaxRecallTextUnits)
	if m.Duration != nil {
		return Summary{
			Text:  text,
			Image: httpsOnly(m.ThumbURL),
			Video: httpsOnly(m.OriURL),
		}
	}
	image := firstHTTPS(m.NormalURL, m.HDURL, m.OriURL, m.ThumbURL)
	full := ""
	if image != "" {
		full = firstHTTPS(m.OriURL, m.HDURL, m.NormalURL)
		if full == "" {
			full = image
		}
	}
	return Summary{Text: text, Image: image, ImageFull: full}
}

func httpsOnly(s string) string {
	if strings.HasPrefix(s, httpsPrefix) {
		return s
	}
	return ""
}

func firstHTTPS(urls ...string) string {
	for _, u := range urls {
		if s := httpsOnly(u); s != "" {
			return s
		}
	}
	return ""
}

// InboundMessage is a message as the renderer sees it, not a socket frame.
// MsgID, CliMsgID, and GlobalMsgID are separate. This package does not treat
// them as the same key. ConversationID is required to route a group; from/to
// is not enough, which is why the recall hook assigns it in a second call.
type InboundMessage struct {
	MsgID          string         `json:"msgId,omitempty"`
	CliMsgID       string         `json:"cliMsgId,omitempty"`
	GlobalMsgID    string         `json:"globalMsgId,omitempty"`
	ConversationID string         `json:"conversationId,omitempty"`
	FromUID        string         `json:"fromUid,omitempty"`
	ToUID          string         `json:"toUid,omitempty"`
	DisplayName    string         `json:"dName,omitempty"`
	SendDttm       *int64         `json:"sendDttm,omitempty"`
	TTL            *int64         `json:"ttl,omitempty"`
	Body           MessageContent `json:"message"`
}

// Validate checks identity. At least one message id is required. Conversation
// id may be empty because the desktop assigns it after the first callback.
func (m InboundMessage) Validate() error {
	if err := validateOpaqueID(m.MsgID, false); err != nil {
		return invalidf("msgId: %v", err)
	}
	if err := validateOpaqueID(m.CliMsgID, false); err != nil {
		return invalidf("cliMsgId: %v", err)
	}
	if err := validateOpaqueID(m.GlobalMsgID, false); err != nil {
		return invalidf("globalMsgId: %v", err)
	}
	if m.MsgID == "" && m.CliMsgID == "" && m.GlobalMsgID == "" {
		return invalidf("message has no id")
	}
	if err := validateOpaqueID(m.ConversationID, false); err != nil {
		return invalidf("conversationId: %v", err)
	}
	if err := validateOpaqueID(m.FromUID, false); err != nil {
		return invalidf("fromUid: %v", err)
	}
	if err := validateOpaqueID(m.ToUID, false); err != nil {
		return invalidf("toUid: %v", err)
	}
	if m.Body.IsRecallPlaceholder() {
		return ErrRecallPlaceholder
	}
	return nil
}

// ValidateRoutable requires a conversation id. Do not key a portal on the
// sender/receiver pair alone.
func (m InboundMessage) ValidateRoutable() error {
	if err := m.Validate(); err != nil {
		return err
	}
	if m.ConversationID == "" {
		return invalidf("conversationId is empty")
	}
	return nil
}

// ParseRendererMessage decodes the object remembered by the recall hook.
// It accepts msgId as a string or a canonical integer. Floats and exponents
// are rejected. toUid falls back to idTo. sendDttm of 0 is stored as absent
// because the desktop uses Number(sendDttm) || null.
func ParseRendererMessage(raw json.RawMessage) (InboundMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || !json.Valid(raw) || raw[0] != '{' {
		return InboundMessage{}, invalidf("renderer message is not an object")
	}
	var probe struct {
		MsgID          json.RawMessage `json:"msgId"`
		CliMsgID       json.RawMessage `json:"cliMsgId"`
		GlobalMsgID    json.RawMessage `json:"globalMsgId"`
		ConversationID json.RawMessage `json:"conversationId"`
		FromUID        json.RawMessage `json:"fromUid"`
		ToUID          json.RawMessage `json:"toUid"`
		IDTo           json.RawMessage `json:"idTo"`
		DisplayName    json.RawMessage `json:"dName"`
		SendDttm       json.RawMessage `json:"sendDttm"`
		TTL            json.RawMessage `json:"ttl"`
		Message        json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return InboundMessage{}, invalidf("renderer message: %v", err)
	}
	msgID, ok := jsonCanonicalID(probe.MsgID)
	if !ok {
		return InboundMessage{}, invalidf("msgId is missing or not an exact id")
	}
	cli, err := optionalID(probe.CliMsgID)
	if err != nil {
		return InboundMessage{}, invalidf("cliMsgId: %v", err)
	}
	global, err := optionalID(probe.GlobalMsgID)
	if err != nil {
		return InboundMessage{}, invalidf("globalMsgId: %v", err)
	}
	msg := InboundMessage{
		MsgID:          msgID,
		CliMsgID:       cli,
		GlobalMsgID:    global,
		ConversationID: jsStringish(probe.ConversationID),
		FromUID:        jsStringish(probe.FromUID),
		ToUID:          jsStringish(probe.ToUID),
		DisplayName:    jsStringish(probe.DisplayName),
	}
	if msg.ToUID == "" {
		msg.ToUID = jsStringish(probe.IDTo)
	}
	if n, ok := jsonInteger(probe.SendDttm); ok && n != 0 && canonicalNumberLiteral(probe.SendDttm, n) {
		msg.SendDttm = &n
	}
	if n, ok := jsonInteger(probe.TTL); ok && canonicalNumberLiteral(probe.TTL, n) {
		msg.TTL = &n
	}
	body, err := parseMessageBody(probe.Message)
	if err != nil {
		return InboundMessage{}, err
	}
	msg.Body = body
	if err := msg.Validate(); err != nil {
		return InboundMessage{}, err
	}
	return msg, nil
}

func optionalID(raw json.RawMessage) (string, error) {
	if !rawPresent(raw) || jsonFalsy(raw) {
		return "", nil
	}
	s, ok := jsonCanonicalID(raw)
	if !ok {
		return "", invalidf("not a canonical id")
	}
	return s, nil
}

// jsStringish matches String(value || ""). Falsy values become "". Numbers
// become their canonical decimal. Other types become "".
func jsStringish(raw json.RawMessage) string {
	if jsonFalsy(raw) {
		return ""
	}
	if s, ok := jsonStringValue(raw); ok {
		return s
	}
	if n, ok := jsonInteger(raw); ok && canonicalNumberLiteral(raw, n) {
		return strconv.FormatInt(n, 10)
	}
	return ""
}

func canonicalNumberLiteral(raw json.RawMessage, n int64) bool {
	return string(bytes.TrimSpace(raw)) == strconv.FormatInt(n, 10)
}

func parseMessageBody(raw json.RawMessage) (MessageContent, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return MessageContent{}, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return MessageContent{}, invalidf("message text: %v", err)
		}
		return MessageContent{Text: s}, nil
	}
	if raw[0] != '{' {
		return MessageContent{}, invalidf("message body is not a string or object")
	}
	var obj struct {
		Title       string          `json:"title"`
		Description string          `json:"description"`
		Href        string          `json:"href"`
		Thumb       string          `json:"thumb"`
		NormalURL   string          `json:"normalUrl"`
		HDURL       string          `json:"hdUrl"`
		OriURL      string          `json:"oriUrl"`
		ThumbURL    string          `json:"thumbUrl"`
		Duration    json.RawMessage `json:"duration"`
		CatID       json.RawMessage `json:"catId"`
		ID          json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return MessageContent{}, invalidf("message object: %v", err)
	}
	body := MessageContent{
		Title:       obj.Title,
		Description: obj.Description,
		Href:        obj.Href,
		Thumb:       obj.Thumb,
		NormalURL:   obj.NormalURL,
		HDURL:       obj.HDURL,
		OriURL:      obj.OriURL,
		ThumbURL:    obj.ThumbURL,
	}
	if rawPresent(obj.Duration) {
		f, ok := jsonNumber(obj.Duration)
		if !ok {
			return MessageContent{}, invalidf("duration is not a number")
		}
		body.Duration = &f
	}
	cat, err := optionalInt32(obj.CatID, "catId")
	if err != nil {
		return MessageContent{}, err
	}
	id, err := optionalInt32(obj.ID, "id")
	if err != nil {
		return MessageContent{}, err
	}
	body.CatID = cat
	body.ID = id
	return body, nil
}

func optionalInt32(raw json.RawMessage, name string) (*int32, error) {
	if !rawPresent(raw) {
		return nil, nil
	}
	n, ok := jsonInteger(raw)
	if !ok || !canonicalNumberLiteral(raw, n) {
		return nil, invalidf("%s is not a canonical integer", name)
	}
	if n > math.MaxInt32 || n < math.MinInt32 {
		return nil, invalidf("%s does not fit in int32", name)
	}
	v := int32(n)
	return &v, nil
}

// EventKind identifies a remote observation. These are not socket opcodes.
type EventKind string

const (
	EventKindMessage      EventKind = "message"
	EventKindRecall       EventKind = "recall"
	EventKindSessionError EventKind = "session_error"
)

// RemoteEvent is one observation the Matrix layer can queue. Unsupported is
// set when the payload was recognized and deliberately not turned into a
// message, so it is not dropped silently.
type RemoteEvent struct {
	Kind        EventKind       `json:"kind"`
	AccountID   string          `json:"accountId,omitempty"`
	Message     *InboundMessage `json:"message,omitempty"`
	Recall      *InboundMessage `json:"recall,omitempty"`
	Session     *RemoteError    `json:"session,omitempty"`
	Unsupported string          `json:"unsupported,omitempty"`
}

// Validate checks the fields the kind requires.
func (e RemoteEvent) Validate() error {
	switch e.Kind {
	case EventKindMessage:
		if e.Message == nil {
			return invalidf("message event has no message")
		}
		return e.Message.Validate()
	case EventKindRecall:
		if e.Recall == nil {
			return invalidf("recall event has no message")
		}
		if err := validateOpaqueID(e.Recall.MsgID, true); err != nil {
			return invalidf("recall msgId: %v", err)
		}
		return nil
	case EventKindSessionError:
		if e.Session == nil {
			return invalidf("session event has no error")
		}
		return nil
	default:
		return unsupported("event kind " + string(e.Kind))
	}
}

// Wire msgType strings carried by get-last-msgs and socket pushes. These are
// not cliMsgType send integers, sync-v2 protobuf MsgType numbers, or the
// desktop's local MSG_* enum. Do not convert between those spaces.
const (
	WireTypeText        = "webchat"
	WireTypePhoto       = "chat.photo"
	WireTypeDoodle      = "chat.doodle"
	WireTypeGIF         = "chat.gif"
	WireTypeVideo       = "chat.video.msg"
	WireTypeVoice       = "chat.voice"
	WireTypeFile        = "share.file"
	WireTypeSticker     = "chat.sticker"
	WireTypeReaction    = "chat.reaction"
	WireTypeRecommended = "chat.recommended"
	WireTypeWebContent  = "chat.webcontent"
	WireTypeLocation    = "chat.location.new"
	WireTypeUndo        = "chat.undo"
	WireTypeDelete      = "chat.delete"
)

// SelfUID is how the wire names the logged-in user in uidFrom and idTo.
const SelfUID = "0"

// GroupIDPrefix turns a raw group id into a conversation id
// (the desktop's GROUPID_PREFIX).
const GroupIDPrefix = "g"

// chat.recommended actions. "recommened" is the client's own spelling.
const (
	ActionFriendRequest = "recommened.user"
	ActionLink          = "recommened.link"
	ActionCallTime      = "recommened.calltime"
	ActionMissCall      = "recommened.misscall"
	ActionCalling       = "recommened.calling"
	ActionReceiveCall   = "recommened.receivecall"
)

// IsCallAction reports the four recommened.* call-notice actions.
func IsCallAction(action string) bool {
	switch action {
	case ActionCallTime, ActionMissCall, ActionCalling, ActionReceiveCall:
		return true
	}
	return false
}

// GroupConversationID returns "g" + the raw group id. An id that already
// carries the prefix is returned unchanged.
func GroupConversationID(rawGroupID string) string {
	if rawGroupID == "" || strings.HasPrefix(rawGroupID, GroupIDPrefix) {
		return rawGroupID
	}
	return GroupIDPrefix + rawGroupID
}

// IsGroupConversationID reports a "g"-prefixed conversation id. User ids are
// numeric, so the prefix is unambiguous.
func IsGroupConversationID(conversationID string) bool {
	return len(conversationID) > len(GroupIDPrefix) && strings.HasPrefix(conversationID, GroupIDPrefix)
}

// LiveKind is the bridge's classification of a live wire message.
type LiveKind string

const (
	LiveKindText          LiveKind = "text"
	LiveKindLink          LiveKind = "link"
	LiveKindLocation      LiveKind = "location"
	LiveKindPhoto         LiveKind = "photo"
	LiveKindDoodle        LiveKind = "doodle"
	LiveKindGIF           LiveKind = "gif"
	LiveKindVideo         LiveKind = "video"
	LiveKindVoice         LiveKind = "voice"
	LiveKindFile          LiveKind = "file"
	LiveKindReaction      LiveKind = "reaction"
	LiveKindFriendRequest LiveKind = "friend_request"
	LiveKindCall          LiveKind = "call"
	LiveKindSticker       LiveKind = "sticker"
	LiveKindRecall        LiveKind = "recall"
	LiveKindPoll          LiveKind = "poll"
	LiveKindUnsupported   LiveKind = "unsupported"
)

// IsMedia reports kinds whose payload is a downloadable file.
func (k LiveKind) IsMedia() bool {
	switch k {
	case LiveKindPhoto, LiveKindDoodle, LiveKindGIF, LiveKindVideo, LiveKindVoice, LiveKindFile:
		return true
	}
	return false
}

// LiveMedia is the downloadable part of a media message. URL and ThumbURL are
// https only; an empty URL means the server did not hand out a link.
type LiveMedia struct {
	URL         string
	ThumbURL    string
	Title       string
	Description string
	FileExt     string
}

// LiveSticker is the identity of a chat.sticker: catId (alias cateId) and
// id (alias stickerId). CatID 0 is the built-in set. The bridge draws the
// static image URL from these ids; no sticker_detail RPC is made.
type LiveSticker struct {
	CatID int64
	ID    int64
}

// ReactionTarget is one rMsg entry. MsgID is gMsgID (the server msgId; the
// wire's "0" is stored as empty). CliMsgID is cMsgID, the cliMsgId, not a
// timestamp.
type ReactionTarget struct {
	MsgID    string
	CliMsgID string
	MsgType  string
}

// ReactionRemove is the rType that removes the sender's reaction.
const ReactionRemove = -1

// LiveReaction is a parsed chat.reaction content object.
type LiveReaction struct {
	Icon    string
	Type    int64
	Emoji   string
	Remove  bool
	Targets []ReactionTarget
}

// reactionIcons is the desktop default set (reactionMsgInfo): rType to rIcon.
var reactionIcons = map[int64]string{
	0:  ":>",
	20: ":-h",
	2:  ":-((",
	3:  "/-strong",
	32: ":o",
	5:  "/-heart",
}

// reactionEmoji maps the six desktop emoticon tokens to Unicode for Matrix.
var reactionEmoji = map[string]string{
	":>":       "\U0001F606", // haha
	":-h":      "\U0001F620", // angry: the web client draws "rage-emoji-icon"
	":-((":     "\U0001F622", // sad
	"/-strong": "\U0001F44D", // like (default)
	":o":       "\U0001F62E", // wow
	"/-heart":  "\u2764\ufe0f",
}

// ReactionEmoji returns the Matrix emoji for a desktop reaction. The icon
// token wins; rType is used only when the token is not one of the six.
// Anything else is not a known reaction and returns false.
func ReactionEmoji(icon string, rType int64) (string, bool) {
	if e, ok := reactionEmoji[icon]; ok {
		return e, true
	}
	if token, ok := reactionIcons[rType]; ok {
		return reactionEmoji[token], true
	}
	return "", false
}

// reactionOrder is the desktop picker order.
var reactionOrder = []string{"/-strong", "/-heart", ":>", ":o", ":-((", ":-h"}

// SupportedReactions lists the Matrix emoji Zalo PC can send, in picker order.
func SupportedReactions() []string {
	out := make([]string, len(reactionOrder))
	for i, icon := range reactionOrder {
		out[i] = reactionEmoji[icon]
	}
	return out
}

// plainEmoji drops variation selectors and skin tones, which Zalo has no
// equivalent for.
func plainEmoji(emoji string) string {
	return strings.Map(func(r rune) rune {
		if r == 0xFE0E || r == 0xFE0F || (r >= 0x1F3FB && r <= 0x1F3FF) {
			return -1
		}
		return r
	}, emoji)
}

// ReactionForEmoji is the reverse of ReactionEmoji. It never substitutes a
// different reaction: an emoji outside the six returns false.
func ReactionForEmoji(emoji string) (LiveReaction, bool) {
	plain := plainEmoji(emoji)
	for rType, icon := range reactionIcons {
		if canonical := reactionEmoji[icon]; plain != "" && plainEmoji(canonical) == plain {
			return LiveReaction{Icon: icon, Type: rType, Emoji: canonical}, true
		}
	}
	return LiveReaction{}, false
}

// ReactionForIcon looks up one of the six reactions by its Zalo token.
func ReactionForIcon(icon string) (LiveReaction, bool) {
	return ReactionForEmoji(reactionEmoji[icon])
}

// ReactionIDPrefix keeps reaction event ids apart from message ids. Zalo
// numbers them in a separate sequence.
const ReactionIDPrefix = "reaction:"

// ParseReactions reads one page of the socket's reaction queues: reacts[] for
// DMs and reactGroups[] for groups, where idTo is the bare group id.
func ParseReactions(raw json.RawMessage, selfUID string) (LastMsgsBatch, error) {
	var data struct {
		Reacts      json.RawMessage `json:"reacts"`
		ReactGroups json.RawMessage `json:"reactGroups"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return LastMsgsBatch{}, invalidf("reaction data: %v", err)
	}
	var batch LastMsgsBatch
	for _, list := range []struct {
		raw   json.RawMessage
		group bool
	}{{data.Reacts, false}, {data.ReactGroups, true}} {
		items, err := rawArray(list.raw)
		if err != nil {
			return LastMsgsBatch{}, err
		}
		for _, item := range items {
			msg, ok := parseLiveItem(item, list.group, selfUID)
			if !ok || msg.Kind != LiveKindReaction || msg.Reaction == nil {
				batch.Dropped++
				continue
			}
			msg.MsgID = ReactionIDPrefix + msg.ID()
			batch.Messages = append(batch.Messages, msg)
		}
	}
	return batch, nil
}

// LiveNotice is a chat.recommended content object turned into a notice.
// Params is the other user's id for recommened.user. DurationSeconds is
// content.duration, falling back to params.duration. The Call fields
// come from a call's params and are empty if Zalo did not state them.
type LiveNotice struct {
	Action          string
	Params          string
	Title           string
	Description     string
	DurationSeconds *float64
	CallType        string `json:",omitempty"`
	CallOutgoing    bool   `json:",omitempty"`
	CallDeclined    bool   `json:",omitempty"` // By this account.
}

// LiveMessage is one routed get-last-msgs item. ConversationID is the peer
// uid for a DM and "g" + raw group id for a group. FromUID and ToUID keep the
// wire values, including "0". SenderUID is the routed sender: the logged-in
// user's real uid when FromSelf (empty if unknown), else FromUID.
type LiveMessage struct {
	ConversationID  string
	IsGroup         bool
	MsgID           string
	CanonicalID     string `json:",omitempty"`
	CliMsgID        string
	FromUID         string
	ToUID           string
	SenderUID       string
	FromSelf        bool
	DisplayName     string
	WireType        string
	Kind            LiveKind
	TimestampMillis int64
	Text            string
	Media           *LiveMedia
	Sticker         *LiveSticker
	Reaction        *LiveReaction
	Notice          *LiveNotice
	Quote           *LiveQuote `json:",omitempty"`
	// Mentions refer to Text, or to Media.Title for a caption.
	Mentions []Mention `json:",omitempty"`
	// Recall is nil for a recall item that names no single message to remove.
	Recall *LiveRecall `json:",omitempty"`
	// Seen is what a read receipt says about this message. It is nil for this
	// account's own messages, reactions and recalls.
	Seen *SeenItem `json:",omitempty"`
	// Poll is set for LiveKindPoll. The sender is empty unless NamesSender.
	Poll *LivePoll `json:",omitempty"`
	// Location is set for LiveKindLocation.
	Location *LiveLocation `json:",omitempty"`
	// Unsupported is set when the payload was recognized but cannot be
	// rendered (unknown wire type, media without a URL, invalid reaction,
	// sticker without ids).
	Unsupported string
}

// LiveQuote is the message that a reply refers to. Text is the preview the
// sender attached, which is empty for most media.
type LiveQuote struct {
	MsgID    string
	CliMsgID string
	Text     string
}

func parseQuote(raw json.RawMessage) *LiveQuote {
	obj := contentObject(raw)
	id := func(key string) string {
		if s := wireID(obj[key]); s != "0" && s != "-1" {
			return s
		}
		return ""
	}
	quote := &LiveQuote{MsgID: id("globalMsgId"), CliMsgID: id("cliMsgId"), Text: wireString(obj, "msg")}
	if quote.MsgID == "" && quote.CliMsgID == "" {
		return nil
	}
	return quote
}

// ID returns the stable Matrix identity while retaining both wire IDs for echo matching.
func (m LiveMessage) ID() string {
	if m.CanonicalID != "" {
		return m.CanonicalID
	}
	if m.MsgID != "" {
		return m.MsgID
	}
	return m.CliMsgID
}

// LastMsgsBatch is one parsed get-last-msgs data object.
type LastMsgsBatch struct {
	Messages []LiveMessage
	// Receipts is filled only when the same data object already carries a
	// delivereds[] or groupSeens[] payload. Nothing is fetched here.
	Receipts []ReceiptEntry
	// Dropped counts items with no id or no routable conversation.
	Dropped int
	// PageMsgs counts official-account items, which are not routed.
	PageMsgs int
}

// ParseLastMsgs routes the decrypted get-last-msgs data object. The server
// ignores the requested threads, so every item is routed by its own fields:
// msgs by uidFrom/idTo ("0" is self), groupMsgs to "g" + idTo. Items that
// cannot be routed are counted, never filed under a guessed chat.
func ParseLastMsgs(raw json.RawMessage, selfUID string) (LastMsgsBatch, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return LastMsgsBatch{}, invalidf("get-last-msgs data is not an object")
	}
	var data struct {
		Msgs       json.RawMessage `json:"msgs"`
		GroupMsgs  json.RawMessage `json:"groupMsgs"`
		PageMsgs   json.RawMessage `json:"pageMsgs"`
		Delivereds json.RawMessage `json:"delivereds"`
		GroupSeens json.RawMessage `json:"groupSeens"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return LastMsgsBatch{}, invalidf("get-last-msgs data: %v", err)
	}
	var batch LastMsgsBatch
	for _, list := range []struct {
		raw   json.RawMessage
		group bool
	}{{data.Msgs, false}, {data.GroupMsgs, true}} {
		items, err := rawArray(list.raw)
		if err != nil {
			return LastMsgsBatch{}, err
		}
		for _, item := range items {
			msg, ok := parseLiveItem(item, list.group, selfUID)
			if !ok {
				batch.Dropped++
				continue
			}
			if msg.Kind == LiveKindRecall {
				batch.Messages = append(batch.Messages, parseRecalls(msg, item, selfUID)...)
				continue
			}
			batch.Messages = append(batch.Messages, msg)
		}
	}
	pages, err := rawArray(data.PageMsgs)
	if err != nil {
		return LastMsgsBatch{}, err
	}
	batch.PageMsgs = len(pages)
	if rawPresent(data.Delivereds) || rawPresent(data.GroupSeens) {
		receipts, err := parseReceiptLists(data.Delivereds, data.GroupSeens)
		if err != nil {
			return LastMsgsBatch{}, err
		}
		batch.Receipts = receipts
	}
	return batch, nil
}

func rawArray(raw json.RawMessage) ([]json.RawMessage, error) {
	if !rawPresent(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, invalidf("expected an array: %v", err)
	}
	return items, nil
}

// wireID reads an id field as the wire wrote it. Unlike jsStringish it keeps
// a literal 0, which is how the wire names the logged-in user.
func wireID(raw json.RawMessage) string {
	if s, ok := jsonStringValue(raw); ok {
		return strings.TrimSpace(s)
	}
	if n, ok := jsonInteger(raw); ok && canonicalNumberLiteral(raw, n) {
		return strconv.FormatInt(n, 10)
	}
	return ""
}

func wireString(obj map[string]json.RawMessage, key string) string {
	s, _ := jsonStringValue(obj[key])
	return s
}

func wireTimestamp(raw json.RawMessage) int64 {
	var ts int64
	if n, ok := jsonInteger(raw); ok {
		ts = n
	} else if s, ok := jsonStringValue(raw); ok {
		ts, _ = strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	}
	if ts > 0 && ts < 100000000000 {
		ts *= 1000
	}
	if ts < 0 {
		ts = 0
	}
	return ts
}

func parseLiveItem(raw json.RawMessage, group bool, selfUID string) (LiveMessage, bool) {
	var item map[string]json.RawMessage
	if err := json.Unmarshal(raw, &item); err != nil || item == nil {
		return LiveMessage{}, false
	}
	msgID, _ := optionalID(item["msgId"])
	cliMsgID, _ := optionalID(item["cliMsgId"])
	// Treat unassigned IDs like the phone history and send paths do.
	if msgID == "0" || msgID == "-1" {
		msgID = ""
	}
	if cliMsgID == "0" || cliMsgID == "-1" {
		cliMsgID = ""
	}
	if msgID == "" && cliMsgID == "" {
		return LiveMessage{}, false
	}
	from := wireID(item["uidFrom"])
	to := wireID(item["idTo"])
	isSelf := func(id string) bool { return id == SelfUID || (selfUID != "" && id == selfUID) }
	msg := LiveMessage{
		IsGroup:         group,
		MsgID:           msgID,
		CliMsgID:        cliMsgID,
		FromUID:         from,
		ToUID:           to,
		DisplayName:     wireString(item, "dName"),
		TimestampMillis: wireTimestamp(item["ts"]),
	}
	if from == "" {
		return LiveMessage{}, false
	}
	msg.FromSelf = isSelf(from)
	if msg.FromSelf {
		msg.SenderUID = selfUID
	} else {
		msg.SenderUID = from
	}
	switch {
	case group:
		if to == "" || isSelf(to) {
			return LiveMessage{}, false
		}
		msg.ConversationID = GroupConversationID(to)
	case to == "":
		return LiveMessage{}, false
	case msg.FromSelf && !isSelf(to):
		msg.ConversationID = to
	case !msg.FromSelf && isSelf(to):
		msg.ConversationID = from
	case msg.FromSelf && isSelf(to):
		// Send-to-self. The desktop files it under the real uid.
		if selfUID == "" {
			return LiveMessage{}, false
		}
		msg.ConversationID = selfUID
	default:
		return LiveMessage{}, false
	}
	if validateOpaqueID(msg.ConversationID, true) != nil || strings.Contains(msg.ConversationID, "/") {
		return LiveMessage{}, false
	}
	msg.WireType, _ = jsonStringValue(item["msgType"])
	classifyLiveContent(&msg, item["content"])
	if msg.Kind != LiveKindReaction && msg.Kind != LiveKindRecall {
		msg.Quote = parseQuote(item["quote"])
		if group {
			msg.Mentions = parseMentions(item["mentions"])
		}
		msg.Seen = parseSeenItem(msg, item)
	}
	return msg, true
}

// contentObject decodes content as an object. Some wire types (chat.reaction)
// carry the object as a JSON string.
func contentObject(raw json.RawMessage) map[string]json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if s, ok := jsonStringValue(raw); ok {
		raw = []byte(strings.TrimSpace(s))
	}
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	return obj
}

func classifyLiveContent(msg *LiveMessage, raw json.RawMessage) {
	text, isText := jsonStringValue(raw)
	switch msg.WireType {
	case "", WireTypeText:
		if isText && text != "" {
			msg.Kind = LiveKindText
			msg.Text = text
			return
		}
		// Formatted text arrives as an object with the plain text as its title.
		if title := wireString(contentObject(raw), "title"); !isText && title != "" {
			msg.Kind = LiveKindText
			msg.Text = title
			return
		}
		msg.Kind = LiveKindUnsupported
		msg.Unsupported = "text message without a text body"
		return
	case WireTypePhoto, WireTypeDoodle, WireTypeGIF, WireTypeVideo, WireTypeVoice, WireTypeFile:
		classifyLiveMedia(msg, contentObject(raw))
		return
	case WireTypeReaction:
		classifyLiveReaction(msg, contentObject(raw))
		return
	case WireTypeSticker:
		classifyLiveSticker(msg, contentObject(raw))
		return
	case WireTypeRecommended:
		classifyRecommended(msg, contentObject(raw))
		return
	case WireTypeUndo, WireTypeDelete:
		msg.Kind = LiveKindRecall
		return
	case WireTypePoll:
		classifyLivePoll(msg, contentObject(raw))
		return
	case WireTypeLocation:
		classifyLiveLocation(msg, contentObject(raw))
		return
	case WireTypeWebContent:
		obj := contentObject(raw)
		if href := httpsOnly(wireString(obj, "href")); href != "" {
			msg.Kind = LiveKindLink
			msg.Text = linkText(wireString(obj, "title"), href)
			return
		}
	}
	msg.Kind = LiveKindUnsupported
	msg.Unsupported = "message type " + msg.WireType
}

func linkText(title, href string) string {
	title = strings.TrimSpace(title)
	if title == "" || title == href {
		return href
	}
	return title + "\n" + href
}

func classifyLiveMedia(msg *LiveMessage, obj map[string]json.RawMessage) {
	switch msg.WireType {
	case WireTypePhoto:
		msg.Kind = LiveKindPhoto
	case WireTypeDoodle:
		msg.Kind = LiveKindDoodle
	case WireTypeGIF:
		msg.Kind = LiveKindGIF
	case WireTypeVideo:
		msg.Kind = LiveKindVideo
	case WireTypeVoice:
		msg.Kind = LiveKindVoice
	case WireTypeFile:
		msg.Kind = LiveKindFile
	}
	media := &LiveMedia{
		Title:       wireString(obj, "title"),
		Description: wireString(obj, "description"),
		FileExt:     wireString(obj, "fileExt"),
	}
	href := wireString(obj, "href")
	normal := wireString(obj, "normalUrl")
	hd := wireString(obj, "hdUrl")
	ori := wireString(obj, "oriUrl")
	switch msg.Kind {
	case LiveKindPhoto, LiveKindDoodle:
		// Largest rendition first; href is the photo itself on the wire.
		media.URL = firstHTTPS(ori, hd, normal, href)
	default:
		media.URL = firstHTTPS(href, ori, hd, normal)
	}
	media.ThumbURL = firstHTTPS(wireString(obj, "thumbUrl"), wireString(obj, "thumb"))
	if media.FileExt == "" {
		if params := contentObject(obj["params"]); params != nil {
			media.FileExt = wireString(params, "fileExt")
		}
	}
	msg.Media = media
	if obj == nil {
		msg.Unsupported = msg.WireType + " without a content object"
	} else if media.URL == "" {
		msg.Unsupported = msg.WireType + " without an https download URL"
	}
}

func classifyLiveReaction(msg *LiveMessage, obj map[string]json.RawMessage) {
	msg.Kind = LiveKindReaction
	icon, iconOK := jsonStringValue(obj["rIcon"])
	rType, typeOK := jsonInteger(obj["rType"])
	// _safeGetReactionContent: rIcon must be a short string, rType a number.
	if obj == nil || !iconOK || len(icon) > 32 || !typeOK {
		msg.Unsupported = "invalid reaction content"
		return
	}
	reaction := &LiveReaction{Icon: icon, Type: rType, Remove: rType == ReactionRemove}
	if !reaction.Remove {
		emoji, ok := ReactionEmoji(icon, rType)
		if !ok {
			msg.Unsupported = "unknown reaction " + strconv.FormatInt(rType, 10)
			return
		}
		reaction.Emoji = emoji
	}
	targets, err := rawArray(obj["rMsg"])
	if err != nil {
		msg.Unsupported = "invalid reaction target list"
		return
	}
	for _, rawTarget := range targets {
		var t map[string]json.RawMessage
		if json.Unmarshal(rawTarget, &t) != nil {
			continue
		}
		target := ReactionTarget{
			MsgID:    wireID(t["gMsgID"]),
			CliMsgID: wireID(t["cMsgID"]),
			MsgType:  wireID(t["msgType"]),
		}
		if target.MsgID == "0" {
			target.MsgID = ""
		}
		if target.CliMsgID == "0" {
			target.CliMsgID = ""
		}
		if target.MsgID == "" && target.CliMsgID == "" {
			continue
		}
		reaction.Targets = append(reaction.Targets, target)
	}
	if len(reaction.Targets) == 0 {
		msg.Unsupported = "reaction without a target message"
		return
	}
	msg.Reaction = reaction
}

func classifyRecommended(msg *LiveMessage, obj map[string]json.RawMessage) {
	action := wireString(obj, "action")
	notice := &LiveNotice{
		Action:      action,
		Title:       wireString(obj, "title"),
		Description: wireString(obj, "description"),
	}
	params := obj["params"]
	if s, ok := jsonStringValue(params); ok {
		notice.Params = strings.TrimSpace(s)
	} else {
		notice.Params = wireID(params)
	}
	switch {
	case action == ActionFriendRequest:
		msg.Kind = LiveKindFriendRequest
		msg.Notice = notice
	case IsCallAction(action):
		msg.Kind = LiveKindCall
		notice.readCall(contentObject(params))
		if d, ok := jsonNumber(obj["duration"]); ok && d >= 0 {
			notice.DurationSeconds = &d
		} else if p := contentObject(params); p != nil {
			if d, ok := jsonNumber(p["duration"]); ok && d >= 0 {
				notice.DurationSeconds = &d
			}
		}
		// params is a JSON blob for calls, not a user id.
		notice.Params = ""
		msg.Notice = notice
	case action == ActionLink:
		if href := httpsOnly(wireString(obj, "href")); href != "" {
			msg.Kind = LiveKindLink
			msg.Text = linkText(notice.Title, href)
			return
		}
		msg.Kind = LiveKindUnsupported
		msg.Unsupported = "link without an https URL"
	default:
		msg.Kind = LiveKindUnsupported
		if action == "" {
			msg.Unsupported = "chat.recommended without an action"
		} else {
			msg.Unsupported = "chat.recommended action " + action
		}
	}
}

// MessageStatus is the desktop bubble status (MSG_SENT..MSG_READ). It is a
// local UI enum: never send it and never compare it with cliMsgType.
type MessageStatus int

const (
	StatusOther     MessageStatus = -1
	StatusSent      MessageStatus = 1
	StatusDelivered MessageStatus = 2
	StatusSeen      MessageStatus = 3
	StatusRead      MessageStatus = 4
)

// ReceiptEntry is one reduced get-last-seen row (getDeliveredsFromData).
// ConversationID is "g" + groupId when groupId is set, else threadId, else
// deliveredUids[0]. groupSeens rows are forced to Seen.
type ReceiptEntry struct {
	ConversationID string
	IsGroup        bool
	MsgID          string
	CliMsgID       string
	Seen           bool
	SeenUIDs       []string
	DeliveredUIDs  []string
}

// Status returns the bubble status for one reader. A DM row with seen set
// and no seenUids counts as seen by the peer (the conversation id).
func (r ReceiptEntry) Status(uid string) MessageStatus {
	for _, s := range r.SeenUIDs {
		if s == uid {
			return StatusSeen
		}
	}
	if r.Seen && !r.IsGroup && len(r.SeenUIDs) == 0 && uid == r.ConversationID {
		return StatusSeen
	}
	for _, d := range r.DeliveredUIDs {
		if d == uid {
			return StatusDelivered
		}
	}
	return StatusSent
}

// Readers lists uids that have seen the message.
func (r ReceiptEntry) Readers() []string {
	if len(r.SeenUIDs) > 0 {
		return append([]string(nil), r.SeenUIDs...)
	}
	if r.Seen && !r.IsGroup && r.ConversationID != "" {
		return []string{r.ConversationID}
	}
	return nil
}

// DeliveredOnly lists uids with a delivered receipt and no seen receipt.
func (r ReceiptEntry) DeliveredOnly() []string {
	var out []string
	for _, uid := range r.DeliveredUIDs {
		if r.Status(uid) == StatusDelivered {
			out = append(out, uid)
		}
	}
	return out
}

// ParseLastSeen reduces a get-last-seen data object: delivereds[] and
// groupSeens[], each {msgId, cliMsgId, seen, seenUids[], deliveredUids[],
// groupId|threadId}.
func ParseLastSeen(raw json.RawMessage) ([]ReceiptEntry, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return nil, invalidf("get-last-seen data is not an object")
	}
	var data struct {
		Delivereds json.RawMessage `json:"delivereds"`
		GroupSeens json.RawMessage `json:"groupSeens"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, invalidf("get-last-seen data: %v", err)
	}
	return parseReceiptLists(data.Delivereds, data.GroupSeens)
}

func parseReceiptLists(delivereds, groupSeens json.RawMessage) ([]ReceiptEntry, error) {
	var out []ReceiptEntry
	for _, list := range []struct {
		raw       json.RawMessage
		groupSeen bool
	}{{delivereds, false}, {groupSeens, true}} {
		items, err := rawArray(list.raw)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if entry, ok := parseReceiptItem(item, list.groupSeen); ok {
				out = append(out, entry)
			}
		}
	}
	return out, nil
}

func parseReceiptItem(raw json.RawMessage, groupSeen bool) (ReceiptEntry, bool) {
	var item map[string]json.RawMessage
	if json.Unmarshal(raw, &item) != nil || item == nil {
		return ReceiptEntry{}, false
	}
	msgID, _ := optionalID(item["msgId"])
	cliMsgID, _ := optionalID(item["cliMsgId"])
	if msgID == "" && cliMsgID == "" {
		return ReceiptEntry{}, false
	}
	entry := ReceiptEntry{
		MsgID:         msgID,
		CliMsgID:      cliMsgID,
		SeenUIDs:      wireIDList(item["seenUids"]),
		DeliveredUIDs: wireIDList(item["deliveredUids"]),
	}
	seen := item["seen"]
	entry.Seen = groupSeen || (rawPresent(seen) && !jsonFalsy(seen))
	groupID := wireID(item["groupId"])
	if groupID == "0" {
		groupID = ""
	}
	switch {
	case groupID != "":
		entry.ConversationID = GroupConversationID(groupID)
		entry.IsGroup = true
	case groupSeen:
		return ReceiptEntry{}, false
	default:
		entry.ConversationID = wireID(item["threadId"])
		if entry.ConversationID == "" && len(entry.DeliveredUIDs) > 0 {
			entry.ConversationID = entry.DeliveredUIDs[0]
		}
	}
	if entry.ConversationID == "" || validateOpaqueID(entry.ConversationID, true) != nil {
		return ReceiptEntry{}, false
	}
	return entry, true
}

func wireIDList(raw json.RawMessage) []string {
	items, err := rawArray(raw)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if id := wireID(item); id != "" {
			out = append(out, id)
		}
	}
	return out
}
