// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"testing"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
)

func assertGroupChatInfo(t *testing.T, info *bridgev2.ChatInfo) {
	t.Helper()
	if info == nil || info.Type == nil || *info.Type != database.RoomTypeDefault {
		t.Fatalf("room type = %+v, want group (default)", info)
	}
	if info.Members == nil || info.Members.OtherUserID != "" {
		t.Fatalf("group members = %+v, want no DM recipient", info.Members)
	}
}

// A "g" id is always a group. Mislabelled metadata must never open it as a DM.
func TestChatInfoNeverOpensGroupIDAsDM(t *testing.T) {
	client := testZaloClientForSenderRouting()
	info, err := client.chatInfo(RemoteChat{
		ID:      "g7007",
		Kind:    ChatKindDM,
		Members: []RemoteUser{{ID: "g7007"}, {ID: "1001"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertGroupChatInfo(t, info)
}

// A chat list group carrying the bare numeric group id must get the canonical
// "g" portal, and must not abort the resync of the DMs listed with it.
func TestPlanChatResyncsCreatesBareGroupWithoutBreakingDMs(t *testing.T) {
	client := testZaloClientForSenderRouting()
	events, skipped, err := client.planChatResyncs(context.Background(), []RemoteChat{
		{ID: "2002", Kind: ChatKindDM, Members: []RemoteUser{{ID: "2002", DisplayName: "Bea"}, {ID: "1001"}}},
		// ListChats lists the chat id itself as the peer member.
		{ID: "7007", Kind: ChatKindGroup, Title: "Old group", Members: []RemoteUser{{ID: "7007", DisplayName: "Old group"}, {ID: "1001"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 0 || len(events) != 2 {
		t.Fatalf("events = %d skipped = %v, want 2 events", len(events), skipped)
	}
	if events[0].PortalKey.ID != "2002" || *events[0].ChatInfo.Type != database.RoomTypeDM {
		t.Fatalf("dm event = %+v", events[0].EventMeta)
	}
	if events[1].PortalKey.ID != "g7007" || !events[1].CreatePortal {
		t.Fatalf("group event = %+v", events[1].EventMeta)
	}
	assertGroupChatInfo(t, events[1].ChatInfo)
	for sender := range events[1].ChatInfo.Members.MemberMap {
		if sender == "7007" || sender == "g7007" {
			t.Fatalf("group id %q became a group member ghost", sender)
		}
	}
}

func TestPhoneSyncResyncClassifiesGroups(t *testing.T) {
	client := testZaloClientForSenderRouting()
	for _, tc := range []struct {
		name    string
		thread  string
		isGroup bool
		friends map[string]RemoteChat
		wantKey string
		wantDM  bool
	}{
		{name: "prefixed group thread", thread: "g7007", isGroup: true, wantKey: "g7007"},
		{name: "prefix without sync flag", thread: "g7007", wantKey: "g7007"},
		{name: "sync flag on bare id", thread: "7007", isGroup: true, wantKey: "g7007"},
		{
			name: "friend list mislabels group as dm", thread: "g7007", isGroup: true, wantKey: "g7007",
			friends: map[string]RemoteChat{"g7007": {ID: "g7007", Kind: ChatKindDM, Title: "Old group"}},
		},
		{name: "unknown direct thread", thread: "2002", wantKey: "2002", wantDM: true},
		{
			name: "sync flag beats friend dm with bare id", thread: "7007", isGroup: true, wantKey: "g7007",
			friends: map[string]RemoteChat{"7007": {ID: "7007", Kind: ChatKindDM, Members: []RemoteUser{{ID: "7007", DisplayName: "Someone"}}}},
		},
		{
			name: "known friend dm", thread: "2002", wantKey: "2002", wantDM: true,
			friends: map[string]RemoteChat{"2002": {ID: "2002", Kind: ChatKindDM, Members: []RemoteUser{{ID: "2002", DisplayName: "Bea"}}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evt, ok := client.phoneSyncResync(tc.friends, tc.thread, phoneSyncThread{newest: 1_700_000_000_000, isGroup: tc.isGroup})
			if !ok {
				t.Fatal("thread was not scheduled")
			}
			if string(evt.PortalKey.ID) != tc.wantKey || !evt.CreatePortal {
				t.Fatalf("portal = %+v, want %s", evt.PortalKey, tc.wantKey)
			}
			if evt.LatestMessageTS.IsZero() {
				t.Fatal("latest message timestamp was dropped")
			}
			if tc.wantDM {
				if *evt.ChatInfo.Type != database.RoomTypeDM || string(evt.ChatInfo.Members.OtherUserID) != tc.thread {
					t.Fatalf("dm info = %+v", evt.ChatInfo.Members)
				}
				return
			}
			assertGroupChatInfo(t, evt.ChatInfo)
		})
	}
}
