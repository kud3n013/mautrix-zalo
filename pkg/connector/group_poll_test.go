// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

type fakeOption struct {
	ID     int64    `json:"option_id"`
	Text   string   `json:"content"`
	Votes  int      `json:"votes"`
	Voted  bool     `json:"voted"`
	Voters []string `json:"voters"`
}

type fakePoll struct {
	ID        int64         `json:"poll_id"`
	Group     string        `json:"group_id"`
	Creator   string        `json:"creator"`
	Question  string        `json:"question"`
	Options   []*fakeOption `json:"options"`
	Joined    bool          `json:"joined"`
	Closed    bool          `json:"closed"`
	Multi     bool          `json:"allow_multi_choices"`
	Anonymous bool          `json:"is_anonymous"`
	Hide      bool          `json:"is_hide_vote_preview"`
	Add       bool          `json:"allow_add_new_option"`
	Expires   int64         `json:"expired_time"`
	Count     int           `json:"num_vote"`
}

// vote replaces one person's selection, like the server does.
func (p *fakePoll) vote(uid string, options ...string) {
	for _, o := range p.Options {
		had, has := slices.Contains(o.Voters, uid), slices.Contains(options, fmt.Sprint(o.ID))
		if had && !has {
			o.Voters = slices.DeleteFunc(o.Voters, func(v string) bool { return v == uid })
		} else if has && !had {
			o.Voters = append(o.Voters, uid)
		}
		if o.Votes = len(o.Voters); uid == "9999" {
			o.Voted = has
		}
	}
	if uid == "9999" {
		p.Joined = len(options) > 0
	}
}

func (p *fakePoll) detail() string {
	out := *p
	out.Options = nil
	voters := map[string]bool{}
	for _, o := range p.Options {
		o := *o
		for _, uid := range o.Voters {
			voters[uid] = true
		}
		if p.Anonymous || (p.Hide && !p.Joined) {
			o.Voters = nil
		}
		out.Options = append(out.Options, &o)
	}
	// Zalo doesn't keep the order once there are votes.
	slices.SortStableFunc(out.Options, func(a, b *fakeOption) int { return b.Votes - a.Votes })
	out.Count = len(voters)
	raw, _ := json.Marshal(out)
	return `{"error_code":0,"data":` + string(raw) + `}`
}

// pollBridge is a bridge connected to a small imitation of Zalo's poll service.
type pollBridge struct {
	*recallBridge
	polls map[string]*fakePoll
	calls []string
	last  map[string]any
	// before can replace the reply to a request, or fail it. With after set,
	// it does so once the request has worked.
	before func(path string) (string, error)
	after  bool
	next   int64
	// ignore is what this Zalo does to a new poll instead of what was asked.
	ignore func(*fakePoll)
	// pins has the pinned items of the group.
	pins     []map[string]any
	pinLimit int
}

func newPollBridge(t *testing.T, polls ...*fakePoll) *pollBridge {
	b := &pollBridge{recallBridge: newRecallBridge(t), polls: map[string]*fakePoll{}, next: 9007199254740993}
	for _, p := range polls {
		b.polls[fmt.Sprint(p.ID)] = p
	}
	s := outboundSession()
	s.meta.ServiceMap.GroupPoll = []string{"https://poll.chat.zalo.me"}
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		if strings.Contains(r.URL, "/api/board/") {
			return b.board(s, r)
		}
		if !strings.Contains(r.URL, "/api/poll/") {
			return netpolicy.Response{StatusCode: 500}, nil // Profiles of new senders.
		}
		path, params := outboundParams(t, s, r)
		if want := map[bool]string{true: "POST", false: "GET"}[path == "/api/poll/create"]; r.Method != want || !strings.HasPrefix(r.URL, "https://poll.chat.zalo.me/") {
			t.Fatal("wrong poll request ", r.Method, r.URL)
		}
		b.calls, b.last = append(b.calls, strings.TrimPrefix(path, "/api/poll/")), params
		var reply string
		var err error
		if b.before != nil {
			reply, err = b.before(path)
		}
		if b.after || (reply == "" && err == nil) {
			if ok := b.handle(path, params); reply == "" {
				reply = ok
			}
		}
		if err != nil {
			return netpolicy.Response{}, err
		}
		return outboundReply(t, s, reply), nil
	}
	b.session = s
	return b
}

func (b *pollBridge) handle(path string, params map[string]any) string {
	switch path {
	case "/api/poll/create":
		b.next++
		p := &fakePoll{ID: b.next, Group: params["group_id"].(string), Creator: "9999", Question: params["question"].(string), Multi: params["allow_multi_choices"].(bool),
			Anonymous: params["is_anonymous"].(bool), Hide: params["is_hide_vote_preview"].(bool), Add: params["allow_add_new_option"].(bool)}
		p.Expires, _ = params["expired_time"].(json.Number).Int64()
		for i, text := range params["options"].([]any) {
			p.Options = append(p.Options, &fakeOption{ID: 9007199254741001 + int64(i), Text: text.(string)})
		}
		if b.ignore != nil {
			b.ignore(p)
		}
		b.polls[fmt.Sprint(p.ID)] = p
		return fmt.Sprintf(`{"error_code":0,"data":{"poll_id":%d}}`, p.ID)
	case "/api/poll/vote":
		p := b.polls[params["poll_id"].(json.Number).String()]
		var options []string
		for _, o := range params["option_ids"].([]any) {
			options = append(options, o.(json.Number).String())
		}
		p.vote("9999", options...)
		return `{"error_code":0,"data":{}}`
	case "/api/poll/detail":
		return b.polls[params["poll_id"].(json.Number).String()].detail()
	}
	b.t.Fatal("unexpected poll request ", path)
	return ""
}

