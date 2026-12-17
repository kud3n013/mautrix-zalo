// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"testing"
)

func TestEvidenceBackedRequestModels(t *testing.T) {
	direct := DirectMessageRequest{ToID: "42", Message: "hello", ClientID: 99, IMEI: "imei"}
	raw, err := json.Marshal(direct)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"toid":"42","message":"hello","clientId":99,"imei":"imei"}` {
		t.Fatalf("direct body %s", raw)
	}
	group := GroupMessageRequest{Grid: "g7", Message: "hello", ClientID: 99, IMEI: "imei"}
	raw, err = json.Marshal(group)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"grid":"g7","message":"hello","clientId":99,"imei":"imei","visibility":0}` {
		t.Fatalf("group body %s", raw)
	}
	login := NewGetLoginInfoRequest("imei", "pc", 1700000000000)
	raw, err = json.Marshal(login)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"imei":"imei","computer_name":"pc","language":"vi","ts":1700000000000}` {
		t.Fatalf("login body %s", raw)
	}
}

func TestRequestModelsRejectMissingRequiredFields(t *testing.T) {
	if err := (DirectMessageRequest{}).Validate(); err == nil {
		t.Fatal("empty direct request accepted")
	}
	if err := (GroupMessageRequest{}).Validate(); err == nil {
		t.Fatal("empty group request accepted")
	}
}
