// SPDX-License-Identifier: Apache-2.0

package connector

import (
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
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
)

const pollRoom = "!g42:test"

// board imitates Zalo's pins.
func (b *pollBridge) board(s *liveSession, r netpolicy.Request) (netpolicy.Response, error) {
	path, params := outboundParams(b.t, s, r)
	if r.Method != "GET" || !strings.HasPrefix(r.URL, defaultGroupBoardHost+"/") {
		b.t.Fatal("wrong pin request ", r.Method, r.URL)
	}
	b.calls = append(b.calls, strings.TrimPrefix(path, "/api/board/"))
	if b.before != nil {
		if reply, err := b.before(path); err != nil {
			return netpolicy.Response{}, err
		} else if reply != "" {
			return outboundReply(b.t, s, reply), nil
		}
	}
	switch path {
	case "/api/board/pin/list":
		if !reflect.DeepEqual(params, map[string]any{"groupId": "42", "boardVersion": json.Number("0"), "imei": "test-device"}) {
			b.t.Fatalf("pin list: %#v", params)
		}
		raw, _ := json.Marshal(map[string]any{"error_code": 0, "data": map[string]any{"items": b.pins, "boardVersion": 3, "pinLimit": b.pinLimit}})
		return outboundReply(b.t, s, string(raw)), nil
	case "/api/board/pinv2":
		if len(params) != 3 || params["grid"] != "42" || params["type"] != json.Number("3") {
			b.t.Fatalf("pin: %#v", params)
		}
		b.pins = append(b.pins, map[string]any{"id": params["topicId"], "type": params["type"]})
		return outboundReply(b.t, s, `{"error_code":0,"data":{}}`), nil
	}
	b.t.Fatal("unexpected pin request ", path)
	return netpolicy.Response{}, nil
}

func (b *pollBridge) poll(mxid string) *bridgev2.MatrixPollStart {
	return matrixPoll(b, "g42", mxid, 1, "A", "B")
}

func (b *pollBridge) made() *fakePoll { return b.polls[fmt.Sprint(b.next)] }

func (b *pollBridge) shownAs() string { return fmt.Sprint("poll:", b.next) }

func (b *pollBridge) settle() {
	b.t.Helper()
	if err := b.settlePolls(b.t.Context()); err != nil {
		b.t.Fatal(err)
	}
}

func (b *pollBridge) notices() (out []string) {
	for _, s := range b.matrix.sent {
		if s.as == "@bot:test" && s.kind == event.EventMessage {
			out = append(out, s.body)
		}
	}
	return
}

func (b *pollBridge) waiting() pollSettings {
	b.t.Helper()
	settings, _, err := b.connector.delivery.pollSettings(b.t.Context(), "9999", "g42")
	if err != nil {
		b.t.Fatal(err)
	}
	return settings
}

func TestParsePollSettings(t *testing.T) {
	for text, want := range map[string]pollSettings{
		"anonymous":                    {Anonymous: true},
		"Hide-Results":                 {HideResults: true},
		"hide results 2h anonymous":    {HideResults: true, Anonymous: true, Minutes: 120},
		"add options pin":              {AddOptions: true, Pin: true},
		"30m":                          {Minutes: 30},
		"1d12h":                        {Minutes: 36 * 60},
		"2H":                           {Minutes: 120},
		"365d":                         {Minutes: 365 * 24 * 60},
		"pin add-options 3d anonymous": {Pin: true, AddOptions: true, Anonymous: true, Minutes: 3 * 24 * 60},
	} {
		if got, word, err := parsePollSettings(strings.Fields(text)); err != nil || got != want {
			t.Errorf("%s: %+v %q %v", text, got, word, err)
		}
	}
	for text, want := range map[string]struct {
		word string
		err  error
	}{
		"anonymos":                 {"anonymos", errPollWord},
		"anonymous hide":           {"hide", errPollWord},
		"2":                        {"2", errPollWord},
		"-2h":                      {"-2h", errPollWord},
		"2h30":                     {"2h30", errPollWord},
		"2w":                       {"2w", errPollWord},
		"reset pin":                {"reset", errPollWord},
		"0m":                       {"0m", errPollDuration},
		"366d":                     {"366d", errPollDuration},
		"9999d99999h999999m":       {"9999d99999h999999m", errPollDuration},
		"1h 2h":                    {"2h", errPollTwice},
		"pin pin":                  {"pin", errPollTwice},
		"hide-results add-options": {"", errPollConflict},
	} {
		if _, word, err := parsePollSettings(strings.Fields(text)); !errors.Is(err, want.err) || word != want.word {
			t.Errorf("%s: %q %v", text, word, err)
		}
	}
	if got := spellMinutes(24*60 + 2*60 + 1); got != "1 day 2 hours 1 minute" {
		t.Error(got)
	}
}

