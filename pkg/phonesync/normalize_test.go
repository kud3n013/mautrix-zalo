// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
)

// resolverAPI maps global ids and fails any batched lookup that contains a
// poison id together with others, as a whole, like a server rejecting one
// malformed id would. The poison id resolves when asked for alone.
type resolverAPI struct {
	mu     sync.Mutex
	ids    map[string]string
	poison map[string]bool
	calls  [][]string
}

func (a *resolverAPI) DecryptGlobalIDs(ctx context.Context, ids []string) (map[string]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, append([]string(nil), ids...))
	for _, id := range ids {
		if a.poison[id] && len(ids) > 1 {
			return nil, errors.New("gid decrypt rejected the batch")
		}
	}
	out := map[string]string{}
	for _, id := range ids {
		if l, ok := a.ids[id]; ok {
			out[id] = l
		}
	}
	return out, nil
}

func (a *resolverAPI) Download(ctx context.Context, url string) ([]byte, error) {
	return nil, errors.New("not used")
}

func (a *resolverAPI) asked(id string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, call := range a.calls {
		for _, c := range call {
			if c == id {
				n++
			}
		}
	}
	return n
}

const (
	nPeer   = "PEERGLOBALID01"
	nSelf   = "SELFGLOBALID01"
	nGroup  = "GROUPGLOBAL001"
	nMember = "MEMBERGLOBAL01"
	nGhost  = "GHOSTGLOBAL001" // never resolves
	nPoison = "POISONGLOBAL01" // breaks the batch it is in, resolves alone
)

func testRun(api API) *run {
	return newRun(NewRunner(api, zerolog.Nop()), Options{UIN: "9999"})
}

func newResolver() *resolverAPI {
	return &resolverAPI{
		ids: map[string]string{
			nPeer: "1111", nSelf: "9999", nGroup: "5555", nMember: "7777", nPoison: "8888",
		},
		poison: map[string]bool{nPoison: true},
	}
}

func TestNormalizeIncludesGroupPartitions(t *testing.T) {
	ru := testRun(newResolver())
	chunk := &MessageChunk{Partitions: []Partition{
		{ID: "group/" + nGroup, Messages: []Message{
			{SenderID: nMember, ClientID: 1, MsgType: 0, Timestamp: 100, GlobalID: "11", Content: "member"},
			{SenderID: nSelf, ClientID: 2, MsgType: 0, Timestamp: 101, GlobalID: "12", Content: "me"},
		}},
		// Bare "g"+digits conversation id from FEATURES.md (GROUPID_PREFIX).
		{ID: "g4242", Messages: []Message{
			{SenderID: "3333", ClientID: 3, MsgType: 0, Timestamp: 102, GlobalID: "13", Content: "numeric member"},
		}},
		{ID: "oneone/" + nPeer, Messages: []Message{
			{SenderID: nPeer, ClientID: 4, MsgType: 0, Timestamp: 103, GlobalID: "14", Content: "dm"},
		}},
	}}
	got := ru.normalize(context.Background(), chunk)
	if len(got) != 4 || ru.result.Dropped != 0 {
		t.Fatalf("got %d messages, result %+v: %+v", len(got), ru.result, got)
	}
	want := []struct {
		thread, group, sender string
		isGroup, self         bool
	}{
		{"g5555", "5555", "7777", true, false},
		{"g5555", "5555", "9999", true, true},
		{"g4242", "4242", "3333", true, false},
		{"1111", "", "1111", false, false},
	}
	for i, w := range want {
		g := got[i]
		if g.ThreadID != w.thread || g.GroupID != w.group || g.SenderID != w.sender || g.IsGroup != w.isGroup || g.FromSelf != w.self {
			t.Errorf("message %d = %+v, want %+v", i, g, w)
		}
	}
	if ConversationID("5555", true) != "g5555" || ConversationID("1111", false) != "1111" {
		t.Error("ConversationID does not follow the g prefix rule")
	}
}

func TestResolveTargetsIncludesGroups(t *testing.T) {
	ru := testRun(newResolver())
	targets := ru.resolveTargets(context.Background(), []Conversation{
		{ConvID: nPeer, ConvType: 1, LastTS: 10},
		{ConvID: "group_" + nGroup, ConvType: 2, LastTS: 9},
		{ConvID: nGroup, ConvType: 2, LastTS: 9}, // same group, bare id + type
		{ConvID: "g4242", LastTS: 8},
		{ConvID: nSelf, ConvType: 1, LastTS: 7}, // the account itself
		{ConvID: nGhost, ConvType: 1, LastTS: 6},
	})
	var got []string
	for _, tg := range targets {
		got = append(got, tg.partition+"="+tg.threadID)
	}
	want := []string{"oneone/" + nPeer + "=1111", "group/" + nGroup + "=g5555", "group/4242=g4242"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("targets = %v, want %v", got, want)
	}
	if ru.result.Drops.UnroutableConversations != 2 || ru.result.Dropped != 2 {
		t.Fatalf("result = %+v", ru.result)
	}
}

