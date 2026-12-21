// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

func TestQueuedMediaAcrossRestart(t *testing.T) {
	ctx := t.Context()
	file := t.TempDir() + "/media.db"
	s := testDelivery(t, file)
	c, _, _ := newTestHistoryClient(t)
	c.connector.delivery = s
	login := c.loginID()
	m := zalolib.LiveMessage{ConversationID: "g11", SenderUID: "2", MsgID: "90", Kind: zalolib.LiveKindVideo, Media: &zalolib.LiveMedia{URL: "https://video.zdn.vn/v"}}
	cursor := "page"
	save := func() {
		if _, err := s.save(ctx, login, []zalolib.LiveMessage{m}, &cursor, 0); err != nil {
			t.Fatal(err)
		}
	}
	due := func(ts int64, n int) []zalolib.LiveMessage {
		msgs, err := s.due(ctx, login, ts)
		if err != nil || len(msgs) != n {
			t.Fatalf("due: got %d, want %d, err=%v", len(msgs), n, err)
		}
		return msgs
	}
	save()
	before := time.Now().Unix()
	bot := &historyUploadBot{}
	old := liveMediaFetch
	t.Cleanup(func() { liveMediaFetch = old })
	liveMediaFetch = fakeFetch(nil, "", &mediaDownloadError{reason: downloadInterrupted}, nil)
	got, err := c.convertQueuedMessage(ctx, nil, bot, &m)
	if got != nil || !errors.Is(err, bridgev2.ErrIgnoringRemoteEvent) || len(bot.rooms) != 0 {
		t.Fatal(got, err)
	}
	if err = s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s = testDelivery(t, file)
	c.connector.delivery = s
	save()
	due(before+14, 0)
	retry := due(time.Now().Unix()+15, 1)[0]
	if retry.Media.URL != m.Media.URL || retry.ID() != m.ID() {
		t.Fatal("lost original attachment")
	}
	history, err := c.historyBackfillMessage(ctx, nil, historyRow{Timestamp: 12345, ChatID: "g11", MsgID: "90", SenderID: "2", Kind: string(m.Kind)}, &historyPage{})
	if err != nil || history != nil {
		t.Fatal("phone import claimed pending video", err)
	}
	liveMediaFetch = fakeFetch([]byte("video"), "video/mp4", nil, nil)
	before = time.Now().Unix()
	got, err = s.convertQueuedMedia(ctx, login, &fakeUploader{err: io.ErrUnexpectedEOF}, "", retry, liveMediaFetch)
	if got != nil || !errors.Is(err, bridgev2.ErrIgnoringRemoteEvent) {
		t.Fatal(got, err)
	}
	due(before+29, 0)
	retry = due(time.Now().Unix()+30, 1)[0]
	got, err = c.convertQueuedMessage(ctx, nil, bot, &retry)
	if err != nil || len(bot.rooms) != 1 || got.Parts[0].Content.MsgType != event.MsgVideo || got.Parts[0].Content.File == nil {
		t.Fatal(got, err)
	}
	// Only a confirmed mapping can complete the row. Late failures and
	// overlapping stream snapshots cannot resurrect it.
	due(time.Now().Unix()+30, 1)
	if err = s.complete(ctx, login, m); err != nil {
		t.Fatal(err)
	}
	if err = s.deferMedia(ctx, login, m, before); err != nil {
		t.Fatal(err)
	}
	save()
	due(before+999, 0)
}

func TestQueuedMediaFallback(t *testing.T) {
	s := testDelivery(t, ":memory:")
	m := zalolib.LiveMessage{ConversationID: "g11", SenderUID: "2", MsgID: "90", Kind: zalolib.LiveKindPhoto, Media: &zalolib.LiveMedia{URL: "https://photo.zdn.vn/a.jpg", ThumbURL: "https://photo.zdn.vn/b.jpg"}}
	cursor := "x"
	if _, err := s.save(t.Context(), "a", []zalolib.LiveMessage{m}, &cursor, 0); err != nil {
		t.Fatal(err)
	}
	for _, code := range []int{408, 429, 503, 403, 404} {
		calls := 0
		fetch := func(_ context.Context, link string) ([]byte, string, error) {
			calls++
			if link == m.Media.URL {
				return nil, "", &mediaDownloadError{status: code}
			}
			return []byte("preview"), "image/jpeg", nil
		}
		got, err := s.convertQueuedMedia(t.Context(), "a", &fakeUploader{}, "", m, fetch)
		if code == 403 || code == 404 {
			if err != nil || calls != 2 || got.Parts[0].Content.MsgType != event.MsgImage {
				t.Fatal(code, calls, err)
			}
		} else if calls != 1 || got != nil || !errors.Is(err, bridgev2.ErrIgnoringRemoteEvent) {
			t.Fatal(code, calls, err)
		}
	}
	for _, reason := range []string{"policy", "size limit"} {
		if temporaryMediaError(&mediaDownloadError{reason: reason}) {
			t.Fatal(reason)
		}
	}
}
