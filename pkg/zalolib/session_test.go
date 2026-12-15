package zalolib

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func sampleRecord(key string) SessionRecord {
	features := json.RawMessage(`{"socket":{"enable_chat_socket":true},"enableVoice":true}`)
	now := int64(1_700_000_000_000)
	clock := float64(1_700_000_000)
	return SessionRecord{
		Version:  SessionVersion,
		ClientID: "client-test-id-123",
		Info: LoginInfo{
			Config: LoginConfig{
				UID:         NewJSONString("12345678"),
				CurrentTime: &clock,
				Settings:    LoginSettings{Features: features},
			},
			UIN:              NewJSONString("12345678"),
			DecryptKey:       key,
			RequestStartTime: &now,
		},
	}
}

func TestSessionRecordFixture(t *testing.T) {
	const raw = `{
	  "version": 1,
	  "clientId": "client-test-id-123",
	  "info": {
	    "config": {
	      "uid": "12345678",
	      "settings": { "features": { "enableVoice": true } }
	    },
	    "UIN": "12345678",
	    "decryptKey": "dummy-decrypt-key"
	  }
	}`
	var rec SessionRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		t.Fatal(err)
	}
	if err := rec.Validate(); err != nil {
		t.Fatal(err)
	}
	if !rec.Matches("client-test-id-123", "12345678") {
		t.Fatal("expected match")
	}
	if rec.Matches("other", "12345678") || rec.Matches("client-test-id-123", "999") {
		t.Fatal("unexpected match")
	}
	enabled, known := rec.ChatSocketEnabled()
	if known || enabled {
		t.Fatalf("socket flag known=%v enabled=%v", known, enabled)
	}
	body, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var again SessionRecord
	if err := json.Unmarshal(body, &again); err != nil {
		t.Fatal(err)
	}
	if again.ClientID != rec.ClientID || again.Info.DecryptKey != rec.Info.DecryptKey || again.Info.Config.UID.String() != "12345678" {
		t.Fatalf("round trip %+v", again)
	}
}

func TestSessionNumericUIDPreserved(t *testing.T) {
	const raw = `{"version":1,"clientId":"c","info":{"config":{"uid":12345678,"current_time":10,"settings":{"features":{}}},"UIN":12345678,"decryptKey":"dummy-decrypt-key","requestStartTime":1000}}`
	var rec SessionRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		t.Fatal(err)
	}
	if err := rec.Validate(); err != nil {
		t.Fatal(err)
	}
	if rec.Info.Config.UID.String() != "12345678" || rec.Info.UIN.String() != "12345678" {
		t.Fatalf("uid %s uin %s", rec.Info.Config.UID, rec.Info.UIN)
	}
	body, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"uid":12345678`) || !strings.Contains(string(body), `"UIN":12345678`) {
		t.Fatalf("numeric id was rewritten: %s", body)
	}
	enabled, known := rec.ChatSocketEnabled()
	if known || enabled {
		t.Fatal("empty features should not claim a socket flag")
	}
}

func TestSessionValidationRejects(t *testing.T) {
	cases := []string{
		`{"version":2,"clientId":"c","info":{"config":{"uid":"1","settings":{"features":{}}},"UIN":"1","decryptKey":"k"}}`,
		`{"version":1,"clientId":"","info":{"config":{"uid":"1","settings":{"features":{}}},"UIN":"1","decryptKey":"k"}}`,
		`{"version":1,"clientId":1,"info":{"config":{"uid":"1","settings":{"features":{}}},"UIN":"1","decryptKey":"k"}}`,
		`{"version":1,"clientId":"c","info":{"config":{"uid":0,"settings":{"features":{}}},"UIN":"1","decryptKey":"k"}}`,
		`{"version":1,"clientId":"c","info":{"config":{"uid":"","settings":{"features":{}}},"UIN":"1","decryptKey":"k"}}`,
		`{"version":1,"clientId":"c","info":{"config":{"uid":"1","settings":{"features":null}},"UIN":"1","decryptKey":"k"}}`,
		`{"version":1,"clientId":"c","info":{"config":{"uid":"1","settings":{"features":0}},"UIN":"1","decryptKey":"k"}}`,
		`{"version":1,"clientId":"c","info":{"config":{"uid":"1","settings":{"features":""}},"UIN":"1","decryptKey":"k"}}`,
		`{"version":1,"clientId":"c","info":{"config":{"uid":"1","settings":{"features":{}}},"UIN":0,"decryptKey":"k"}}`,
		`{"version":1,"clientId":"c","info":{"config":{"uid":"1","settings":{"features":{}}},"UIN":"1","decryptKey":""}}`,
		`{"version":1,"clientId":"c","info":{"config":{"uid":1e2,"settings":{"features":{}}},"UIN":"1","decryptKey":"k"}}`,
		`{"version":"1","clientId":"c","info":{"config":{"uid":"1","settings":{"features":{}}},"UIN":"1","decryptKey":"k"}}`,
	}
	for i, raw := range cases {
		var rec SessionRecord
		err := json.Unmarshal([]byte(raw), &rec)
		if err == nil {
			err = rec.Validate()
		}
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("case %d: got %v", i, err)
		}
		if strings.Contains(err.Error(), "dummy") {
			t.Fatalf("case %d leaked: %v", i, err)
		}
	}
}

func TestSessionTruthyFeatures(t *testing.T) {
	raw := `{"version":1,"clientId":"c","info":{"config":{"uid":"1","settings":{"features":[]}},"UIN":"0","decryptKey":"k"}}`
	var rec SessionRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		t.Fatal(err)
	}
	if err := rec.Validate(); err != nil {
		t.Fatal(err)
	}
	socket := `{"version":1,"clientId":"c","info":{"config":{"uid":"1","settings":{"features":{"socket":{"enable_chat_socket":false}}}},"UIN":"1","decryptKey":"k"}}`
	if err := json.Unmarshal([]byte(socket), &rec); err != nil {
		t.Fatal(err)
	}
	enabled, known := rec.ChatSocketEnabled()
	if !known || enabled {
		t.Fatalf("known %v enabled %v", known, enabled)
	}
}

func TestRebaseServerClock(t *testing.T) {
	rec := sampleRecord("dummy-decrypt-key")
	next, err := rec.RebaseServerClock(time.UnixMilli(1_700_000_010_000))
	if err != nil {
		t.Fatal(err)
	}
	if *next.Info.Config.CurrentTime != 1_700_000_010 {
		t.Fatalf("clock %v", *next.Info.Config.CurrentTime)
	}
	if *next.Info.RequestStartTime != 1_700_000_010_000 {
		t.Fatalf("start %d", *next.Info.RequestStartTime)
	}
	if *rec.Info.Config.CurrentTime != 1_700_000_000 || *rec.Info.RequestStartTime != 1_700_000_000_000 {
		t.Fatal("rebase mutated the stored record")
	}
	rec.Info.Config.CurrentTime = nil
	if _, err := rec.RebaseServerClock(time.UnixMilli(1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("got %v", err)
	}
}

func TestSessionRedaction(t *testing.T) {
	rec := sampleRecord("dummy-decrypt-key")
	rendered := fmt.Sprintf("%v %+v %#v", rec, rec, rec)
	if strings.Contains(rendered, "dummy-decrypt-key") {
		t.Fatalf("leaked: %s", rendered)
	}
	if !strings.Contains(rendered, RedactedMarker) || !strings.Contains(rendered, "12345678") {
		t.Fatalf("rendered %s", rendered)
	}
}
