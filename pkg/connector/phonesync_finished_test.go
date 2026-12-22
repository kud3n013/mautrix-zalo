// SPDX-License-Identifier: Apache-2.0

package connector

import "testing"

func TestOnlyFinishedChatsAreRecorded(t *testing.T) {
	got := finishedThreads(map[string]phoneSyncThread{"1": {newest: 5}, "2": {newest: 6}}, map[string]bool{"2": true, "3": true})
	if len(got) != 1 || got["1"].newest != 5 {
		t.Fatal(got)
	}
}

func TestHistoryTotals(t *testing.T) {
	_, store, _ := newTestHistoryClient(t)
	if _, err := store.Insert(t.Context(), "9999", historyMsgs(3)); err != nil {
		t.Fatal(err)
	}
	if m, n, err := store.totals(t.Context(), "9999"); err != nil || m != 3 || n != 1 {
		t.Fatal(m, n, err)
	}
	if m, n, err := store.totals(t.Context(), "other"); err != nil || m != 0 || n != 0 {
		t.Fatal(m, n, err)
	}
}