func TestNormalizeKeepsMediaWithoutHref(t *testing.T) {
	ru := testRun(newResolver())
	att := func(a Attach) *MetaData { return &MetaData{Attachs: []Attach{a}} }
	msgs := []Message{
		{SenderID: nPeer, ClientID: 1, MsgType: 2, Timestamp: 100, GlobalID: "1", Meta: att(Attach{Thumb: "https://f.zdn.vn/jxl/t/x.jxl"})},
		{SenderID: nPeer, ClientID: 2, MsgType: 19, Timestamp: 101, GlobalID: "2", Meta: att(Attach{Title: "clip"})},
		{SenderID: nPeer, ClientID: 3, MsgType: 22, Timestamp: 102, GlobalID: "3", Meta: att(Attach{Title: "report.pdf"})},
		{SenderID: nPeer, ClientID: 4, MsgType: 6, Timestamp: 103, GlobalID: "4"},
		{SenderID: nPeer, ClientID: 5, MsgType: 10, Timestamp: 104, GlobalID: "5", Meta: att(Attach{CatID: 10023, ID: 46281})},
		{SenderID: nPeer, ClientID: 6, MsgType: 23, Timestamp: 105, GlobalID: "6"},
		{SenderID: nPeer, ClientID: 7, MsgType: 22, Timestamp: 106, GlobalID: "7", Meta: att(Attach{Title: "ok.zip", Href: "https://f.zdn.vn/ok.zip"})},
	}
	// Round-trip through the wire encoding so catId/id/thumb decoding is covered.
	chunk, err := DecodeMessageChunk(encodeMessageChunk("oneone/"+nPeer, msgs...))
	if err != nil {
		t.Fatal(err)
	}
	got := ru.normalize(context.Background(), chunk)
	if len(got) != len(msgs) || ru.result.Dropped != 0 {
		t.Fatalf("got %d of %d, result %+v", len(got), len(msgs), ru.result)
	}
	want := []struct{ kind, text, file string }{
		{"photo", "", ""}, {"video", "clip", ""}, {"file", "", "report.pdf"}, {"voice", "", ""},
		{"sticker", "", ""}, {"gif", "", ""}, {"file", "", "ok.zip"},
	}
	for i, w := range want {
		g := got[i]
		if g.Kind != w.kind || g.Text != w.text || g.FileName != w.file {
			t.Errorf("message %d = %+v, want kind %q text %q file %q", i, g, w.kind, w.text, w.file)
		}
		wantMissing := i != 6
		if g.MediaMissing != wantMissing || (wantMissing && g.MediaURL != "") {
			t.Errorf("message %d MediaMissing=%v url=%q", i, g.MediaMissing, g.MediaURL)
		}
	}
	if got[0].ThumbURL != "https://f.zdn.vn/jpg/t/x.jpg" {
		t.Errorf("photo thumb = %q", got[0].ThumbURL)
	}
	if got[4].StickerCatID != 10023 || got[4].StickerID != 46281 {
		t.Errorf("sticker ids = %d/%d", got[4].StickerCatID, got[4].StickerID)
	}
	if got[6].MediaURL != "https://f.zdn.vn/ok.zip" {
		t.Errorf("file url = %q", got[6].MediaURL)
	}
	if ru.result.MissingMedia != 5 {
		t.Errorf("MissingMedia = %d, want 5", ru.result.MissingMedia)
	}
	for _, g := range got {
		if g.Kind == "unsupported" {
			t.Errorf("media row became unsupported: %+v", g)
		}
	}
}

