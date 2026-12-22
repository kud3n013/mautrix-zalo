// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// scriptedSocket ends with EOF, so a failed sink can't be hidden by a
// successful replay during the same test.
type scriptedSocket struct {
	in  [][]byte
	out []zalolib.Frame
}

func (c *scriptedSocket) dial(context.Context, string, map[string]string) (WSConn, error) {
	return c, nil
}

func (c *scriptedSocket) ReadMessage(context.Context) (int, []byte, error) {
	if len(c.in) == 0 {
		return 0, nil, io.EOF
	}
	first := c.in[0]
	c.in = c.in[1:]
	return wsOpBinary, first, nil
}
func (c *scriptedSocket) WriteMessage(_ context.Context, _ int, raw []byte) error {
	f, err := zalolib.DecodeFrame(raw)
	c.out = append(c.out, f)
	return err
}
func (*scriptedSocket) Close() error { return nil }
func (c *scriptedSocket) feed(t *testing.T, cmd uint16, sub uint8, data any) {
	t.Helper()
	raw, err := zalolib.EncodeFrame(cmd, sub, 1, data)
	if err != nil {
		t.Fatal(err)
	}
	c.in = append(c.in, raw)
}
func (c *scriptedSocket) pull(t *testing.T, i int, cmd uint16, sub uint8) map[string]any {
	t.Helper()
	if i >= len(c.out) || c.out[i].Cmd != cmd || c.out[i].SubCmd != sub {
		t.Fatalf("want %d_%d at %d, got %+v", cmd, sub, i, c.out)
	}
	var data map[string]any
	if err := decodeJSON(c.out[i].Payload, &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStreamBurstReplayAndMissingIDs(t *testing.T) {
	conn := &scriptedSocket{}
	conn.feed(t, CmdAuthen, 0, authFrame())
	conn.feed(t, CmdCtrlPull, 0, json.RawMessage(`{"data":{"lastActionId":400}}`))
	rows := make([]any, 100)
	for i := range rows {
		rows[i] = map[string]any{"uidFrom": "21", "idTo": "0", "msgId": fmt.Sprint(i + 1), "msgType": "webchat", "content": "same", "ts": 1770000000000}
	}
	conn.feed(t, 510, 1, map[string]any{"data": map[string]any{
		"msgs": rows, "more": 1, "queueStatus": map[string]any{"510_1": map[string]any{"lastId": json.Number("9007199254740993"), "ids": []string{"100"}}},
	}})
	conn.feed(t, 510, 1, json.RawMessage(`{"data":{"msgs":[{"uidFrom":"0","idTo":"21","msgId":"101","content":"sent"}],"groupMsgs":[{"uidFrom":"21","idTo":"52","msgId":"102","content":"group"}],"lastActionId":"9007199254740994"}}`))
	conn.feed(t, 533, 0, json.RawMessage(`{"data":{"queueId":"510_1","ids":["103"]}}`))
	conn.feed(t, 570, 0, json.RawMessage(`{"data":{"msgs":[{"uidFrom":"22","idTo":"0","msgId":"103","content":"missed"}]}}`))
	s := NewSocket(conn.dial, nil, "", nil, zerolog.Nop(), nil)
	var all []zalolib.LiveMessage
	var checkpoints []string
	err := s.EnableChat("35", `{"510_1":"89","511_0":92}`, func(_ context.Context, b zalolib.LastMsgsBatch, cursor string) error {
		all = append(all, b.Messages...)
		checkpoints = append(checkpoints, cursor)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.runOnce(t.Context(), 0); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if len(conn.out) != 4 {
		t.Fatalf("unexpected writes: %+v", conn.out)
	}
	conn.pull(t, 0, 603, 0)
	if got := conn.pull(t, 1, 510, 1); got["first"] != false || got["lastId"] != "89" {
		t.Fatalf("bad resume %+v", got)
	}
	if got := conn.pull(t, 2, 510, 1); got["lastId"] != json.Number("9007199254740993") || fmt.Sprint(got["preIds"]) != "[100]" {
		t.Fatalf("bad continuation %+v", got)
	}
	if got := conn.pull(t, 3, 570, 0); got["queueId"] != "510_1" || got["lastId"] != "1" || fmt.Sprint(got["ids"]) != "[103]" {
		t.Fatalf("bad missing IDs %+v", got)
	}
	if len(all) != 103 || !all[100].FromSelf || all[101].ConversationID != "g52" || all[102].ConversationID != "22" {
		t.Fatalf("bad delivery count or routing, got %d", len(all))
	}
	for i, m := range all {
		if m.ID() != fmt.Sprint(i+1) {
			t.Fatalf("at %d got %q", i, m.ID())
		}
	}
	if len(checkpoints) != 3 || checkpoints[0] != `{"510_1":{"lastId":9007199254740993,"preIds":["100"]},"511_0":92}` || checkpoints[1] != `{"510_1":"9007199254740994","511_0":92}` || checkpoints[2] != checkpoints[1] {
		t.Fatalf("bad checkpoint list %v", checkpoints)
	}
}

func TestChatCommitBeforePaging(t *testing.T) {
	conn := &scriptedSocket{}
	s := NewSocket(conn.dial, nil, "", nil, zerolog.Nop(), nil)
	storageErr := errors.New("transaction rolled back")
	if err := s.EnableChat("35", "", func(context.Context, zalolib.LastMsgsBatch, string) error { return storageErr }); err != nil {
		t.Fatal(err)
	}
	conn.feed(t, CmdAuthen, 0, authFrame())
	conn.feed(t, 510, 1, json.RawMessage(`{"data":{"msgs":[{"uidFrom":"12","idTo":"0","msgId":"3","content":"new"}],"lastActionId":"991","more":1}}`))
	if _, err := s.runOnce(t.Context(), 0); !errors.Is(err, storageErr) {
		t.Fatalf("got %v", err)
	}
	if len(conn.out) != 2 {
		t.Fatal("requested more before commit")
	}
	conn.feed(t, CmdAuthen, 0, authFrame())
	if _, err := s.runOnce(t.Context(), 0); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if got := conn.pull(t, 3, 510, 1); got["first"] != true || got["lastId"] != json.Number("1") {
		t.Fatalf("resumed past uncommitted frame: %+v", got)
	}
}

func TestStreamRejectsIncompleteData(t *testing.T) {
	for _, raw := range []string{
		`{"error_code":44}`,
		`{"encrypt":3,"data":"invalid"}`,
		`{"data":{"msgs":[{"uidFrom":"21","idTo":"0","msgId":"1"}],"lastActionId":99}}`,
		`{"data":{"msgs":[{"msgId":"1","content":"no sender"}],"lastActionId":99}}`,
	} {
		conn := &scriptedSocket{}
		conn.feed(t, CmdAuthen, 0, authFrame())
		conn.feed(t, 510, 1, json.RawMessage(raw))
		s := NewSocket(conn.dial, nil, "", nil, zerolog.Nop(), nil)
		if err := s.EnableChat("35", "", func(context.Context, zalolib.LastMsgsBatch, string) error {
			t.Fatal("bad page was committed")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.runOnce(t.Context(), 0); err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("did not reject %s", raw)
		}
	}
}

func TestSocketChatOptIn(t *testing.T) {
	conn := &scriptedSocket{}
	conn.feed(t, CmdAuthen, 0, authFrame())
	conn.feed(t, CmdHasMsg, 0, json.RawMessage(`{"data":{"queueId":"510_1","ids":["103"]}}`))
	s := NewSocket(conn.dial, nil, "", nil, zerolog.Nop(), nil)
	if _, err := s.runOnce(t.Context(), 0); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if len(conn.out) != 1 || conn.out[0].Cmd != 603 {
		t.Fatalf("control socket pulled a chat queue: %+v", conn.out)
	}
	for _, bad := range []string{`{"603_0":"4"}`, `{"510_0":1}`, `{"510_1":true}`, `invalid`} {
		if err := s.EnableChat("35", bad, func(context.Context, zalolib.LastMsgsBatch, string) error { return nil }); err == nil {
			t.Errorf("accepted checkpoint %q", bad)
		}
	}
}

func TestChatStreamGroupSafety(t *testing.T) {
	for _, tc := range []struct {
		cmd  uint16
		raw  string
		want string
	}{
		{521, `{"msgs":[{"uidFrom":"0","idTo":"52","msgId":"11","content":"mine"}]}`, "g52"},
		{511, `{"msgs":[{"uidFrom":"24","idTo":"52","msgId":"11","content":"theirs"}]}`, "g52"},
		{570, `{"msgs":[{"isGroup":1,"uidFrom":"24","idTo":"52","msgId":"11","content":"theirs"}]}`, "g52"},
		{510, `{"msgs":[{"groupId":"52","uidFrom":"24","idTo":"0","msgId":"11","content":"group"}]}`, "g52"},
		{521, `{"msgs":[{"uidFrom":"24","idTo":"0","msgId":"11","content":"no room"}]}`, ""},
		{521, `{"groupMsgs":[{"uidFrom":"24","msgId":"11","content":"no room"}]}`, ""},
		{521, `{"groupMsgs":[{"uidFrom":"24","idTo":"g0","msgId":"11","content":"no room"}]}`, ""},
		{511, `{"msgId":"11","content":"unknown shape","lastActionId":"32"}`, ""},
	} {
		var data map[string]any
		if err := decodeJSON([]byte(tc.raw), &data); err != nil {
			t.Fatal(err)
		}
		batch, err := parseChatData(data, "35", tc.cmd)
		if tc.want == "" {
			if err == nil {
				t.Fatalf("advanced past bad frame %s", tc.raw)
			}
		} else if err != nil || len(batch.Messages) != 1 || batch.Messages[0].ConversationID != tc.want || !batch.Messages[0].IsGroup {
			t.Fatalf("bad route for %s: %+v %v", tc.raw, batch, err)
		}
	}
}

func TestRecoveryWaitsForFinalCommittedPages(t *testing.T) {
	conn := &scriptedSocket{}
	conn.feed(t, CmdAuthen, 0, authFrame())
	conn.feed(t, 510, 1, json.RawMessage(`{"data":{"msgs":[],"more":1,"lastActionId":98}}`))
	for range 2 {
		conn.feed(t, CmdHasMsg, 0, json.RawMessage(`{"data":{"queueId":"510_1","ids":["103"]}}`))
	}
	conn.feed(t, 510, 1, json.RawMessage(`{"data":{"msgs":[],"lastActionId":99}}`))
	for range 2 {
		conn.feed(t, CmdGetMsg, 0, json.RawMessage(`{"data":{"msgs":[]}}`))
	}
	s := NewSocket(conn.dial, nil, "", nil, zerolog.Nop(), nil)
	var steps []string
	s.OnChatRecovery = func(active bool) { steps = append(steps, fmt.Sprint(active)) }
	if err := s.EnableChat("35", "", func(context.Context, zalolib.LastMsgsBatch, string) error {
		steps = append(steps, "commit")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.runOnce(t.Context(), 0); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if got := fmt.Sprint(steps); got != "[true commit commit commit commit false true]" {
		t.Fatal(got)
	}
}

func TestResumeInterruptedBurst(t *testing.T) {
	var saved string
	conn := &scriptedSocket{}
	run := func() {
		t.Helper()
		s := NewSocket(conn.dial, nil, "", nil, zerolog.Nop(), nil)
		if err := s.EnableChat("35", saved, func(_ context.Context, _ zalolib.LastMsgsBatch, cursor string) error {
			saved = cursor
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.runOnce(t.Context(), 0); !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	}
	conn.feed(t, CmdAuthen, 0, authFrame())
	conn.feed(t, 510, 1, json.RawMessage(`{"data":{"msgs":[],"more":1,"queueStatus":{"510_1":{"lastId":"c2","ids":["123",9007199254740993]}}}}`))
	run()
	conn.feed(t, CmdAuthen, 0, authFrame())
	conn.feed(t, 510, 1, json.RawMessage(`{"data":{"msgs":[],"lastActionId":"c3"}}`))
	run()
	for _, index := range []int{2, 4} {
		pull := conn.pull(t, index, 510, 1)
		if pull["lastId"] != "c2" || fmt.Sprint(pull["preIds"]) != "[123 9007199254740993]" || pull["first"] != false {
			t.Fatal(pull)
		}
	}
	if saved != `{"510_1":"c3"}` {
		t.Fatal(saved)
	}
}

func TestReactionQueues(t *testing.T) {
	auth := map[string]any{"encrypt": 0, "data": `{"error_code":0,"data":{"ctrl_qCmds":[{"cmd":603,"subCmd":0},{"cmd":610,"subCmd":1},{"cmd":611,"subCmd":1}]}}`}
	react := func(id string) map[string]any {
		return map[string]any{"msgId": id, "uidFrom": "21", "idTo": "0", "msgType": "chat.reaction", "content": map[string]any{
			"rIcon": "/-strong", "rType": 3, "rMsg": []any{map[string]any{"gMsgID": "9", "cMsgID": 8}}}}
	}
	run := func(enabled bool, sinkErr error) (*scriptedSocket, []string) {
		conn := &scriptedSocket{}
		conn.feed(t, CmdAuthen, 0, auth)
		conn.feed(t, 610, 1, map[string]any{"data": map[string]any{"reacts": []any{react("1")}, "more": 1, "lastActionId": "500"}})
		conn.feed(t, 612, 0, map[string]any{"data": map[string]any{"reactGroups": []any{map[string]any{
			"msgId": "2", "uidFrom": "21", "idTo": "52", "msgType": "chat.reaction", "content": react("2")["content"]}}}})
		s := NewSocket(conn.dial, nil, "", nil, zerolog.Nop(), nil)
		if err := s.EnableChat("35", "", func(context.Context, zalolib.LastMsgsBatch, string) error {
			t.Fatal("reaction reached the chat sink")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var got []string
		if enabled {
			s.EnableReactions(func(_ context.Context, b zalolib.LastMsgsBatch) error {
				for _, m := range b.Messages {
					got = append(got, m.ConversationID+" "+m.ID())
				}
				return sinkErr
			})
		}
		if _, err := s.runOnce(t.Context(), 0); !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		return conn, got
	}
	conn, got := run(true, nil)
	if fmt.Sprint(got) != "[21 reaction:1 g52 reaction:2]" {
		t.Fatal(got)
	}
	conn.pull(t, 1, 610, 1)
	conn.pull(t, 2, 611, 1)
	if next := conn.pull(t, 3, 610, 1); fmt.Sprint(next["lastId"]) != "500" {
		t.Fatalf("bad continuation %+v", next)
	}
	// A failed save must neither move the cursor nor stop the chat socket.
	if conn, got = run(true, errors.New("disk")); len(conn.out) != 3 || len(got) != 2 {
		t.Fatalf("%d writes, %v", len(conn.out), got)
	}
	if conn, _ = run(false, nil); len(conn.out) != 1 {
		t.Fatal("pulled reaction queues without a sink")
	}
}
