// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"strings"
)

// DirectMessageRequest is the evidence-backed body for /api/message/sms.
type DirectMessageRequest struct {
	ToID           string          `json:"toid"`
	Message        string          `json:"message"`
	ClientID       uint64          `json:"clientId"`
	IMEI           string          `json:"imei"`
	TextProperties json.RawMessage `json:"textProperties,omitempty"`
}

func (r DirectMessageRequest) Validate() error {
	if err := validateOpaqueID(r.ToID, true); err != nil {
		return invalidf("toid: %v", err)
	}
	if strings.TrimSpace(r.Message) == "" {
		return invalidf("message is empty")
	}
	if r.ClientID == 0 {
		return invalidf("clientId is zero")
	}
	if strings.TrimSpace(r.IMEI) == "" {
		return invalidf("imei is empty")
	}
	if len(r.TextProperties) > 0 && !json.Valid(r.TextProperties) {
		return invalidf("textProperties is invalid JSON")
	}
	return nil
}

// GroupMessageRequest is the evidence-backed body for /api/group/sendmsg.
type GroupMessageRequest struct {
	Grid           string          `json:"grid"`
	Message        string          `json:"message"`
	ClientID       uint64          `json:"clientId"`
	IMEI           string          `json:"imei"`
	Visibility     int             `json:"visibility"`
	TextProperties json.RawMessage `json:"textProperties,omitempty"`
}

func (r GroupMessageRequest) Validate() error {
	if err := validateOpaqueID(r.Grid, true); err != nil {
		return invalidf("grid: %v", err)
	}
	if strings.TrimSpace(r.Message) == "" {
		return invalidf("message is empty")
	}
	if r.ClientID == 0 {
		return invalidf("clientId is zero")
	}
	if strings.TrimSpace(r.IMEI) == "" {
		return invalidf("imei is empty")
	}
	if r.Visibility != 0 {
		return invalidf("visibility must be zero")
	}
	if len(r.TextProperties) > 0 && !json.Valid(r.TextProperties) {
		return invalidf("textProperties is invalid JSON")
	}
	return nil
}

// GetLoginInfoRequest is the ParamCipher payload for /api/login/getLoginInfo.
type GetLoginInfoRequest struct {
	IMEI         string `json:"imei"`
	ComputerName string `json:"computer_name"`
	Language     string `json:"language"`
	TS           int64  `json:"ts"`
}

func NewGetLoginInfoRequest(imei, computerName string, ts int64) GetLoginInfoRequest {
	return GetLoginInfoRequest{IMEI: imei, ComputerName: computerName, Language: "vi", TS: ts}
}