func (b *pollBridge) count(call string) (n int) {
	for _, c := range b.calls {
		if c == call {
			n++
		}
	}
	return
}

// event is what the parser makes of a group.poll message.
func (b *pollBridge) event(mid, action, from string, pollID int64) zalolib.LiveMessage {
	b.t.Helper()
	raw := fmt.Sprintf(`{"groupMsgs":[{"msgId":"%s","cliMsgId":"1%s","uidFrom":"%s","idTo":"42","dName":"Someone","ts":%d,"msgType":"group.poll","content":{"action":"%s","params":"{\"pollId\":%d,\"question\":\"Lunch?\"}"}}]}`,
		mid, mid, from, time.Now().UnixMilli(), action, pollID)
	batch, err := zalolib.ParseLastMsgs(json.RawMessage(raw), "9999")
	if err != nil || len(batch.Messages) != 1 {
		b.t.Fatal(batch, err)
	}
	return batch.Messages[0]
}

func (b *pollBridge) starts() (out []recallSend) {
	for _, s := range b.matrix.sent {
		if s.kind == event.EventUnstablePollStart {
			out = append(out, s)
		}
	}
	return
}

func (b *pollBridge) wantSent(kinds ...string) {
	b.t.Helper()
	got := []string{}
	for _, s := range b.matrix.sent {
		kind := s.kind.Type
		if s.raw["m.new_content"] != nil {
			kind += " edit"
		}
		got = append(got, strings.TrimPrefix(kind, "org.matrix.msc3381."))
	}
	if !slices.Equal(got, kinds) {
		b.t.Fatalf("sent %q, want %q", got, kinds)
	}
}

func startOf(s recallSend) event.PollStart {
	raw := s.raw
	if edit, ok := raw["m.new_content"].(map[string]any); ok {
		raw = edit
	}
	start, _ := raw["org.matrix.msc3381.poll.start"].(event.PollStart)
	return start
}

func answersOf(start event.PollStart) (out []string) {
	for _, a := range start.Answers {
		out = append(out, a.ID+"="+a.Text)
	}
	return
}

func (b *pollBridge) portal(chat string) *bridgev2.Portal {
	b.t.Helper()
	key, _ := b.portalKey(chat)
	portal, err := b.login.Bridge.GetExistingPortalByKey(b.t.Context(), key)
	if err != nil || portal == nil {
		b.t.Fatal(err)
	}
	return portal
}

func (b *pollBridge) message(remoteID string) *database.Message {
	b.t.Helper()
	part, err := b.login.Bridge.DB.Message.GetFirstPartByID(b.t.Context(), "9999", networkid.MessageID("g42/"+remoteID))
	if err != nil {
		b.t.Fatal(err)
	}
	return part
}

func (b *pollBridge) results(remoteID string) *bridgev2.PollResults {
	b.t.Helper()
	results, err := b.FetchPollResults(b.t.Context(), b.portal("g42"), b.message(remoteID))
	if err != nil || results == nil {
		b.t.Fatal(results, err)
	}
	return results
}

func (b *pollBridge) vote(remoteID string, answers ...string) error {
	b.t.Helper()
	resp, err := b.HandleMatrixPollVote(b.t.Context(), &bridgev2.MatrixPollVote{
		MatrixMessage: bridgev2.MatrixMessage{MatrixEventBase: bridgev2.MatrixEventBase[*event.MessageEventContent]{Portal: b.portal("g42")}},
		VoteTo:        b.message(remoteID), Content: &event.PollResponseEventContent{Response: event.PollResponse{Answers: answers}},
	})
	if err == nil && (resp == nil || resp.DB == nil || resp.DB.ID == networkid.MessageID("g42/"+remoteID)) {
		b.t.Fatal("a vote must have its own message row")
	}
	return err
}

func matrixPoll(b *pollBridge, chat, mxid string, max int, texts ...string) *bridgev2.MatrixPollStart {
	start := event.PollStart{Kind: pollKindDisclosed, MaxSelections: max, Question: event.MSC1767Message{Text: " Lunch? "}}
	for i, text := range texts {
		start.Answers = append(start.Answers, event.PollOption{ID: fmt.Sprint(i + 1), MSC1767Message: event.MSC1767Message{Text: text}})
	}
	portal := b.portal(chat)
	return &bridgev2.MatrixPollStart{Content: &event.PollStartEventContent{PollStart: start},
		MatrixMessage: bridgev2.MatrixMessage{MatrixEventBase: bridgev2.MatrixEventBase[*event.MessageEventContent]{
			Event: &event.Event{ID: id.EventID(mxid), RoomID: portal.MXID, Sender: "@u:test"}, Portal: portal}}}
}

