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
