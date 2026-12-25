// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// captionBridge answers uploads and records what is posted to the chat.
type captionBridge struct {
	*recallBridge
	posts   []string // "file", or the text
	clients map[string]string
	fail    map[string]error // By post, once.
	refuse  bool
	answers map[string]string // By post.
}

func newCaptionBridge(t *testing.T) *captionBridge {
	b := &captionBridge{recallBridge: newRecallBridge(t), clients: map[string]string{}, fail: map[string]error{}}
	b.connect()
	return b
}

func (b *captionBridge) connect() {
	s := outboundSession()
	s.meta.ServiceMap.Chat = []string{"https://chat.chat.zalo.me"}
	s.meta.ServiceMap.Group = []string{"https://group.chat.zalo.me"}
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		path, p := outboundParams(b.t, s, r)
		if strings.HasSuffix(path, "/upload") {
			return outboundReply(b.t, s, `{"error_code":0,"data":{"chunkId":1,"finished":1,"fileId":"17","url":"https://files.zdn.vn/17"}}`), nil
		}
		post := "file"
		if text := firstString(p, "message"); text != "" {
			post = text
		} else if strings.Contains(path, "undo") {
			post = "undo " + firstString(p, "msgId")
		}
		b.posts = append(b.posts, post)
		b.clients[post] = firstString(p, "clientId")
		if err := b.fail[post]; err != nil {
			delete(b.fail, post)
			return netpolicy.Response{}, err
		}
		if answer := b.answers[post]; answer != "" {
			return outboundReply(b.t, s, answer), nil
		}
		if b.refuse {
			return outboundReply(b.t, s, `{"error_code":5,"data":{}}`), nil
		}
		return outboundReply(b.t, s, fmt.Sprintf(`{"error_code":0,"data":{"msgId":"9%s"}}`, b.clients[post])), nil
	}
	b.session = s
	b.login.Bridge.Bot = captionBot{outboundMatrix{t: b.t, file: captionFile, data: []byte("test")}, b.matrix}
	b.connector.Bridge = b.login.Bridge
}

// captionBot downloads the file, and sends notices like recallIntent.
type captionBot struct {
	outboundMatrix
	m *recallMatrix
}

func (c captionBot) GetMXID() id.UserID { return "@bot:test" }
func (c captionBot) SendMessage(ctx context.Context, room id.RoomID, kind event.Type, content *event.Content, extra *bridgev2.MatrixSendExtra) (*mautrix.RespSendEvent, error) {
	return recallIntent{m: c.m, mxid: "@bot:test"}.SendMessage(ctx, room, kind, content, extra)
}

var captionFile = &event.EncryptedFileInfo{URL: "mxc://matrix.test/encrypted"}

func captioned(chat string, n int, text string) *bridgev2.MatrixMessage {
	msg := queuedText(n)
	room := id.RoomID("!" + chat + ":test")
	msg.Portal.ID, msg.Portal.MXID, msg.Event.RoomID = networkid.PortalID(chat), room, room
	if text == "" {
		return msg
	}
	msg.Content = &event.MessageEventContent{MsgType: event.MsgFile, FileName: "report.txt", Body: text, File: captionFile}
	return msg
}

// restart reopens the database, as after a crash.
func (b *captionBridge) restart() {
	if err := b.connector.delivery.db.Close(); err != nil {
		b.t.Fatal(err)
	}
	b.open()
	b.connect()
	b.echoes.restart()
}

func (b *captionBridge) work() {
	b.t.Helper()
	// The worker leaves the newest jobs alone for a few seconds.
	b.exec("UPDATE zalo_outbox SET client_id=client_id-100000 WHERE client_id>$1", time.Now().UnixMilli()-50000)
	_ = b.retryMessages(b.t.Context(), b.session.(identifiedTextSender))
	if err := b.tellUnconfirmed(b.t.Context()); err != nil {
		b.t.Fatal(err)
	}
}

