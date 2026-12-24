// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func livePollItem(action, params string) string {
	return `{"msgId":"700","cliMsgId":"70","uidFrom":"3003","idTo":"42","dName":"Voter","ts":"1700000000000","msgType":"group.poll",
 "content":{"action":"` + action + `","href":"","thumb":"","title":"t","description":"d","params":` + params + `}}`
}

func TestParseLivePoll(t *testing.T) {
	asString, _ := json.Marshal(`{"pollId":9007199254740993,"question":" Lunch? ","dName":"Voter","uid":"3003","isAnonymous":true}`)
	for _, tc := range []struct {
		name, list, action, params string
		want                       *LivePoll
		sender                     string
	}{
		{"created", "groupMsgs", "create", string(asString), &LivePoll{"9007199254740993", "create", "Lunch?"}, "3003"},
		{"params as an object", "groupMsgs", "close", `{"pollId":"12","question":"Q"}`, &LivePoll{"12", "close", "Q"}, "3003"},
		{"a vote names nobody", "groupMsgs", "vote", string(asString), &LivePoll{"9007199254740993", "vote", "Lunch?"}, ""},
		{"an added option names nobody", "groupMsgs", "update", `{"pollId":12}`, &LivePoll{"12", "update", ""}, ""},
		{"an unknown action names nobody", "groupMsgs", "later", `{"pollId":12}`, &LivePoll{"12", "later", ""}, ""},
		{"no id", "groupMsgs", "create", `{"question":"Q"}`, nil, "3003"},
		{"zero id", "groupMsgs", "create", `{"pollId":0}`, nil, "3003"},
	} {
		batch, err := ParseLastMsgs(json.RawMessage(`{"`+tc.list+`":[`+livePollItem(tc.action, tc.params)+`]}`), "9999")
		if err != nil || len(batch.Messages) != 1 {
			t.Fatal(tc.name, err)
		}
		m := batch.Messages[0]
		if !reflect.DeepEqual(m.Poll, tc.want) || m.SenderUID != tc.sender || m.ConversationID != "g42" {
			t.Errorf("%s: got %+v from %q", tc.name, m.Poll, m.SenderUID)
		}
		if (tc.want != nil) != (m.Kind == LiveKindPoll) || (tc.want == nil && m.Unsupported == "") {
			t.Errorf("%s: kind %s", tc.name, m.Kind)
		}
		raw, _ := json.Marshal(m)
		if tc.sender == "" && (strings.Contains(string(raw), "3003") || strings.Contains(string(raw), "Voter")) {
			t.Errorf("%s: the stored event names the voter", tc.name)
		}
	}
}

func TestParsePollDetail(t *testing.T) {
	poll, err := ParsePollDetail(json.RawMessage(`{"poll_id":9007199254740993,"group_id":42,"creator":9007199254740995,"question":"Q",
 "options":[{"option_id":9007199254740997,"content":" A ","votes":2,"voted":true,"voters":["3003",9007199254740999]},{"option_id":"2","content":"B","votes":0,"voters":[]}],
 "joined":true,"closed":0,"allow_multi_choices":1,"is_anonymous":false,"is_hide_vote_preview":"0","expired_time":1700000000000,"num_vote":2,"allow_add_new_option":null,"poll_type":0,"9x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	want := PollDetail{ID: "9007199254740993", GroupID: "42", Creator: "9007199254740995", Question: "Q", Joined: true, MultiChoice: true, ExpiresMillis: 1700000000000, VoterCount: 2,
		MissingFlags: []string{"allow_add_new_option"}, OtherFields: []string{"poll_type"},
		Options: []PollOption{{ID: "9007199254740997", Text: "A", Votes: 2, Voted: true, Voters: []string{"3003", "9007199254740999"}}, {ID: "2", Text: "B", Voters: []string{}}}}
	if !reflect.DeepEqual(poll, want) {
		t.Fatalf("got %+v", poll)
	}
	if !poll.Over(time.UnixMilli(1700000000001)) || poll.Over(time.UnixMilli(1699999999999)) {
		t.Error("wrong deadline")
	}
	// The voter list decides, and "voted" only fills in for it.
	if poll.Options[0].Chosen("9999") || !poll.Options[0].Chosen("3003") {
		t.Error("wrong choice from the voter list")
	}

	anonymous, err := ParsePollDetail(json.RawMessage(`{"poll_id":1,"creator":"3003","question":"Q","is_anonymous":true,
 "options":[{"option_id":1,"content":"A","votes":3,"voted":true,"voters":["3003"]},{"option_id":2,"content":"B","votes":1}]}`))
	if err != nil || anonymous.Options[0].Voters != nil || !reflect.DeepEqual(anonymous.Choice("9999"), []string{"1"}) {
		t.Fatalf("anonymous poll keeps voters: %+v %v", anonymous, err)
	}
	if anonymous.Voters() != 4 {
		t.Errorf("single choice: got %d voters", anonymous.Voters())
	}
	if anonymous.MultiChoice = true; anonymous.Voters() != 3 {
		t.Errorf("multiple choice: got %d voters", anonymous.Voters())
	}

	for _, raw := range []string{
		``, `[]`, `{}`,
		`{"poll_id":1,"creator":"3","question":"Q"}`,
		`{"poll_id":1,"creator":"3","question":"Q","options":[]}`,
		`{"poll_id":1,"creator":"3","question":"Q","options":[{"content":"A"}]}`,
		`{"poll_id":1,"creator":"3","question":"Q","options":[{"option_id":1,"content":"A"},{"option_id":1,"content":"B"}]}`,
		`{"poll_id":1,"creator":"3","options":[{"option_id":1,"content":"A"}]}`,
		`{"poll_id":1,"question":"Q","options":[{"option_id":1,"content":"A"}]}`,
	} {
		if _, err := ParsePollDetail(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestParsePollControl(t *testing.T) {
	control := func(raw string) map[string]any {
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, group := range []string{`"42"`, `"g42"`, `42`} {
		chat, poll, ok := ParsePollControl(control(`{"content":{"act_type":"poll","idTo":` + group + `,"uidFrom":"3003","content":{"action":"close","params":"{\"pollId\":7}"}}}`))
		if !ok || chat != "g42" || poll == nil || *poll != (LivePoll{ID: "7", Action: "close"}) {
			t.Fatal(group, chat, poll, ok)
		}
	}
	if chat, poll, ok := ParsePollControl(control(`{"content":{"act_type":"poll"}}`)); !ok || chat != "" || poll != nil {
		t.Fatal("an unreadable control was not reported", chat, poll, ok)
	}
	if _, _, ok := ParsePollControl(control(`{"content":{"act_type":"group"}}`)); ok {
		t.Fatal("read another control as a poll")
	}
}
