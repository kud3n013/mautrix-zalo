package zalolib

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestOutboundCallUsesCliMsgTypesAndFailsClosedForUploads(t *testing.T) {
	cases := []struct {
		kind SendKind
		name string
		cli  int
	}{
		{SendSticker, "message_sticker", CliMsgTypeSticker},
		{SendPhoto, "message_photo", CliMsgTypePhoto},
		{SendFile, "message_sharefile_full", CliMsgTypeFile},
		{SendVoice, "message_voice_upload", CliMsgTypeVoice},
	}
	for _, tc := range cases {
		call, err := (SendRequest{Kind: tc.kind, ConversationID: "peer"}).BuildOutboundCall()
		if tc.kind == SendSticker {
			if err != nil {
				t.Fatalf("%s: %v", tc.kind, err)
			}
		} else if !errors.Is(err, ErrUploadBodyUnspecified) {
			t.Fatalf("%s error = %v", tc.kind, err)
		}
		if call.Endpoint.Path == "" || call.Endpoint.CommandID == 0 || call.CLIMessageType != tc.cli {
			t.Fatalf("%s call = %+v", tc.kind, call)
		}
		endpoint, ok := endpointByNameForTest(tc.name)
		if !ok || call.Endpoint.Path != endpoint.Path {
			t.Fatalf("%s path = %s", tc.kind, call.Endpoint.Path)
		}
	}
	voicePlan, voiceErr := (SendRequest{Kind: SendVoice, ConversationID: "peer"}).BuildOutboundPlan()
	if !errors.Is(voiceErr, ErrUploadBodyUnspecified) || len(voicePlan.Calls) != 2 || voicePlan.Calls[1].Endpoint.Path != "/api/message/voicemp3" {
		t.Fatalf("voice plan = %+v err=%v", voicePlan, voiceErr)
	}
	if _, err := (SendRequest{Kind: SendText, ConversationID: "peer", Text: "hello"}).BuildOutboundCall(); err != nil {
		t.Fatal(err)
	}
}

func endpointByNameForTest(name string) (struct{ Path string }, bool) {
	switch name {
	case "message_sticker":
		return struct{ Path string }{"/api/message/sticker"}, true
	case "message_photo":
		return struct{ Path string }{"/api/message/photo"}, true
	case "message_sharefile_full":
		return struct{ Path string }{"/api/message/sharefile_full"}, true
	case "message_voice_upload":
		return struct{ Path string }{"/api/message/voice/upload"}, true
	default:
		return struct{ Path string }{}, false
	}
}

func TestAPIClientNamedCallsAndReceiptParsing(t *testing.T) {
	var got APIRequest
	client := &APIClient{Do: func(_ context.Context, request APIRequest) (APIResponse, error) {
		got = request
		return APIResponse{StatusCode: 200, Body: []byte(`{"error_code":0,"data":{"delivereds":[{"msgId":123,"cliMsgId":"456","seen":"1","seenUids":["u1"],"deliveredUids":["u2"],"threadId":"peer"}],"groupSeens":[{"msgId":"g1","groupId":99}]}}`)}, nil
	}}
	result, err := client.GetSeenV2(context.Background(), ReceiptRequest{MsgID: "123", CliMsgID: "456", ThreadID: "peer"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Endpoint.Path != "/api/message/seenv2" || got.Endpoint.CommandID != 12118 || got.Method != "POST" {
		t.Fatalf("request = %+v", got)
	}
	if len(result.Delivereds) != 1 || result.Delivereds[0].MsgID != "123" || result.Delivereds[0].Seen != 1 || result.GroupSeens[0].GroupID != "99" {
		t.Fatalf("result = %+v", result)
	}
	var payload map[string]any
	if err := json.Unmarshal(got.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["msgInfos"] == nil {
		t.Fatalf("missing msgInfos: %s", got.Payload)
	}
}

func TestAPIClientRejectsMissingRecoveryInputs(t *testing.T) {
	client := &APIClient{}
	if _, err := client.RenewLink(context.Background(), RenewLinkRequest{}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := client.DownloadCloud(context.Background(), CloudDownloadRequest{}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}
