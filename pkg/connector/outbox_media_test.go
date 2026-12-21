// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type faultDownload struct {
	outboundMatrix
	fault error
}

func (b *faultDownload) DownloadMediaToFile(ctx context.Context, uri id.ContentURIString, file *event.EncryptedFileInfo, w bool, cb func(*os.File) error) error {
	if b.fault != nil {
		return b.fault
	}
	return b.outboundMatrix.DownloadMediaToFile(ctx, uri, file, w, cb)
}

func TestMediaOutboxInterruptedTransfer(t *testing.T) {
	for _, chat := range []string{"2002", "g42"} {
		t.Run(chat, func(t *testing.T) {
			ctx := t.Context()
			file := t.TempDir() + "/out.db"
			c, _, _ := newTestHistoryClient(t)
			c.connector.delivery = testDelivery(t, file)
			restart := func() {
				if err := c.connector.delivery.db.Close(); err != nil {
					t.Fatal(err)
				}
				c.connector.delivery = testDelivery(t, file)
			}
			s := outboundSession()
			c.session = s
			msg := queuedText(1)
			if chat == "g42" {
				msg.Portal.ID = "g42"
			}
			msg.Content = &event.MessageEventContent{MsgType: event.MsgFile, Body: "report.txt", File: &event.EncryptedFileInfo{URL: "mxc://matrix.test/encrypted"}}
			b := &faultDownload{outboundMatrix: outboundMatrix{t: t, file: msg.Content.File, data: make([]byte, uploadChunkSize+10)}, fault: io.ErrUnexpectedEOF}
			c.connector.Bridge = &bridgev2.Bridge{Bot: b}
			check := func(want string) string {
				var state, body string
				if err := c.connector.delivery.db.QueryRow(ctx, "SELECT state,body FROM zalo_outbox WHERE mxid=$1", msg.Event.ID).Scan(&state, &body); err != nil || state != want {
					t.Fatalf("state=%s want=%s err=%v", state, want, err)
				}
				return body
			}
			var client string
			chunks, posts := 0, 0
			s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
				path, p := outboundParams(t, s, r)
				if client == "" {
					client = firstString(p, "clientId")
				}
				if client == "" || client != firstString(p, "clientId") {
					t.Fatal("client ID changed")
				}
				if strings.HasSuffix(path, "/upload") {
					chunks++
					if !strings.Contains(check("queued"), "mxc://") {
						t.Fatal("lost reference during upload")
					}
					if number(p["chunkId"]) == 1 {
						return outboundReply(t, s, `{"error_code":0,"data":{"chunkId":1}}`), nil
					}
					if chunks == 2 {
						return netpolicy.Response{StatusCode: 429}, nil
					}
					if chunks == 4 {
						return netpolicy.Response{}, io.ErrUnexpectedEOF
					}
					return outboundReply(t, s, `{"error_code":0,"data":{"chunkId":2,"finished":1,"fileId":"17","url":"https://files.zdn.vn/17"}}`), nil
				}
				if !strings.HasSuffix(path, "/asyncfile/msg") || check("uncertain") != "media:file" {
					t.Fatal("publish before durable transition")
				}
				posts++
				if posts == 1 {
					return netpolicy.Response{}, &net.OpError{Op: "dial", Err: errors.New("offline")}
				}
				return netpolicy.Response{}, context.DeadlineExceeded
			}
			send := func(want error) {
				t.Helper()
				_, err := c.sendQueuedMessage(ctx, msg)
				if !errors.Is(err, want) {
					t.Fatalf("got %v want %v", err, want)
				}
			}
			for range 4 {
				send(errSendPending)
				if !strings.Contains(check("queued"), "mxc://") {
					t.Fatal("missing encrypted reference")
				}
				b.fault = nil
				restart()
			}
			send(errSendUnknown)
			restart()
			send(errSendUnknown)
			if posts != 2 || chunks != 8 {
				t.Fatalf("unexpected requests %d %d", posts, chunks)
			}
			jobs, err := c.connector.delivery.pendingPage(ctx, c.loginID(), 0, time.Now().UnixMilli()+1000)
			if err != nil || len(jobs) != 0 {
				t.Fatal("ambiguous POST scheduled for retry")
			}
			echo := zalolib.LiveMessage{ConversationID: chat, FromSelf: true, SenderUID: "9999", Kind: zalolib.LiveKindFile, MsgID: "77", CliMsgID: client, TimestampMillis: time.Now().UnixMilli()}
			for _, change := range []func(*zalolib.LiveMessage){
				func(m *zalolib.LiveMessage) { m.Kind = zalolib.LiveKindVideo },
				func(m *zalolib.LiveMessage) { m.ConversationID = "other" },
				func(m *zalolib.LiveMessage) { m.SenderUID = "1" },
				func(m *zalolib.LiveMessage) { m.CliMsgID = "0" + client },
				func(m *zalolib.LiveMessage) { m.FromSelf = false },
				func(m *zalolib.LiveMessage) { m.MsgID = "0" },
			} {
				wrong := echo
				change(&wrong)
				if ok, err := c.reconcileEcho(ctx, wrong); ok || err != nil {
					t.Fatal("mismatched echo", err)
				}
			}
			check("uncertain")
			if ok, err := c.reconcileEcho(ctx, echo); !ok || err != nil {
				t.Fatal("matching echo", err)
			}
			if check("accepted") != "" {
				t.Fatal("retained payload")
			}
			restart()
			got, err := c.sendQueuedMessage(ctx, msg)
			if err != nil || got.ID != "77" || posts != 2 {
				t.Fatal("duplicate send after recovery", err)
			}
		})
	}
}