func TestPollCommand(t *testing.T) {
	b := newPollBridge(t)
	b.expect(seenBotRoom, "poll anonymous", "inside the Zalo group")
	b.expect("!2002:test", "poll anonymous", "only has polls in groups")
	b.expect(pollRoom, "poll", "No settings are waiting", "poll anonymous 2h")
	b.expect(pollRoom, "poll anonymous 1d2h", "within an hour", "- anonymous", "everyone sees the results at once", "others can't add options", "voting ends 1 day 2 hours after", "- not pinned", "poll reset")
	// A mistake changes nothing.
	for text, want := range map[string]string{
		"poll anonymos":                 `doesn't know "anonymos"`,
		"poll hide-results add-options": "Choose hide-results or add-options",
		"poll 0m":                       "from 1 minute",
		"poll pin pin":                  "one time only",
	} {
		b.expect(pollRoom, text, "Nothing changed", want)
	}
	b.expect(pollRoom, "poll", "voting ends 1 day 2 hours after")
	// A new choice replaces the old one, and a restart keeps it.
	b.expect(pollRoom, "poll add options", "not anonymous", "no deadline", "- others can add options")
	b.restart()
	if got := b.waiting(); got != (pollSettings{AddOptions: true}) {
		t.Fatalf("%+v", got)
	}
	b.expect(pollRoom, "poll reset", "ordinary one again")
	if got := b.waiting(); got != (pollSettings{}) || len(b.calls) != 0 {
		t.Fatalf("%+v %v", got, b.calls)
	}
}

func TestPollSettingsAreSent(t *testing.T) {
	for _, tc := range []struct {
		command, field string
		off            any
	}{
		{"anonymous", "is_anonymous", false},
		{"hide-results", "is_hide_vote_preview", false},
		{"add-options", "allow_add_new_option", false},
		{"2h", "expired_time", json.Number("0")},
	} {
		t.Run(tc.command, func(t *testing.T) {
			b := newPollBridge(t)
			var requests []map[string]any
			b.before = func(path string) (string, error) {
				if path == "/api/poll/create" {
					requests = append(requests, b.last)
				}
				return "", nil
			}
			b.expect(pollRoom, "poll "+tc.command)
			b.matrix.sent = nil
			start := time.Now()
			if err := b.create(b.poll("$one")); err != nil {
				t.Fatal(err)
			}
			end := time.Now()
			// Only the next poll has the setting.
			if err := b.create(b.poll("$two")); err != nil {
				t.Fatal(err)
			}
			b.settle()
			if got := b.notices(); len(got) != 0 {
				t.Fatal(got)
			}
			if b.count("create") != 2 {
				t.Fatal(b.calls)
			}
			got := requests[0][tc.field]
			if tc.command == "2h" {
				ms, _ := got.(json.Number).Int64()
				if at := time.UnixMilli(ms).Add(-2 * time.Hour); at.Before(start.Add(-time.Millisecond)) || at.After(end.Add(time.Minute)) || ms%60000 != 0 {
					t.Fatal("wrong deadline ", got)
				}
			} else if got != true {
				t.Fatal("not sent ", got)
			}
			requests[0][tc.field] = tc.off
			if !reflect.DeepEqual(requests[0], requests[1]) || requests[0]["pinAct"] != false {
				t.Fatalf("other fields changed: %v %v", requests[0], requests[1])
			}
			calls := len(b.calls)
			if b.settle(); len(b.calls) != calls {
				t.Fatal("checked twice")
			}
		})
	}
}

