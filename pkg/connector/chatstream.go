// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/phonesync"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

func (c *ZaloClient) newSocketRunner(session phoneSyncSession, params phoneSyncParams, log zerolog.Logger) *phonesync.Runner {
	runner := phonesync.NewRunner(session, log.With().Str("component", "phonesync").Logger())
	dial := func(ctx context.Context, rawURL string, headers map[string]string) (phonesync.WSConn, error) {
		return netpolicy.Policy{AllowZalo: true}.DialWebSocket(ctx, rawURL, headers)
	}
	headers := map[string]string{
		"Cookie":     SessionCookieName + "=" + params.Sek + "; _zlang=vi",
		"Origin":     "https://chat.zalo.me",
		"User-Agent": zaloUserAgent,
	}
	query := "zpw_ver=" + transport.ZPWVer + "&zpw_type=" + transport.ZPWType
	trace := make(frameTrace)
	runner.Socket = phonesync.NewSocket(dial, params.WS, query, headers, log.With().Str("component", "zalo_ws").Logger(), func(evt phonesync.Event) {
		runner.HandleEvent(evt)
		data, _ := evt.Payload["data"].(map[string]any)
		items, _ := data["controls"].([]any)
		trace.log(&log, evt, items)
		if zalolib.RouteEvent(evt.Cmd) != zalolib.EventControl {
			return
		}
		for _, sig := range c.callMessages(evt.Cmd, items, callMediaUID(params.Sek), time.Now()) {
			go c.postCall(c.login.Log.WithContext(context.Background()), sig)
		}
		c.groupMemberSignals(evt.Cmd, items, time.Now())
		c.pollControls(items)
		c.typingSignals(evt.Payload, time.Now())
		if receiver, ok := session.(interface{ recordMediaControl(map[string]any) }); ok {
			for _, item := range items {
				if ctrl, ok := item.(map[string]any); ok {
					receiver.recordMediaControl(ctrl)
				}
			}
		}
	})
	return runner
}

// runChatStream is called only when the pilot is enabled. Keep the runner
// around between transfers so it can retain the transfer_after_login key.
func (c *ZaloClient) runChatStream(ctx context.Context, cursor string, gate *recoveryGate, save func(context.Context, zalolib.LastMsgsBatch, string) error) error {
	session, ok := c.session.(phoneSyncSession)
	if !ok {
		return errors.New("zalo: session does not support chat streaming")
	}
	params := session.phoneSyncParams()
	if params.Sek == "" || params.UIN == "" {
		return errors.New("zalo: chat stream requires a complete session")
	}
	runner := c.newSocketRunner(session, params, c.login.Log)
	runner.Socket.OnChatRecovery = func(active bool) {
		gate.set(active)
		if !active {
			c.echoes.caughtUp(echoWait)
		}
	}
	if err := runner.Socket.EnableChat(params.UIN, cursor, save); err != nil {
		return err
	}
	// Record when reactions were first enabled before the server replays the
	// ones it has retained.
	if err := c.saveReactions(ctx, nil); err != nil {
		return err
	}
	runner.Socket.EnableReactions(func(ctx context.Context, b zalolib.LastMsgsBatch) error {
		if err := c.saveReactions(ctx, b.Messages); err != nil {
			return err
		}
		gate.signal()
		return nil
	})
	state := &c.phoneSync
	// A login-triggered phone sync or a previous poller may still own the
	// socket. Wait for its read loop to exit before opening another one.
	for {
		state.mu.Lock()
		done := state.socketDone
		if done == nil {
			state.socketDone = make(chan struct{})
			state.stream = runner
			state.mu.Unlock()
			break
		}
		state.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
	runner.Socket.Run(ctx)
	state.mu.Lock()
	if state.cancel != nil {
		state.cancel()
	}
	state.stream = nil
	close(state.socketDone)
	state.socketDone = nil
	state.mu.Unlock()
	return ctx.Err()
}

// phoneRunner borrows the stream when present, otherwise owns a control-only
// socket until release. StartPhoneSync already serializes phone sync jobs.
func (c *ZaloClient) phoneRunner(ctx context.Context, session phoneSyncSession, params phoneSyncParams) (*phonesync.Runner, func()) {
	state := &c.phoneSync
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stream != nil {
		return state.stream, func() {}
	}
	runner := c.newSocketRunner(session, params, *zerolog.Ctx(ctx))
	sockCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	state.socketDone = done
	go func() {
		runner.Socket.Run(sockCtx)
		state.mu.Lock()
		close(done)
		state.socketDone = nil
		state.mu.Unlock()
	}()
	return runner, func() { stop(); <-done }
}
