// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// A reply to a call signal can disturb the user's phone, so a call must not
// change what the socket writes.
func TestCallSignalsAreNotAnswered(t *testing.T) {
	run := func(frames ...map[string]any) (wrote []uint16, seen int) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			sent := make(chan uint16, 1000)
			conn := newFakeConn(func(cmd uint16, _ map[string]any) { sent <- cmd })
			dialed := false
			dial := func(ctx context.Context, _ string, _ map[string]string) (WSConn, error) {
				if dialed {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				dialed = true
				return conn, nil
			}
			socket := NewSocket(dial, nil, "q=1", nil, zerolog.Nop(), func(Event) { seen++ })
			done := make(chan struct{})
			go func() { socket.Run(ctx); close(done) }()
			conn.push(t, 1, authFrame())
			synctest.Wait()
			for _, frame := range frames {
				conn.push(t, CmdCtrlPush, frame)
				synctest.Wait()
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			cancel()
			_ = conn.Close()
			<-done
			synctest.Wait()
			close(sent)
			for cmd := range sent {
				// Pings run on their own timer with a random interval.
				if cmd != zalolib.CmdPing {
					wrote = append(wrote, cmd)
				}
			}
		})
		return
	}
	call := func(act, data string) map[string]any {
		return map[string]any{"data": map[string]any{"controls": []any{map[string]any{"actionId": "7", "content": map[string]any{"act_type": "voip", "act": act, "data": data}}}}}
	}
	quiet, before := run()
	ringing, after := run(
		call("request", `{"callId":7001,"uidN":"2002","uidFrom":"222","uidTo":"111","ts":1}`),
		call("answer", `{"callId":7001,"status":5}`),
		call("cancel", `{"callId":7001}`),
		call("group_request", `{"id":7002,"groupId":42,"hostCall":222,"receiverId":111}`),
	)
	if after-before != 4 {
		t.Fatalf("the socket delivered %d call frames, want 4", after-before)
	}
	if len(quiet) == 0 || len(ringing) != len(quiet) {
		t.Fatalf("wrote %v during a call and %v without one", ringing, quiet)
	}
	for i := range quiet {
		if quiet[i] != ringing[i] {
			t.Fatalf("wrote %v during a call and %v without one", ringing, quiet)
		}
	}
}
