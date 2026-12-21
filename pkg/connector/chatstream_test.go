// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"testing"

	"go.mau.fi/mautrix-zalo/pkg/phonesync"
)

func TestPhoneRunnerBorrowsChatSocket(t *testing.T) {
	client := &ZaloClient{}
	owner := &phonesync.Runner{Socket: &phonesync.Socket{}}
	client.phoneSync.stream = owner
	client.phoneSync.socketDone = make(chan struct{})
	runner, release := client.phoneRunner(t.Context(), nil, phoneSyncParams{})
	if runner != owner {
		t.Fatal("phone sync requested another socket")
	}
	release()
	if client.phoneSync.stream != owner {
		t.Fatal("releasing phone sync cleared the chat socket")
	}
	select {
	case <-client.phoneSync.socketDone:
		t.Fatal("releasing phone sync interrupted the chat socket")
	default:
	}
}

func TestFullTransferSchedulesUnchangedChats(t *testing.T) {
	c, store, _ := newTestHistoryClient(t)
	rows := historyMsgs(2)
	rows[0].ThreadID = "g298"
	if _, err := store.Insert(t.Context(), "9999", rows); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Insert(t.Context(), "different", []phonesync.SyncedMessage{{ThreadID: "899", MsgID: "42"}}); err != nil {
		t.Fatal(err)
	}
	touched := map[string]phoneSyncThread{"1111": {newest: rows[1].Timestamp + 2}}
	if err := c.includeStoredThreads(t.Context(), touched); err != nil {
		t.Fatal(err)
	}
	if len(touched) != 2 || !touched["g298"].isGroup || touched["1111"].newest != rows[1].Timestamp+2 {
		t.Fatalf("bad targets: %v", touched)
	}
	for chat, thread := range touched {
		evt, ok := c.phoneSyncResync(nil, chat, thread)
		if !ok || !evt.ChatInfo.CanBackfill || !evt.CreatePortal || evt.LatestMessageTS.UnixMilli() != thread.newest {
			t.Fatalf("missing resync for %s", chat)
		}
	}
}
