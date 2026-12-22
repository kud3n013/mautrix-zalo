package zalolib

import (
	"encoding/json"
	"testing"
)

func TestParseRecalls(t *testing.T) {
	const self = "15"
	type want struct {
		chat   string
		recall *LiveRecall
	}
	undo := func(extra string) string {
		return `{"msgType":"chat.undo","msgId":"900","cliMsgId":"9","ts":"1700000000000",` + extra + `}`
	}
	del := func(from, to, entries string) string {
		return `{"msgType":"chat.delete","msgId":"900","cliMsgId":"9","uidFrom":"` + from + `","idTo":"` + to + `","content":` + entries + `}`
	}
	for name, tc := range map[string]struct {
		group bool
		item  string
		want  []want
	}{
		"peer": {false, undo(`"uidFrom":"22","idTo":"0","content":{"globalMsgId":555,"cliMsgId":41,"srcId":0,"destId":0}`),
			[]want{{"22", &LiveRecall{"555", "41", "22", false}}}},
		"own other device": {false, undo(`"uidFrom":"0","idTo":"22","content":{"globalMsgId":"555","cliMsgId":"41","destId":"22"}`),
			[]want{{"22", &LiveRecall{"555", "41", self, false}}}},
		"destination names this account": {false, undo(`"uidFrom":"22","idTo":"15","content":{"globalMsgId":"555","destId":"15"}`),
			[]want{{"22", &LiveRecall{"555", "", "22", false}}}},
		"group": {true, undo(`"uidFrom":"22","idTo":"42","content":{"globalMsgId":"555","cliMsgId":"41","destId":"42"}`),
			[]want{{"g42", &LiveRecall{"555", "41", "22", false}}}},
		"group in a string": {true, undo(`"uidFrom":"22","idTo":"42","content":"{\"globalMsgId\":\"555\",\"cliMsgId\":\"41\"}"`),
			[]want{{"g42", &LiveRecall{"555", "41", "22", false}}}},
		"client id only": {false, undo(`"uidFrom":"22","idTo":"0","content":{"globalMsgId":0,"cliMsgId":41}`),
			[]want{{"22", &LiveRecall{"", "41", "22", false}}}},
		"no target":   {false, undo(`"uidFrom":"22","idTo":"0","content":{"globalMsgId":0,"cliMsgId":"0"}`), []want{{"22", nil}}},
		"bad target":  {false, undo(`"uidFrom":"22","idTo":"0","content":{"globalMsgId":"client:1:2:3"}`), []want{{"22", nil}}},
		"text target": {false, undo(`"uidFrom":"22","idTo":"0","content":"hello"`), []want{{"22", nil}}},
		"admin removes two": {true, del("33", "42", `[{"uidFrom":"22","uidTo":"42","globalDelMsgId":"555","clientDelMsgId":"41","type":1,"actionType":1,"destId":"42"},
 {"uidFrom":"0","uidTo":"42","globalDelMsgId":556,"clientDelMsgId":42,"type":3,"actionType":1}]`),
			[]want{{"g42", &LiveRecall{"555", "41", "22", false}}, {"g42", &LiveRecall{"556", "42", self, false}}}},
		"direct": {false, del("22", "0", `[{"uidFrom":"22","uidTo":"0","globalDelMsgId":"555","type":1,"actionType":1}]`),
			[]want{{"22", &LiveRecall{"555", "", "22", false}}}},
		"for me in a group": {true, del("0", "42", `[{"uidFrom":"22","uidTo":"42","globalDelMsgId":"555","clientDelMsgId":"41","type":1,"actionType":0}]`),
			[]want{{"g42", &LiveRecall{"555", "41", "22", true}}}},
		"for me, from the peer": {false, del("0", "22", `[{"uidFrom":"22","uidTo":"15","globalDelMsgId":"555","type":3}]`),
			[]want{{"22", &LiveRecall{"555", "", "22", true}}}},
		"for me, my own": {false, del("15", "22", `[{"uidFrom":"0","uidTo":"22","globalDelMsgId":"555","type":1}]`),
			[]want{{"22", &LiveRecall{"555", "", self, true}}}},
		"peer only for themselves":   {false, del("22", "0", `[{"uidFrom":"22","uidTo":"0","globalDelMsgId":"555","type":1}]`), []want{{"22", nil}}},
		"member only for themselves": {true, del("33", "42", `[{"uidFrom":"0","uidTo":"42","globalDelMsgId":"555","type":1,"actionType":0}]`), []want{{"g42", nil}}},
		"whole conversation for me":  {false, del("0", "22", `[{"uidFrom":"22","uidTo":"0","globalDelMsgId":"555","type":2}]`), []want{{"22", nil}}},
		"whole conversation":         {true, del("0", "42", `[{"uidFrom":"22","uidTo":"42","globalDelMsgId":"555","type":4,"actionType":1}]`), []want{{"g42", nil}}},
		"delete not a list":          {true, del("0", "42", `{"globalDelMsgId":"555","type":1,"actionType":1}`), []want{{"g42", nil}}},
	} {
		key := "msgs"
		if tc.group {
			key = "groupMsgs"
		}
		batch, err := ParseLastMsgs(json.RawMessage(`{"`+key+`":[`+tc.item+`]}`), self)
		if err != nil || len(batch.Messages) != len(tc.want) {
			t.Fatalf("%s: %+v %v", name, batch, err)
		}
		seen := map[string]bool{}
		for i, m := range batch.Messages {
			w := tc.want[i]
			if m.Kind != LiveKindRecall || m.ConversationID != w.chat || (m.Recall == nil) != (w.recall == nil) || (m.Recall != nil && *m.Recall != *w.recall) {
				t.Errorf("%s: %+v recall %+v", name, m, m.Recall)
			}
			if m.ID() == "900" || m.ID() == "555" || seen[m.ID()] {
				t.Errorf("%s: id %q can collide", name, m.ID())
			}
			seen[m.ID()] = true
		}
	}
}
