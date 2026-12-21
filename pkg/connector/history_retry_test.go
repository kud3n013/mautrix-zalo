// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestHistoryRetryBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, store, _ := newTestHistoryClient(t)
		bot := &historyUploadBot{}
		c.login.Bridge = &bridgev2.Bridge{Bot: bot}
		portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "1111", Receiver: "9999"}, MXID: "!room:test"}}
		rows := historyMsgs(4)
		for i := range rows {
			rows[i].Timestamp = rows[0].Timestamp
		}
		rows[1].Kind, rows[1].MediaURL = "photo", "https://photo.zdn.vn/p"
		if _, err := store.Insert(t.Context(), "9999", rows); err != nil {
			t.Fatal(err)
		}
		prev := liveMediaFetch
		defer func() { liveMediaFetch = prev }()
		liveMediaFetch = fakeFetch(nil, "", io.ErrUnexpectedEOF, nil)
		p := bridgev2.FetchMessagesParams{Portal: portal, Count: 4, Task: &database.BackfillTask{}, Cursor: networkid.PaginationCursor(historyCursor(rows[0].Timestamp+1, "z"))}
		page, err := c.FetchMessages(t.Context(), p)
		if err != nil || !page.HasMore || !slices.Equal(backfillIDs(page.Messages), []string{"1111/c1", "1111/d1"}) {
			t.Fatal(page, err)
		}
		p.Cursor = page.Cursor
		page, err = c.FetchMessages(t.Context(), p)
		if !errors.Is(err, errHistoryTransfer) || page != nil || len(bot.rooms) != 0 {
			t.Fatal(page, err)
		}
		liveMediaFetch = fakeFetch(webpBytes, "image/webp", nil, nil)
		page, err = c.FetchMessages(t.Context(), p)
		if err != nil || page.HasMore || !slices.Equal(backfillIDs(page.Messages), []string{"1111/a1", "1111/b1"}) || len(bot.rooms) != 1 || page.Messages[1].Parts[0].Content.File == nil {
			t.Fatal(page, err)
		}
	})
}

type interruptedHistoryUpload struct{ calls int }

func (u *interruptedHistoryUpload) UploadMedia(_ context.Context, _ id.RoomID, b []byte, _, _ string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	u.calls++
	if u.calls == 1 {
		b[0] = 0
		return "", nil, io.ErrUnexpectedEOF
	}
	if string(b) != "video" {
		return "", nil, errors.New("reused mutated data")
	}
	return "", &event.EncryptedFileInfo{URL: "mxc://example.org/video"}, nil
}

func TestHistoryRetryTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		row := historyRow{Kind: "video", MediaURL: "https://video.zdn.vn/example"}
		bot := &interruptedHistoryUpload{}
		calls := 0
		fetch := func(context.Context, string) ([]byte, string, error) {
			calls++
			if calls == 1 {
				return nil, "", &mediaDownloadError{status: 503}
			}
			return []byte("video"), "video/mp4", nil
		}
		start := time.Now()
		part, err := new(historyPage).transfer(t.Context(), bot, "!r:test", row, fetch)
		if err != nil || part.Content.File == nil || calls != 3 || bot.calls != 2 || time.Since(start) != 10*time.Second {
			t.Fatal(part, err, calls, bot.calls)
		}
		start = time.Now()
		part, err = new(historyPage).transfer(t.Context(), bot, "!r:test", row, fakeFetch(nil, "", &mediaDownloadError{status: 403}, nil))
		if err != nil || part.Content.MsgType != event.MsgNotice || time.Since(start) != 0 {
			t.Fatal(part, err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		part, err = new(historyPage).transfer(ctx, bot, "!r:test", row, fakeFetch(nil, "", io.ErrUnexpectedEOF, nil))
		if !errors.Is(err, context.DeadlineExceeded) || part != nil {
			t.Fatal(part, err)
		}
	})
}

func TestHistoryRetryPageBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		page := &historyPage{}
		for range 10 {
			part, err := page.transfer(t.Context(), &fakeUploader{}, "!r:test", historyRow{Kind: "photo", MediaURL: "https://photo.zdn.vn/p"}, fakeFetch(nil, "", io.ErrUnexpectedEOF, nil))
			if !errors.Is(err, errHistoryTransfer) || part.Content.MsgType != event.MsgNotice {
				t.Fatal(part, err)
			}
		}
		if time.Since(start) != 20*time.Second {
			t.Fatal(time.Since(start))
		}
	})
}
