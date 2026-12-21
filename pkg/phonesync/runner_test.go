// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/crypto/chacha20poly1305"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// fakeConn is an in-memory WSConn driven by a fake Zalo server.
type fakeConn struct {
	in     chan []byte
	closed chan struct{}
	once   sync.Once
	onSend func(cmd uint16, body map[string]any)
}

func newFakeConn(onSend func(uint16, map[string]any)) *fakeConn {
	return &fakeConn{in: make(chan []byte, 256), closed: make(chan struct{}), onSend: onSend}
}

func (c *fakeConn) ReadMessage(ctx context.Context) (int, []byte, error) {
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case <-c.closed:
		return 0, nil, io.EOF
	case b := <-c.in:
		return wsOpBinary, b, nil
	}
}

func (c *fakeConn) WriteMessage(ctx context.Context, op int, data []byte) error {
	frame, err := zalolib.DecodeFrame(data)
	if err != nil {
		return err
	}
	var body map[string]any
	if err := decodeJSON(frame.Payload, &body); err != nil {
		return err
	}
	if c.onSend != nil {
		go c.onSend(frame.Cmd, body)
	}
	return nil
}

func (c *fakeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *fakeConn) push(t testing.TB, cmd uint16, payload any) {
	t.Helper()
	b, err := zalolib.EncodeFrame(cmd, 0, 1, payload)
	if err != nil {
		t.Fatal(err)
	}
	c.in <- b
}

func authFrame() map[string]any {
	inner, _ := json.Marshal(map[string]any{"error_code": 0, "data": map[string]any{
		"ctrl_qCmds": []any{map[string]any{"cmd": 603, "subCmd": 0}},
		"qCmds":      []any{map[string]any{"cmd": 510, "subCmd": 1}},
	}})
	return map[string]any{"encrypt": 0, "data": string(inner)}
}

func controlFrame(items ...map[string]any) map[string]any {
	controls := make([]any, 0, len(items))
	for _, it := range items {
		data, _ := json.Marshal(it["data"])
		controls = append(controls, map[string]any{"actionId": "100", "content": map[string]any{
			"act_type": "transfer_sync2", "act": it["act"], "data": string(data),
		}})
	}
	return map[string]any{"data": map[string]any{"controls": controls}}
}

type fakeAPI struct {
	mu    sync.Mutex
	blobs map[string][]byte
	ids   map[string]string
}

func (a *fakeAPI) DecryptGlobalIDs(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		if l, ok := a.ids[id]; ok {
			out[id] = l
		}
	}
	return out, nil
}

func (a *fakeAPI) Download(ctx context.Context, url string) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	b, ok := a.blobs[url]
	if !ok {
		return nil, fmt.Errorf("unknown url %s", url)
	}
	return b, nil
}

func frameBlob(frames ...[]byte) []byte {
	var out []byte
	for _, f := range frames {
		n := len(f)
		out = append(out, byte(n), byte(n>>8), byte(n>>16), byte(n>>24))
		out = append(out, f...)
	}
	return out
}

func encodeConversationChunk(convs ...Conversation) []byte {
	out := pbVarField(nil, 1, 1)
	for _, c := range convs {
		rec := pbField(nil, 1, []byte(c.ConvID))
		rec = pbVarField(rec, 2, uint64(c.ConvType))
		rec = pbVarField(rec, 4, c.LastTS)
		rec = pbField(rec, 5, []byte(c.LastGlobalID))
		out = pbField(out, 2, rec)
	}
	return out
}

func encodeMessageChunk(partition string, msgs ...Message) []byte {
	return encodeMessageChunkParts(Partition{ID: partition, Messages: msgs})
}

func encodeMessageChunkParts(parts ...Partition) []byte {
	out := pbVarField(nil, 1, 1)
	for _, p := range parts {
		out = pbField(out, 2, encodePartition(p.ID, p.Messages...))
	}
	return out
}

func encodeAttach(a Attach) []byte {
	var att []byte
	if a.Action != "" {
		att = pbField(att, 3, []byte(a.Action))
	}
	if a.Params != "" {
		att = pbField(att, 4, []byte(a.Params))
	}
	att = pbField(att, 5, []byte(a.Title))
	att = pbField(att, 6, []byte(a.Href))
	if a.Thumb != "" {
		att = pbField(att, 7, []byte(a.Thumb))
	}
	if a.Description != "" {
		att = pbField(att, 8, []byte(a.Description))
	}
	if a.CatID != 0 {
		att = pbVarField(att, 9, uint64(a.CatID))
	}
	if a.ID != 0 {
		att = pbVarField(att, 10, uint64(a.ID))
	}
	return att
}

