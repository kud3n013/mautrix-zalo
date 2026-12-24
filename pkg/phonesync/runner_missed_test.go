// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
)

// fakePhone sends 30 chats, so the messages take two requests. quiet says how
// the phone behaves for the n-th message request: "" sends everything,
// "silent" sends nothing and "part" stops after the first batch.
func runWithQuietPhone(t *testing.T, quiet func(n int, first bool) string) (*Result, map[string]bool, int, error) {
	t.Helper()
	_, ik, ek := gv055Keys(t)
	origEK := newEphemeralKey
	newEphemeralKey = func() (*KeyPair, error) { return KeyPairFromPrivate(mustHex(t, gv055ReceiverEKPriv)) }
	defer func() { newEphemeralKey = origEK }()
	rec, _, _, err := DecryptMetadata(mustHex(t, gv055MetadataCTHex), ik, ek)
	if err != nil {
		t.Fatal(err)
	}
	seal := func(plain []byte, n byte) []byte {
		ct, err := EncryptMessage(plain, rec, [32]byte{n}, [12]byte{n})
		if err != nil {
			t.Fatal(err)
		}
		return frameBlob(ct)
	}
	const chats = MaxQueriesPerRequest + 5
	var convs []Conversation
	blobs := map[string][]byte{"https://f.zdn.vn/meta": frameBlob(resealMetadata(t, mustHex(t, gv055MetadataCTHex), rec, nil))}
	for i := range chats {
		id := fmt.Sprint(1000 + i)
		convs = append(convs, Conversation{ConvID: id, ConvType: 1, LastTS: 1700000000500, LastGlobalID: "77"})
	}
	blobs["https://f.zdn.vn/conv"] = seal(encodeConversationChunk(convs...), 1)
	for name, r := range map[string][2]int{"first": {0, MaxQueriesPerRequest}, "second": {MaxQueriesPerRequest, chats}} {
		for half, span := range map[string][2]int{"a": {r[0], r[0] + 2}, "b": {r[0] + 2, r[1]}} {
			var parts []Partition
			for i := span[0]; i < span[1]; i++ {
				id := fmt.Sprint(1000 + i)
				parts = append(parts, Partition{ID: "oneone/" + id, Messages: []Message{{SenderID: id, ClientID: 1, Timestamp: 1700000000100, GlobalID: "5" + id, Content: "hi"}}})
			}
			blobs["https://f.zdn.vn/"+name+half] = seal(encodeMessageChunkParts(parts...), byte(len(blobs)+1))
		}
	}
	runner := NewRunner(&fakeAPI{blobs: blobs}, zerolog.Nop())
	var requests atomic.Int64 // each request is answered on its own goroutine
	var conn *fakeConn
	conn = newFakeConn(func(cmd uint16, body map[string]any) {
		if cmd == CmdSyncAckDelete {
			conn.push(t, cmd, map[string]any{"reqId": body["reqId"], "error_code": 0})
		}
		if cmd != CmdSyncRequest {
			return
		}
		data := body["data"].(map[string]any)
		req := data["req"].(map[string]any)
		conn.push(t, cmd, map[string]any{"reqId": body["reqId"], "error_code": 0})
		batch := func(btype, idx int, last bool, name string) map[string]any {
			d := map[string]any{"syncId": data["syncId"], "batchType": btype, "idx": idx, "msgUrl": "https://f.zdn.vn/" + name}
			if last {
				d["isLast"] = 1
			}
			return map[string]any{"act": "upload_batch", "data": d}
		}
		if req["type"] == "conversation" {
			conn.push(t, CmdCtrlPush, controlFrame(batch(2, 0, false, "meta"), batch(1, 1, true, "conv")))
			return
		}
		n := int(requests.Add(1))
		first := req["queries"].([]any)[0].(map[string]any)["partition"] == "oneone/1000"
		name := "second"
		if first {
			name = "first"
		}
		switch quiet(n, first) {
		case "":
			conn.push(t, CmdCtrlPush, controlFrame(batch(2, 0, false, "meta"), batch(1, 1, false, name+"a"), batch(1, 2, true, name+"b")))
		case "part":
			conn.push(t, CmdCtrlPush, controlFrame(batch(2, 0, false, "meta"), batch(1, 1, false, name+"a")))
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	runner.Socket = NewSocket(func(context.Context, string, map[string]string) (WSConn, error) {
		conn.push(t, CmdAuthen, authFrame())
		return conn, nil
	}, nil, "q=1", nil, zerolog.Nop(), runner.HandleEvent)
	stopped := make(chan struct{})
	go func() { runner.Socket.Run(ctx); close(stopped) }()
	got := map[string]bool{}
	res, err := runner.Run(ctx, Options{UIN: "9999", Identity: ik, OnMessages: func(_ context.Context, msgs []SyncedMessage) error {
		for _, m := range msgs {
			got[m.ThreadID] = true
		}
		return nil
	}})
	cancel()
	conn.Close()
	<-stopped
	return res, got, int(requests.Load()), err
}

func TestQuietPhoneIsAskedAgain(t *testing.T) {
	const chats = MaxQueriesPerRequest + 5
	for _, tc := range []struct {
		name                           string
		quiet                          func(n int, first bool) string
		got, messages, unfinished, req int
	}{
		{"never quiet", func(int, bool) string { return "" }, chats, chats, 0, 2},
		{"silent once", func(n int, _ bool) string { return map[int]string{1: "silent"}[n] }, chats, chats, 0, 3},
		{"stops halfway once", func(n int, _ bool) string { return map[int]string{1: "part"}[n] }, chats, chats, 0, 3},
		{"last group silent once", func(n int, _ bool) string { return map[int]string{2: "silent"}[n] }, chats, chats, 0, 3},
		{"one group always stops", func(_ int, first bool) string {
			if first {
				return "part"
			}
			return ""
		}, 7, 7, MaxQueriesPerRequest, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				res, got, requests, err := runWithQuietPhone(t, tc.quiet)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != tc.got || res.Messages != tc.messages || len(res.Unfinished) != tc.unfinished || requests != tc.req || len(res.Warnings) != 0 {
					t.Fatalf("chats %d, messages %d, unfinished %d, requests %d, warnings %v", len(got), res.Messages, len(res.Unfinished), requests, res.Warnings)
				}
			})
		})
	}
}