// waitForEchoes lets the time pass that Zalo gets to repeat a message.
func (b *captionBridge) waitForEchoes() {
	b.echoes.restart()
	b.echoes.caughtUp(-time.Second)
}

func (b *captionBridge) states() string {
	b.t.Helper()
	rows, err := b.connector.delivery.db.Query(b.t.Context(), "SELECT state FROM zalo_outbox ORDER BY client_id")
	states, err := dbutil.NewRowIterWithError(rows, dbutil.ScanSingleColumn[string], err).AsList()
	if err != nil {
		b.t.Fatal(err)
	}
	return strings.Join(states, " ")
}

func (b *captionBridge) expect(posts []string, states string) {
	b.t.Helper()
	if got := b.states(); !slices.Equal(b.posts, posts) || got != states {
		b.t.Fatalf("posts %q, states %q; want %q, %q", b.posts, got, posts, states)
	}
}

func TestCaptionFollowsFile(t *testing.T) {
	for _, chat := range []string{"2002", "g42"} {
		b := newCaptionBridge(t)
		msg := captioned(chat, 1, "the report")
		sent, err := b.sendQueuedMessage(t.Context(), msg)
		if err != nil || sent.ID != "9"+b.clients["file"] {
			t.Fatal(sent, err)
		}
		b.expect([]string{"file", "the report"}, "accepted done")
		// Redelivery of the event and the echo of the text change nothing.
		if _, err = b.sendQueuedMessage(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
		echo := textItem(chat, "9999", "9"+b.clients["the report"], b.clients["the report"])
		echo.Text = "the report"
		b.receive(echo)
		b.restart()
		b.work()
		if len(b.posts) != 2 || b.pending() != 0 {
			t.Fatalf("sent again: %q, %d pending", b.posts, b.pending())
		}
		for _, sent := range b.matrix.sent {
			if sent.content != nil {
				t.Fatalf("caption appeared in Beeper: %+v", sent)
			}
		}
		if n := b.count("SELECT COUNT(*) FROM message WHERE mxid LIKE '~fake:%'"); n != 1 {
			t.Fatalf("%d caption mappings", n)
		}
	}
}

func TestCaptionWaitsForFile(t *testing.T) {
	offline := &net.OpError{Op: "dial", Err: errors.New("offline")}
	t.Run("file queued, then a crash", func(t *testing.T) {
		b := newCaptionBridge(t)
		b.fail["file"] = offline
		if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, "cap")); !errors.Is(err, errSendPending) {
			t.Fatal(err)
		}
		// A later text stays behind both.
		if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 2, "")); !errors.Is(err, errSendPending) {
			t.Fatal(err)
		}
		b.expect([]string{"file"}, "queued held queued")
		b.restart()
		b.work()
		b.work()
		b.expect([]string{"file", "file", "cap", "same"}, "done done done")
	})
	t.Run("caption offline", func(t *testing.T) {
		b := newCaptionBridge(t)
		b.fail["cap"] = offline
		if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, "cap")); err != nil {
			t.Fatal(err)
		}
		b.expect([]string{"file", "cap"}, "accepted queued")
		b.restart()
		b.work()
		b.expect([]string{"file", "cap", "cap"}, "done done")
	})
	t.Run("file unconfirmed until its echo", func(t *testing.T) {
		b := newCaptionBridge(t)
		b.fail["file"] = io.ErrUnexpectedEOF
		if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, "cap")); !errors.Is(err, errSendUnknown) {
			t.Fatal(err)
		}
		b.work()
		// It must not hold up the chat.
		if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 2, "")); err != nil {
			t.Fatal(err)
		}
		b.expect([]string{"file", "same"}, "uncertain held accepted")
		client := b.count("SELECT client_id FROM zalo_outbox WHERE state='uncertain'")
		b.receive(zalolib.LiveMessage{ConversationID: "2002", FromSelf: true, SenderUID: "9999", Kind: zalolib.LiveKindFile, MsgID: "77", CliMsgID: fmt.Sprint(client), TimestampMillis: 1700000000000})
		b.work()
		b.expect([]string{"file", "same", "cap"}, "done done done")
	})
	t.Run("caption unconfirmed", func(t *testing.T) {
		b := newCaptionBridge(t)
		b.fail["cap"] = io.ErrUnexpectedEOF
		if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, "cap")); err != nil {
			t.Fatal(err)
		}
		b.restart()
		b.work()
		b.expect([]string{"file", "cap"}, "done uncertain")
		if len(b.matrix.sent) != 1 || b.matrix.sent[0].body != captionUnconfirmed {
			t.Fatalf("notice: %+v", b.matrix.sent)
		}
	})
	t.Run("file refused", func(t *testing.T) {
		b := newCaptionBridge(t)
		b.refuse = true
		if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, "cap")); !errors.Is(err, errUploadRejected) {
			t.Fatal(err)
		}
		b.work()
		b.expect([]string{"file"}, "rejected rejected")
	})
}

