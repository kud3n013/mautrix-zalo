// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestHistoryRepairRequiresOneTargetAndExplicitApply(t *testing.T) {
	for _, test := range []struct {
		reply id.EventID
		args  []string
		want  id.EventID
		apply bool
	}{
		{"$old", nil, "$old", false},
		{"", []string{"$old"}, "$old", false},
		{"$old", []string{"apply"}, "$old", true},
		{"", []string{"$old", "apply"}, "$old", true},
		{"$old", []string{"$other", "apply"}, "", false},
		{"", []string{"all", "apply"}, "", false},
		{"", []string{"apply"}, "", false},
		{"", []string{"$old", "yes"}, "", false},
	} {
		if got, apply := historyRepairArgs(test.reply, test.args); got != test.want || apply != test.apply {
			t.Errorf("target %q args %v got %q apply=%v", test.reply, test.args, got, apply)
		}
	}
}

func TestHistoryRepairChecksOriginalAndEdits(t *testing.T) {
	row := historyRow{Kind: "photo", ChatID: "g55", MsgID: "4321", SenderID: "99", Timestamp: 1700000000000, Text: "caption", MediaURL: "https://f.zdn.vn/p.jpg"}
	room := &database.Portal{PortalKey: networkid.PortalKey{ID: "g55", Receiver: "1"}, MXID: "!room:example.org"}
	r := historyRepair{row: row, room: room.MXID, target: "$old"}
	part := &database.Message{ID: "g55/4321", MXID: "$old", Room: room.PortalKey, SenderID: "99", SenderMXID: "@peer:example.org", Timestamp: time.UnixMilli(row.Timestamp)}
	content := &event.MessageEventContent{MsgType: event.MsgText, Body: "📷 Photo: caption\nhttps://f.zdn.vn/p.jpg"}
	original := event.Event{ID: "$old", RoomID: room.MXID, Type: event.EventMessage, Sender: part.SenderMXID, Timestamp: row.Timestamp, Content: event.Content{Parsed: content}}
	if !r.matchesTarget(room, part) || !historyOriginalMatches(room, part, &original) || !exactHistoryPlaceholder(row, &original) {
		t.Fatal("did not verify original")
	}
	for _, mutate := range []func(*event.Event){
		func(e *event.Event) { e.ID = "$other" },
		func(e *event.Event) { e.RoomID = "!another:example.org" },
		func(e *event.Event) { e.Sender = "@other:example.org" },
		func(e *event.Event) { e.Unsigned.RedactedBecause = &event.Event{} },
		func(e *event.Event) { e.Unsigned.Relations = &event.Relations{LatestEdit: &event.Event{}} },
		func(e *event.Event) { e.Mautrix.LastEditID = "$edit" },
		func(e *event.Event) { e.Type = event.EventEncrypted },
	} {
		changed := original
		mutate(&changed)
		if historyOriginalMatches(room, part, &changed) {
			t.Fatalf("matched a changed original %+v", changed)
		}
	}
	content.Body = "📷 Photo: another caption\nhttps://f.zdn.vn/p.jpg"
	if exactHistoryPlaceholder(row, &original) {
		t.Fatal("matched another caption")
	}
	content.MsgType = event.MsgNotice
	content.Body = "📷 Photo was not bridged: Zalo sent no download link\ncaption"
	if !exactHistoryPlaceholder(row, &original) {
		t.Fatal("did not recognize recovered attachment")
	}
	part.Timestamp = part.Timestamp.Add(time.Millisecond)
	if r.matchesTarget(room, part) {
		t.Fatal("accepted wrong stored time")
	}
	empty := &mautrix.RespGetRelations{Chunk: []*event.Event{}}
	if !confirmsNoEdits(empty, nil) || confirmsNoEdits(empty, errors.New("404")) || confirmsNoEdits(nil, nil) || confirmsNoEdits(&mautrix.RespGetRelations{}, nil) ||
		confirmsNoEdits(&mautrix.RespGetRelations{Chunk: []*event.Event{&original}}, nil) || confirmsNoEdits(&mautrix.RespGetRelations{Chunk: []*event.Event{}, NextBatch: "more"}, nil) {
		t.Fatal("unsafe relations check")
	}
}

func TestHistoryRepairEditsOnlyOriginalOnce(t *testing.T) {
	for _, row := range []historyRow{
		{Kind: "sticker", StickerID: 3},
		{Kind: "photo", MediaURL: "https://f.zdn.vn/p.jpg"},
		{Kind: "voice", MediaURL: "https://f.zdn.vn/a.m4a"},
	} {
		original := &database.Message{ID: "g55/4321", MXID: "$old", SenderMXID: "@sender:example.org", RowID: 11, Timestamp: time.UnixMilli(1700000000000)}
		part := convertHistoryRow(context.Background(), &fakeUploader{}, "!r:example.org", row, fakeFetch(webpBytes, "", nil, nil))
		edit, err := historyMediaEdit(original, part)
		if err != nil || edit.AddedParts != nil || len(edit.DeletedParts) != 0 || len(edit.ModifiedParts) != 1 {
			t.Fatalf("bad edit %v %v", edit, err)
		}
		modified := edit.ModifiedParts[0]
		want := *original
		want.EditCount = 1
		if modified.Type != event.EventMessage || *modified.Part != want || modified.Content.URL == "" || original.EditCount != 0 ||
			(row.Kind == "sticker" && modified.Content.MsgType != event.MsgImage) {
			t.Fatalf("wrong replacement %+v", modified)
		}
		if _, err := historyMediaEdit(modified.Part, part); !errors.Is(err, bridgev2.ErrIgnoringRemoteEvent) {
			t.Fatal("repeated edit")
		}
	}
	if _, err := historyMediaEdit(&database.Message{}, noticePart("failed")); !errors.Is(err, bridgev2.ErrIgnoringRemoteEvent) {
		t.Fatal("overwriting with a notice")
	}
}

func TestCurrentHistoryFileNoticeMatchesOnlyExactOriginal(t *testing.T) {
	row := historyRow{Kind: "file", FileName: "notes.txt", Text: "hello", MediaURL: "https://f.dlfl.vn/item"}
	msg := &event.MessageEventContent{MsgType: event.MsgNotice, Body: "📎 File was not bridged: download from Zalo failed\nnotes.txt\nhello"}
	evt := &event.Event{Type: event.EventMessage, Content: event.Content{Parsed: msg}}
	if !exactHistoryPlaceholder(row, evt) {
		t.Fatal("did not recognize generated notice")
	}
	row.FileName = "other.txt"
	if exactHistoryPlaceholder(row, evt) {
		t.Fatal("accepted another file")
	}
}
