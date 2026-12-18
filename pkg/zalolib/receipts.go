package zalolib

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
)

// ReceiptStatus is shared by get-last-seen, deliveredv2, and seenv2. The
// server uses the same fields for both direct and group conversations.
type ReceiptStatus struct {
	MsgID         string   `json:"msgId,omitempty"`
	CliMsgID      string   `json:"cliMsgId,omitempty"`
	Seen          int      `json:"seen,omitempty"`
	SeenUIDs      []string `json:"seenUids,omitempty"`
	DeliveredUIDs []string `json:"deliveredUids,omitempty"`
	GroupID       string   `json:"groupId,omitempty"`
	ThreadID      string   `json:"threadId,omitempty"`
}

type ReceiptResponse struct {
	Delivereds []ReceiptStatus `json:"delivereds,omitempty"`
	GroupSeens []ReceiptStatus `json:"groupSeens,omitempty"`
}

// LastSeenRequest is intentionally small. The desktop sends its cursor map
// and IMEI; callers that have a different cursor shape should use
// GetLastSeenRaw rather than guessing fields here.
type LastSeenRequest struct {
	ThreadIDLocalMsgID map[string]string `json:"threadIdLocalMsgId,omitempty"`
	IMEI               string            `json:"imei,omitempty"`
}

type ReceiptRequest struct {
	ThreadID string
	GroupID  string
	MsgID    string
	CliMsgID string
	IMEI     string
	Group    bool
}

func (r ReceiptRequest) payload() (map[string]any, error) {
	if r.MsgID == "" && r.CliMsgID == "" {
		return nil, invalidf("receipt requires msgId or cliMsgId")
	}
	info := map[string]any{"data": []map[string]string{{"gmi": r.MsgID, "cmi": r.CliMsgID}}}
	if r.Group {
		if r.GroupID == "" {
			return nil, invalidf("group receipt requires groupId")
		}
		info["grid"] = r.GroupID
	} else if r.ThreadID != "" {
		info["senderId"] = r.ThreadID
	}
	encoded, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	return map[string]any{"msgInfos": string(encoded), "imei": r.IMEI}, nil
}

// GetLastSeen calls cmd 12009 and parses delivereds[] and groupSeens[].
func (c *APIClient) GetLastSeen(ctx context.Context, req LastSeenRequest) (ReceiptResponse, error) {
	response, err := c.call(ctx, "get_last_seen", "GET", req)
	if err != nil {
		return ReceiptResponse{}, err
	}
	var result ReceiptResponse
	if err := decodeAPIData(response.Body, &result); err != nil {
		return ReceiptResponse{}, err
	}
	return result, nil
}

func (c *APIClient) GetLastSeenRaw(ctx context.Context, payload json.RawMessage) (APIResponse, error) {
	if !json.Valid(payload) {
		return APIResponse{}, invalidf("last-seen payload is invalid JSON")
	}
	return c.call(ctx, "get_last_seen", "GET", json.RawMessage(payload))
}

// GetDeliveredV2 calls the direct or group deliveredv2 endpoint selected by
// req.Group. It does not update any Matrix state.
func (c *APIClient) GetDeliveredV2(ctx context.Context, req ReceiptRequest) (ReceiptResponse, error) {
	return c.receiptV2(ctx, req, false)
}

// GetSeenV2 calls the direct or group seenv2 endpoint selected by req.Group.
func (c *APIClient) GetSeenV2(ctx context.Context, req ReceiptRequest) (ReceiptResponse, error) {
	return c.receiptV2(ctx, req, true)
}

func (c *APIClient) receiptV2(ctx context.Context, req ReceiptRequest, seen bool) (ReceiptResponse, error) {
	payload, err := req.payload()
	if err != nil {
		return ReceiptResponse{}, err
	}
	name := "message_deliveredv2"
	if seen {
		name = "message_seenv2"
	}
	if req.Group && seen {
		name = "group_seenv2"
	} else if req.Group {
		name = "group_deliveredv2"
	}
	response, err := c.call(ctx, name, "POST", payload)
	if err != nil {
		return ReceiptResponse{}, err
	}
	var result ReceiptResponse
	if err := decodeAPIData(response.Body, &result); err != nil {
		return ReceiptResponse{}, err
	}
	return result, nil
}

// DeliveredV2 and SeenV2 are concise aliases for callers using the wire names.
func (c *APIClient) DeliveredV2(ctx context.Context, req ReceiptRequest) (ReceiptResponse, error) {
	return c.GetDeliveredV2(ctx, req)
}

func (c *APIClient) SeenV2(ctx context.Context, req ReceiptRequest) (ReceiptResponse, error) {
	return c.GetSeenV2(ctx, req)
}

// UnmarshalJSON accepts Zalo's string or numeric id representation without
// converting through float64.
func (r *ReceiptStatus) UnmarshalJSON(data []byte) error {
	var raw struct {
		MsgID         json.RawMessage `json:"msgId"`
		CliMsgID      json.RawMessage `json:"cliMsgId"`
		Seen          json.RawMessage `json:"seen"`
		SeenUIDs      []string        `json:"seenUids"`
		DeliveredUIDs []string        `json:"deliveredUids"`
		GroupID       json.RawMessage `json:"groupId"`
		ThreadID      json.RawMessage `json:"threadId"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var err error
	if r.MsgID, err = jsonID(raw.MsgID); err != nil {
		return fmt.Errorf("msgId: %w", err)
	}
	if r.CliMsgID, err = jsonID(raw.CliMsgID); err != nil {
		return fmt.Errorf("cliMsgId: %w", err)
	}
	if r.GroupID, err = jsonID(raw.GroupID); err != nil {
		return fmt.Errorf("groupId: %w", err)
	}
	if r.ThreadID, err = jsonID(raw.ThreadID); err != nil {
		return fmt.Errorf("threadId: %w", err)
	}
	r.Seen = jsonInt(raw.Seen)
	r.SeenUIDs = raw.SeenUIDs
	r.DeliveredUIDs = raw.DeliveredUIDs
	return nil
}

func jsonID(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", err
		}
		return s, nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return "", err
	}
	if _, err := strconv.ParseInt(n.String(), 10, 64); err != nil {
		return "", err
	}
	return n.String(), nil
}

func jsonInt(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		n, _ = strconv.Atoi(s)
	}
	return n
}