func TestRecallTakesCaptionAlong(t *testing.T) {
	b := newCaptionBridge(t)
	if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, "cap")); err != nil {
		t.Fatal(err)
	}
	b.work() // Maps the file.
	file, caption := "9"+b.clients["file"], "9"+b.clients["cap"]
	if err := b.remove("2002", file); err != nil {
		t.Fatal(err)
	}
	if want := []string{"file", "cap", "undo " + file, "undo " + caption}; !slices.Equal(b.posts, want) || len(b.matrix.sent) != 0 {
		t.Fatalf("posts %q, want %q, notices %+v", b.posts, want, b.matrix.sent)
	}

	// A caption that is still queued is cancelled.
	b = newCaptionBridge(t)
	b.fail["cap"] = &net.OpError{Op: "dial", Err: errors.New("offline")}
	if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, "cap")); err != nil {
		t.Fatal(err)
	}
	b.exec("UPDATE zalo_outbox SET client_id=client_id-100000 WHERE state='accepted'")
	job, _ := b.connector.delivery.captionRow(t.Context(), "9999", "$1")
	if err := b.finishSend(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if err := b.remove("2002", job.remote); err != nil {
		t.Fatal(err)
	}
	b.work()
	b.expect([]string{"file", "cap", "undo " + job.remote}, "done rejected")

	// A refusal for the caption alone is explained.
	b = newCaptionBridge(t)
	if _, err := b.sendQueuedMessage(t.Context(), captioned("2002", 1, "cap")); err != nil {
		t.Fatal(err)
	}
	b.work()
	b.fail["undo 9"+b.clients["cap"]] = io.ErrUnexpectedEOF
	if err := b.remove("2002", "9"+b.clients["file"]); err != nil || len(b.matrix.sent) != 1 || b.matrix.sent[0].body != captionNotRecalled {
		t.Fatalf("%v %+v", err, b.matrix.sent)
	}
}

func TestCaptionCapabilities(t *testing.T) {
	for kind, want := range map[event.MessageType]event.CapabilitySupportLevel{
		event.MsgImage: event.CapLevelPartialSupport, event.MsgVideo: event.CapLevelPartialSupport, event.MsgFile: event.CapLevelPartialSupport,
		event.MsgAudio: event.CapLevelPartialSupport, event.CapMsgGIF: event.CapLevelPartialSupport, event.CapMsgVoice: event.CapLevelRejected, event.CapMsgSticker: event.CapLevelRejected,
	} {
		if got := roomCaps.File[kind].Caption; got != want {
			t.Errorf("%s: %v", kind, got)
		}
	}
	photo := &event.MessageEventContent{MsgType: event.MsgImage, FileName: "a.jpg", Body: "look", URL: "mxc://matrix.test/id"}
	request, err := matrixMediaRequest(photo, "2002")
	if err != nil || request.Text != "look" || separateCaption(photo, request.Kind) != "" {
		t.Fatal("a photo carries its own caption", request, err)
	}
}
