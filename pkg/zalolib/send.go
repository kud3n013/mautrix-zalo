package zalolib

import "strings"

// SendKind is the kind of outbound payload. Only text is a candidate for a
// future transport. Media has no upload endpoint in the open tree.
type SendKind string

const (
	SendText  SendKind = "text"
	SendMedia SendKind = "media"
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

// SendRequest is an outbound message. It carries no URL, host, or body
// encoding. Those are not in the open tree.
type SendRequest struct {
	Kind           SendKind `json:"kind"`
	ConversationID string   `json:"conversationId"`
	Text           string   `json:"text,omitempty"`
	Quote          *Quote   `json:"quote,omitempty"`
}

// SendResult is what a transport would return. RemoteID stays empty: this
// package never invents a message id.
type SendResult struct {
	RemoteID string `json:"remoteId,omitempty"`
}

// Validate checks the local shape. Text must be non-empty after trim and
// must not be a recall placeholder. Media is ErrUnsupported. Unknown kinds
// are ErrUnsupported. A valid text request does not mean it can be sent.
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
	case SendMedia:
		return unsupported("media upload endpoint is not in the open tree")
	case "":
		return invalidf("send kind is empty")
	default:
		return unsupported("send kind " + string(r.Kind))
	}
}