func TestPollSettingsThatZaloIgnores(t *testing.T) {
	for _, tc := range []struct {
		command, want string
		ignore        func(*fakePoll)
	}{
		{"anonymous", "people can see who voted", func(p *fakePoll) { p.Anonymous = false }},
		{"hide-results", "people see the results before they vote", func(p *fakePoll) { p.Hide = false }},
		{"add-options", "others can't add options", func(p *fakePoll) { p.Add = false }},
		{"anonymous", "others can add options", func(p *fakePoll) { p.Add = true }},
		{"2h", "the poll has no deadline", func(p *fakePoll) { p.Expires = 0 }},
		{"2h", "the deadline is at another time", func(p *fakePoll) { p.Expires += 7200000 }},
		{"pin", "the poll has a deadline", func(p *fakePoll) { p.Expires = 1900000000000 }},
	} {
		b := newPollBridge(t)
		b.ignore = tc.ignore
		b.expect(pollRoom, "poll "+tc.command)
		if err := b.create(b.poll("$poll")); err != nil {
			t.Fatal(err)
		}
		b.matrix.sent = nil
		b.settle()
		b.settle()
		if got := b.notices(); len(got) != 1 || !strings.Contains(got[0], tc.want+". Check it in Zalo.") {
			t.Errorf("%s: %q", tc.command, got)
		}
	}
}

func TestPollSettingsThatCannotBeChecked(t *testing.T) {
	b := newPollBridge(t)
	b.expect(pollRoom, "poll anonymous")
	if err := b.create(b.poll("$poll")); err != nil {
		t.Fatal(err)
	}
	b.matrix.sent = nil
	b.before = func(string) (string, error) { return `{"error_code":77}`, nil }
	if b.settle(); len(b.notices()) != 0 {
		t.Fatal("gave up at once")
	}
	b.restart()
	b.exec("UPDATE zalo_poll_send SET ts=ts-200000")
	// The notice waits for Beeper without asking Zalo again.
	b.matrix.fail = errors.New("offline")
	b.login.Bridge.Bot = recallIntent{m: b.matrix, mxid: "@bot:test"}
	b.settle()
	calls := len(b.calls)
	b.matrix.fail = nil
	b.settle()
	b.settle()
	if got := b.notices(); len(got) != 1 || !strings.Contains(got[0], "couldn't check the settings") || len(b.calls) != calls {
		t.Fatal(got, b.calls)
	}
	// A reply without the setting is no proof either.
	b = newPollBridge(t)
	b.expect(pollRoom, "poll anonymous")
	if err := b.create(b.poll("$poll")); err != nil {
		t.Fatal(err)
	}
	b.matrix.sent = nil
	b.before = func(string) (string, error) {
		return strings.Replace(b.made().detail(), "is_anonymous", "isAnonymous", 1), nil
	}
	b.settle()
	if got := b.notices(); len(got) != 1 || !strings.Contains(got[0], "doesn't say whether the poll is anonymous") {
		t.Fatal(got)
	}
}

func TestPollSettingsAfterRefusal(t *testing.T) {
	for _, fail := range []func(string) (string, error){
		func(string) (string, error) { return `{"error_code":161}`, nil },
		func(string) (string, error) { return "", &net.OpError{Op: "dial", Err: errors.New("offline")} },
	} {
		b := newPollBridge(t)
		b.expect(pollRoom, "poll anonymous 2h")
		b.before = fail
		if err := b.create(b.poll("$poll")); err == nil {
			t.Fatal("no error")
		}
		if got := b.waiting(); got != (pollSettings{Anonymous: true, Minutes: 120}) {
			t.Fatalf("lost the settings: %+v", got)
		}
		b.before = nil
		if err := b.create(b.poll("$poll")); err != nil || !b.made().Anonymous || b.made().Expires == 0 {
			t.Fatal(err, b.made())
		}
	}
	// What the user chose while the request ran is newer.
	b := newPollBridge(t)
	b.expect(pollRoom, "poll anonymous")
	b.before = func(string) (string, error) {
		if err := b.connector.delivery.savePollSettings(t.Context(), "9999", "g42", pollSettings{Pin: true}); err != nil {
			t.Error(err)
		}
		return `{"error_code":161}`, nil
	}
	if err := b.create(b.poll("$poll")); err == nil || b.waiting() != (pollSettings{Pin: true}) {
		t.Fatal(err, b.waiting())
	}
}

