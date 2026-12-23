// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
)

// drainHistory requests pages the way the backfill queue does, keeping the cursor
// after a failure. It returns the message IDs and the number of failed pages.
func drainHistory(t *testing.T, c *ZaloClient, start int64, limit int) (out []*bridgev2.BackfillMessage, failed int) {
	t.Helper()
	p := bridgev2.FetchMessagesParams{
		Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "1111", Receiver: "9999"}, MXID: "!room:test"}},
		Count:  2, Task: &database.BackfillTask{}, Cursor: networkid.PaginationCursor(historyCursor(start, "z")),
	}
	for range limit {
		page, err := c.FetchMessages(t.Context(), p)
		if errors.Is(err, errHistoryTransfer) {
			failed++
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		out = append(slices.Clone(page.Messages), out...)
		if !page.HasMore {
			return out, failed
		}
		p.Cursor = page.Cursor
	}
	return out, failed
}

func TestCleanSlateHistoryPassesBrokenLinks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		online   bool
		old      bool
		failed   int
		messages int
	}{
		{"retired host", &mediaDownloadError{reason: downloadHostGone}, true, false, 0, 6},
		{"expired link", &mediaDownloadError{status: 404, reason: "HTTP 404"}, true, false, 0, 6},
		{"recent 502", &mediaDownloadError{status: 502, reason: "HTTP 502"}, true, false, maxHistoryAttempts - 2, 6},
		{"old 502", &mediaDownloadError{status: 502, reason: "HTTP 502"}, true, true, 0, 6},
		{"old timeout", &mediaDownloadError{reason: downloadTimeout}, true, true, 0, 6},
		{"old outage", &mediaDownloadError{reason: "network"}, false, true, 18, 3},
		{"outage", &mediaDownloadError{reason: "network"}, false, false, 18, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, store, _ := newTestHistoryClient(t)
				c.login.Bridge = &bridgev2.Bridge{Bot: &historyUploadBot{}}
				rows := historyMsgs(6)
				age := time.Hour
				if tc.old {
					age = 2 * historyRetryAge
				}
				for i := range rows {
					rows[i].Timestamp = time.Now().Add(-age).UnixMilli() + int64(i)
				}
				rows[2].Kind, rows[2].MediaURL = "photo", "https://f1-zpc.zdn.vn/p"
				if _, err := store.Insert(t.Context(), "9999", rows); err != nil {
					t.Fatal(err)
				}
				prevFetch, prevReach := liveMediaFetch, zaloReachable
				defer func() { liveMediaFetch, zaloReachable = prevFetch, prevReach }()
				liveMediaFetch = fakeFetch(nil, "", tc.err, nil)
				zaloReachable = func(context.Context) bool { return tc.online }

				got, failed := drainHistory(t, c, rows[5].Timestamp+1, 20)
				if failed != tc.failed || len(got) != tc.messages {
					t.Fatalf("failed pages %d, messages %d", failed, len(got))
				}
				if tc.online && got[2].Parts[0].Content.MsgType != event.MsgNotice {
					t.Fatal("broken link did not become a notice")
				}
			})
		})
	}
}

type loadingSession struct {
	*historySession
	calls [][]string
}

func (s *loadingSession) LoadUsers(_ context.Context, ids []string) error {
	s.calls = append(s.calls, ids)
	return nil
}

func TestHistoryPageLoadsSendersTogether(t *testing.T) {
	c, store, session := newTestHistoryClient(t)
	loader := &loadingSession{historySession: session}
	c.session = loader
	rows := historyMsgs(6)
	for i := range rows {
		rows[i].SenderID, rows[i].FromSelf = fmt.Sprint(7000+i%3), false
	}
	if _, err := store.Insert(t.Context(), "9999", rows); err != nil {
		t.Fatal(err)
	}
	_, err := c.FetchMessages(t.Context(), bridgev2.FetchMessagesParams{
		Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "1111", Receiver: "9999"}}},
		Count:  6, Cursor: networkid.PaginationCursor(historyCursor(rows[5].Timestamp+1, "z")),
	})
	if err != nil || len(loader.calls) != 1 || len(loader.calls[0]) != 3 {
		t.Fatal(loader.calls, err)
	}
}

func TestHistoryPageSkipsUnreachableHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := map[string]int{}
		fetch := func(_ context.Context, raw string) ([]byte, string, error) {
			calls[mediaHost(raw)]++
			if mediaHost(raw) == "do1.dlfl.vn" {
				return nil, "", &mediaDownloadError{reason: downloadTimeout}
			}
			return []byte("doc"), "text/plain", nil
		}
		page := &historyPage{queued: true}
		for i, host := range []string{"do1.dlfl.vn", "do1.dlfl.vn", "do2.dlfl.vn", "do1.dlfl.vn"} {
			row := historyRow{ChatID: "1111", MsgID: fmt.Sprint(i), Kind: "file", FileName: "n.txt", MediaURL: "https://" + host + "/x"}
			part, err := page.transfer(t.Context(), &historyUploadBot{}, "!r:test", row, fetch)
			if broken := host == "do1.dlfl.vn"; errors.Is(err, errHistoryTransfer) != broken || (part.Content.MsgType == event.MsgNotice) != broken || broken && !page.download {
				t.Fatal(i, part, err)
			}
		}
		if calls["do1.dlfl.vn"] != 3 || calls["do2.dlfl.vn"] != 1 {
			t.Fatal(calls)
		}
	})
}

// One old photo whose server took 37 seconds to answer 502 held up the import
// for almost four minutes. Quick failures and dropped transfers keep their retries.
func TestHistoryPageAsksSlowLinkOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queued bool
		wait   time.Duration
		resp   netpolicy.Response
		err    error
		calls  int
	}{
		{"slow 502", true, 37 * time.Second, netpolicy.Response{StatusCode: 502}, nil, 1},
		{"slow timeout", true, 2 * time.Minute, netpolicy.Response{}, context.DeadlineExceeded, 1},
		{"quick 502", true, time.Second, netpolicy.Response{StatusCode: 502}, nil, 6},
		{"dropped transfer", true, 37 * time.Second, netpolicy.Response{}, io.ErrUnexpectedEOF, 6},
		{"recent messages", false, 37 * time.Second, netpolicy.Response{StatusCode: 502}, nil, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				fetch := func(ctx context.Context, raw string) ([]byte, string, error) {
					resp, err := fetchMediaWithRetry(ctx, raw, func(context.Context, netpolicy.Request) (netpolicy.Response, error) {
						calls++
						time.Sleep(tc.wait)
						return tc.resp, tc.err
					})
					if err != nil {
						return nil, "", &mediaDownloadError{reason: downloadFailureReason(err)}
					}
					return nil, "", &mediaDownloadError{status: resp.StatusCode, reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
				}
				row := historyRow{ChatID: "1111", MsgID: "1", Kind: "photo", MediaURL: "https://f1-zpg.zdn.vn/p"}
				part, err := (&historyPage{queued: tc.queued}).transfer(t.Context(), &historyUploadBot{}, "!r:test", row, fetch)
				if !errors.Is(err, errHistoryTransfer) || part.Content.MsgType != event.MsgNotice || calls != tc.calls {
					t.Fatal(calls, part, err)
				}
			})
		})
	}
}
