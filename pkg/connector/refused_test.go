// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"errors"
	"net"
	"strings"
	"testing"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

func TestRefusedText(t *testing.T) {
	for _, chat := range []string{"2002", "g77"} {
		for answer, want := range map[string]string{
			`{"error_code":164,"data":null}`:              "You are no longer in this group. It was not sent (Zalo error 164).",
			`{"error_code":5,"data":{}}`:                  "Zalo refused this message. It was not sent (Zalo error 5).",
			`{"error_code":1,"data":{}}`:                  "",
			`{"error_code":5,"data":{"msgId":"9"}}`:       "",
			`{"error_code":0,"data":{"cliMsgId":"none"}}`: "",
		} {
			b := newCaptionBridge(t)
			b.answers = map[string]string{"same": answer}
			_, err := b.sendQueuedMessage(t.Context(), captioned(chat, 1, ""))
			var status bridgev2.MessageStatus
			if !errors.As(err, &status) || status.Status != event.MessageStatusFail || status.IsCertain != (want != "") {
				t.Fatalf("%s: %v %+v", answer, err, status)
			}
			if want == "" {
				if !errors.Is(err, errSendUnknown) {
					t.Fatal(answer, err)
				}
				b.expect([]string{"same"}, "uncertain")
				continue
			}
			if status.Message != want || b.job("body", "$1") != "" {
				t.Fatalf("%s: %q", answer, status.Message)
			}
			// Beeper repeats the event. The chat goes on.
			b.restart()
			if _, err = b.sendQueuedMessage(t.Context(), captioned(chat, 1, "")); !errors.As(err, &status) || !status.IsCertain || !strings.Contains(status.Message, "not sent") {
				t.Fatal(answer, err)
			}
			b.answers = nil
			b.work()
			if _, err = b.sendQueuedMessage(t.Context(), captioned(chat, 2, "")); err != nil {
				t.Fatal(answer, err)
			}
			b.expect([]string{"same", "same"}, "rejected accepted")
		}
	}
}

// Beeper is still waiting for these, so nobody returns an error to it.
func TestRefusedByWorker(t *testing.T) {
	b := newCaptionBridge(t)
	b.fail["same"] = &net.OpError{Op: "dial", Err: errors.New("offline")}
	if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, "")); !errors.Is(err, errSendPending) {
		t.Fatal(err)
	}
	m := b.flaky()
	b.answers = map[string]string{"same": `{"error_code":127,"data":{}}`}
	b.work()
	b.work()
	b.expect([]string{"same", "same"}, "rejected")
	b.wantStatus(m, event.MessageStatusFail)
}

func TestRefusedCaption(t *testing.T) {
	for _, offline := range []bool{false, true} {
		b := newCaptionBridge(t)
		b.answers = map[string]string{"cap": `{"error_code":123,"data":{}}`}
		posts := []string{"file", "cap"}
		if offline {
			b.fail["cap"] = &net.OpError{Op: "dial", Err: errors.New("offline")}
			posts = append(posts, "cap")
		}
		if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, "cap")); err != nil {
			t.Fatal(err)
		}
		b.work()
		b.work()
		b.expect(posts, "done rejected")
		if len(b.matrix.sent) != 1 || !strings.Contains(b.matrix.sent[0].body, "but not its caption. Zalo doesn't allow this text.") {
			t.Fatalf("%+v", b.matrix.sent)
		}
	}
}