// Old settings must not turn into an ordinary poll with visible voters.
func TestOldPollSettingsStopThePoll(t *testing.T) {
	b := newPollBridge(t)
	b.expect(pollRoom, "poll anonymous")
	b.exec("UPDATE zalo_poll_settings SET ts=ts-3700000")
	for range 2 {
		var status bridgev2.MessageStatus
		if err := b.create(b.poll("$poll")); !errors.Is(err, errPollSettingsOld) || !errors.As(err, &status) || !status.IsCertain || len(b.calls) != 0 {
			t.Fatal(err, b.calls)
		}
	}
	b.expect(pollRoom, "poll", "more than an hour old", "- anonymous", "poll reset")
	b.expect(pollRoom, "poll reset")
	if err := b.create(b.poll("$poll")); err != nil || b.made().Anonymous {
		t.Fatal(err)
	}
	// The same event again gets its poll, even with old settings waiting.
	b.expect(pollRoom, "poll anonymous")
	b.exec("UPDATE zalo_poll_settings SET ts=ts-3700000")
	if resp, err := b.HandleMatrixPollStart(t.Context(), b.poll("$poll")); err != nil || resp == nil || b.count("create") != 1 {
		t.Fatal(err, b.calls)
	}
}

func TestPollSettingsAfterLostReply(t *testing.T) {
	b := newPollBridge(t)
	b.expect(pollRoom, "poll add-options anonymous 2h")
	b.matrix.sent = nil
	b.after = true
	b.before = func(path string) (string, error) {
		if path == "/api/poll/create" {
			return "", context.DeadlineExceeded
		}
		return "", nil
	}
	// Zalo also drops one setting. The poll is still the same one.
	b.ignore = func(p *fakePoll) { p.Anonymous = false }
	if err := b.create(b.poll("$poll")); !errors.Is(err, errPollCreateUnknownSettings) {
		t.Fatal(err)
	}
	b.restart()
	if err := b.create(b.poll("$poll")); !errors.Is(err, errPollCreateUnknownSettings) || b.count("create") != 1 {
		t.Fatal("repeated an unclear request ", err, b.calls)
	}
	if b.waiting() != (pollSettings{}) {
		t.Fatal("the settings wait for another poll")
	}
	// Somebody adds an option before the echo arrives.
	p := b.made()
	p.Options = append(p.Options, &fakeOption{ID: 9007199254741050, Text: "C"})
	b.receive(b.event("800", "create", "0", p.ID))
	if part := b.message(b.shownAs()); part == nil || part.MXID != "$poll" || b.pending() != 0 {
		t.Fatal("the echo was not linked ", part)
	}
	b.login.Bridge.Bot = recallIntent{m: b.matrix, mxid: "@bot:test"}
	b.settle()
	if got := b.notices(); len(got) != 1 || !strings.Contains(got[0], "chose: people can see who voted. Check") {
		t.Fatal(got)
	}
	if got := answersOf(startOf(b.starts()[0])); !slices.Equal(got, []string{"1=A", "2=B", "zalo-9007199254741050=C"}) {
		t.Fatal(got)
	}

	// Without the setting, another option means another poll.
	b = newPollBridge(t)
	b.after = true
	b.before = func(path string) (string, error) {
		if path == "/api/poll/create" {
			return "", context.DeadlineExceeded
		}
		return "", nil
	}
	if err := b.create(b.poll("$poll")); !errors.Is(err, errPollCreateUnknown) {
		t.Fatal(err)
	}
	p = b.made()
	p.Options = append(p.Options, &fakeOption{ID: 9007199254741050, Text: "C"})
	b.receive(b.event("800", "create", "0", p.ID))
	b.wantSent("poll.start")
}

// The bridge stops right after Zalo created the poll.
func TestPollSettingsAfterRestart(t *testing.T) {
	b := newPollBridge(t)
	b.expect(pollRoom, "poll hide-results pin 2h")
	b.matrix.sent = nil
	if err := b.create(b.poll("$poll")); err != nil {
		t.Fatal(err)
	}
	b.restart()
	b.settle()
	b.wantSent("poll.start edit")
	if startOf(b.starts()[0]).Kind != pollKindUndisclosed || b.count("pinv2") != 1 || b.count("create") != 1 {
		t.Fatal(b.starts(), b.calls)
	}
	// The poll has not reached Beeper's message table yet.
	b = newPollBridge(t)
	b.expect(pollRoom, "poll hide-results")
	b.matrix.sent = nil
	if _, err := b.HandleMatrixPollStart(t.Context(), b.poll("$poll")); err != nil {
		t.Fatal(err)
	}
	b.settle()
	if b.wantSent(); b.recallBridge.count("SELECT COUNT(*) FROM zalo_poll_send WHERE settings<>''") != 1 {
		t.Fatal("didn't wait for the message")
	}
}

