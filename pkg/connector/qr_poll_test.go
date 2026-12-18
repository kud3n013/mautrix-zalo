// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"testing"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
)

type fakeTimeoutErr struct{}

func (fakeTimeoutErr) Error() string   { return "Client.Timeout exceeded while awaiting headers" }
func (fakeTimeoutErr) Timeout() bool   { return true }
func (fakeTimeoutErr) Temporary() bool { return true }

// The QR scan endpoint is a long poll that holds the request open. A
// client-side timeout on one poll must not end the login: the poll is
// repeated until the ticket's own qr_timeout passes.
func TestWaitQRScanRetriesAfterPollTimeout(t *testing.T) {
	calls := 0
	restore := qrDo
	qrDo = func(context.Context, string) (netpolicy.Response, error) {
		calls++
		if calls == 1 {
			return netpolicy.Response{}, fakeTimeoutErr{}
		}
		return netpolicy.Response{StatusCode: 200, Body: []byte(`{"error_code":0,"data":{"avatar":"x"}}`)}, nil
	}
	t.Cleanup(func() { qrDo = restore })

	data, err := waitQRScan(context.Background(), qrTicket{WaitScan: "https://qr-id.zaloapp.com/scan", TimeoutSeconds: 60})
	if err != nil || data == nil || calls != 2 {
		t.Fatalf("data=%v err=%v calls=%d", data, err, calls)
	}
}

func TestWaitQRConfirmRetriesAfterPollTimeout(t *testing.T) {
	calls := 0
	restore := qrDo
	qrDo = func(context.Context, string) (netpolicy.Response, error) {
		calls++
		if calls == 1 {
			return netpolicy.Response{}, fakeTimeoutErr{}
		}
		return netpolicy.Response{StatusCode: 200, Headers: map[string][]string{"Set-Cookie": {"zpw_sek=fresh; Path=/"}}, Body: []byte(`{"error_code":0,"data":{}}`)}, nil
	}
	t.Cleanup(func() { qrDo = restore })

	cookie, err := waitQRConfirm(context.Background(), qrTicket{WaitConfirm: "https://qr-id.zaloapp.com/confirm", TimeoutSeconds: 60})
	if err != nil || cookie != "fresh" || calls != 2 {
		t.Fatalf("cookie=%q err=%v calls=%d", cookie, err, calls)
	}
}

// A poll must be allowed to outlive the server's long-poll window; the
// default 10 s netpolicy timeout cut every scan poll short.
func TestQRPollTimeoutOutlivesLongPoll(t *testing.T) {
	if qrPollTimeout < 60*time.Second {
		t.Fatalf("qrPollTimeout = %s, want at least 60s", qrPollTimeout)
	}
}
