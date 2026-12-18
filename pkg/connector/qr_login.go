// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
	"maunium.net/go/mautrix/bridgev2"
)

const (
	LoginFlowIDQR  = "qr"
	qrComputerName = "DESKTOP"
)

type qrTicket struct {
	TokenID        string
	QRPayload      string
	WaitScan       string
	WaitConfirm    string
	TimeoutSeconds int
	RetryCount     int
}

type qrLogin struct {
	User *bridgev2.User
	Main *ZaloConnector

	mu           sync.Mutex
	imei         string
	computerName string
	ticket       qrTicket
	cancelled    bool

	// newLogin overrides User.NewLogin in tests.
	newLogin loginCreator
}

var _ bridgev2.LoginProcess = (*qrLogin)(nil)
var _ bridgev2.LoginProcessDisplayAndWait = (*qrLogin)(nil)

func (l *qrLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	if l == nil {
		return nil, errors.New("zalo: nil QR login")
	}
	imei, err := newIMEI()
	if err != nil {
		return nil, err
	}
	ticket, err := requestQRTicket(ctx, imei, qrComputerName)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.imei = imei
	l.computerName = qrComputerName
	l.ticket = ticket
	l.mu.Unlock()
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeDisplayAndWait,
		StepID:       "fi.mau.zalo.qr",
		Instructions: msgStepQRInstructions.Message(),
		DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
			Type:      bridgev2.LoginDisplayTypeQR,
			Data:      ticket.QRPayload,
			CanCancel: true,
		},
	}, nil
}

func (l *qrLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	l.mu.Lock()
	if l.cancelled {
		l.mu.Unlock()
		return nil, bridgev2.ErrLoginCancelled
	}
	ticket, imei, computerName := l.ticket, l.imei, l.computerName
	l.mu.Unlock()
	if ticket.WaitScan == "" || ticket.WaitConfirm == "" || imei == "" {
		return nil, errors.New("zalo: QR login was not started")
	}
	if _, err := waitQRScan(ctx, ticket); err != nil {
		return nil, err
	}
	cookie, err := waitQRConfirm(ctx, ticket)
	if err != nil {
		return nil, err
	}
	session, err := OpenLiveSessionWithDevice(ctx, map[string]string{SessionCookieName: cookie}, imei, computerName)
	if err != nil {
		return nil, err
	}
	return l.complete(ctx, session, cookie)
}

// complete stores the login for a session opened from a confirmed QR code.
func (l *qrLogin) complete(ctx context.Context, session Session, cookie string) (*bridgev2.LoginStep, error) {
	account, err := session.Account(ctx)
	if err != nil {
		return nil, err
	}
	return completeLogin(ctx, l.Main, newLoginFunc(l.User, l.newLogin), session, account, map[string]string{SessionCookieName: cookie})
}

func (l *qrLogin) Cancel() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.cancelled = true
	l.mu.Unlock()
}

func requestQRTicket(ctx context.Context, imei, computerName string) (qrTicket, error) {
	params := map[string]any{
		"language":       "vi",
		"client_time":    time.Now().Unix(),
		"imei":           imei,
		"computer_name":  computerName,
		"logged_uids":    "[]",
		"self_g":         1,
		"qr_form":        0,
		"type":           transport.ZPWType,
		"client_version": transport.ZPWVer,
	}
	params["signkey"] = zalolib.SignKey("reqqr", params)
	query := url.Values{}
	for key, value := range params {
		query.Set(key, fmt.Sprint(value))
	}
	for _, host := range []string{transport.AuthHost, transport.WPAChatHost} {
		response, err := qrRequest(ctx, host+"/api/login/reqqr?"+query.Encode())
		if err != nil {
			continue
		}
		if response.StatusCode != 200 {
			continue
		}
		ticket, err := parseQRTicket(response.Body)
		if err == nil {
			return ticket, nil
		}
		return qrTicket{}, err
	}
	return qrTicket{}, errors.New("zalo: QR request failed on all login hosts")
}

func parseQRTicket(raw []byte) (qrTicket, error) {
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return qrTicket{}, fmt.Errorf("zalo: QR response is not JSON: %w", err)
	}
	if code := number(envelope["error_code"]); code != 0 {
		return qrTicket{}, fmt.Errorf("zalo: QR request error %d: %s", code, firstString(envelope, "error_message", "message"))
	}
	data, ok := envelope["data"].(map[string]any)
	if !ok {
		return qrTicket{}, errors.New("zalo: QR response has no data")
	}
	ticket := qrTicket{
		TokenID:        firstString(data, "token_id"),
		QRPayload:      firstString(data, "qr_cnt"),
		WaitScan:       firstString(data, "chk_wait_scan"),
		WaitConfirm:    firstString(data, "chk_wait_cfirm"),
		TimeoutSeconds: int(number(data["qr_timeout"])),
		RetryCount:     int(number(data["qr_retry"])),
	}
	if ticket.TimeoutSeconds <= 0 {
		ticket.TimeoutSeconds = 180
	}
	if ticket.RetryCount <= 0 {
		ticket.RetryCount = 3
	}
	if ticket.QRPayload == "" || ticket.WaitScan == "" || ticket.WaitConfirm == "" {
		return qrTicket{}, errors.New("zalo: QR response is missing required fields")
	}
	return ticket, nil
}

