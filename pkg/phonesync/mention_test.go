// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"slices"
	"testing"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

func TestNormalizeMentions(t *testing.T) {
	meta := &MetaData{Mentions: []Mention{
		{UID: nMember, Pos: 0, Len: 3}, {UID: nSelf, Pos: 4, Len: 3}, {UID: "3333", Pos: 8, Len: 3},
		{UID: "-1", Pos: 12, Len: 4, Type: 1}, {UID: nGhost, Pos: 17, Len: 2},
	}}
	message := func(kind int32) Message {
		return Message{SenderID: nMember, ClientID: 1, MsgType: kind, Timestamp: 100, GlobalID: "11", Content: "@An @Me @Ba @All @X", Meta: meta}
	}
	ru := testRun(newResolver())
	out := ru.normalize(t.Context(), &MessageChunk{Partitions: []Partition{
		{ID: "group/" + nGroup, Messages: []Message{message(0)}},
		{ID: "oneone/" + nPeer, Messages: []Message{{SenderID: nPeer, ClientID: 4, Timestamp: 103, GlobalID: "14", Content: "@An @Me @Ba", Meta: meta}}},
	}})
	want := []zalolib.Mention{{Pos: 0, Len: 3, UID: "7777"}, {Pos: 4, Len: 3, UID: "9999"}, {Pos: 8, Len: 3, UID: "3333"}, {Pos: 12, Len: 4, UID: "-1", Type: 1}}
	// The last one can't be resolved, so it stays ordinary text.
	if len(out) != 2 || !slices.Equal(out[0].Mentions, want) || out[0].Text != "@An @Me @Ba @All @X" {
		t.Fatalf("%+v", out)
	}
	if out[1].Mentions != nil {
		t.Fatal("mention in a direct chat")
	}
}
