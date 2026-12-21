// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"go.mau.fi/mautrix-zalo/pkg/phonesync"
	"strings"
	"testing"
)

func TestPhoneRecoveryOnlyCommittedChats(t *testing.T) {
	c, h, _ := newTestHistoryClient(t)
	ctx := t.Context()
	rows := historyMsgs(2)
	if _, err := h.Insert(ctx, c.loginID(), rows[:1]); err != nil {
		t.Fatal(err)
	}
	rows[1].ThreadID = "g99"
	changed := map[string]bool{}
	n, err := h.insertBatch(ctx, c.loginID(), rows, changed)
	if err != nil || n != 1 || len(changed) != 1 || !changed["g99"] {
		t.Fatal(n, changed, err)
	}
	changed = map[string]bool{}
	if n, err = h.insertBatch(ctx, c.loginID(), rows, changed); err != nil || n != 0 || len(changed) != 0 {
		t.Fatal(n, changed, err)
	}
	if _, err = h.db.Exec(ctx, "CREATE TRIGGER reject_test BEFORE INSERT ON zalo_phone_history WHEN NEW.chat_id='g99' BEGIN SELECT RAISE(ABORT,'rollback'); END"); err != nil {
		t.Fatal(err)
	}
	if n, err = h.insertBatch(ctx, "another", rows, changed); err == nil || n != 0 || len(changed) != 0 || h.MaxTimestamp(ctx, "another", "1111") != 0 {
		t.Fatal("failed batch was counted")
	}
}

func TestPhoneRecoveryReport(t *testing.T) {
	if phoneDropSummary(phonesync.DropCounts{}) != "" {
		t.Fatal("unexpected warning")
	}
	text := phoneDropSummary(phonesync.DropCounts{Recalled: 600, NoID: 5, NoTimestamp: 3})
	for _, want := range []string{"600 recall or deletion records", "5 messages missing an ID", "3 messages missing a timestamp"} {
		if !strings.Contains(text, want) {
			t.Fatal(text)
		}
	}
	if strings.Contains(text, "unresolved") {
		t.Fatal(text)
	}
}