func waitQRScan(ctx context.Context, ticket qrTicket) (map[string]any, error) {
	deadline := time.Now().Add(time.Duration(ticket.TimeoutSeconds) * time.Second)
	rawURL := ticket.WaitScan
	if !strings.Contains(rawURL, "?") {
		rawURL += "?lang=vi"
	} else {
		rawURL += "&lang=vi"
	}
	for time.Now().Before(deadline) {
		response, err := qrRequest(ctx, rawURL)
		if isPollTimeout(ctx, err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if response.StatusCode == 408 {
			continue
		}
		if response.StatusCode != 200 {
			return nil, fmt.Errorf("zalo: QR scan poll HTTP %d", response.StatusCode)
		}
		var envelope map[string]any
		if err := json.Unmarshal(response.Body, &envelope); err != nil {
			return nil, err
		}
		code := number(envelope["error_code"])
		if code == 0 {
			data, _ := envelope["data"].(map[string]any)
			if data != nil {
				return data, nil
			}
		}
		if code != 18012 {
			return nil, fmt.Errorf("zalo: QR scan error %d: %s", code, firstString(envelope, "error_message", "message"))
		}
	}
	return nil, errors.New("zalo: QR scan timed out")
}

func waitQRConfirm(ctx context.Context, ticket qrTicket) (string, error) {
	deadline := time.Now().Add(time.Duration(ticket.TimeoutSeconds) * time.Second)
	for time.Now().Before(deadline) {
		response, err := qrRequest(ctx, ticket.WaitConfirm)
		if isPollTimeout(ctx, err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if response.StatusCode == 408 {
			continue
		}
		if response.StatusCode != 200 {
			return "", fmt.Errorf("zalo: QR confirmation poll HTTP %d", response.StatusCode)
		}
		var envelope map[string]any
		if err := json.Unmarshal(response.Body, &envelope); err != nil {
			return "", err
		}
		code := number(envelope["error_code"])
		if code == 18012 {
			continue
		}
		if code != 0 {
			return "", fmt.Errorf("zalo: QR confirmation error %d: %s", code, firstString(envelope, "error_message", "message"))
		}
		if cookie := extractSessionCookie(response.Headers); cookie != "" {
			return cookie, nil
		}
		data, _ := envelope["data"].(map[string]any)
		if cookie := firstString(data, SessionCookieName, "zpw_kt", "token"); cookie != "" {
			return cookie, nil
		}
		return "", errors.New("zalo: QR confirmation returned no session cookie")
	}
	return "", errors.New("zalo: QR confirmation timed out")
}

// qrPollTimeout bounds one QR long poll. Zalo holds the waiting-scan and
// confirm requests open, so the default 10 s netpolicy timeout ended every
// poll early and failed the login long before the QR expired.
const qrPollTimeout = 90 * time.Second

func qrRequest(ctx context.Context, rawURL string) (netpolicy.Response, error) {
	return qrDo(ctx, rawURL)
}

var qrDo = func(ctx context.Context, rawURL string) (netpolicy.Response, error) {
	return (netpolicy.Policy{AllowZalo: true, Timeout: qrPollTimeout}).Do(ctx, netpolicy.Request{
		Method: "GET",
		URL:    rawURL,
		Headers: map[string]string{
			"User-Agent": zaloUserAgent,
			"Origin":     "https://chat.zalo.me",
			"Referer":    "https://chat.zalo.me/",
			"Accept":     "application/json, text/plain, */*",
		},
	})
}

// isPollTimeout reports a client-side timeout on one long poll while the
// login itself is still live; the caller polls again.
func isPollTimeout(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func extractSessionCookie(headers map[string][]string) string {
	for key, values := range headers {
		if !strings.EqualFold(key, "Set-Cookie") {
			continue
		}
		for _, value := range values {
			for _, part := range strings.Split(value, ";") {
				name, cookie, ok := strings.Cut(strings.TrimSpace(part), "=")
				if ok && name == SessionCookieName && cookie != "" && cookie != "EXPIRED" {
					return cookie
				}
			}
		}
	}
	return ""
}
