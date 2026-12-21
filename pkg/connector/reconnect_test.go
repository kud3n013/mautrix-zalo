// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"io"
	"net/url"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/bridgeconfig"
	"maunium.net/go/mautrix/bridgev2/database"
)

// Run the actual bridgev2 pre-dispatch wait, including its polling loop.
func TestMatrixSendDuringStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &ZaloClient{connector: &ZaloConnector{}, meta: fixtureLoginMeta()}
		login := &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "user-1"}, Client: c}
		c.login = login
		portal := &bridgev2.Portal{Bridge: &bridgev2.Bridge{Config: &bridgeconfig.BridgeConfig{SendReconnectWait: 30 * time.Second}}}
		wait := portal.Internal().WaitForReceiverLogin
		start := time.Now()
		if wait(t.Context(), login) || time.Since(start) != 30*time.Second {
			t.Fatal("unavailable login must time out")
		}
		c.connector.OpenSession = func(context.Context, *SessionMetadata) (Session, error) {
			time.Sleep(4 * time.Second)
			return &fakeSession{account: RemoteAccount{UserID: "user-1"}}, nil
		}
		start = time.Now()
		go c.connectOutcome(t.Context())
		if !wait(t.Context(), login) || time.Since(start) > 4200*time.Millisecond || !c.IsThisUser(t.Context(), "user-1") {
			t.Fatal("did not resume after login")
		}
	})
}

func TestInterruptedMediaDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, cause := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, netpolicy.ErrURLRejected} {
			calls := 0
			resp, err := fetchMediaWithRetry(t.Context(), "https://media.zdn.vn/video", func(context.Context, netpolicy.Request) (netpolicy.Response, error) {
				calls++
				if calls == 1 {
					return netpolicy.Response{}, &url.Error{Op: "Get", URL: "https://media.zdn.vn/secret", Err: cause}
				}
				return netpolicy.Response{StatusCode: 200}, nil
			})
			if cause == netpolicy.ErrURLRejected {
				if calls != 1 || downloadFailureReason(err) != "policy" {
					t.Fatal("retried or disclosed rejected URL")
				}
			} else if err != nil || calls != 2 || resp.StatusCode != 200 {
				t.Fatal("did not recover", cause)
			}
		}
	})
}