func TestNormalizeCountsDroppedSenders(t *testing.T) {
	api := newResolver()
	ru := testRun(api)
	chunk := &MessageChunk{Partitions: []Partition{
		{ID: "oneone/" + nPeer, Messages: []Message{
			{SenderID: nPeer, ClientID: 1, MsgType: 0, Timestamp: 100, GlobalID: "1", Content: "kept"},
			{SenderID: nGhost, ClientID: 2, MsgType: 0, Timestamp: 101, GlobalID: "2", Content: "ghost"},
			{SenderID: "4444", ClientID: 3, MsgType: 0, Timestamp: 102, GlobalID: "3", Content: "third party in a DM"},
			{SenderID: "", ClientID: 4, MsgType: 0, Timestamp: 103, GlobalID: "4", Content: "no sender"},
			{SenderID: nPeer, ClientID: 5, MsgType: 36, Timestamp: 104, GlobalID: "5"},
			{SenderID: nPeer, ClientID: 6, MsgType: 33, Timestamp: 105, GlobalID: "6"},
			{SenderID: nPoison, ClientID: 7, MsgType: 0, Timestamp: 106, GlobalID: "7", Content: "poison"},
		}},
		{ID: "group/" + nGroup, Messages: []Message{
			{SenderID: nGhost, ClientID: 8, MsgType: 0, Timestamp: 107, GlobalID: "8", Content: "ghost in group"},
			// Poison resolved alone to 8888, a valid group member.
			{SenderID: nPoison, ClientID: 9, MsgType: 0, Timestamp: 108, GlobalID: "9", Content: "member"},
		}},
		{ID: "oneone/" + nGhost, Messages: []Message{
			{SenderID: nGhost, ClientID: 10, MsgType: 0, Timestamp: 109, GlobalID: "10", Content: "unroutable chat"},
		}},
	}}
	got := ru.normalize(context.Background(), chunk)
	d := ru.result.Drops
	t.Logf("kept=%d dropped=%d drops=%+v", len(got), ru.result.Dropped, d)
	if len(got) != 2 || got[0].Text != "kept" || got[1].Text != "member" || got[1].SenderID != "8888" {
		t.Fatalf("kept = %+v", got)
	}
	// The poison id breaks its batch, so the batch is retried one id at a
	// time and it resolves. In the DM it is not the peer, so it is an
	// unknown sender, not an unresolved one.
	want := DropCounts{UnresolvedThread: 1, UnresolvedSender: 2, UnknownSender: 3, Recalled: 2}
	if d != want {
		t.Fatalf("drops = %+v, want %+v", d, want)
	}
	if ru.result.Dropped != 8 {
		t.Fatalf("Dropped = %d, want 8", ru.result.Dropped)
	}
	// An id that did not resolve is not looked up again for the next batch.
	before := api.asked(nGhost)
	ru.normalize(context.Background(), &MessageChunk{Partitions: []Partition{{ID: "oneone/" + nPeer, Messages: []Message{
		{SenderID: nGhost, ClientID: 11, MsgType: 0, Timestamp: 110, GlobalID: "11", Content: "again"},
	}}}})
	if api.asked(nGhost) != before {
		t.Errorf("unresolved id was looked up again")
	}
	if ru.result.Drops.UnresolvedSender != 3 {
		t.Errorf("second batch drop not counted: %+v", ru.result.Drops)
	}
	ru.summarizeDrops()
	if len(ru.result.Warnings) == 0 || !strings.Contains(strings.Join(ru.result.Warnings, "\n"), "3 messages skipped: the sender id could not be resolved") {
		t.Errorf("warnings = %v", ru.result.Warnings)
	}
	for _, w := range ru.result.Warnings {
		if strings.Contains(w, nGhost) {
			t.Errorf("warning leaks an id: %q", w)
		}
	}
}

func TestNormalizeCallNotice(t *testing.T) {
	ru := testRun(newResolver())
	chunk := &MessageChunk{Partitions: []Partition{{ID: "oneone/" + nPeer, Messages: []Message{
		{SenderID: nPeer, ClientID: 1, MsgType: 12, Timestamp: 100, GlobalID: "1",
			Meta: &MetaData{Attachs: []Attach{{Action: "recommened.misscall", Description: "Cuộc gọi thoại"}}}},
		{SenderID: nSelf, ClientID: 2, MsgType: 12, Timestamp: 101, GlobalID: "2", Content: "2:05",
			Meta: &MetaData{Attachs: []Attach{{Action: "recommened.calltime", Description: "Cuộc gọi video"}}}},
		{SenderID: nPeer, ClientID: 3, MsgType: 12, Timestamp: 102, GlobalID: "3",
			Meta: &MetaData{Attachs: []Attach{{Title: "a link", Href: "https://example.com"}}}},
	}}}}
	got := ru.normalize(context.Background(), chunk)
	if len(got) != 3 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Kind != "call" || got[0].Text != "📞 Missed voice call" {
		t.Errorf("missed call = %+v", got[0])
	}
	if got[1].Kind != "call" || got[1].Text != "📞 Video call (2:05)" || !got[1].FromSelf {
		t.Errorf("call time = %+v", got[1])
	}
	if got[2].Kind != "link" || got[2].MediaURL != "https://example.com" {
		t.Errorf("link = %+v", got[2])
	}
}

func TestPhoneRecoveryDropCounts(t *testing.T) {
	ru := testRun(newResolver())
	var seen DropCounts
	ru.opts.OnProgress = func(p Progress) { seen = p.Drops }
	rows := ru.normalize(t.Context(), &MessageChunk{Partitions: []Partition{{ID: "oneone/" + nPeer, Messages: []Message{
		{MsgType: 33}, {MsgType: 36}, {SenderID: nPeer, Timestamp: 21}, {SenderID: nPeer, GlobalID: "42"},
		{SenderID: nPeer, Timestamp: 22, ClientID: 987, Content: "kept"},
		{SenderID: nPeer, Timestamp: 23, GlobalID: "123", MsgType: 10, Meta: &MetaData{Attachs: []Attach{{CatID: 0, ID: 1}}}},
	}}}})
	ru.progress(Progress{Stage: StageReceiving})
	ru.summarizeDrops()
	if seen != (DropCounts{Recalled: 2, NoID: 1, NoTimestamp: 1}) || ru.result.Dropped != 4 || len(ru.result.Warnings) != 0 || len(rows) != 2 || rows[0].MsgID != "987" {
		t.Fatalf("drops %+v, kept %d, warnings %d", seen, len(rows), len(ru.result.Warnings))
	}
}
