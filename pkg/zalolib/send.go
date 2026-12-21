package zalolib

import (
	"encoding/json"
	"errors"
	"strings"

	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

// ErrUploadBodyUnspecified is returned when the desktop identifies an upload
// command but the multipart schema is not established by the protocol notes.
// Callers may inspect the endpoint metadata, but must not send guessed fields.
var ErrUploadBodyUnspecified = errors.New("zalo: media upload body schema is unspecified")

// SendKind is the protocol kind of an outbound payload. These values are
// local names; they are not the desktop UI enum or Sync V2 protobuf numbers.
type SendKind string

const (
	SendText    SendKind = "text"
	SendSticker SendKind = "sticker"
	SendPhoto   SendKind = "photo"
	SendFile    SendKind = "file"
	SendVoice   SendKind = "voice"
	SendVideo   SendKind = "video"
	// SendMedia is retained as a deliberately generic, unsupported kind. New
	// callers must choose one of the concrete media kinds above.
	SendMedia SendKind = "media"
)

const (
	CliMsgTypeText    = 1
	CliMsgTypeVoice   = 31
	CliMsgTypePhoto   = 32
	CliMsgTypeSticker = 36
	CliMsgTypeFile    = 46
)

// Quote is the quote sub-TLV as integer strings, not float64. The desktop
// parser casts cliMsgId and globalMsgId through f64; this struct does not.
type Quote struct {
	OwnerID     string `json:"ownerId,omitempty"`
	CliMsgID    string `json:"cliMsgId,omitempty"`
	GlobalMsgID string `json:"globalMsgId,omitempty"`
	CliMsgType  *int32 `json:"cliMsgType,omitempty"`
	TS          *int64 `json:"ts,omitempty"`
	TTL         *int64 `json:"ttl,omitempty"`
	Msg         string `json:"msg,omitempty"`
	FromD       string `json:"fromD,omitempty"`
}

func (q Quote) Validate() error {
	if err := validateOpaqueID(q.OwnerID, false); err != nil {
		return invalidf("quote ownerId: %v", err)
	}
	if err := validateOpaqueID(q.CliMsgID, false); err != nil {
		return invalidf("quote cliMsgId: %v", err)
	}
	if err := validateOpaqueID(q.GlobalMsgID, false); err != nil {
		return invalidf("quote globalMsgId: %v", err)
	}
	if q.OwnerID == "" && q.CliMsgID == "" && q.GlobalMsgID == "" && q.Msg == "" {
		return invalidf("quote has no identity")
	}
	return nil
}

// SendRequest is the transport-neutral input for an outbound message. Media
// fields are metadata for the next transport layer; this package never makes
// up a multipart upload layout.
type SendRequest struct {
	Kind           SendKind `json:"kind"`
	ConversationID string   `json:"conversationId"`
	Text           string   `json:"text,omitempty"`
	Quote          *Quote   `json:"quote,omitempty"`
	Group          bool     `json:"group,omitempty"`

	MediaURL   string `json:"mediaUrl,omitempty"`
	FileName   string `json:"fileName,omitempty"`
	MIMEType   string `json:"mimeType,omitempty"`
	DurationMS int64  `json:"durationMs,omitempty"`
	ClientID   string `json:"clientId,omitempty"`
	IMEI       string `json:"imei,omitempty"`

	StickerCatID string `json:"stickerCatId,omitempty"`
	StickerID    string `json:"stickerId,omitempty"`
	StickerType  int    `json:"stickerType,omitempty"`
}

// SendResult is what a transport would return. RemoteID stays empty: this
// package never invents a message id.
type SendResult struct {
	RemoteID string `json:"remoteId,omitempty"`
}

// OutboundCall identifies the real Zalo command without claiming that an
// upload body has been reverse engineered. Body is populated only for the
// evidence-backed sticker command.
type OutboundCall struct {
	Endpoint       transport.Endpoint
	ConversationID string
	CLIMessageType int
	Body           json.RawMessage
}

// OutboundPlan keeps the ordered HTTP operations for one send. Voice has a
// required upload operation followed by voicemp3; the other supported kinds
// have one operation.
type OutboundPlan struct {
	Calls []OutboundCall
}

// BuildOutboundPlan returns both voice operations instead of silently
// dropping the second command.
func (r SendRequest) BuildOutboundPlan() (OutboundPlan, error) {
	call, err := r.BuildOutboundCall()
	plan := OutboundPlan{Calls: []OutboundCall{call}}
	if r.Kind != SendVoice {
		return plan, err
	}
	if call.Endpoint.Path == "" {
		return plan, err
	}
	name := "message_voicemp3"
	if r.Group {
		name = "group_sendmp3"
	}
	endpoint, ok := transport.EndpointByName(name)
	if !ok {
		return plan, invalidf("missing endpoint %s", name)
	}
	plan.Calls = append(plan.Calls, OutboundCall{
		Endpoint: endpoint, ConversationID: r.ConversationID, CLIMessageType: CliMsgTypeVoice,
	})
	return plan, err
}

func (c OutboundCall) HasBody() bool { return len(c.Body) != 0 }

// BuildOutboundCall selects the endpoint, command id, and cliMsgType for a
// send. For photo, file, and voice it returns the exact endpoint metadata and
// ErrUploadBodyUnspecified rather than guessing a multipart schema.
func (r SendRequest) BuildOutboundCall() (OutboundCall, error) {
	if err := r.Validate(); err != nil {
		return OutboundCall{}, err
	}
	name := ""
	cliType := 0
	switch r.Kind {
	case SendText:
		name, cliType = "message_text", CliMsgTypeText
	case SendSticker:
		if r.Group {
			name = "group_sticker"
		} else {
			name = "message_sticker"
		}
		cliType = CliMsgTypeSticker
	case SendPhoto:
		if r.Group {
			name = "group_photo"
		} else {
			name = "message_photo"
		}
		cliType = CliMsgTypePhoto
	case SendFile:
		if r.Group {
			name = "group_sharefile_full"
		} else {
			name = "message_sharefile_full"
		}
		cliType = CliMsgTypeFile
	case SendVoice:
		if r.Group {
			name = "group_voice_upload"
		} else {
			name = "message_voice_upload"
		}
		cliType = CliMsgTypeVoice
	default:
		return OutboundCall{}, unsupported("send kind " + string(r.Kind))
	}
	endpoint, ok := transport.EndpointByName(name)
	if !ok {
		return OutboundCall{}, invalidf("missing endpoint %s", name)
	}
	call := OutboundCall{Endpoint: endpoint, ConversationID: r.ConversationID, CLIMessageType: cliType}
	if r.Kind == SendText {
		return call, nil
	}
	if r.Kind == SendSticker {
		stickerBody := map[string]any{
			"stickerId": r.StickerID,
			"cateId":    r.StickerCatID,
			"type":      r.StickerType,
		}
		if r.Group {
			stickerBody["grid"] = r.ConversationID
		} else {
			stickerBody["toid"] = r.ConversationID
		}
		if r.ClientID != "" {
			stickerBody["clientId"] = r.ClientID
		}
		if r.IMEI != "" {
			stickerBody["imei"] = r.IMEI
		}
		body, err := json.Marshal(stickerBody)
		if err != nil {
			return OutboundCall{}, err
		}
		call.Body = body
		return call, nil
	}
	return call, ErrUploadBodyUnspecified
}

// Validate checks the local shape. Concrete media kinds are accepted so a
// caller can select the protocol operation; generic media remains fail-closed.
func (r SendRequest) Validate() error {
	if err := validateOpaqueID(r.ConversationID, true); err != nil {
		return invalidf("conversationId: %v", err)
	}
	switch r.Kind {
	case SendText:
		if strings.TrimSpace(r.Text) == "" {
			return invalidf("text is empty")
		}
		if r.Text == PlaceholderRecalled || r.Text == PlaceholderDeleted {
			return ErrRecallPlaceholder
		}
		if r.Quote != nil {
			if err := r.Quote.Validate(); err != nil {
				return err
			}
		}
		return nil
	case SendSticker, SendPhoto, SendFile, SendVoice, SendVideo:
		return nil
	case SendMedia:
		return unsupported("generic media send kind")
	case "":
		return invalidf("send kind is empty")
	default:
		return unsupported("send kind " + string(r.Kind))
	}
}
