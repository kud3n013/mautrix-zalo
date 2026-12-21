// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"encoding/json"
	"testing"
)

func TestGlobalIDMappings(t *testing.T) {
	for _, raw := range []string{
		`{"peer":"1234567890123456789","extra":"123"}`,
		`{"data":{"peer":1234567890123456789,"other":"0"}}`,
		`{"data":{"data":{"peer":"1234567890123456789","other":null}}}`,
	} {
		var response map[string]any
		if err := decodeJSON([]byte(raw), &response); err != nil {
			t.Fatal(err)
		}
		got, err := globalIDMappings(response, []string{"peer", "other"})
		if err != nil || len(got) != 1 || got["peer"] != "1234567890123456789" {
			t.Fatalf("unexpected mapping %v, %v", got, err)
		}
	}
	if _, err := globalIDMappings(map[string]any{"data": map[string]any{"error_code": json.Number("42")}}, []string{"peer"}); err == nil {
		t.Fatal("ignored inner error")
	}
}