// create sends a poll from Beeper and stores the message as bridgev2 does.
func (b *pollBridge) create(msg *bridgev2.MatrixPollStart) error {
	b.t.Helper()
	resp, err := b.HandleMatrixPollStart(b.t.Context(), msg)
	if err != nil {
		return err
	}
	part := resp.DB
	part.BridgeID, part.MXID, part.Room, part.SenderMXID = "test", msg.Event.ID, msg.Portal.PortalKey, msg.Event.Sender
	if _, err = b.login.Bridge.GetGhostByID(b.t.Context(), part.SenderID); err != nil {
		b.t.Fatal(err)
	}
	if err = b.login.Bridge.DB.Message.Insert(b.t.Context(), part); err != nil {
		b.t.Fatal(err)
	}
	return nil
}

// restart reopens the database, which forgets everything in memory.
func (b *pollBridge) restart() {
	b.t.Helper()
	if err := b.connector.delivery.db.Close(); err != nil {
		b.t.Fatal(err)
	}
	b.open()
}

func lunch(id int64) *fakePoll {
	return &fakePoll{ID: id, Group: "42", Creator: "3003", Question: "Lunch?", Options: []*fakeOption{{ID: 9007199254740997, Text: "Phở"}, {ID: 9007199254740998, Text: "Cơm"}}}
}

const phở = "zalo-9007199254740997"

func TestShowPollAndKeepItCurrent(t *testing.T) {
	p := lunch(9007199254740993)
	b := newPollBridge(t, p)
	b.receive(b.event("700", "create", "3003", p.ID))
	b.wantSent("poll.start")
	sent := b.starts()[0]
	start := startOf(sent)
	if sent.as != "@zalo_3003:test" || start.Kind != pollKindDisclosed || start.MaxSelections != 1 || start.Question.Text != "Lunch?" ||
		!slices.Equal(answersOf(start), []string{phở + "=Phở", "zalo-9007199254740998=Cơm"}) || sent.body != "📊 Lunch?\n1. Phở\n2. Cơm" {
		t.Fatalf("got %+v from %s: %q", start, sent.as, sent.body)
	}
	if b.pending() != 0 {
		t.Fatal("the poll is still pending")
	}

	// A vote adds nothing to the timeline. Beeper reads the results itself.
	p.vote("4004", "9007199254740998")
	b.receive(b.event("701", "vote", "4004", p.ID))
	if b.wantSent("poll.start"); b.count("detail") != 1 || b.pending() != 0 {
		t.Fatal("a vote asked Zalo for the poll", b.calls)
	}
	p.vote("9999", "9007199254740997")
	got := b.results("700")
	if got.Closed || got.TotalVoters != 2 || !reflect.DeepEqual(*got.Answers[0], bridgev2.PollAnswerResult{ID: phở, Voters: 1, Chosen: true, RecentVoters: []networkid.UserID{"9999"}}) ||
		!reflect.DeepEqual(*got.Answers[1], bridgev2.PollAnswerResult{ID: "zalo-9007199254740998", Voters: 1, RecentVoters: []networkid.UserID{"4004"}}) {
		t.Fatalf("results: %+v %+v %+v", got, got.Answers[0], got.Answers[1])
	}

	// An added option edits the poll, also after a restart, and only once.
	b.restart()
	p.Options = append(p.Options, &fakeOption{ID: 9007199254740999, Text: "Bún"})
	b.receive(b.event("702", "update", "4004", p.ID))
	b.wantSent("poll.start", "poll.start edit")
	edit := b.starts()[1]
	if edit.as != "@zalo_3003:test" || edit.raw["com.beeper.dont_render_edited"] != true || !slices.Equal(answersOf(startOf(edit)), []string{phở + "=Phở", "zalo-9007199254740998=Cơm", "zalo-9007199254740999=Bún"}) {
		t.Fatalf("edit: %+v", edit)
	}
	b.results("700")
	b.wantSent("poll.start", "poll.start edit")

	// The end is sent once, by the person who created the poll.
	p.Closed = true
	b.receive(b.event("703", "close", "5005", p.ID))
	b.wantSent("poll.start", "poll.start edit", "poll.end")
	end := b.matrix.sent[2]
	if end.as != "@zalo_3003:test" || end.content.RelatesTo.EventID != b.message("700").MXID || !b.results("700").Closed {
		t.Fatalf("end: %+v", end)
	}
	b.restart()
	b.receive(b.event("704", "close", "5005", p.ID))
	if b.wantSent("poll.start", "poll.start edit", "poll.end"); b.pending() != 0 {
		t.Fatal("events are still pending")
	}
}

func TestResultsFindMissedChanges(t *testing.T) {
	p := lunch(7)
	b := newPollBridge(t, p)
	b.receive(b.event("700", "create", "3003", 7))
	p.Options = append(p.Options, &fakeOption{ID: 9007199254740999, Text: "Bún"})
	p.Expires = time.Now().Add(-time.Minute).UnixMilli()
	if got := b.results("700"); !got.Closed || len(got.Answers) != 3 {
		t.Fatalf("results: %+v", got)
	}
	b.wantSent("poll.start", "poll.start edit", "poll.end")
	// A control does the same for a poll in Beeper, and ignores any other.
	p.Options = append(p.Options, &fakeOption{ID: 9007199254741000, Text: "Xôi"})
	for _, poll := range []string{"7", "8"} {
		if err := b.pollControl(t.Context(), "g42", poll); err != nil {
			t.Fatal(err)
		}
	}
	b.wantSent("poll.start", "poll.start edit", "poll.end", "poll.start edit")
	// Other messages have no results.
	b.put("g42", "555", "3003", "@zalo_3003:test", "$text")
	if got, err := b.FetchPollResults(t.Context(), b.portal("g42"), b.message("555")); got != nil || err != nil {
		t.Fatal(got, err)
	}
}

