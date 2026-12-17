// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"testing"
)

func TestWSFrameCodecUsesLittleEndianHeaderAndJSONBody(t *testing.T) {
	frame, err := EncodeFrame(592, 7, 1, map[string]any{"id": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(frame) < 4 || frame[0] != 1 || frame[1] != 0x50 || frame[2] != 0x02 || frame[3] != 7 {
		t.Fatalf("header %v", frame[:min(len(frame), 4)])
	}
	decoded, err := DecodeFrame(frame)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Version != 1 || decoded.Cmd != 592 || decoded.SubCmd != 7 {
		t.Fatalf("decoded header %+v", decoded)
	}
	var payload map[string]string
	if err := json.Unmarshal(decoded.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["id"] != "x" {
		t.Fatalf("payload %v", payload)
	}
}

func TestWSFrameCodecRejectsTruncatedAndInvalidJSON(t *testing.T) {
	for _, raw := range [][]byte{{}, {1, 2, 3}, {1, 2, 3, 4, '{'}} {
		if _, err := DecodeFrame(raw); err == nil {
			t.Fatalf("accepted %x", raw)
		}
	}
}

func TestWSEventRoutingMatchesObservedCommandSets(t *testing.T) {
	for _, cmd := range []uint16{501, 510, 511, 513, 514, 515, 517, 518, 521, 534, 570} {
		if got := RouteEvent(cmd); got != EventChat {
			t.Fatalf("cmd %d routed as %v", cmd, got)
		}
	}
	for _, cmd := range []uint16{1, 2, 4} {
		if got := RouteEvent(cmd); got == EventChat {
			t.Fatalf("control cmd %d routed as chat", cmd)
		}
	}
	for _, cmd := range []uint16{601, 602, 603, 604} {
		if got := RouteEvent(cmd); got != EventControl {
			t.Fatalf("cmd %d routed as %v", cmd, got)
		}
	}
	if RouteEvent(999) != EventUnknown {
		t.Fatal("unknown command was routed")
	}
}

func TestEmptyWSFrameBodyDecodesAsJSONNull(t *testing.T) {
	frame, err := EncodeFrame(2, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeFrame(frame)
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded.Payload) != "null" {
		t.Fatalf("payload %s", decoded.Payload)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