func TestPollFromBeeperWithHiddenResults(t *testing.T) {
	b := newPollBridge(t)
	b.expect(pollRoom, "poll hide-results anonymous")
	b.matrix.sent = nil
	if err := b.create(b.poll("$poll")); err != nil {
		t.Fatal(err)
	}
	b.settle()
	b.wantSent("poll.start edit")
	b.made().vote("4004", "9007199254741002")
	got := b.results(b.shownAs())
	if got.TotalVoters != 0 || got.Answers[1].Voters != 0 || len(got.Answers[1].RecentVoters) != 0 {
		t.Fatalf("shows hidden results: %+v", got.Answers[1])
	}
	if err := b.vote(b.shownAs(), "1"); err != nil {
		t.Fatal(err)
	}
	got = b.results(b.shownAs())
	if got.TotalVoters != 2 || got.Answers[1].Voters != 1 || !got.Answers[0].Chosen {
		t.Fatalf("still hidden: %+v", got)
	}
	for _, a := range got.Answers {
		if len(a.RecentVoters) != 0 {
			t.Fatal("names an anonymous voter")
		}
	}
	b.wantSent("poll.start edit", "poll.start edit")
	if startOf(b.starts()[1]).Kind != pollKindDisclosed {
		t.Fatal("still hidden after the vote")
	}
	if err := b.vote(b.shownAs(), "2"); !errors.Is(err, errPollFinalVote) {
		t.Fatal(err)
	}
}

func TestDeadlineEndsPoll(t *testing.T) {
	b := newPollBridge(t)
	ends := pollEnds{}
	due := func(now time.Time) {
		t.Helper()
		if err := b.endDuePolls(t.Context(), ends, now); err != nil {
			t.Fatal(err)
		}
	}
	b.expect(pollRoom, "poll 2h")
	b.matrix.sent = nil
	if err := b.create(b.poll("$poll")); err != nil {
		t.Fatal(err)
	}
	b.settle()
	calls := len(b.calls)
	if due(time.Now().Add(time.Hour)); len(b.calls) != calls {
		t.Fatal("asked before the deadline")
	}
	// The deadline passes while nobody looks at the poll.
	b.restart()
	past := time.Now().Add(-time.Second)
	b.made().Expires = past.UnixMilli()
	b.exec("UPDATE zalo_poll SET expires=$1", past.UnixMilli())
	now := time.Now()
	b.before = func(string) (string, error) { return "", context.DeadlineExceeded }
	due(now)
	due(now.Add(time.Second)) // Too early for another try.
	if b.wantSent(); len(b.calls) != calls+1 {
		t.Fatal(b.calls)
	}
	b.before = nil
	due(now.Add(time.Minute))
	b.wantSent("poll.end")
	if b.matrix.sent[0].as != "@u:test" {
		t.Fatal("ended by ", b.matrix.sent[0].as)
	}
	calls = len(b.calls)
	due(now.Add(time.Hour))
	if b.wantSent("poll.end"); len(b.calls) != calls || len(ends) != 0 {
		t.Fatal("ended twice")
	}
	if err := b.vote(b.shownAs(), "1"); !errors.Is(err, errPollOver) || !b.results(b.shownAs()).Closed {
		t.Fatal(err)
	}

	// The same for a poll from Zalo, whose deadline can also change.
	p := lunch(7)
	p.Expires = time.Now().Add(time.Hour).UnixMilli()
	b = newPollBridge(t, p)
	b.receive(b.event("700", "create", "3003", 7))
	p.Expires = time.Now().Add(3 * time.Hour).UnixMilli()
	due(time.Now().Add(2 * time.Hour))
	b.wantSent("poll.start")
	calls = len(b.calls)
	if due(time.Now().Add(150 * time.Minute)); len(b.calls) != calls {
		t.Fatal("forgot the new deadline")
	}
}