func TestAnonymousPollNamesNobody(t *testing.T) {
	p := lunch(7)
	p.Anonymous = true
	b := newPollBridge(t, p)
	var log bytes.Buffer
	b.login.Log = zerolog.New(&log)
	// The bridge first hears of an older poll when somebody votes.
	p.vote("4004", "9007199254740998")
	b.receive(b.event("701", "vote", "4004", 7))
	b.wantSent("poll.start")
	if as := b.starts()[0].as; as != "@zalo_3003:test" {
		t.Fatal("poll sent as ", as)
	}
	if got := answersOf(startOf(b.starts()[0])); got[0] != phở+"=Phở" {
		t.Fatal("the order shows the votes ", got)
	}
	got := b.results("701")
	if got.TotalVoters != 1 || got.Answers[1].Voters != 1 || got.Answers[1].RecentVoters != nil {
		t.Fatalf("results: %+v %+v", got, got.Answers[1])
	}
	if strings.Contains(log.String(), "4004") || b.recallBridge.count("SELECT COUNT(*) FROM zalo_message_alias WHERE sender='4004'") != 0 || b.recallBridge.count("SELECT COUNT(*) FROM ghost WHERE id='4004'") != 0 {
		t.Fatal("the voter was kept or logged")
	}
	// If the poll can't be read, the text line doesn't name the voter either.
	b.connector.delivery.opened = time.Now().Add(-time.Hour)
	b.before = func(string) (string, error) { return `{"error_code":5}`, nil }
	m := b.event("702", "vote", "4004", 8)
	m.TimestampMillis -= time.Hour.Milliseconds()
	b.receive(m)
	if last := b.matrix.sent[len(b.matrix.sent)-1]; last.as != "@bot:test" || last.body != "📊 Poll activity: Lunch?\nOpen Zalo to see it." {
		t.Fatalf("got %+v", last)
	}
	m = b.event("703", "vote", "4004", 8)
	m.TimestampMillis -= time.Hour.Milliseconds()
	b.receive(m)
	if b.wantSent("poll.start", "m.room.message"); b.pending() != 0 {
		t.Fatal("one line about the poll is enough")
	}
}

func TestHiddenResults(t *testing.T) {
	p := lunch(7)
	p.Hide = true
	p.vote("4004", "9007199254740998")
	b := newPollBridge(t, p)
	b.receive(b.event("700", "create", "3003", 7))
	if kind := startOf(b.starts()[0]).Kind; kind != pollKindUndisclosed {
		t.Fatal("kind ", kind)
	}
	if got := b.results("700"); got.TotalVoters != 0 || got.Answers[1].Voters != 0 || got.Answers[1].RecentVoters != nil {
		t.Fatalf("revealed results before the vote: %+v %+v", got, got.Answers[1])
	}
	if err := b.vote("700", phở); err != nil {
		t.Fatal(err)
	}
	if got := b.results("700"); got.TotalVoters != 2 || got.Answers[1].Voters != 1 || !got.Answers[0].Chosen {
		t.Fatalf("results after the vote: %+v", got)
	}
	b.wantSent("poll.start", "poll.start edit")
	if kind := startOf(b.starts()[1]).Kind; kind != pollKindDisclosed {
		t.Fatal("kind after the vote ", kind)
	}
	for _, answers := range [][]string{{"zalo-9007199254740998"}, nil} {
		if err := b.vote("700", answers...); !errors.Is(err, errPollFinalVote) {
			t.Fatal(answers, err)
		}
	}
	if b.count("vote") != 1 {
		t.Fatal("sent a vote that can't be changed")
	}

	// A vote made in the Zalo app reveals them too.
	q := lunch(8)
	q.Hide = true
	b = newPollBridge(t, q)
	b.receive(b.event("700", "create", "3003", 8))
	q.vote("9999", "9007199254740998")
	b.receive(b.event("701", "vote", "0", 8))
	b.wantSent("poll.start", "poll.start edit")
}

