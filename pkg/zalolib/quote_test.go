// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"testing"
)

func TestParseQuotedMessages(t *testing.T) {
	batch, err := ParseLastMsgs(json.RawMessage(`{"msgs":[
{"msgId":"1","uidFrom":"2","idTo":"0","msgType":"webchat","content":"a","quote":{"ownerId":"0","globalMsgId":555,"cliMsgId":"1766000000001","msg":"original"}},
{"msgId":"2","uidFrom":"2","idTo":"0","msgType":"webchat","content":"b","quote":{"globalMsgId":0,"cliMsgId":0,"msg":"lost"}},
{"msgId":"3","uidFrom":"2","idTo":"0","msgType":"webchat","content":"c","quote":null},
{"msgId":"4","uidFrom":"2","idTo":"0","msgType":"webchat","content":{"title":"styled","params":"{}"},"quote":"{\"globalMsgId\":\"556\"}"}]}`), "9")
	if err != nil || len(batch.Messages) != 4 {
		t.Fatal(len(batch.Messages), err)
	}
	m := batch.Messages
	if m[0].Quote == nil || *m[0].Quote != (LiveQuote{MsgID: "555", CliMsgID: "1766000000001", Text: "original"}) || m[0].Text != "a" {
		t.Fatalf("%+v", m[0].Quote)
	}
	if m[1].Quote != nil || m[2].Quote != nil {
		t.Fatal("made up a quote without an id")
	}
	if m[3].Kind != LiveKindText || m[3].Text != "styled" || m[3].Quote == nil || m[3].Quote.MsgID != "556" {
		t.Fatalf("%+v", m[3])
	}
}
