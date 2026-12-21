// SPDX-License-Identifier: Apache-2.0

package phonesync

import "testing"

func TestStructuredHistory(t *testing.T) {
	ru := testRun(newResolver())
	for _, tc := range []struct {
		typ        int32
		a          Attach
		kind, text string
	}{
		{53, Attach{ZinstantMsg: `{"customMsg":{"msg":{"vi":"Xin chào %1$s","en":"Hello"},"highLightsV2":[{"dpn":"An"}]}}`}, "system", "Xin chào An"},
		{24, Attach{Params: `{"customMsg":{"msg":{"en":"Hello %2$s"},"highLights":[{"dpn":"A"},{"dpn":"B"}]}}`}, "system", "Hello B"},
		{24, Attach{Params: `{"customMsg":{"msg":{"en":"Hello %2$s"}}}`}, "unsupported", "empty message type 24"},
		{29, Attach{Title: "Preview"}, "system", "Preview"},
		{32, Attach{Description: "Description"}, "system", "Description"},
		{35, Attach{Params: `{"uid":"private"}`}, "unsupported", "message type 35"},
		{26, Attach{Action: "vote", Params: `{"question":" Lunch? ","dName":"private","isAnonymous":true,"options":["private"],"msg":{"en":"private"}}`}, "system", "Voted in poll: Lunch?"},
		{26, Attach{Action: "create", Params: `{"question":"Where?"}`}, "poll", "Where?"},
		{26, Attach{Action: "other", Params: `{"question":"Where?"}`}, "system", "Poll update: Where?"},
		{26, Attach{Title: "Question", Params: "{"}, "poll", "Question"},
		{26, Attach{Params: "{}"}, "unsupported", "empty message type 26"},
		{24, Attach{Params: `{"pcItem":{"bundle_data":"{\"post\":{\"title\":\"News\",\"description\":\"Details\"}}"}}`}, "system", "News\nDetails"},
		{53, Attach{ZinstantData: `{"item":{"bundle_data":{"post":{"title":"News"}}}}`}, "system", "News"},
		{53, Attach{ZinstantMsg: `{"title":"Preview"}`}, "system", "Preview"},
		{53, Attach{ZinstantData: `{"title":"<html>","description":"https://example.org/?sig=private"}`}, "unsupported", "empty message type 53"},
		{24, Attach{Title: "Original", Params: `{"title":"Other"}`}, "link", "Original"},
		{24, Attach{Params: `{"pcItem":{"data_url":"https://example.org/"}}`}, "unsupported", "empty message type 24"},
	} {
		got, reason := ru.normalizeMessage(Message{MsgType: tc.typ, SenderID: "1", ClientID: 1, Timestamp: 1, Meta: &MetaData{Attachs: []Attach{tc.a}}}, "2", true)
		if reason != keep || got.Kind != tc.kind || got.Text != tc.text {
			t.Errorf("type %d got %q %q, want %q %q", tc.typ, got.Kind, got.Text, tc.kind, tc.text)
		}
	}
}

func TestPhonePollHighlight(t *testing.T) {
	ru := testRun(newResolver())
	for _, tc := range []struct{ action, kind, body string }{
		{"vote", "system", "Voted in poll: A: 🍜?"},
		{"create", "poll", "A: 🍜?"},
		{"share", "system", "Shared poll: A: 🍜?"},
		{"update", "system", "Updated poll: A: 🍜?"},
		{"close", "system", "Closed poll: A: 🍜?"},
		{"", "system", "Poll update: A: 🍜?"},
	} {
		m := Message{MsgType: 26, SenderID: "1", ClientID: 1, Timestamp: 1, Content: "An 🐦: A: 🍜?", Meta: &MetaData{Attachs: []Attach{{Action: tc.action, Params: `{"pollId":42,"highLights":[{"pos":0,"len":5,"uid":"private"},{"pos":7,"len":6}]}`}}}}
		got, reason := ru.normalizeMessage(m, "2", true)
		if reason != keep || got.Kind != tc.kind || got.Text != tc.body {
			t.Errorf("%q got %q %q", tc.action, got.Kind, got.Text)
		}
	}
	for _, tc := range []struct{ params, content, want string }{
		{`{"highLights":[{"pos":4,"len":3}]}`, "An: Ăn?", "Voted in poll: Ăn?"},
		{`{"highLights":[{"pos":0,"len":2}]}`, "An: Ăn?", ""},
		{`{"highLights":[{"pos":4,"len":2}]}`, "An: Ăn?", ""},
		{`{"highLights":[{"pos":4,"len":3}]}`, "An: {x}", ""},
		{`{"question":"Q","highLights":[{"pos":4,"len":3}]}`, "An: Ăn?", "Voted in poll: Q"},
	} {
		if _, text := pollActivity(Attach{Action: "vote", Params: tc.params}, tc.content); text != tc.want {
			t.Errorf("got %q want %q", text, tc.want)
		}
	}
}

func TestRemainingPhoneHistory(t *testing.T) {
	ru := testRun(newResolver())
	for _, tc := range []struct {
		typ             int32
		content, params string
		ttl             uint64
		want            string
	}{
		{24, "[Bank account]", `{"customMsg":{"msg":{"en":"[Bank account]"}}}`, 0, "[Bank account]"},
		{24, "[Thông báo] A <> B", `{"customMsg":{"msg":{"vi":"[Thông báo] A <> B"}}}`, 0, "[Thông báo] A <> B"},
		{24, "[Wrong]", `{"customMsg":{"msg":{"en":"[Other]"}}}`, 0, ""},
		{24, "[<script>]", `{"customMsg":{"msg":{"en":"[<script>]"}}}`, 0, ""},
		{24, "[1,2]", `{"customMsg":{"msg":{"en":"[1,2]"}}}`, 0, ""},
		{24, "[https://example.org/]", `{"customMsg":{"msg":{"en":"[https://example.org/]"}}}`, 0, ""},
		{24, "", `{"type":34,"item":{"data_type":2,"data_url":"https://example.org/private"}}`, 0, "Zalo web card (preview unavailable)"},
		{29, "Đã đổi hình nền", `{"data":{"backgroundUrl":"https://example.org/private"}}`, 0, "Đã đổi hình nền"},
		{32, "", `{"isEnd":1,"live_location_id":42,"lat":1,"long":2}`, 0, "Live location sharing ended"},
		{32, "", `{"isEnd":true,"live_location_id":42}`, 0, "Live location sharing ended"},
		{32, "", `{"isEnd":false,"live_location_id":42}`, 0, "Shared a live location"},
		{32, "", `{"isEnd":1}`, 0, ""},
		{35, "private", `{"uid":"1","desc":"private","phone":"secret","ttl":100}`, 100, "Zalo friend notification (temporary)"},
		{35, "private", `{"uid":"1","desc":"private","ttl":100}`, 99, ""},
	} {
		m := Message{MsgType: tc.typ, SenderID: "1", ClientID: 1, Timestamp: 1, Content: tc.content, Meta: &MetaData{TTL: tc.ttl, Attachs: []Attach{{Params: tc.params}}}}
		got, reason := ru.normalizeMessage(m, "2", true)
		if reason != keep || got.MediaURL != "" || (tc.want == "" && got.Kind != "unsupported") || (tc.want != "" && (got.Kind != "system" || got.Text != tc.want)) {
			t.Errorf("type %d got %q %q want %q", tc.typ, got.Kind, got.Text, tc.want)
		}
	}
}