func encodePartition(partition string, msgs ...Message) []byte {
	part := pbField(nil, 1, []byte(partition))
	for _, m := range msgs {
		rec := pbField(nil, 1, []byte(m.SenderID))
		rec = pbVarField(rec, 2, m.ClientID)
		rec = pbVarField(rec, 4, uint64(m.MsgType))
		rec = pbVarField(rec, 5, m.Timestamp)
		rec = pbField(rec, 6, []byte(m.GlobalID))
		rec = pbField(rec, 7, []byte(m.Content))
		if m.Meta != nil {
			var meta []byte
			for _, a := range m.Meta.Attachs {
				meta = pbField(meta, 1, encodeAttach(a))
			}
			rec = pbField(rec, 8, meta)
		}
		part = pbField(part, 2, rec)
	}
	return part
}

func TestRunnerEndToEndWithGoldenSession(t *testing.T) {
	_, ik, _ := gv055Keys(t)
	origEK := newEphemeralKey
	newEphemeralKey = func() (*KeyPair, error) { return KeyPairFromPrivate(mustHex(t, gv055ReceiverEKPriv)) }
	defer func() { newEphemeralKey = origEK }()

	_, ikForRec, ekForRec := gv055Keys(t)
	rec, _, _, err := DecryptMetadata(mustHex(t, gv055MetadataCTHex), ikForRec, ekForRec)
	if err != nil {
		t.Fatal(err)
	}
	// Reseal the golden metadata without its test-vector plaintext, as a
	// phone does when the session batch carries no embedded chunk.
	metadata := resealMetadata(t, mustHex(t, gv055MetadataCTHex), rec, nil)
	if _, plain, _, err := DecryptMetadata(metadata, ikForRec, ekForRec); err != nil || len(plain) != 0 {
		t.Fatalf("resealed metadata: %q, %v", plain, err)
	}
	seal := func(plain []byte, n byte) []byte {
		var salt [32]byte
		var nonce [12]byte
		salt[0], nonce[0] = n, n
		ct, err := EncryptMessage(plain, rec, salt, nonce)
		if err != nil {
			t.Fatal(err)
		}
		return ct
	}
	const peerGlobal = "ABCDEFGHJKLMNP"
	const selfGlobal = "SELFGLOBALID99"
	const groupGlobal = "GROUPGLOBALID1"
	const memberGlobal = "MEMBERGLOBAL77"
	convChunk := encodeConversationChunk(
		Conversation{ConvID: peerGlobal, ConvType: 1, LastTS: 1700000000500, LastGlobalID: "77"},
		Conversation{ConvID: "group_GROUPGLOBALID1", ConvType: 2, LastTS: 1700000000400, LastGlobalID: "76"},
	)
	msgChunk := encodeMessageChunkParts(
		Partition{ID: "oneone/" + peerGlobal, Messages: []Message{
			{SenderID: peerGlobal, ClientID: 11, MsgType: 0, Timestamp: 1700000000100, GlobalID: "501", Content: "hi"},
			{SenderID: selfGlobal, ClientID: 12, MsgType: 0, Timestamp: 1700000000200, GlobalID: "502", Content: "yo"},
			{SenderID: "ZZZZZZZZZZZZZZ", ClientID: 13, MsgType: 0, Timestamp: 1700000000300, GlobalID: "503", Content: "who"},
			{SenderID: peerGlobal, ClientID: 14, MsgType: 3, Timestamp: 1700000000400, GlobalID: "504",
				Meta: &MetaData{Attachs: []Attach{{Title: "cat", Href: "https://f.zdn.vn/jxl/a/b.jxl"}}}},
		}},
		Partition{ID: "group/" + groupGlobal, Messages: []Message{
			{SenderID: memberGlobal, ClientID: 21, MsgType: 0, Timestamp: 1700000000350, GlobalID: "601", Content: "hello group"},
		}},
	)
	api := &fakeAPI{
		blobs: map[string][]byte{
			"https://f.zdn.vn/meta":  frameBlob(metadata),
			"https://f.zdn.vn/conv":  frameBlob(seal(zstdCompress(t, convChunk), 1)),
			"https://f.zdn.vn/msg-a": frameBlob(seal(msgChunk[:len(msgChunk)/2], 2), seal(msgChunk[len(msgChunk)/2:], 3)),
		},
		ids: map[string]string{peerGlobal: "1111", selfGlobal: "9999", groupGlobal: "5555", memberGlobal: "7777"},
	}
	runner := NewRunner(api, zerolog.Nop())
	var conn *fakeConn
	var disposeMu sync.Mutex
	var disposed []float64
	requests := 0
	conn = newFakeConn(func(cmd uint16, body map[string]any) {
		switch cmd {
		case CmdSyncRequest:
			data := body["data"].(map[string]any)
			syncID := data["syncId"].(string)
			req := data["req"].(map[string]any)
			conn.push(t, CmdSyncRequest, map[string]any{"reqId": body["reqId"], "error_code": 0})
			requests++
			if req["type"] == "conversation" {
				conn.push(t, CmdCtrlPush, controlFrame(
					map[string]any{"act": "transfer_status", "data": map[string]any{"syncId": syncID, "status": 3}},
					map[string]any{"act": "transfer_status", "data": map[string]any{"syncId": syncID, "status": 4}},
					map[string]any{"act": "upload_batch", "data": map[string]any{"syncId": syncID, "batchType": 2, "idx": 0, "msgUrl": "https://f.zdn.vn/meta"}},
					map[string]any{"act": "upload_batch", "data": map[string]any{"syncId": syncID, "batchType": 1, "idx": 1, "isLast": 1, "msgUrl": "https://f.zdn.vn/conv"}},
				))
				return
			}
			queries := req["queries"].([]any)
			if len(queries) != 2 || queries[0].(map[string]any)["partition"] != "oneone/"+peerGlobal ||
				queries[1].(map[string]any)["partition"] != "group/"+groupGlobal {
				t.Errorf("unexpected message queries: %v", queries)
			}
			// Message batch first: it must wait for the metadata session record.
			conn.push(t, CmdCtrlPush, controlFrame(
				map[string]any{"act": "upload_batch", "data": map[string]any{"syncId": syncID, "batchType": 1, "idx": 1, "isLast": 1, "msgUrl": "https://f.zdn.vn/msg-a"}},
				map[string]any{"act": "upload_batch", "data": map[string]any{"syncId": syncID, "batchType": 2, "idx": 0, "msgUrl": "https://f.zdn.vn/meta"}},
			))
		case CmdSyncAckDelete:
			data := body["data"].(map[string]any)
			n, _ := i64(data["reason"])
			disposeMu.Lock()
			disposed = append(disposed, float64(n))
			disposeMu.Unlock()
			conn.push(t, CmdSyncAckDelete, map[string]any{"reqId": body["reqId"], "error_code": 0})
		}
	})
	var pulled []uint16
	var pullMu sync.Mutex
	inner := conn.onSend
	conn.onSend = func(cmd uint16, body map[string]any) {
		if cmd == CmdCtrlPull || cmd == 510 {
			pullMu.Lock()
			pulled = append(pulled, cmd)
			pullMu.Unlock()
		}
		inner(cmd, body)
	}
	dial := func(ctx context.Context, rawURL string, headers map[string]string) (WSConn, error) {
		if !strings.HasPrefix(rawURL, "wss://ws1-msg.chat.zalo.me/?zpw_ver=1&zpw_type=30&t=") {
			t.Errorf("unexpected socket url %q", rawURL)
		}
		conn.push(t, CmdAuthen, authFrame())
		return conn, nil
	}
	socket := NewSocket(dial, []string{"wss://ws1-msg.chat.zalo.me"}, "zpw_ver=1&zpw_type=30", nil, zerolog.Nop(), runner.HandleEvent)
	runner.Socket = socket
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	go socket.Run(ctx)

	var got []SyncedMessage
	var stages []Stage
	res, err := runner.Run(ctx, Options{
		UIN: "9999", Identity: ik,
		OnProgress: func(p Progress) { stages = append(stages, p.Stage) },
		OnMessages: func(ctx context.Context, msgs []SyncedMessage) error {
			got = append(got, msgs...)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Conversations != 2 || res.Messages != 4 || res.Dropped != 1 || res.Drops.UnresolvedSender != 1 {
		t.Fatalf("result = %+v", res)
	}
	if len(got) != 4 {
		t.Fatalf("messages = %+v", got)
	}
	if g := got[3]; g.ThreadID != "g5555" || !g.IsGroup || g.GroupID != "5555" || g.SenderID != "7777" || g.FromSelf || g.Text != "hello group" {
		t.Errorf("group = %+v", g)
	}
	if got[0].ThreadID != "1111" || got[0].SenderID != "1111" || got[0].FromSelf || got[0].Text != "hi" || got[0].MsgID != "501" {
		t.Errorf("incoming = %+v", got[0])
	}
	if !got[1].FromSelf || got[1].SenderID != "9999" || got[1].Text != "yo" {
		t.Errorf("outgoing = %+v", got[1])
	}
	if got[2].Kind != "photo" || got[2].MediaURL != "https://f.zdn.vn/jpg/a/b.jpg" || got[2].Text != "cat" {
		t.Errorf("photo = %+v", got[2])
	}
	wantStages := map[Stage]bool{StageWaitingConfirm: false, StageConfirmed: false, StageDiscovered: false, StageDone: false}
	for _, s := range stages {
		if _, ok := wantStages[s]; ok {
			wantStages[s] = true
		}
	}
	for s, seen := range wantStages {
		if !seen {
			t.Errorf("stage %d not reported (got %v)", s, stages)
		}
	}
	if requests != 2 {
		t.Errorf("sync requests = %d, want 2", requests)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		disposeMu.Lock()
		n := len(disposed)
		disposeMu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	disposeMu.Lock()
	if len(disposed) != 2 || disposed[0] != DisposeSuccess || disposed[1] != DisposeSuccess {
		t.Errorf("dispose reasons = %v", disposed)
	}
	disposeMu.Unlock()
	pullMu.Lock()
	if len(pulled) != 1 || pulled[0] != CmdCtrlPull {
		t.Errorf("queue pulls = %v, want only the control queue", pulled)
	}
	pullMu.Unlock()
}

func resealMetadata(t *testing.T, template []byte, rec *SessionRecord, plain []byte) []byte {
	t.Helper()
	f := decodeMetaFields(t, template)
	_, aad2 := DeriveAADPair(rec.SessionAAD)
	aad := append(append(append([]byte{}, rec.SessionID[:]...), aad2[:]...), 0x01)
	aead, err := chacha20poly1305.New(rec.SessionKey[:])
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 12)
	nonce[0] = 0x11
	f.encryptedData = append(nonce, aead.Seal(nil, nonce, plain, aad)...)
	return f.encode()
}

func TestRunnerRejectedAndV1Fallback(t *testing.T) {
	_, ik, _ := gv055Keys(t)
	for _, tc := range []struct {
		name string
		resp func(conn *fakeConn, reqID any, syncID string)
		want error
	}{
		{"rejected", func(conn *fakeConn, reqID any, syncID string) {
			conn.push(t, CmdSyncRequest, map[string]any{"reqId": reqID, "error_code": 0})
			conn.push(t, CmdCtrlPush, controlFrame(map[string]any{"act": "transfer_status", "data": map[string]any{"syncId": syncID, "status": 6}}))
		}, ErrRejected},
		{"ack 211", func(conn *fakeConn, reqID any, syncID string) {
			conn.push(t, CmdSyncRequest, map[string]any{"reqId": reqID, "error_code": 211, "error_message": "use v1"})
		}, ErrV2Unavailable},
		{"batch error 1034", func(conn *fakeConn, reqID any, syncID string) {
			conn.push(t, CmdSyncRequest, map[string]any{"reqId": reqID, "error_code": 0})
			conn.push(t, CmdCtrlPush, controlFrame(map[string]any{"act": "transfer_error", "data": map[string]any{"syncId": syncID, "errorCode": 1034}}))
		}, ErrV2Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := NewRunner(&fakeAPI{}, zerolog.Nop())
			var conn *fakeConn
			conn = newFakeConn(func(cmd uint16, body map[string]any) {
				switch cmd {
				case CmdSyncRequest:
					tc.resp(conn, body["reqId"], body["data"].(map[string]any)["syncId"].(string))
				case CmdSyncAckDelete:
					conn.push(t, CmdSyncAckDelete, map[string]any{"reqId": body["reqId"], "error_code": 0})
				}
			})
			dial := func(ctx context.Context, rawURL string, headers map[string]string) (WSConn, error) {
				conn.push(t, CmdAuthen, authFrame())
				return conn, nil
			}
			socket := NewSocket(dial, nil, "q=1", nil, zerolog.Nop(), runner.HandleEvent)
			runner.Socket = socket
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			go socket.Run(ctx)
			_, err := runner.Run(ctx, Options{UIN: "9999", Identity: ik})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestExtractControlEvents(t *testing.T) {
	var node any
	raw := `{"controls":[
		{"content":{"act_type":"transfer_sync2","act":"transfer_after_login","data":"{\"temp_key\":\"tk\"}"}},
		{"content":{"act_type":"transfer_sync2","act":"transfer_status","data":{"syncId":"s1","status":"5"}}},
		{"content":{"act_type":"transfer_sync2","act":"upload_batch","data":"{\"syncId\":\"s1\",\"batchType\":1,\"idx\":3,\"isLast\":\"1\",\"msgUrl\":\"https://x.zdn.vn/a\"}"}},
		{"content":{"act_type":"transfer_sync2","act":"upload_batch","data":{"syncId":"s1","isLast":1}}},
		{"content":{"act_type":"transfer_sync2","act":"upload_batch","data":{"syncId":"s1","err":502,"idx":4}}},
		{"content":{"act_type":"transfer_msg","act":"user_confirm","data":{"user_action":0}}},
		{"content":{"act_type":"transfer_msg","act":"transfer_error","data":{"status":1,"pc_name":"x","public_key":"y"}}},
		{"content":{"act_type":"voip","act":"request","data":{}}}
	]}`
	if err := decodeJSON([]byte(raw), &node); err != nil {
		t.Fatal(err)
	}
	evs := ExtractControlEvents(node)
	kinds := make([]ControlKind, len(evs))
	for i, e := range evs {
		kinds[i] = e.Kind
	}
	want := []ControlKind{CtrlTransferAfterLogin, CtrlConfirmed, CtrlBatch, CtrlEmptyDone, CtrlError, CtrlRejected}
	if fmt.Sprint(kinds) != fmt.Sprint(want) {
		t.Fatalf("kinds = %v, want %v", kinds, want)
	}
	if evs[0].TempKey != "tk" || !evs[1].Bypass || evs[2].Idx != 3 || !evs[2].HasIdx || !evs[2].IsLast || evs[2].URL == "" {
		t.Errorf("decoded fields = %+v", evs[:3])
	}
	if evs[4].Err != 502 || evs[4].Idx != 4 || evs[5].V2 || evs[5].SyncID != "" {
		t.Errorf("error/v1 fields = %+v %+v", evs[4], evs[5])
	}
}

func TestDecryptPayloadGCM(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCMWithNonceSize(block, 16)
	iv := []byte("0123456789abcdef")
	aad := []byte("fedcba9876543210")
	plain := []byte(`{"error_code":0}`)
	blob := append(append(append([]byte{}, iv...), aad...), gcm.Seal(nil, iv, plain, aad)...)
	enc := base64.StdEncoding.EncodeToString(blob)
	escaped := strings.NewReplacer("+", "%2B", "/", "%2F", "=", "%3D").Replace(enc)
	for _, data := range []string{enc, escaped} {
		got, err := decryptPayload(key, 3, data)
		if err != nil || string(got) != string(plain) {
			t.Fatalf("decryptPayload(%q) = %q, %v", data, got, err)
		}
	}
	blob[len(blob)-1] ^= 1
	if _, err := decryptPayload(key, 3, base64.StdEncoding.EncodeToString(blob)); err == nil {
		t.Fatal("tampered GCM payload decrypted")
	}
	if _, err := decryptPayload(nil, 2, enc); err == nil {
		t.Fatal("decrypt without key succeeded")
	}
}

func TestQueueCursorAndControlQueues(t *testing.T) {
	var payload map[string]any
	_ = decodeJSON([]byte(`{"data":{"controls":[{"actionId":"9007199254740993"},{"actionId":"12"}]}}`), &payload)
	if got := queueCursor(queueKey{603, 0}, payload); got != "9007199254740993" {
		t.Fatalf("cursor = %v", got)
	}
	_ = decodeJSON([]byte(`{"data":{"lastActionId":1}}`), &payload)
	if got := queueCursor(queueKey{603, 0}, payload); got != nil {
		t.Fatalf("lastActionId 1 accepted as cursor: %v", got)
	}
	var auth map[string]any
	_ = decodeJSON([]byte(`{"data":{"ctrl_qCmds":[{"cmd":603,"subCmd":0},{"cmd":603,"subCmd":0}],"qCmds":[{"cmd":510,"subCmd":1},{"cmd":604,"subCmd":0}]}}`), &auth)
	if got := controlQueues(auth); fmt.Sprint(got) != "[{603 0} {604 0}]" {
		t.Fatalf("queues = %v", got)
	}
}

func TestSingleThreadPhoneTransferScope(t *testing.T) {
	ru := newRun(NewRunner(nil, zerolog.Nop()), Options{UIN: "99", OnlyThread: "g123"})
	got := ru.resolveTargets(t.Context(), []Conversation{{ConvID: "oneone/123", LastTS: 1}, {ConvID: "group/123", LastTS: 1}, {ConvID: "group/456", LastTS: 1}})
	if len(got) != 1 || got[0].partition != "group/123" {
		t.Fatal(got)
	}
}
