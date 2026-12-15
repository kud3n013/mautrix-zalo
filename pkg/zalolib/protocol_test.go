package zalolib

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestClassifyTransportError(t *testing.T) {
	cases := []struct {
		raw  string
		want ErrorClass
	}{
		{`{"error_code":102}`, ErrorClassSessionRejected},
		{`{"error_code":600}`, ErrorClassSessionRejected},
		{`{"error_code":210}`, ErrorClassSessionRejected},
		{`{"error_code":212}`, ErrorClassSessionRejected},
		{`{"error_code":999}`, ErrorClassServer},
		{`{"error_code":0}`, ErrorClassServer},
		{`{"error_code":"102"}`, ErrorClassServer},
		{`{"code":102}`, ErrorClassSessionRejected},
		{`{"code":"ERR_NO_NETWORK"}`, ErrorClassNetwork},
		{`{"code":"OFFLINE_STARTUP_TIMEOUT"}`, ErrorClassNetwork},
		{`{"code":"OFFLINE_CANCELLED"}`, ErrorClassOther},
		{`{"status":0}`, ErrorClassNetwork},
		{`{"status":0,"error_code":102}`, ErrorClassSessionRejected},
		{`{"data":{"error_code":600}}`, ErrorClassSessionRejected},
		{`{"data":{"error_code":0},"error_code":102}`, ErrorClassSessionRejected},
		{`{"data":{"error_code":999},"code":102}`, ErrorClassServer},
		{`"ERR_NO_NETWORK"`, ErrorClassNetwork},
		{`{"code":"ERR_CONNECTION_RESET","status":500}`, ErrorClassNetwork},
		{`{"code":"ERR_NO_NETWORK","error_code":999}`, ErrorClassServer},
		{`{"status":0.0}`, ErrorClassNetwork},
		{`{"error_code":102.0}`, ErrorClassSessionRejected},
	}
	for _, tc := range cases {
		got, err := ClassifyRaw(json.RawMessage(tc.raw))
		if err != nil {
			t.Fatalf("%s: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("%s: got %s want %s", tc.raw, got, tc.want)
		}
		var obj RemoteError
		if tc.raw[0] == '{' {
			if err := json.Unmarshal([]byte(tc.raw), &obj); err != nil {
				t.Fatal(err)
			}
			if obj.MayUseCachedSession() != (tc.want == ErrorClassNetwork) {
				t.Fatalf("%s cache fallback", tc.raw)
			}
		}
	}
}

func TestMessageParseAndIDs(t *testing.T) {
	msg, err := ParseRendererMessage(json.RawMessage(`{
		"msgId": "m1",
		"fromUid": "9",
		"idTo": "8",
		"dName": "Nam",
		"sendDttm": 1700000000000,
		"message": "hello"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if msg.ToUID != "8" || msg.Body.Text != "hello" || msg.SendDttm == nil || *msg.SendDttm != 1700000000000 {
		t.Fatalf("%+v", msg)
	}
	if err := msg.ValidateRoutable(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing conversation: %v", err)
	}
	msg.ConversationID = "conv"
	if err := msg.ValidateRoutable(); err != nil {
		t.Fatal(err)
	}

	photo, err := ParseRendererMessage(json.RawMessage(`{
		"msgId": 42,
		"fromUid": 0,
		"toUid": "7",
		"message": {"title":"pic","normalUrl":"http://nope","hdUrl":"https://cdn.example/hd","oriUrl":"https://cdn.example/ori","thumbUrl":"https://cdn.example/th"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if photo.FromUID != "" || photo.MsgID != "42" {
		t.Fatalf("%+v", photo)
	}
	sum := photo.Body.Summarize()
	if sum.Image != "https://cdn.example/hd" || sum.ImageFull != "https://cdn.example/ori" || sum.Text != "pic" {
		t.Fatalf("%+v", sum)
	}

	video, err := ParseRendererMessage(json.RawMessage(`{
		"msgId": "v",
		"message": {"duration": 1.5, "oriUrl": "https://cdn.example/v.mp4", "thumbUrl": "https://cdn.example/c.jpg", "normalUrl": "https://cdn.example/ignore"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	vsum := video.Body.Summarize()
	if vsum.Video != "https://cdn.example/v.mp4" || vsum.Image != "https://cdn.example/c.jpg" || vsum.ImageFull != "" {
		t.Fatalf("%+v", vsum)
	}

	for _, raw := range []string{
		`{"msgId":"m","message":"[Tin nhắn đã được thu hồi]"}`,
		`{"msgId":"m","message":"[Tin nhắn đã bị xóa]"}`,
		`{"msgId":"m","message":{"catId":0,"id":0,"title":"nope"}}`,
		`{"msgId":0,"message":"x"}`,
		`{"msgId":1.5,"message":"x"}`,
		`{"msgId":"1e2","message":"x"}`,
		`{"msgId":1e21,"message":"x"}`,
	} {
		_, err := ParseRendererMessage(json.RawMessage(raw))
		if err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	// A decimal string above 2^53 is kept. The float form of the same value is not.
	big, err := ParseRendererMessage(json.RawMessage(`{"msgId":"9007199254740993","message":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if big.MsgID != "9007199254740993" {
		t.Fatal(big.MsgID)
	}

	body, err := json.Marshal(big)
	if err != nil {
		t.Fatal(err)
	}
	var round InboundMessage
	if err := json.Unmarshal(body, &round); err != nil {
		t.Fatal(err)
	}
	if round.MsgID != big.MsgID || round.Body.Text != "x" {
		t.Fatalf("%+v", round)
	}
}

func TestSendValidation(t *testing.T) {
	ok := SendRequest{Kind: SendText, ConversationID: "c1", Text: "hello"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (SendRequest{Kind: SendText, ConversationID: "c1", Text: "  "}).Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err := (SendRequest{Kind: SendText, ConversationID: "", Text: "hi"}).Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err := (SendRequest{Kind: SendText, ConversationID: "1.5", Text: "hi"}).Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err := (SendRequest{Kind: SendMedia, ConversationID: "c1"}).Validate(); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if err := (SendRequest{Kind: "sticker", ConversationID: "c1"}).Validate(); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	quote := ok
	quote.Quote = &Quote{CliMsgID: "99", GlobalMsgID: "100"}
	if err := quote.Validate(); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(quote)
	if err != nil {
		t.Fatal(err)
	}
	var again SendRequest
	if err := json.Unmarshal(body, &again); err != nil {
		t.Fatal(err)
	}
	if again.Text != "hello" || again.Quote == nil || again.Quote.GlobalMsgID != "100" {
		t.Fatalf("%+v", again)
	}
}

func TestBinNetRefusesAndTags(t *testing.T) {
	if BinNetProperty != 0x05 || BinNetQuoteCliMsgID != 0x51 || BinNetQuoteGlobalMsgID != 0x52 || BinNetMentionType != 0x68 || BinNetAttachOriginalURL != 0x44 {
		t.Fatal("tag drift")
	}
	if err := DecodeBinNet([]byte{1, 2, 3}); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if err := EncodeBinNet(nil); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
}

func TestCapabilities(t *testing.T) {
	seen := map[string]Capability{}
	for _, c := range Capabilities() {
		if _, ok := seen[c.Name]; ok {
			t.Fatalf("duplicate %s", c.Name)
		}
		seen[c.Name] = c
		switch c.Availability {
		case AvailabilityImplemented:
			if c.Err() != nil {
				t.Fatal(c.Name)
			}
		case AvailabilityUnavailable:
			if !errors.Is(c.Err(), ErrProtocolUnavailable) {
				t.Fatal(c.Name, c.Err())
			}
		case AvailabilityUnsupported:
			if !errors.Is(c.Err(), ErrUnsupported) {
				t.Fatal(c.Name, c.Err())
			}
		default:
			t.Fatal(c.Availability)
		}
	}
	for _, name := range []string{CapSendText, CapLogin, CapChatSocket, CapSyncV2, CapLongPollSync} {
		if seen[name].Availability != AvailabilityUnavailable {
			t.Fatalf("%s", name)
		}
	}
	if seen[CapCalls].Availability != AvailabilityUnsupported || seen[CapSessionCookie].Availability != AvailabilityImplemented {
		t.Fatal("boundary moved")
	}
}