func TestPollFallsBackToText(t *testing.T) {
	p := lunch(7)
	b := newPollBridge(t, p)
	b.before = func(string) (string, error) { return "", context.DeadlineExceeded }
	m := b.event("700", "create", "3003", 7)
	b.receive(m)
	if b.wantSent(); b.pending() != 1 {
		t.Fatal("gave up after one failure")
	}
	b.connector.delivery.opened = time.Now().Add(-time.Hour)
	b.exec("UPDATE zalo_inbox SET payload=REPLACE(payload,$1,$2)", fmt.Sprint(m.TimestampMillis), "1700000000000")
	b.drain()
	b.wantSent("m.room.message")
	if sent := b.matrix.sent[0]; sent.as != "@zalo_3003:test" || sent.body != "📊 Poll: Lunch?\nOpen Zalo to see the options and vote." {
		t.Fatalf("got %+v", sent)
	}
	if b.pending() != 0 {
		t.Fatal("still pending")
	}
	// The next event tries again and shows the poll.
	b.before = nil
	b.receive(b.event("701", "vote", "4004", 7))
	b.wantSent("m.room.message", "poll.start")
	b.receive(b.event("702", "share", "5005", 7))
	b.wantSent("m.room.message", "poll.start", "m.room.message")
	if sent := b.matrix.sent[2]; sent.as != "@zalo_5005:test" || sent.body != "📊 Shared a poll: Lunch?" {
		t.Fatalf("got %+v", sent)
	}
	// Text of a poll that belongs to another group is not trusted.
	other := lunch(9)
	other.Group = "77"
	b.polls["9"] = other
	b.receive(b.event("703", "create", "3003", 9))
	b.wantSent("m.room.message", "poll.start", "m.room.message")
}

func TestPollIsSentAfterMatrixFailure(t *testing.T) {
	b := newPollBridge(t, lunch(7))
	b.matrix.fail = errors.New("offline")
	b.receive(b.event("700", "create", "3003", 7))
	b.receive(b.event("701", "vote", "4004", 7))
	if b.pending() != 2 || len(b.matrix.sent) != 0 {
		t.Fatal("lost a poll that never reached Matrix", b.pending())
	}
	b.matrix.fail = nil
	b.restart()
	b.drain()
	b.drain()
	if b.wantSent("poll.start"); b.pending() != 0 {
		t.Fatal("still pending")
	}
	if part := b.message("700"); part == nil || part.SenderID != "3003" {
		t.Fatal("wrong mapping ", part)
	}
}

func TestPollKeepsItsOrder(t *testing.T) {
	p := lunch(7)
	b := newPollBridge(t, p)
	b.receive(b.event("700", "create", "3003", 7))
	p.vote("4004", "9007199254740998")
	b.results("700")
	b.restart()
	if got := b.results("700"); got.Answers[0].ID != phở || got.Answers[1].Voters != 1 {
		t.Fatalf("results: %+v %+v", got.Answers[0], got.Answers[1])
	}
	b.wantSent("poll.start")
	p.Options = append(p.Options, &fakeOption{ID: 9007199254740999, Text: "Bún"})
	p.vote("5005", "9007199254740999")
	p.vote("6006", "9007199254740999")
	b.results("700")
	b.wantSent("poll.start", "poll.start edit")
	if got := answersOf(startOf(b.starts()[1])); !slices.Equal(got, []string{phở + "=Phở", "zalo-9007199254740998=Cơm", "zalo-9007199254740999=Bún"}) {
		t.Fatal(got)
	}

	// The same for a poll that was created in Beeper.
	b = newPollBridge(t)
	if err := b.create(matrixPoll(b, "g42", "$poll", 1, "A", "B", "C")); err != nil {
		t.Fatal(err)
	}
	remoteID := fmt.Sprint("poll:", b.next)
	if err := b.vote(remoteID, "3"); err != nil {
		t.Fatal(err)
	}
	if got := b.results(remoteID); got.Answers[0].ID != "1" || !got.Answers[2].Chosen {
		t.Fatalf("results: %+v %+v", got.Answers[0], got.Answers[2])
	}
	b.wantSent()
}

func TestFailedPollEditIsRepeated(t *testing.T) {
	p := lunch(7)
	b := newPollBridge(t, p)
	b.receive(b.event("700", "create", "3003", 7))
	p.Options = append(p.Options, &fakeOption{ID: 9007199254740999, Text: "Bún"})
	b.matrix.fail = errors.New("offline")
	b.results("700")
	b.matrix.fail = nil
	b.wantSent("poll.start")
	b.results("700")
	b.results("700")
	b.wantSent("poll.start", "poll.start edit")
}

func TestPollsWithoutStoreAreText(t *testing.T) {
	b := newPollBridge(t, lunch(7))
	batch := zalolib.LastMsgsBatch{Messages: []zalolib.LiveMessage{b.event("700", "create", "3003", 7), b.event("701", "vote", "4004", 7)}}
	if events := b.collectLiveEvents(t.Context(), batch, false); len(events) != 1 || len(b.calls) != 0 {
		t.Fatal(events, b.calls)
	}
}

