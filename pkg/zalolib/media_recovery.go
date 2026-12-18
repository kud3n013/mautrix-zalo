package zalolib

import (
	"context"
	"encoding/json"
)

// RenewLinkRequest and CloudDownloadRequest keep the payload opaque except for
// the documented fields. The live adapter can add account/session fields
// without this layer guessing them.
type RenewLinkRequest struct {
	Href     string `json:"href,omitempty"`
	MsgID    string `json:"msgId,omitempty"`
	CliMsgID string `json:"cliMsgId,omitempty"`
}

type CloudDownloadRequest struct {
	Href  string `json:"href,omitempty"`
	Path  string `json:"path,omitempty"`
	MsgID string `json:"msgId,omitempty"`
}

// RenewLink calls cmd 12094. It returns the raw response because the desktop
// has multiple link fields depending on media kind.
func (c *APIClient) RenewLink(ctx context.Context, req RenewLinkRequest) (APIResponse, error) {
	if req.Href == "" && req.MsgID == "" && req.CliMsgID == "" {
		return APIResponse{}, invalidf("renewlink requires href or message identity")
	}
	return c.call(ctx, "message_renewlink", "POST", req)
}

// DownloadCloud calls cmd 12509. Its response is kept raw: cloud downloads
// can return a URL envelope or bytes depending on the media row.
func (c *APIClient) DownloadCloud(ctx context.Context, req CloudDownloadRequest) (APIResponse, error) {
	if req.Href == "" && req.Path == "" && req.MsgID == "" {
		return APIResponse{}, invalidf("cloud download requires href, path, or message id")
	}
	return c.call(ctx, "cloud_download", "POST", req)
}

// RenewLinkRaw and DownloadCloudRaw are escape hatches for fields learned by
// another protocol branch. Raw JSON is passed through unchanged after syntax
// validation; no multipart or cloud schema is invented here.
func (c *APIClient) RenewLinkRaw(ctx context.Context, payload json.RawMessage) (APIResponse, error) {
	if !json.Valid(payload) {
		return APIResponse{}, invalidf("renewlink payload is invalid JSON")
	}
	return c.call(ctx, "message_renewlink", "POST", json.RawMessage(payload))
}

func (c *APIClient) DownloadCloudRaw(ctx context.Context, payload json.RawMessage) (APIResponse, error) {
	if !json.Valid(payload) {
		return APIResponse{}, invalidf("cloud download payload is invalid JSON")
	}
	return c.call(ctx, "cloud_download", "POST", json.RawMessage(payload))
}