func TestOutboxBurstConcurrentRedelivery(t *testing.T) {
	ctx := t.Context()
	c, _, _ := newTestHistoryClient(t)
	c.connector.delivery = testDelivery(t, ":memory:")
	s := outboundSession()
	c.session = s
	file := &event.EncryptedFileInfo{URL: "mxc://matrix.test/encrypted"}
	c.connector.Bridge = &bridgev2.Bridge{Bot: outboundMatrix{t: t, file: file, data: []byte("test")}}
	var mu sync.Mutex
	posted := map[string]int{}
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		path, p := outboundParams(t, s, r)
		if strings.HasSuffix(path, "/upload") {
			return outboundReply(t, s, `{"error_code":0,"data":{"chunkId":1,"finished":1,"fileId":"17","url":"https://files.zdn.vn/17"}}`), nil
		}
		mu.Lock()
		defer mu.Unlock()
		key := firstString(p, "clientId")
		posted[key]++
		return outboundReply(t, s, fmt.Sprintf(`{"error_code":0,"data":{"msgId":"m%s"}}`, key)), nil
	}
	var wg sync.WaitGroup
	for i := range 60 {
		for range 3 {
			wg.Go(func() {
				msg := queuedText(i)
				if i%2 == 1 {
					msg.Portal.ID = "g42"
				}
				msg.Content = &event.MessageEventContent{MsgType: event.MsgFile, Body: "report.txt", File: file}
				if _, err := c.sendQueuedMessage(ctx, msg); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	if len(posted) != 60 {
		t.Fatalf("got %d distinct sends", len(posted))
	}
	for k, n := range posted {
		if k == "" || n != 1 {
			t.Fatal("duplicate publish")
		}
	}
}

type retryMatrix struct {
	bridgev2.MatrixConnector
	bot       *faultDownload
	successes []id.EventID
}

func (m *retryMatrix) Init(*bridgev2.Bridge)                           {}
func (m *retryMatrix) BotIntent() bridgev2.MatrixAPI                   { return m.bot }
func (m *retryMatrix) GhostIntent(networkid.UserID) bridgev2.MatrixAPI { return m.bot }
func (m *retryMatrix) SendMessageStatus(_ context.Context, status *bridgev2.MessageStatus, info *bridgev2.MessageStatusEventInfo) {
	if status.Status == event.MessageStatusSuccess {
		m.successes = append(m.successes, info.SourceEventID)
	}
}

func TestOutboxWorkerResumesAndMapsMedia(t *testing.T) {
	ctx := t.Context()
	file := t.TempDir() + "/worker.db"
	c, _, _ := newTestHistoryClient(t)
	c.login.UserMXID = "@u:test"
	s := outboundSession()
	c.session = s
	msg := queuedText(101)
	msg.Content = &event.MessageEventContent{MsgType: event.MsgFile, Body: "report.txt", File: &event.EncryptedFileInfo{URL: "mxc://matrix.test/encrypted"}}
	matrix := &retryMatrix{bot: &faultDownload{outboundMatrix: outboundMatrix{t: t, file: msg.Content.File, data: []byte("test")}, fault: io.ErrUnexpectedEOF}}
	open := func() {
		db, err := dbutil.NewWithDialect(file, "sqlite3")
		if err != nil {
			t.Fatal(err)
		}
		db.RawDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		br := bridgev2.NewBridge("test", db, zerolog.Nop(), nil, matrix, c.connector, func(*bridgev2.Bridge) bridgev2.CommandProcessor { return nil })
		br.Config.SplitPortals = true
		br.BackgroundCtx = ctx
		if err = br.DB.Upgrade(ctx); err != nil {
			t.Fatal(err)
		}
		c.login.Bridge = br
		c.connector.delivery, err = newDeliveryStore(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
	}
	open()
	if err := c.login.Bridge.DB.Portal.Insert(ctx, msg.Portal.Portal); err != nil {
		t.Fatal(err)
	}
	if _, err := c.sendQueuedMessage(ctx, msg); !errors.Is(err, errSendPending) {
		t.Fatal(err)
	}
	// Use an already aged client ID so the worker can run without a real sleep.
	if _, err := c.connector.delivery.db.Exec(ctx, "UPDATE zalo_outbox SET client_id=1234"); err != nil {
		t.Fatal(err)
	}
	if err := c.connector.delivery.db.Close(); err != nil {
		t.Fatal(err)
	}
	open()
	matrix.bot.fault = nil
	posts := 0
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		path, p := outboundParams(t, s, r)
		if firstString(p, "clientId") != "1234" {
			t.Fatal("wrong client ID")
		}
		if strings.HasSuffix(path, "/upload") {
			return outboundReply(t, s, `{"error_code":0,"data":{"chunkId":1,"finished":1,"fileId":"17","url":"https://files.zdn.vn/17"}}`), nil
		}
		posts++
		return netpolicy.Response{}, io.ErrUnexpectedEOF
	}
	for range 2 {
		if err := c.retryMessages(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	echo := zalolib.LiveMessage{ConversationID: "2002", FromSelf: true, SenderUID: "9999", Kind: zalolib.LiveKindFile, MsgID: "77", CliMsgID: "1234", TimestampMillis: time.Now().Add(-time.Minute).UnixMilli()}
	for range 2 {
		if ok, err := c.reconcileEcho(ctx, echo); err != nil || !ok {
			t.Fatal("reconcile", ok, err)
		}
	}
	if err := c.retryMessages(ctx, s); err != nil {
		t.Fatal(err)
	}
	part, err := c.login.Bridge.DB.Message.GetPartByMXID(ctx, msg.Event.ID)
	if err != nil || part == nil || part.ID != "2002/77" || posts != 1 || len(matrix.successes) != 1 || matrix.successes[0] != msg.Event.ID {
		t.Fatal("wrong final mapping", err, posts, matrix.successes)
	}
}

func TestMediaOutboxNativeRefusalThenFileFallback(t *testing.T) {
	f := testClip(t, "note.m4a", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "aac")
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	c, _, _ := newTestHistoryClient(t)
	c.connector.delivery = testDelivery(t, ":memory:")
	s := outboundSession()
	c.session = s
	msg := queuedText(3)
	msg.Content = &event.MessageEventContent{MsgType: event.MsgAudio, Body: "note.m4a", File: &event.EncryptedFileInfo{URL: "mxc://matrix.test/encrypted"}, MSC3245Voice: &event.MSC3245Voice{}}
	c.connector.Bridge = &bridgev2.Bridge{Bot: outboundMatrix{t: t, file: msg.Content.File, data: data}}
	var client string
	calls := 0
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		calls++
		path, p := outboundParams(t, s, r)
		var body, state string
		if err := c.connector.delivery.db.QueryRow(ctx, "SELECT state,body FROM zalo_outbox").Scan(&state, &body); err != nil {
			t.Fatal(err)
		}
		switch path {
		case "/api/message/voice/upload":
			return outboundReply(t, s, `{"error_code":1,"data":{"fileId":"42","amr":"https://voice.zdn.vn/a","aac":"https://voice.zdn.vn/b.aac"}}`), nil
		case "/api/message/forward":
			if state != "uncertain" || body != "media:voice" {
				t.Fatal("missing voice publication marker")
			}
			client = firstString(p, "clientId")
			return outboundReply(t, s, `{"error_code":112}`), nil
		case "/api/message/asyncfile/upload":
			if state != "queued" || !strings.Contains(body, "mxc://") {
				t.Fatal("lost fallback reference")
			}
			return outboundReply(t, s, `{"error_code":0,"data":{"finished":1,"fileId":"43","url":"https://files.zdn.vn/recording"}}`), nil
		case "/api/message/asyncfile/msg":
			if state != "uncertain" || body != "media:file" || firstString(p, "clientId") != client {
				t.Fatal("wrong fallback publication marker")
			}
			return netpolicy.Response{}, io.ErrUnexpectedEOF
		default:
			t.Fatal("unexpected request")
		}
		return netpolicy.Response{}, nil
	}
	for range 2 {
		if _, err := c.sendQueuedMessage(t.Context(), msg); !errors.Is(err, errSendUnknown) {
			t.Fatal(err)
		}
	}
	if calls != 4 {
		t.Fatal(calls)
	}
}