func TestDeadlineIsAFullMinute(t *testing.T) {
	b := newPollBridge(t)
	s := b.connector.delivery
	for now, want := range map[string]string{
		"2026-12-24T18:25:41.5Z": "2026-12-24T18:31:00Z",
		"2026-12-24T18:25:00Z":   "2026-12-24T18:30:00Z",
	} {
		at, _ := time.Parse(time.RFC3339, now)
		end, _ := time.Parse(time.RFC3339, want)
		if err := s.savePollSettings(t.Context(), "2", "g42", pollSettings{Minutes: 5}); err != nil {
			t.Fatal(err)
		}
		got, err := s.takePollSettings(t.Context(), "2", "g42", at)
		if err != nil || got.Expires != end.UnixMilli() {
			t.Fatal(now, time.UnixMilli(got.Expires).UTC(), err)
		}
	}
}

func TestPinPoll(t *testing.T) {
	other := func(id int) map[string]any { return map[string]any{"id": fmt.Sprint(id), "type": 3} }
	refuse := func(reply string) func(string) (string, error) {
		return func(path string) (string, error) {
			if path == "/api/board/pinv2" {
				return reply, nil
			}
			return "", nil
		}
	}
	// A group that never had a pin answers the list with 265 instead of data.
	firstPin := func(reply string) func(string) (string, error) {
		tried := false
		return func(path string) (string, error) {
			switch {
			case path == "/api/board/pinv2":
				tried = true
				return reply, nil
			case path == "/api/board/pin/list" && (!tried || reply != ""):
				return `{"error_code":265}`, nil
			}
			return "", nil
		}
	}
	for name, tc := range map[string]struct {
		pins   []map[string]any
		before func(string) (string, error)
		tries  int
		notice string
	}{
		"pinned":            {[]map[string]any{other(1)}, nil, 1, ""},
		"full":              {[]map[string]any{other(1), other(2), other(3)}, nil, 0, "as many pins as Zalo allows"},
		"not allowed":       {nil, refuse(`{"error_code":166}`), 1, "doesn't let you pin"},
		"other error":       {nil, refuse(`{"error_code":258}`), 1, "Zalo error 258"},
		"ignored":           {nil, refuse(`{"error_code":0,"data":{}}`), 1, "the poll is not pinned."},
		"first pin":         {nil, firstPin(""), 1, ""},
		"first pin ignored": {nil, firstPin(`{"error_code":0,"data":{}}`), 1, "the poll is not pinned."},
		"no list": {nil, func(path string) (string, error) {
			return "", map[bool]error{true: context.DeadlineExceeded}[path == "/api/board/pin/list"]
		}, 0, "couldn't confirm"},
	} {
		b := newPollBridge(t)
		b.pins, b.pinLimit, b.before = tc.pins, 3, tc.before
		b.expect(pollRoom, "poll pin")
		if err := b.create(b.poll("$poll")); err != nil {
			t.Fatal(name, err)
		}
		b.matrix.sent = nil
		b.settle()
		b.settle()
		got := strings.Join(b.notices(), "|")
		if b.count("pinv2") != tc.tries || (tc.notice == "") != (got == "") || !strings.Contains(got, tc.notice) || b.count("create") != 1 {
			t.Errorf("%s: %q %v", name, got, b.calls)
		}
	}
	// A lost reply is no failure if the list has the poll, and a second run
	// finds the pin instead of repeating it.
	b := newPollBridge(t)
	b.pinLimit = 3
	b.expect(pollRoom, "poll pin")
	if err := b.create(b.poll("$poll")); err != nil {
		t.Fatal(err)
	}
	b.before = func(path string) (string, error) {
		if path == "/api/board/pinv2" {
			b.pins = append(b.pins, map[string]any{"id": b.next, "type": "3"})
			return "", context.DeadlineExceeded
		}
		return "", nil
	}
	for range 2 {
		if err := b.session.(pollPinner).pinPoll(t.Context(), "g42", fmt.Sprint(b.next)); err != nil || b.count("pinv2") != 1 {
			t.Fatal(err, b.calls)
		}
	}
}

