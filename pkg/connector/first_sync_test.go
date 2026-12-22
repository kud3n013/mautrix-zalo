// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/phonesync"
)

func TestFirstSyncRetries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		errs  []error
		calls int
		want  error
	}{
		{"works", []error{nil}, 1, nil},
		{"phone slow once", []error{phonesync.ErrNoResponse, nil}, 2, nil},
		{"never answers", []error{phonesync.ErrNoResponse, phonesync.ErrNoResponse, phonesync.ErrConfirmWait}, 3, phonesync.ErrConfirmWait},
		{"declined", []error{phonesync.ErrRejected}, 1, phonesync.ErrRejected},
	} {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			err := retryFirstSync(t.Context(), func() error { calls++; return tc.errs[calls-1] })
			if calls != tc.calls || !errors.Is(err, tc.want) {
				t.Fatal(tc.name, calls, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	if err := retryFirstSync(ctx, func() error { calls++; cancel(); return ctx.Err() }); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatal("retried after a cancel", calls, err)
	}
}

func TestWaitForImport(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []importStatus // the last one repeats
		after time.Duration
		text  string
	}{
		{"finishes", []importStatus{{2, 1, 10}, {1, 0, 20}, {0, 0, 30}}, 4 * importCheckInterval, "✅ Sync done. 30 messages"},
		{"room without a task yet", []importStatus{{0, 0, 1}, {1, 0, 2}, {0, 0, 3}}, 4 * importCheckInterval, "3 messages"},
		{"chat that cannot open", []importStatus{{0, 2, 5}}, importRoomLimit + importCheckInterval, "2 stored chats could not"},
		{"stuck", []importStatus{{3, 0, 5}}, importStallLimit + importCheckInterval, "3 chats are still missing"},
	} {
		synctest.Test(t, func(t *testing.T) {
			start, i := time.Now(), -1
			got, ok := waitForImport(t.Context(), func() (importStatus, bool, error) {
				i = min(i+1, len(tc.steps)-1)
				return tc.steps[i], true, nil
			})
			if !ok || time.Since(start) != tc.after || !strings.Contains(importDoneText(got), tc.text) {
				t.Fatal(tc.name, ok, time.Since(start), importDoneText(got))
			}
		})
	}
	synctest.Test(t, func(t *testing.T) {
		if _, ok := waitForImport(t.Context(), func() (importStatus, bool, error) { return importStatus{}, false, nil }); ok {
			t.Fatal("reported a result after logout")
		}
	})
}

func TestImportStatusCounts(t *testing.T) {
	_, store, _ := newTestHistoryClient(t)
	ctx := t.Context()
	for _, q := range []string{
		"CREATE TABLE backfill_task (bridge_id TEXT, user_login_id TEXT, is_done BOOLEAN)",
		"CREATE TABLE portal (bridge_id TEXT, id TEXT, receiver TEXT, mxid TEXT)",
		"CREATE TABLE message (bridge_id TEXT, room_receiver TEXT)",
		"INSERT INTO backfill_task VALUES ('b','9999',false),('b','9999',true),('b','other',false)",
		"INSERT INTO message VALUES ('b','9999'),('b','9999'),('b','other')",
	} {
		if _, err := store.db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Insert(ctx, "9999", historyMsgs(3)); err != nil {
		t.Fatal(err)
	}
	got, err := store.importStatus(ctx, "b", "9999")
	if err != nil || got != (importStatus{tasks: 1, rooms: 1, messages: 2}) {
		t.Fatal(got, err)
	}
	if _, err = store.db.Exec(ctx, "INSERT INTO portal VALUES ('b','1111','9999','!r:test')"); err != nil {
		t.Fatal(err)
	}
	if got, err = store.importStatus(ctx, "b", "9999"); err != nil || got.rooms != 0 {
		t.Fatal(got, err)
	}
}

func TestSignInKeepsFirstSyncStage(t *testing.T) {
	old := &UserLoginMetadata{FirstSync: firstSyncImport}
	old.CopyFrom(&UserLoginMetadata{UserID: "9999"})
	if old.FirstSync != firstSyncImport {
		t.Fatal("a repeated sign-in dropped the unfinished stage")
	}
}
