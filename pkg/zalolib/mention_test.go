// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
)

func TestParseMentions(t *testing.T) {
	const items = `{"msgId":"1","uidFrom":"2","idTo":"77","msgType":"webchat","content":"@An @All","mentions":%s}`
	want := []Mention{{Pos: 0, Len: 3, UID: "8"}, {Pos: 4, Len: 4, UID: "-1", Type: 1}}
	for _, raw := range []string{
		`[{"uid":"8","pos":0,"len":3,"type":0},{"uid":"-1","pos":4,"len":4,"type":1}]`,
		`[{"uid":8,"pos":"0","len":"3"},{"uid":-1,"pos":4,"len":4}]`,
		`"[{\"uid\":\"8\",\"pos\":0,\"len\":3,\"type\":0},{\"uid\":\"5\",\"pos\":4,\"len\":4,\"type\":1}]"`,
		`[{"uid":"8","pos":0,"len":3},{"uid":"","pos":0,"len":1},{"uid":"9","pos":0.5,"len":1},{"uid":"9"},null,{"uid":"-1","pos":4,"len":4}]`,
		`null`, `{}`, `[1]`, `"x"`, `""`,
	} {
		batch, err := ParseLastMsgs(json.RawMessage(`{"groupMsgs":[`+strings.Replace(items, "%s", raw, 1)+`],"msgs":[`+strings.Replace(`{"msgId":"2","uidFrom":"2","idTo":"0","msgType":"webchat","content":"@An","mentions":%s}`, "%s", raw, 1)+`]}`), "9")
		if err != nil || len(batch.Messages) != 2 {
			t.Fatal(raw, len(batch.Messages), err)
		}
		for _, m := range batch.Messages {
			if !m.IsGroup {
				if m.Mentions != nil {
					t.Fatal("mention in a direct chat")
				}
				continue
			}
			expected := want
			if len(raw) < 6 {
				expected = nil
			}
			if m.Text != "@An @All" || !slices.Equal(m.Mentions, expected) {
				t.Errorf("%s: %+v", raw, m)
			}
		}
	}
}

func TestMentionSpans(t *testing.T) {
	// The emoji is two UTF-16 units. "ễ" is one unit, or three when decomposed.
	const text = "😀 @Nguyễn Ân ơi @Nguye\u0302\u0303n"
	for _, tc := range []struct {
		name     string
		mentions []Mention
		want     []string
	}{
		{"valid", []Mention{{Pos: 17, Len: 9, UID: "2"}, {Pos: 3, Len: 10, UID: "1"}}, []string{"@Nguyễn Ân", "@Nguye\u0302\u0303n"}},
		{"whole text", []Mention{{Pos: 0, Len: 26, UID: "1"}}, []string{text}},
		{"past the end", []Mention{{Pos: 17, Len: 10, UID: "1"}}, nil},
		{"at the end", []Mention{{Pos: 26, Len: 1, UID: "1"}, {Pos: 27, Len: 1, UID: "1"}}, nil},
		{"huge", []Mention{{Pos: math.MaxInt, Len: math.MaxInt, UID: "1"}, {Pos: 1, Len: math.MaxInt, UID: "1"}, {Pos: math.MinInt, Len: math.MinInt, UID: "1"}}, nil},
		{"negative or empty", []Mention{{Pos: -1, Len: 3, UID: "1"}, {Pos: 3, Len: 0, UID: "1"}, {Pos: 3, Len: -2, UID: "1"}}, nil},
		{"splits the emoji", []Mention{{Pos: 1, Len: 4, UID: "1"}, {Pos: 0, Len: 1, UID: "1"}}, nil},
		{"overlap", []Mention{{Pos: 3, Len: 10, UID: "1"}, {Pos: 5, Len: 3, UID: "2"}, {Pos: 17, Len: 9, UID: "3"}}, []string{"@Nguye\u0302\u0303n"}},
		{"same range, other user", []Mention{{Pos: 3, Len: 10, UID: "1"}, {Pos: 3, Len: 10, UID: "2"}}, nil},
		{"repeated", []Mention{{Pos: 3, Len: 10, UID: "1"}, {Pos: 3, Len: 10, UID: "1"}}, []string{"@Nguyễn Ân"}},
	} {
		var got []string
		for _, span := range MentionSpans(text, tc.mentions) {
			got = append(got, text[span.Start:span.End])
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q", tc.name, got)
		}
	}
	if MentionSpans("", []Mention{{Len: 1, UID: "1"}}) != nil {
		t.Error("mention in an empty text")
	}
	_ = MentionSpans("a\xffb", []Mention{{Pos: 1, Len: 1, UID: "1"}})
}

func FuzzMentionSpans(f *testing.F) {
	f.Add("😀 @Ân", 3, 3, 0, 2)
	f.Fuzz(func(t *testing.T, text string, a, b, c, d int) {
		last := 0
		for _, span := range MentionSpans(text, []Mention{{Pos: a, Len: b, UID: "1"}, {Pos: c, Len: d, UID: "2"}}) {
			if span.Start < last || span.End <= span.Start || span.End > len(text) {
				t.Fatalf("%q: %+v", text, span)
			}
			last = span.End
		}
	})
}
