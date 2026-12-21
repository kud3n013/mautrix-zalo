// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

func outboundSession() *liveSession {
	s := newLiveSession(nil, map[string]string{SessionCookieName: "test"})
	s.account.UserID = "15"
	s.meta.ServiceMap = serviceMapFrom(nil)
	s.meta.IMEI = "test-device"
	s.secret = []byte("0123456789abcdef")
	return s
}

func outboundReply(t *testing.T, s *liveSession, inner string) netpolicy.Response {
	t.Helper()
	data, err := zalolib.EncodeAES(s.secret, inner)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"error_code": 0, "data": data})
	if err != nil {
		t.Fatal(err)
	}
	return netpolicy.Response{StatusCode: 200, Body: body}
}

func outboundParams(t *testing.T, s *liveSession, req netpolicy.Request) (string, map[string]any) {
	t.Helper()
	u, err := url.Parse(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("params") == "" {
		q, err = url.ParseQuery(string(req.Body))
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := zalolib.DecodeAES(s.secret, q.Get("params"))
	if err != nil {
		t.Fatal(err)
	}
	var params map[string]any
	if err = decodeJSON([]byte(raw), &params); err != nil {
		t.Fatal(err)
	}
	return u.Path, params
}

type outboundMatrix struct {
	bridgev2.MatrixAPI
	file *event.EncryptedFileInfo
	data []byte
	t    *testing.T
}

func (m outboundMatrix) DownloadMediaToFile(_ context.Context, uri id.ContentURIString, file *event.EncryptedFileInfo, _ bool, cb func(*os.File) error) error {
	if file == nil || file.URL != m.file.URL || uri != file.URL {
		m.t.Fatal("lost encrypted attachment metadata")
	}
	f, err := os.CreateTemp(m.t.TempDir(), "matrix")
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.Write(m.data); err != nil {
		return err
	}
	return cb(f)
}

func TestOutboundEncryptedGroupVideoAsChunkedFile(t *testing.T) {
	s := outboundSession()
	data := bytes.Repeat([]byte{0xe0, 0x33}, uploadChunkSize/2+1)
	var received bytes.Buffer
	var clientID string
	calls := 0
	s.do = func(ctx context.Context, req netpolicy.Request) (netpolicy.Response, error) {
		calls++
		path, p := outboundParams(t, s, req)
		if req.Method != "POST" || p["grid"] != "42" || p["toid"] != nil {
			t.Fatalf("incorrect group destination %v", p)
		}
		if calls == 1 {
			clientID = firstString(p, "clientId")
		}
		if clientID == "" || firstString(p, "clientId") != clientID {
			t.Fatal("clientId changed")
		}
		switch calls {
		case 1, 2:
			u, _ := url.Parse(req.URL)
			if path != "/api/group/asyncfile/upload" || u.Query().Get("type") != "11" || p["imei"] != "test-device" || number(p["chunkId"]) != int64(calls) || number(p["totalChunk"]) != 2 || number(p["totalSize"]) != int64(len(data)) || p["checksum"] != nil {
				t.Fatalf("chunk %s %v", path, p)
			}
			mt, params, err := mime.ParseMediaType(req.Headers["Content-Type"])
			if err != nil || mt != "multipart/form-data" {
				t.Fatal("wrong content type")
			}
			parts := multipart.NewReader(bytes.NewReader(req.Body), params["boundary"])
			part, err := parts.NextPart()
			if err != nil || part.FormName() != "chunkContent" || part.FileName() != "demo.mp4" {
				t.Fatal("wrong multipart field")
			}
			if _, err = io.Copy(&received, part); err != nil {
				t.Fatal(err)
			}
			if _, err = parts.NextPart(); err != io.EOF {
				t.Fatal("unexpected extra multipart field")
			}
			if calls == 1 {
				return outboundReply(t, s, `{"error_code":0,"data":{"chunkId":1}}`), nil
			}
			for _, id := range []string{"wrong", "55"} {
				s.recordMediaControl(map[string]any{"content": map[string]any{"fileId": id, "act_type": "file_done", "data": `{"url":"https://files.zdn.vn/` + id + `"}`}})
			}
			return outboundReply(t, s, `{"error_code":0,"data":{"finished":true,"fileId":"55","chunkId":2}}`), nil
		case 3:
			if path != "/api/group/asyncfile/msg" || p["fileUrl"] != "https://files.zdn.vn/55" || p["imei"] != nil || p["extension"] != "mp4" || p["checksum"] != fmt.Sprintf("%x", md5.Sum(data)) || !bytes.Equal(data, received.Bytes()) {
				t.Fatalf("incorrect file send %s %v", path, p)
			}
			return outboundReply(t, s, `{"error_code":0,"data":{"msgId":9007199254740993}}`), nil
		}
		t.Fatal("unexpected repeat")
		return netpolicy.Response{}, nil
	}
	encrypted := &event.EncryptedFileInfo{URL: "mxc://matrix.test/encrypted"}
	client := &ZaloClient{session: s, connector: &ZaloConnector{Bridge: &bridgev2.Bridge{Bot: outboundMatrix{t: t, file: encrypted, data: data}}}}
	msg := matrixMessage(&bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "g42"}}}, event.MsgVideo, "demo.mp4")
	msg.Content.File = encrypted
	client.login = &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "9999"}}
	client.connector.delivery = testDelivery(t, ":memory:")
	msg.Event = &event.Event{ID: "$video", RoomID: "!group:test", Sender: "@u:test"}
	msg.Portal.MXID = msg.Event.RoomID
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	res, err := client.HandleMatrixMessage(ctx, msg)
	if err != nil || res.DB.ID != "g42/9007199254740993" || calls != 3 || len(s.uploads.listeners) != 0 {
		t.Fatalf("result %v err %v calls %d", res, err, calls)
	}
}

