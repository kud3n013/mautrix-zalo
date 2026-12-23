// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

type seenRequest struct {
	path string
	info struct {
		Data     []zalolib.SeenItem `json:"data"`
		SenderID string             `json:"senderId"`
		Grid     string             `json:"grid"`
	}
}

func receiptBridge(t *testing.T, reply *string) (*recallBridge, *[]seenRequest) {
	b := newRecallBridge(t)
	s := outboundSession()
	s.meta.ServiceMap.Group = []string{"https://tt-group-wpa.chat.zalo.me"}
	got := &[]seenRequest{}
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		req := seenRequest{}
		var params map[string]any
		req.path, params = outboundParams(t, s, r)
		if params["imei"] != "test-device" || json.Unmarshal([]byte(params["msgInfos"].(string)), &req.info) != nil {
			t.Fatalf("bad request %v", params)
		}
		*got = append(*got, req)
		if *reply == "" {
			return netpolicy.Response{}, errors.New("Post https://tt/x?params=secret: broken")
		}
		return netpolicy.Response{StatusCode: 200, Body: []byte(*reply)}, nil
	}
	b.session = s
	b.connector.Config.SendReadReceipts = true
	return b, got
}

func (b *recallBridge) unread(chat string, n int) *database.Message {
	b.t.Helper()
	group := zalolib.IsGroupConversationID(chat)
	raw := fmt.Sprintf(`{"msgs":[{"msgId":"90071992547409%d","cliMsgId":"5%d","uidFrom":"2002","idTo":"0","msgType":"webchat","content":"x","ts":"%d","st":3,"at":0,"cmd":501}]}`, 100+n, n, n)
	if group {
		raw = fmt.Sprintf(`{"groupMsgs":[{"msgId":"90071992547409%d","cliMsgId":"5%d","uidFrom":"2002","idTo":"42","msgType":"chat.photo","content":{"href":"x"},"ts":"%d"}]}`, 100+n, n, n)
	}
	batch, err := zalolib.ParseLastMsgs(json.RawMessage(raw), "9999")
	if err != nil || len(batch.Messages) != 1 {
		b.t.Fatal(err, batch)
	}
	converted := textPart("x")
	b.linkLiveQuote(b.t.Context(), nil, batch.Messages[0], converted)
	if _, err = b.login.Bridge.GetGhostByID(b.t.Context(), "2002"); err != nil {
		b.t.Fatal(err)
	}
	key, _ := b.portalKey(chat)
	msg := &database.Message{BridgeID: "test", ID: networkid.MessageID(fmt.Sprintf("%s/%d", chat, n)), MXID: id.EventID(fmt.Sprintf("$%s-%d", chat, n)), Room: key,
		SenderID: "2002", SenderMXID: "@ghost:test", Timestamp: time.UnixMilli(int64(n)), Metadata: converted.Parts[0].DBMetadata}
	if err = b.login.Bridge.DB.Message.Insert(b.t.Context(), msg); err != nil {
		b.t.Fatal(err)
	}
	return msg
}

func (b *recallBridge) read(msg *database.Message, last int64) error {
	evt := &bridgev2.MatrixReadReceipt{Portal: &bridgev2.Portal{Portal: &database.Portal{PortalKey: msg.Room}}, ExactMessage: msg, ReadUpTo: msg.Timestamp}
	if last > 0 {
		evt.LastRead = time.UnixMilli(last)
	}
	return b.HandleMatrixReadReceipt(b.t.Context(), evt)
}

func TestReadReceiptRequests(t *testing.T) {
	reply := `{"error_code":0}`
	b, got := receiptBridge(t, &reply)
	b.unread("2002", 1)
	b.unread("2002", 2)
	last := b.unread("2002", 3)
	if err := b.read(last, 1); err != nil {
		t.Fatal(err)
	}
	req := (*got)[0]
	if req.path != "/api/message/seenv2" || req.info.SenderID != "2002" || req.info.Grid != "" || len(req.info.Data) != 2 {
		t.Fatalf("direct receipt %+v", req)
	}
	item, _ := json.Marshal(req.info.Data[0])
	if want := `{"cmi":"52","gmi":"90071992547409102","si":"2002","di":"0","mt":"webchat","st":3,"at":0,"cmd":501,"ts":"2"}`; string(item) != want {
		t.Fatalf("item = %s", item)
	}
	// Without an earlier position only the exact message is read.
	if err := b.read(last, 0); err != nil || len((*got)[1].info.Data) != 1 || (*got)[1].info.Data[0].CliMsgID != "53" {
		t.Fatalf("first receipt %v %+v", err, (*got)[1])
	}
	if err := b.read(b.unread("g42", 4), 0); err != nil {
		t.Fatal(err)
	}
	req = (*got)[2]
	item, _ = json.Marshal(req.info.Data[0])
	if want := `{"cmi":"54","gmi":"90071992547409104","si":"2002","di":"42","mt":"chat.photo","st":-1,"at":-1,"cmd":-1,"ts":"4"}`; req.path != "/api/group/seenv2" || req.info.Grid != "42" || req.info.SenderID != "" || string(item) != want {
		t.Fatalf("group receipt %+v %s", req, item)
	}
}

func TestReadReceiptLimitAndErrors(t *testing.T) {
	reply := `{"error_code":0}`
	b, got := receiptBridge(t, &reply)
	var last *database.Message
	for i := 1; i <= 60; i++ {
		last = b.unread("2002", i)
	}
	if err := b.read(last, 1); err != nil || len((*got)[0].info.Data) != 50 || (*got)[0].info.Data[49].CliMsgID != "560" {
		t.Fatalf("limit: %v, %d items", err, len((*got)[0].info.Data))
	}
	for _, tc := range []struct {
		reply string
		fails bool
	}{{`{"error_code":114}`, false}, {`{"error_code":-69}`, false}, {`{"error_code":7}`, true}, {"", true}} {
		reply = tc.reply
		before := len(*got)
		err := b.read(last, 0)
		if (err != nil) != tc.fails || len(*got) != before+1 {
			t.Fatalf("reply %q: %v after %d requests", tc.reply, err, len(*got)-before)
		}
		if err != nil && err.Error() != stripQuery(err.Error()) {
			t.Fatalf("error shows the request: %v", err)
		}
	}
}

func TestReadReceiptsAreOffByDefault(t *testing.T) {
	reply := `{"error_code":0}`
	b, got := receiptBridge(t, &reply)
	b.connector.Config = Config{}
	msg := b.unread("2002", 1)
	if msg.Metadata.(*MessageMetadata).Seen != nil {
		t.Fatal("receipt data stored while the option is off")
	}
	if err := b.read(msg, 0); err != nil || len(*got) != 0 {
		t.Fatalf("receipt while off: %v, %d requests", err, len(*got))
	}
	off := b.GetCapabilities(t.Context(), nil)
	b.connector.Config.SendReadReceipts = true
	on := b.GetCapabilities(t.Context(), nil)
	if off.ReadReceipts || !on.ReadReceipts || off.ID == on.ID || roomCaps.ReadReceipts {
		t.Fatalf("caps %v %v", off.ID, on.ID)
	}
	// A message from before the option was on has nothing to send.
	if err := b.read(msg, 0); err != nil || len(*got) != 0 {
		t.Fatalf("old message: %v, %d requests", err, len(*got))
	}
}
