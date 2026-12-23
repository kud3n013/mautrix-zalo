// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-zalo/pkg/phonesync"
)

func TestCallShapeLogHasNoPrivateValues(t *testing.T) {
	b := newRecallBridge(t)
	var out bytes.Buffer
	b.login.Log = zerolog.New(&out)
	direct := map[string]any{"callId": 7001, "uidN": "2002", "uidFrom": "222", "uidTo": "111", "ts": 1, "status": "SECRET-status",
		"session": "SECRET-session", "rtpAddress": "192.0.2.7:9100", "SECRET key": 1, "900100200300": 1,
		"params": `{"Dname":"SECRET-name","sessId":"SECRET-sess","status":0,"extendData":"{\"callType\":1,\"serverAddr\":[{\"rtp\":\"192.0.2.8:1\"}]}"}`}
	b.signal(voip("request", direct), voip("SECRET act!", direct))
	b.signal(voip("group_request", with(with(with(groupRing(7001, 7), "groupName", "SECRET-group"), "ts", 1), "groupNoiseId", "4200100200300")))
	b.signal(voip("group_end_call", map[string]any{"id": 7001, "hostCall": 222, "fromId": 111, "userId": 222, "reason": 2}))
	b.signal(voip("group_end_call", map[string]any{"id": 7001, "hostCall": 222, "fromId": 0, "userId": 333, "reason": "SECRET"}))
	// The age depends on the clock, so its digits can match an ID by chance.
	log := regexp.MustCompile(`"age":[0-9.]+`).ReplaceAllString(out.String(), `"age":0`)
	for _, private := range []string{"SECRET", "192.0.2", "900100200300", "4200100200300", "Bao", "2002", "222", "333"} {
		if strings.Contains(log, private) {
			t.Errorf("log contains %q: %s", private, log)
		}
	}
	for _, want := range []string{`"level":"debug"`, `"cmd":601`, `"group":false`, `"group":true`, `"act":"request"`, `"act":"group_request"`, `"act":"(other)"`,
		`"params_keys":["Dname","extendData","sessId","status"]`, `"extend_data_keys":["callType","serverAddr"]`, `"raw_call_type":"1"`, `"raw_call_type":"7"`,
		`"status":"(other)"`, `"params_status":"0"`, `"rtpAddress"`, `"partnerInfo"`, `"no_alert":"too old"`,
		`"group_noise_id":"13 digits"`, `"reason":"2"`, `"fromId_is":"self"`, `"userId_is":"host"`, `"fromId_is":"server"`, `"userId_is":"other"`, `"reason":"(other)"`} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %s: %s", want, log)
		}
	}
}

func TestIDMapFormShowsNoID(t *testing.T) {
	for want, v := range map[string]any{
		"object of 1, 9 digits to 19 digits":        map[string]any{"900100200": "2002000000000000002"},
		"object of 1, 19 digits to 9 digits":        `{"2002000000000000002":900100200}`,
		"list of 1 with [noiseId userId]":           []any{map[string]any{"userId": 900100200, "noiseId": "2002000000000000002"}},
		"list of 2, 19 digits":                      []any{"2002000000000000002", "2002000000000000003"},
		"empty list":                                []any{},
		"empty object":                              map[string]any{},
		"not an object":                             "2002000000000000002",
		"object of 1, 6 characters to 6 characters": map[string]any{"SECRET": "SECRET"},
	} {
		if got := idMapForm(v); got != want {
			t.Errorf("idMapForm(%v) = %q, want %q", v, got, want)
		}
	}
}

func TestUnknownFramesAreLoggedOnce(t *testing.T) {
	var out bytes.Buffer
	log := zerolog.New(&out)
	trace := make(frameTrace)
	controls := []any{
		map[string]any{"content": map[string]any{"act_type": "phone", "act": "ring", "data": "SECRET"}},
		map[string]any{"content": map[string]any{"act_type": "voip", "act": "request"}},
		"SECRET",
	}
	for range 3 {
		trace.log(&log, phonesync.Event{Cmd: 601}, controls)
		trace.log(&log, phonesync.Event{Cmd: 604, Payload: map[string]any{"data": map[string]any{"voip": "SECRET"}}}, nil)
		trace.log(&log, phonesync.Event{Cmd: 700, SubCmd: 2, Payload: map[string]any{"data": "SECRET"}}, nil)
		trace.log(&log, phonesync.Event{Cmd: 501, Payload: map[string]any{"data": "SECRET"}}, nil)
	}
	got := out.String()
	if n := strings.Count(got, "\n"); n != 4 || strings.Contains(got, "SECRET") || strings.Contains(got, `"cmd":501`) ||
		!strings.Contains(got, `"act_type":"phone","act":"ring"`) || !strings.Contains(got, `"cmd":604`) || !strings.Contains(got, `"cmd":700,"sub_cmd":2`) {
		t.Fatalf("%d lines: %s", n, got)
	}
}
