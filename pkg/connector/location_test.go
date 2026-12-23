// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

func liveLocation(t *testing.T, content string) zalolib.LiveMessage {
	t.Helper()
	raw := fmt.Sprintf(`{"msgs":[],"groupMsgs":[{"msgId":"1","cliMsgId":"2","uidFrom":"2002","idTo":"42","ts":"1","msgType":"chat.location.new","content":%s}]}`, content)
	batch, err := zalolib.ParseLastMsgs(json.RawMessage(raw), "9999")
	if err != nil || len(batch.Messages) != 1 {
		t.Fatal(err, batch)
	}
	// The inbox stores the message as JSON.
	stored, err := json.Marshal(batch.Messages[0])
	var msg zalolib.LiveMessage
	if err != nil || json.Unmarshal(stored, &msg) != nil {
		t.Fatal(err)
	}
	return msg
}

func TestIncomingLocation(t *testing.T) {
	for _, tc := range []struct{ content, geo, body string }{
		{`{"title":"Cafe <1>","description":"12 Test Street","href":"https://evil.test/","params":"{\"latitude\":10.5,\"longitude\":-106.25,\"placeId\":\"p\",\"isUserLocation\":0}"}`,
			"geo:10.5,-106.25", "📍 Location: Cafe <1>\n12 Test Street\nhttps://maps.google.com/?q=10.5,-106.25"},
		{`{"title":"","description":"","params":{"latitude":"0.00000012","longitude":"106","isUserLocation":1}}`,
			"geo:0.00000012,106", "📍 Current location: 0.00000012,106\nhttps://maps.google.com/?q=0.00000012,106"},
	} {
		msg := liveLocation(t, tc.content)
		content := convertLivePart(t.Context(), nil, "", msg, nil).Content
		if content.MsgType != event.MsgLocation || content.GeoURI != tc.geo || content.Body != tc.body {
			t.Errorf("%+v", content)
		}
		if strings.Contains(content.FormattedBody, "<1>") || strings.Contains(content.FormattedBody, "evil") {
			t.Errorf("unsafe HTML %q", content.FormattedBody)
		}
	}
	if got := liveQuotePreview(liveLocation(t, `{"description":"12 Test Street","params":"{\"latitude\":1,\"longitude\":2}"}`)); got != "[Vị trí] 12 Test Street" {
		t.Errorf("preview %q", got)
	}
}

func TestIncomingLocationWithoutCoordinates(t *testing.T) {
	for _, params := range []string{`""`, `"{}"`, `"{\"latitude\":91,\"longitude\":2}"`, `"{\"latitude\":\"NaN\",\"longitude\":2}"`, `"{\"latitude\":null,\"longitude\":2}"`} {
		content := convertLivePart(t.Context(), nil, "", liveLocation(t, `{"title":"x","params":`+params+`}`), nil).Content
		if content.MsgType != event.MsgNotice || content.Body != "Unsupported Zalo message: location without coordinates" || content.GeoURI != "" {
			t.Errorf("%s: %+v", params, content)
		}
	}
}