func TestOutboundPhotoAndSticker(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, stickerID, catID string
		native                 bool
	}{
		{"photo", "", "", false}, {"builtin", "1", "0", true}, {"catalog", "99", "4", true}, {"different bytes", "2", "0", false}, {"wrong category", "99", "5", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := outboundSession()
			req := zalolib.SendRequest{Kind: zalolib.SendPhoto, Text: "caption", FileName: "photo.png", ConversationID: "99"}
			if test.stickerID != "" {
				req.Kind = zalolib.SendSticker
				req.Text = ""
				req.StickerCatID = test.catID
				req.StickerID = test.stickerID
			}
			delivered := 0
			s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
				u, _ := url.Parse(r.URL)
				if r.Method == "GET" && !strings.HasSuffix(u.Path, "sticker_detail") {
					if len(r.Headers) > 0 {
						t.Fatal("credentials on CDN request")
					}
					body := bytes.Clone(buf.Bytes())
					if test.name == "different bytes" {
						body[len(body)-1] ^= 1
					}
					return netpolicy.Response{StatusCode: 200, Body: body}, nil
				}
				path, p := outboundParams(t, s, r)
				if path == "/api/message/sticker/sticker_detail" {
					if number(p["sid"]) != 99 || len(p) != 1 {
						t.Fatal("invalid catalog query")
					}
					return outboundReply(t, s, `{"error_code":0,"data":{"id":99,"cateId":4,"type":3}}`), nil
				}
				if p["toid"] != "99" || p["grid"] != nil {
					t.Fatalf("bad destination %v", p)
				}
				switch path {
				case "/api/message/photo_original/upload":
					if test.native || u.Query().Get("type") != "2" {
						t.Fatal("unexpected photo upload")
					}
					return outboundReply(t, s, `{"error_code":0,"data":{"isFinish":1,"photoId":"67","normalUrl":"https://photo.zdn.vn/x","thumbUrl":"https://photo.zdn.vn/t"}}`), nil
				case "/api/message/photo_original/send":
					if test.native || p["desc"] != req.Text || p["rawUrl"] != "https://photo.zdn.vn/x" || p["normalUrl"] != p["rawUrl"] || p["thumbUrl"] != "https://photo.zdn.vn/t" || number(p["width"]) != 2 || number(p["height"]) != 3 {
						t.Fatalf("bad photo params %v", p)
					}
				case "/api/message/sticker":
					if !test.native || fmt.Sprint(p["stickerId"]) != test.stickerID || fmt.Sprint(p["cateId"]) != test.catID || number(p["type"]) != map[string]int64{"0": 7, "4": 3}[test.catID] {
						t.Fatalf("bad sticker params %v", p)
					}
				default:
					t.Fatal("unexpected endpoint")
				}
				delivered++
				return outboundReply(t, s, `{"error_code":0,"data":{"msgId":"77"}}`), nil
			}
			msg, err := s.SendMedia(t.Context(), req, bytes.NewReader(buf.Bytes()), int64(buf.Len()))
			if err != nil || msg.ID != "77" || delivered != 1 {
				t.Fatalf("response %#v err %v sends %d", msg, err, delivered)
			}
		})
	}
}

func TestOutboundValidationAndUncertainDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, upload string
		calls        int
	}{
		{"no completion", `{"finished":false,"fileId":"7"}`, 1},
		{"no id", `{"finished":true,"url":"https://files.dlfl.vn/x"}`, 1},
		{"untrusted", `{"finished":true,"fileId":"7","url":"https://other.invalid/x"}`, 1},
		{"missing message id", `{"finished":true,"fileId":"7","url":"https://files.dlfl.vn/x"}`, 2},
		{"network failure", `{"finished":true,"fileId":"7","url":"https://files.dlfl.vn/x"}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := outboundSession()
			calls := 0
			s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
				calls++
				if calls == 1 {
					return outboundReply(t, s, `{"error_code":0,"data":`+tc.upload+`}`), nil
				}
				if tc.name == "network failure" {
					return netpolicy.Response{}, errors.New("https://example.invalid/?SECRET")
				}
				return outboundReply(t, s, `{"error_code":0,"data":{"cliMsgId":"not-confirmed"}}`), nil
			}
			_, err := s.SendMedia(t.Context(), zalolib.SendRequest{Kind: zalolib.SendVoice, FileName: "v.m4a", ConversationID: "29"}, strings.NewReader("a"), 1)
			if err == nil || calls != tc.calls || strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("calls=%d, err=%v", calls, err)
			}
			if tc.calls == 2 {
				status := bridgev2.WrapErrorInStatus(err)
				if status.Status != event.MessageStatusFail || status.IsCertain {
					t.Fatalf("uncertain delivery %v", status)
				}
			}
		})
	}
}

func TestOutboundMediaCapabilities(t *testing.T) {
	for _, tc := range []struct {
		mt    event.MessageType
		voice bool
		kind  zalolib.SendKind
	}{
		{event.MsgAudio, false, zalolib.SendFile}, {event.MsgAudio, true, zalolib.SendVoice}, {event.MsgFile, false, zalolib.SendFile}, {event.MsgVideo, false, zalolib.SendVideo}, {event.MsgImage, false, zalolib.SendPhoto}, {event.CapMsgSticker, false, zalolib.SendSticker},
	} {
		c := &event.MessageEventContent{MsgType: tc.mt, URL: "mxc://matrix.test/id", Body: "attachment"}
		if tc.voice {
			c.MSC3245Voice = &event.MSC3245Voice{}
		}
		req, err := matrixMediaRequest(c, "g123")
		if err != nil || req.Kind != tc.kind || !req.Group || roomCaps.File[c.GetCapMsgType()] == nil {
			t.Fatalf("capability %s %v %v", c.GetCapMsgType(), req, err)
		}
	}
}

func TestOutboundLostControlReplaysOnlyLastChunk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := outboundSession()
		uploads, sends := 0, 0
		start := time.Now()
		s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
			path, p := outboundParams(t, s, r)
			switch path {
			case "/api/message/asyncfile/upload":
				uploads++
				if uploads == 1 {
					return outboundReply(t, s, `{"error_code":0,"data":{"finished":true,"fileId":"81"}}`), nil
				}
				if uploads != 2 || time.Since(start) != 30*time.Second {
					t.Fatal("unexpected upload retry")
				}
				return outboundReply(t, s, `{"error_code":1,"data":{"fileId":"81","url":"https://files.dlfl.vn/x"}}`), nil
			case "/api/message/asyncfile/msg":
				sends++
				if p["fileUrl"] != "https://files.dlfl.vn/x" || p["imei"] != "test-device" {
					t.Fatal("missing replay data")
				}
				return outboundReply(t, s, `{"error_code":0,"data":{"msgId":"82"}}`), nil
			default:
				t.Fatal("unknown endpoint")
				return netpolicy.Response{}, nil
			}
		}
		msg, err := s.SendMedia(t.Context(), zalolib.SendRequest{Kind: zalolib.SendFile, FileName: "file.txt", ConversationID: "7"}, strings.NewReader("a"), 1)
		if err != nil || msg.ID != "82" || uploads != 2 || sends != 1 {
			t.Fatalf("uploads=%d sends=%d err=%v", uploads, sends, err)
		}
	})
}

func TestEncryptedPhotoChunkingAndRejection(t *testing.T) {
	for _, tc := range []struct {
		size   int
		reject bool
	}{{361050, false}, {1048577, false}, {361050, true}} {
		t.Run(fmt.Sprintf("%d-reject-%t", tc.size, tc.reject), func(t *testing.T) {
			s := outboundSession()
			c, _, _ := newTestHistoryClient(t)
			c.session = s
			c.connector.delivery = testDelivery(t, ":memory:")
			data := make([]byte, tc.size)
			copy(data, testStickerStrip(t))
			msg := queuedText(43)
			msg.Content = &event.MessageEventContent{MsgType: event.MsgImage, Body: "photo.png", File: &event.EncryptedFileInfo{URL: "mxc://matrix.test/photo"}}
			c.connector.Bridge = &bridgev2.Bridge{Bot: outboundMatrix{t: t, file: msg.Content.File, data: data}}
			chunks := (tc.size + 1048575) / 1048576
			calls := 0
			s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
				calls++
				path, p := outboundParams(t, s, r)
				if calls <= chunks {
					if path != "/api/message/photo_original/upload" || number(p["totalChunk"]) != int64(chunks) || number(p["chunkId"]) != int64(calls) {
						t.Fatal("incorrect photo chunk", calls)
					}
					if tc.reject {
						return outboundReply(t, s, `{"error_code":112,"data":null}`), nil
					}
					if calls < chunks {
						return outboundReply(t, s, `{"error_code":0,"data":{"chunkId":1,"finished":0}}`), nil
					}
					return outboundReply(t, s, fmt.Sprintf(`{"error_code":0,"data":{"chunkId":%d,"finished":1,"photoId":"17","normalUrl":"https://photo.zdn.vn/p"}}`, calls)), nil
				}
				if path != "/api/message/photo_original/send" || tc.reject {
					t.Fatal("unexpected send")
				}
				return outboundReply(t, s, `{"error_code":0,"data":{"msgId":"77"}}`), nil
			}
			for range 2 {
				res, err := c.HandleMatrixMessage(t.Context(), msg)
				if tc.reject {
					if !errors.Is(err, errUploadRejected) || calls != 1 || !bridgev2.WrapErrorInStatus(err).IsCertain {
						t.Fatal("rejection", err, calls)
					}
				} else if err != nil || res.DB.ID != "2002/77" || calls != chunks+1 {
					t.Fatal("send", err, calls)
				}
			}
			var state string
			var size int
			if err := c.connector.delivery.db.QueryRow(t.Context(), "SELECT state,length(body) FROM zalo_outbox").Scan(&state, &size); err != nil || size != 0 || (tc.reject && state != "rejected") {
				t.Fatal(state, size, err)
			}
		})
	}
}