func TestDeletingVoteDoesNotRecallPoll(t *testing.T) {
	b := newPollBridge(t, lunch(7))
	b.receive(b.event("701", "vote", "4004", 7))
	resp, err := b.HandleMatrixPollVote(t.Context(), &bridgev2.MatrixPollVote{
		MatrixMessage: bridgev2.MatrixMessage{MatrixEventBase: bridgev2.MatrixEventBase[*event.MessageEventContent]{Portal: b.portal("g42")}},
		VoteTo:        b.message("701"), Content: &event.PollResponseEventContent{Response: event.PollResponse{Answers: []string{phở}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Neither the vote nor a card that a vote brought in has a message in Zalo.
	resp.DB.Room = b.portal("g42").PortalKey
	calls := len(b.calls)
	for _, target := range []*database.Message{resp.DB, b.message("701")} {
		if err = b.HandleMatrixMessageRemove(t.Context(), &bridgev2.MatrixMessageRemove{
			MatrixEventBase: bridgev2.MatrixEventBase[*event.RedactionEventContent]{Portal: b.portal("g42")}, TargetMessage: target}); err == nil {
			t.Fatal("recalled a message")
		}
	}
	if len(b.calls) != calls {
		t.Fatal(b.calls)
	}
}

func TestVoteInPoll(t *testing.T) {
	p := lunch(9007199254740993)
	b := newPollBridge(t, p)
	b.receive(b.event("700", "create", "3003", p.ID))
	b.restart()
	step := func(want error, votes int, answers ...string) {
		t.Helper()
		if err := b.vote("700", answers...); !errors.Is(err, want) || (want == nil && err != nil) {
			t.Fatalf("vote %q: %v, want %v", answers, err, want)
		}
		if got := b.count("vote"); got != votes {
			t.Fatalf("vote %q: %d requests, want %d", answers, got, votes)
		}
	}
	step(nil, 1, phở)
	if ids := b.last; !reflect.DeepEqual(ids, map[string]any{"poll_id": json.Number("9007199254740993"), "imei": "test-device"}) {
		t.Fatal("the vote was not checked afterwards ", ids)
	}
	step(nil, 1, phở) // Already chosen.
	step(nil, 2, "zalo-9007199254740998")
	step(errPollOneChoice, 2, phở, "zalo-9007199254740998")
	step(errPollOldOption, 2, "zalo-99")
	step(errPollOldOption, 2, "1")
	step(nil, 3)
	if p.Joined || p.Options[1].Votes != 0 {
		t.Fatal("the vote was not withdrawn")
	}
	p.Multi = true
	step(nil, 4, phở, "zalo-9007199254740998", phở)
	// An option that was added since is known by its id.
	p.Options = append(p.Options, &fakeOption{ID: 9007199254740999, Text: "Bún"})
	step(nil, 5, "zalo-9007199254740999")

	p.Expires = time.Now().Add(-time.Second).UnixMilli()
	step(errPollOver, 5, phở)
	p.Expires, p.Closed = 0, true
	step(errPollOver, 5, phở)
	p.Closed = false
	b.before = func(path string) (string, error) {
		if path == "/api/poll/vote" {
			return `{"error_code":166}`, nil
		}
		return "", nil
	}
	step(errPollOver, 6, phở)

	b.put("g42", "555", "3003", "@zalo_3003:test", "$text")
	if err := b.vote("555", phở); !errors.Is(err, errPollNotShown) {
		t.Fatal(err)
	}
}

func TestVoteRequest(t *testing.T) {
	b := newPollBridge(t, lunch(7))
	for _, options := range [][]string{{"9007199254740997", "9007199254740998"}, {}} {
		if err := b.session.(pollSession).votePoll(t.Context(), "7", options); err != nil {
			t.Fatal(err)
		}
		want := []any{}
		for _, o := range options {
			want = append(want, json.Number(o))
		}
		if !reflect.DeepEqual(b.last, map[string]any{"poll_id": json.Number("7"), "option_ids": want, "imei": "test-device"}) {
			t.Fatalf("params: %#v", b.last)
		}
	}
}

func TestVoteIsNotTrustedOrRepeated(t *testing.T) {
	refused := `{"error_code":77}`
	for _, tc := range []struct {
		name  string
		after bool
		reply string
		err   error
		blind bool // The poll can't be read after the vote.
		want  error
	}{
		{"reported success without a change", false, `{"error_code":0,"data":{}}`, nil, false, errPollVoteIgnored},
		{"lost reply, vote counted", true, "", context.DeadlineExceeded, false, nil},
		{"lost reply, vote not counted", false, "", context.DeadlineExceeded, false, errPollVoteUnknown},
		{"success that can't be checked", true, "", nil, true, errPollVoteUnknown},
		{"offline", false, "", &net.OpError{Op: "dial", Err: errors.New("offline")}, false, errPollNotSent},
	} {
		b := newPollBridge(t, lunch(7))
		b.receive(b.event("700", "create", "3003", 7))
		voted := false
		b.after = tc.after
		b.before = func(path string) (string, error) {
			if path == "/api/poll/vote" {
				voted = true
				return tc.reply, tc.err
			} else if voted && tc.blind {
				return refused, nil
			}
			return "", nil
		}
		if err := b.vote("700", phở); !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if b.count("vote") != 1 {
			t.Errorf("%s: %d requests", tc.name, b.count("vote"))
		}
	}
	b := newPollBridge(t, lunch(7))
	b.receive(b.event("700", "create", "3003", 7))
	b.before = func(string) (string, error) { return refused, nil }
	if err := b.vote("700", phở); !errors.Is(err, errPollUnreadable) || b.count("vote") != 0 {
		t.Fatal(err, b.calls)
	}
}

func TestCreatePoll(t *testing.T) {
	b := newPollBridge(t)
	var request map[string]any
	b.before = func(path string) (string, error) {
		if path == "/api/poll/create" {
			request = b.last
		}
		return "", nil
	}
	if err := b.create(matrixPoll(b, "g42", "$poll", 1, "Phở ", "Cơm")); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"group_id": "42", "question": "Lunch?", "options": []any{"Phở", "Cơm"}, "expired_time": json.Number("0"), "pinAct": false, "allow_multi_choices": false,
		"allow_add_new_option": false, "is_hide_vote_preview": false, "is_anonymous": false, "poll_type": json.Number("0"), "src": json.Number("1"), "imei": "test-device"}
	if !reflect.DeepEqual(request, want) {
		t.Fatalf("request: %#v", request)
	}
	pollID := b.next
	remoteID := fmt.Sprint("poll:", pollID)

	// The echo and every later copy of it stay out of Beeper.
	echo := b.event("800", "create", "0", pollID)
	b.receive(echo)
	b.receive(echo)
	b.restart()
	b.receive(b.event("800", "create", "9999", pollID))
	if b.wantSent(); b.pending() != 0 {
		t.Fatal("the echo is still pending")
	}
	// Zalo's message id now leads to the poll, for reactions and replies.
	key, _ := b.portalKey("g42")
	if id, err := b.bridgedReactionTarget(t.Context(), key, zalolib.ReactionTarget{MsgID: "800"}); err != nil || id != networkid.MessageID("g42/"+remoteID) {
		t.Fatal(id, err)
	}

	// Beeper's answer ids keep working after a restart and an added option.
	p := b.polls[fmt.Sprint(pollID)]
	p.Options = append([]*fakeOption{{ID: 1, Text: "Bún"}}, p.Options...)
	if err := b.vote(remoteID, "2"); err != nil || p.Options[2].Votes != 1 {
		t.Fatal("voted for the wrong option ", err)
	}
	got := b.results(remoteID)
	if ids := []string{got.Answers[0].ID, got.Answers[1].ID, got.Answers[2].ID}; !slices.Equal(ids, []string{"1", "2", "zalo-1"}) || !got.Answers[1].Chosen {
		t.Fatal("answers ", ids)
	}
	b.wantSent("poll.start edit")
	if as := b.matrix.sent[0].as; as != "@u:test" {
		t.Fatal("edited as ", as)
	}
}

func TestCreatePollRepeatedEvent(t *testing.T) {
	b := newPollBridge(t)
	msg := matrixPoll(b, "g42", "$poll", 2, "A", "B")
	if err := b.create(msg); err != nil {
		t.Fatal(err)
	}
	b.restart()
	msg.Portal = b.portal("g42")
	resp, err := b.HandleMatrixPollStart(t.Context(), msg)
	if err != nil || resp.DB.ID != networkid.MessageID(fmt.Sprint("g42/poll:", b.next)) || b.count("create") != 1 {
		t.Fatal(resp, err, b.calls)
	}
	if !b.polls[fmt.Sprint(b.next)].Multi {
		t.Fatal("lost the multiple choice")
	}
}

func TestCreatePollRejects(t *testing.T) {
	b := newPollBridge(t)
	many := make([]string, 31)
	for i := range many {
		many[i] = fmt.Sprint("option ", i)
	}
	poll := func(chat string, max int, texts []string, change func(*event.PollStart)) *bridgev2.MatrixPollStart {
		msg := matrixPoll(b, chat, "$bad", max, texts...)
		if change != nil {
			change(&msg.Content.PollStart)
		}
		return msg
	}
	ab := []string{"A", "B"}
	for name, tc := range map[string]struct {
		msg  *bridgev2.MatrixPollStart
		want error
	}{
		"direct chat":     {poll("2002", 1, ab, nil), errPollGroupOnly},
		"hidden results":  {poll("g42", 1, ab, func(p *event.PollStart) { p.Kind = pollKindUndisclosed }), errPollHiddenKind},
		"no question":     {poll("g42", 1, ab, func(p *event.PollStart) { p.Question.Text = " " }), errPollQuestion},
		"long question":   {poll("g42", 1, ab, func(p *event.PollStart) { p.Question.Text = strings.Repeat("😀", 101) }), errPollQuestion},
		"one option":      {poll("g42", 1, ab[:1], nil), errPollOptions},
		"many options":    {poll("g42", 1, many, nil), errPollOptions},
		"same options":    {poll("g42", 1, []string{"A", "A "}, nil), errPollOptions},
		"empty option":    {poll("g42", 1, []string{"A", " "}, nil), errPollOptions},
		"long option":     {poll("g42", 1, []string{"A", strings.Repeat("b", 121)}, nil), errPollOptions},
		"same answer ids": {poll("g42", 1, ab, func(p *event.PollStart) { p.Answers[1].ID = "1" }), errPollOptions},
		"limited choices": {poll("g42", 2, []string{"A", "B", "C"}, nil), errPollLimit},
	} {
		if err := b.create(tc.msg); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(b.calls) != 0 {
		t.Fatal("asked Zalo anyway ", b.calls)
	}
	// A refusal and a failed connection are certain, so the event may be retried.
	for _, fail := range []func(string) (string, error){
		func(string) (string, error) { return `{"error_code":161}`, nil },
		func(string) (string, error) { return "", &net.OpError{Op: "dial", Err: errors.New("offline")} },
	} {
		b.before = fail
		err := b.create(matrixPoll(b, "g42", "$bad", 1, ab...))
		var status bridgev2.MessageStatus
		if !errors.As(err, &status) || !status.IsCertain {
			t.Fatal(err)
		}
	}
	if b.recallBridge.count("SELECT COUNT(*) FROM zalo_poll_send") != 0 {
		t.Fatal("kept a poll that wasn't created")
	}
}

func TestCreatePollWithoutConfirmation(t *testing.T) {
	b := newPollBridge(t)
	b.after = true
	b.before = func(path string) (string, error) {
		if path == "/api/poll/create" {
			return "", context.DeadlineExceeded
		}
		return "", nil
	}
	msg := matrixPoll(b, "g42", "$poll", 1, "A", "B")
	if err := b.create(msg); !errors.Is(err, errPollCreateUnknown) {
		t.Fatal(err)
	}
	b.restart()
	msg.Portal = b.portal("g42")
	if err := b.create(msg); !errors.Is(err, errPollCreateUnknown) || b.count("create") != 1 {
		t.Fatal("repeated an unclear request ", err, b.calls)
	}
	// Somebody else's poll and a different own poll are not the missing one.
	mine := b.next
	p := *b.polls[fmt.Sprint(mine)]
	p.ID, p.Creator = 50, "3003"
	b.polls["50"] = &p
	b.receive(b.event("801", "create", "3003", 50))
	q := p
	q.ID, q.Creator, q.Multi = 51, "9999", true
	b.polls["51"] = &q
	b.receive(b.event("802", "create", "0", 51))
	b.wantSent("poll.start", "poll.start")
	// The echo proves that it worked, also if somebody has voted already.
	b.polls[fmt.Sprint(mine)].vote("4004", "9007199254741002")
	b.receive(b.event("800", "create", "0", mine))
	b.wantSent("poll.start", "poll.start")
	part := b.message(fmt.Sprint("poll:", mine))
	if part == nil || part.MXID != "$poll" || part.SenderID != "9999" || b.pending() != 0 {
		t.Fatal("the echo was not linked ", part, b.pending())
	}
	if err := b.vote(fmt.Sprint("poll:", mine), "2"); err != nil {
		t.Fatal(err)
	}
}

func TestCreatedPollSurvivesCrash(t *testing.T) {
	b := newPollBridge(t)
	// The bridge stops after Zalo's reply, before the framework saves the event.
	if _, err := b.HandleMatrixPollStart(t.Context(), matrixPoll(b, "g42", "$poll", 1, "A", "B")); err != nil {
		t.Fatal(err)
	}
	b.restart()
	b.receive(b.event("800", "create", "0", b.next))
	if b.pending() != 1 || b.message(fmt.Sprint("poll:", b.next)) != nil {
		t.Fatal("didn't leave the framework time to save the event")
	}
	b.exec("UPDATE zalo_poll_send SET ts=ts-60000")
	b.drain()
	if part := b.message(fmt.Sprint("poll:", b.next)); part == nil || part.MXID != "$poll" || b.pending() != 0 {
		t.Fatal("the event was not restored ", part, b.pending())
	}
	b.wantSent()
}

func TestEchoWaitsForCreation(t *testing.T) {
	b := newPollBridge(t, lunch(7))
	b.pollCreating.Store("g42", true)
	b.receive(b.event("800", "create", "0", 7))
	if b.wantSent(); b.pending() != 1 || len(b.calls) != 0 {
		t.Fatal("handled an echo during the creation")
	}
	b.pollCreating.Delete("g42")
	b.drain()
	b.wantSent("poll.start")
}

func TestPollHost(t *testing.T) {
	group := map[string]any{"group": []any{"https://group.chat.zalo.me"}}
	with := func(host string) ServiceMap {
		services := map[string]any{"group_poll": []any{host}}
		for k, v := range group {
			services[k] = v
		}
		return serviceMapFrom(map[string]any{"zpw_service_map_v3": services})
	}
	if m := with("https://poll.chat.zalo.me"); !slices.Equal(m.GroupPoll, []string{"https://poll.chat.zalo.me"}) || m.Validate() != nil {
		t.Fatal(m.GroupPoll)
	}
	if m := with("https://poll.example.com"); m.GroupPoll != nil || m.Validate() != nil {
		t.Fatal("kept an unknown host ", m.GroupPoll)
	}
	// A stored session has no poll host yet and uses the group host.
	s := outboundSession()
	s.meta.ServiceMap.Group = []string{"https://group.chat.zalo.me"}
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		if !strings.HasPrefix(r.URL, "https://group.chat.zalo.me/api/poll/detail?") {
			t.Fatal(r.URL)
		}
		return netpolicy.Response{StatusCode: 500}, nil
	}
	// Errors never contain the encrypted request.
	if _, err := s.pollDetail(t.Context(), "7"); !errors.Is(err, errPollNoReply) || strings.Contains(err.Error(), "params") {
		t.Fatal(err)
	}
}

func TestPollCapabilities(t *testing.T) {
	if roomCaps.Poll != event.CapLevelRejected || roomCaps.PollResultsAPI {
		t.Fatal("direct chats offer polls")
	}
	if groupCaps.Poll != event.CapLevelPartialSupport || !groupCaps.PollResultsAPI || groupCaps.PollEnd != event.CapLevelRejected || groupCaps.PollMaxOptions != 30 {
		t.Fatalf("group caps: %+v", groupCaps)
	}
}
