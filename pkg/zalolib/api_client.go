package zalolib

import (
	"context"
	"encoding/json"
	"fmt"

	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

// APIRequest is the authenticated, encrypted-parameter boundary used by the
// live HTTP adapter. Payload is plaintext protocol data; the adapter owns
// ParamCipher, cookies, and response decryption.
type APIRequest struct {
	Endpoint transport.Endpoint
	Method   string
	Payload  json.RawMessage
}

// APIResponse is deliberately raw. The live adapter may need to decrypt an
// envelope before a feature-specific response type can be selected.
type APIResponse struct {
	StatusCode int
	Body       []byte
}

// APIDoer is injected so this protocol package cannot accidentally bypass the
// bridge's network policy or print session secrets.
type APIDoer func(context.Context, APIRequest) (APIResponse, error)

// APIClient exposes named Zalo HTTP operations without owning credentials.
type APIClient struct {
	Do APIDoer
}

func (c *APIClient) call(ctx context.Context, name, method string, payload any) (APIResponse, error) {
	if ctx == nil {
		return APIResponse{}, invalidf("nil context")
	}
	if c == nil || c.Do == nil {
		return APIResponse{}, protocolUnavailable(name)
	}
	endpoint, ok := transport.EndpointByName(name)
	if !ok {
		return APIResponse{}, fmt.Errorf("%w: endpoint %s", ErrInvalid, name)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return APIResponse{}, fmt.Errorf("zalo: encode %s request: %w", name, err)
	}
	response, err := c.Do(ctx, APIRequest{Endpoint: endpoint, Method: method, Payload: body})
	if err != nil {
		return APIResponse{}, err
	}
	if response.StatusCode != 0 && (response.StatusCode < 200 || response.StatusCode >= 300) {
		return APIResponse{}, fmt.Errorf("zalo: %s HTTP status %d", name, response.StatusCode)
	}
	return response, nil
}

func decodeAPIData(body []byte, out any) error {
	if len(body) == 0 {
		return invalidf("empty API response")
	}
	var envelope struct {
		ErrorCode    int64           `json:"error_code"`
		ErrorMessage string          `json:"error_message"`
		Message      string          `json:"message"`
		Data         json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("zalo: decode API response: %w", err)
	}
	if envelope.ErrorCode != 0 {
		message := envelope.ErrorMessage
		if message == "" {
			message = envelope.Message
		}
		return fmt.Errorf("zalo: API error %d: %s", envelope.ErrorCode, message)
	}
	data := envelope.Data
	if len(data) == 0 || string(data) == "null" {
		data = body
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("zalo: decode API data: %w", err)
	}
	return nil
}
