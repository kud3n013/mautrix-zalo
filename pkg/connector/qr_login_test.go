// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"testing"
)

func TestParseQRTicket(t *testing.T) {
	ticket, err := parseQRTicket([]byte(`{"error_code":0,"data":{"token_id":"zaloqr:v2_ticket","qr_cnt":"https://zaloapp.com/qr/l?tk=ticket","chk_wait_scan":"https://qr-id.zaloapp.com/polling/qr/waiting?code=scan","chk_wait_cfirm":"https://qr-id.zaloapp.com/polling/qr/pc-status?code=confirm","qr_timeout":180,"qr_retry":3}}`))
	if err != nil {
		t.Fatal(err)
	}
	if ticket.TokenID != "zaloqr:v2_ticket" || ticket.QRPayload == "" || ticket.WaitScan == "" || ticket.WaitConfirm == "" {
		t.Fatalf("ticket = %+v", ticket)
	}
	if ticket.TimeoutSeconds != 180 || ticket.RetryCount != 3 {
		t.Fatalf("ticket timing = %+v", ticket)
	}
}

func TestExtractSessionCookie(t *testing.T) {
	headers := map[string][]string{
		"Set-Cookie": {
			"other=value; Path=/",
			"zpw_sek=fresh-session-key; Domain=.zaloapp.com; Path=/; Secure",
		},
	}
	if got := extractSessionCookie(headers); got != "fresh-session-key" {
		t.Fatalf("cookie = %q", got)
	}
}

func TestQRLoginError(t *testing.T) {
	if _, err := parseQRTicket([]byte(`{"error_code":18012,"error_message":"rate limited"}`)); err == nil {
		t.Fatal("expected QR request error")
	}
}