func TestPinHost(t *testing.T) {
	with := func(host string) ServiceMap {
		return serviceMapFrom(map[string]any{"zpw_service_map_v3": map[string]any{"group_board": []any{host}}})
	}
	if m := with("https://board.chat.zalo.me"); !slices.Equal(m.GroupBoard, []string{"https://board.chat.zalo.me"}) || m.Validate() != nil || &m.clone().GroupBoard[0] == &m.GroupBoard[0] {
		t.Fatal(m.GroupBoard)
	}
	if m := with("https://board.example.com"); m.GroupBoard != nil || m.Validate() != nil {
		t.Fatal("kept an unknown host ", m.GroupBoard)
	}
}

func TestPollSettingsLogNamesNothing(t *testing.T) {
	b := newPollBridge(t, lunch(9007199254740993))
	var log strings.Builder
	b.login.Log = zerolog.New(&log).Level(zerolog.InfoLevel)
	detail, err := b.fetchPoll(t.Context(), "g42", "9007199254740993")
	if err != nil {
		t.Fatal(err)
	}
	b.logPollFlags(detail)
	want := `{"level":"info","hide_until_vote":false,"joined":false,"anonymous":false,"multiple":false,"add_options":false,"closed":false,"deadline":false,"missing":[],"other_fields":[],"message":"Zalo poll settings"}`
	if got := strings.TrimSpace(log.String()); got != want {
		t.Fatal(got)
	}
}

func TestUpgradePollTables(t *testing.T) {
	db, err := dbutil.NewWithDialect(t.TempDir()+"/old.db", "sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	// The tables and statements of the previous version.
	oldPoll := `CREATE TABLE IF NOT EXISTS zalo_poll (
 login_id TEXT NOT NULL, chat TEXT NOT NULL, poll_id TEXT NOT NULL, message TEXT NOT NULL,
 shown BOOLEAN NOT NULL, hidden BOOLEAN NOT NULL DEFAULT false, ended BOOLEAN NOT NULL DEFAULT false,
 answers TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(login_id,chat,poll_id))`
	oldSend := `CREATE TABLE IF NOT EXISTS zalo_poll_send (
 login_id TEXT NOT NULL, mxid TEXT NOT NULL, chat TEXT NOT NULL, room TEXT NOT NULL,
 sender TEXT NOT NULL, txn TEXT NOT NULL, question TEXT NOT NULL, answers TEXT NOT NULL,
 multi BOOLEAN NOT NULL, state TEXT NOT NULL, poll_id TEXT NOT NULL DEFAULT '', ts BIGINT NOT NULL,
 PRIMARY KEY(login_id,mxid))`
	savePoll := func(id string) {
		exec(`INSERT INTO zalo_poll(login_id,chat,poll_id,message,shown,hidden,ended,answers)
 VALUES('9999','g42','` + id + `','700',true,false,false,'') ON CONFLICT(login_id,chat,poll_id) DO UPDATE SET message=excluded.message,
 shown=excluded.shown,hidden=excluded.hidden,ended=excluded.ended,answers=excluded.answers`)
	}
	saveSend := func(mxid string) {
		exec(`INSERT INTO zalo_poll_send(login_id,mxid,chat,room,sender,txn,question,answers,multi,state,poll_id,ts)
 VALUES('9999','` + mxid + `','g42','!r','@u','','Q','[]',false,'uncertain','',5) ON CONFLICT(login_id,mxid) DO NOTHING`)
	}
	exec(oldPoll)
	exec(oldSend)
	savePoll("1")
	saveSend("$old")
	var store *deliveryStore
	for range 2 {
		if store, err = newDeliveryStore(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if row, err := store.findPoll(ctx, "9999", "g42", "1", ""); err != nil || row == nil || row.expires != 0 || !row.shown {
		t.Fatal(row, err)
	}
	job, err := scanPollJob(db.QueryRow(ctx, "SELECT "+pollJobColumns+" FROM zalo_poll_send WHERE mxid='$old'"))
	if err != nil || job.settings != (pollSettings{}) || job.ts != 5 {
		t.Fatal(job, err)
	}
	// Going back to the previous version.
	exec(oldPoll)
	exec(oldSend)
	savePoll("1")
	savePoll("2")
	saveSend("$new")
	if row, err := store.findPoll(ctx, "9999", "g42", "2", ""); err != nil || row == nil {
		t.Fatal(row, err)
	}
}
