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
