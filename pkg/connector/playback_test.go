// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

func testClip(t *testing.T, name string, args ...string) *os.File {
	t.Helper()
	for _, bin := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip("requires FFmpeg")
		}
	}
	filename := filepath.Join(t.TempDir(), name)
	cmd := exec.CommandContext(t.Context(), "ffmpeg", append(args, filename)...)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture %v %s", err, b)
	}
	f, err := os.Open(filename)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestVideoPlayback(t *testing.T) {
	f := testClip(t, "video.mp4", "-v", "error", "-f", "lavfi", "-i", "color=s=160x90:r=10:d=1", "-c:v", "libx264", "-threads", "1")
	stat, _ := f.Stat()
	for _, tc := range []string{"dm", "group", "rejected", "unknown", "offline", "bad preview"} {
		t.Run(tc, func(t *testing.T) {
			s := outboundSession()
			req := zalolib.SendRequest{Kind: zalolib.SendVideo, ConversationID: "23", FileName: "video.mp4", ClientID: "123"}
			prefix := "/api/message/"
			if tc == "group" {
				req.Group = true
				req.ConversationID = "g23"
				prefix = "/api/group/"
			}
			forward, files := 0, 0
			s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
				path, p := outboundParams(t, s, r)
				switch path {
				case prefix + "asyncfile/upload":
					return outboundReply(t, s, `{"error_code":0,"data":{"finished":1,"fileId":"44","url":"https://files.zdn.vn/clip"}}`), nil
				case prefix + "photo_original/upload":
					if firstString(p, "clientId") == req.ClientID || number(p["totalSize"]) <= 0 {
						t.Fatal("preview")
					}
					if tc == "offline" {
						return netpolicy.Response{}, context.DeadlineExceeded
					}
					if tc == "bad preview" {
						return outboundReply(t, s, `{"error_code":112}`), nil
					}
					return outboundReply(t, s, `{"error_code":0,"data":{"finished":1,"photoId":"42","normalUrl":"https://photo.zdn.vn/preview"}}`), nil
				case prefix + "forward":
					forward++
					var info map[string]any
					if json.Unmarshal([]byte(firstString(p, "msgInfo")), &info) != nil || number(p["msgType"]) != 5 || p["clientId"] != "123" || number(info["width"]) != 160 || number(info["height"]) != 90 || number(info["duration"]) != 1000 || info["thumbUrl"] != "https://photo.zdn.vn/preview" || info["videoUrl"] != "https://files.zdn.vn/clip" {
						t.Fatal("video fields")
					}
					if req.Group && (p["grid"] != "23" || p["toId"] != nil) || !req.Group && p["toId"] != "23" {
						t.Fatal("destination")
					}
					if tc == "unknown" {
						return netpolicy.Response{}, errors.New("lost response")
					}
					if tc == "rejected" {
						return outboundReply(t, s, `{"error_code":112}`), nil
					}
				case prefix + "asyncfile/msg":
					files++
				default:
					t.Fatal("unexpected endpoint")
				}
				return outboundReply(t, s, `{"error_code":0,"data":{"msgId":"77"}}`), nil
			}
			m, err := s.SendMedia(t.Context(), req, f, stat.Size())
			if tc == "offline" {
				if !errors.Is(err, errUploadOffline) || forward != 0 || files != 0 {
					t.Fatal("interrupted native upload triggered fallback", err)
				}
				return
			}
			if (tc == "unknown") != (err != nil) || err == nil && m.ID != "77" || forward > 1 || files > 1 || (forward == 1) != (tc != "bad preview") || (files == 1) != (tc == "rejected" || tc == "bad preview") {
				t.Fatalf("forward=%d file=%d err=%v", forward, files, err)
			}
		})
	}
}

func TestUnrecognizedClipFallsBack(t *testing.T) {
	u := mediaUpload{data: strings.NewReader("unknown")}
	if params, err := u.videoParams(t.Context(), "https://files.zdn.vn/clip"); params != nil || err != nil {
		t.Fatal("expected file fallback")
	}
}

func TestVoiceRecording(t *testing.T) {
	f := testClip(t, "note.m4a", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:a", "aac")
	s := outboundSession()
	u := mediaUpload{session: s, host: firstOr(s.meta.ServiceMap.File, ""), prefix: "/api/message/", destKey: "toid", dest: "23", kind: "2", data: f, request: zalolib.SendRequest{Kind: zalolib.SendVoice, ClientID: "123", FileName: "note.m4a"}}
	data := u.encodeNote(t.Context())
	if ms := voiceDuration(data); ms < 2000 || ms > 2100 || voiceDuration(data[:len(data)-1]) != 0 {
		t.Fatal("voice duration", ms)
	}
	const amr = "https://voice.zdn.vn/one"
	const aac = "https://voice.zdn.vn/two"
	calls := 0
	s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		calls++
		path, p := outboundParams(t, s, r)
		if path != "/api/message/voice/upload" || p["fileType"] != "aac" || number(p["totalSize"]) != int64(len(data)) || p["toid"] != "23" {
			t.Fatal("wrong upload")
		}
		s.recordMediaControl(map[string]any{"content": map[string]any{"act_type": "voice_aac_success", "fileId": "42", "data": map[string]any{"5": amr, "6": aac}}})
		return outboundReply(t, s, `{"error_code":0,"data":{"fileId":"42","finished":1,"chunkId":1}}`), nil
	}
	a, b, linkErr := u.voiceLinks(t.Context(), data)
	if linkErr != nil || a != amr || b != aac || calls != 1 || u.request.FileName != "note.m4a" {
		t.Fatal("voice links")
	}
}

func TestVoiceLink(t *testing.T) {
	for raw, want := range map[string]string{
		"https://voice.zdn.vn/a":           "https://voice.zdn.vn/a.aac",
		"https://voice.zdn.vn/a.aac?key=x": "https://voice.zdn.vn/a.aac?key=x",
		"https://voice.zdn.vn/a?key=x":     "",
		"https://example.com/a":            "",
		"https://voice.zdn.vn/a.mp4":       "",
	} {
		if got := voiceLink(raw); got != want {
			t.Errorf("%q => %q", raw, got)
		}
	}
}

func TestVoicePublication(t *testing.T) {
	f := testClip(t, "note.m4a", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "aac")
	stat, _ := f.Stat()
	for _, tc := range []string{"success", "unknown", "rejected", "offline", "unsafe"} {
		t.Run(tc, func(t *testing.T) {
			s := outboundSession()
			forward, files := 0, 0
			s.do = func(ctx context.Context, r netpolicy.Request) (netpolicy.Response, error) {
				path, p := outboundParams(t, s, r)
				switch path {
				case "/api/message/voice/upload":
					if tc == "offline" {
						return netpolicy.Response{}, context.DeadlineExceeded
					}
					if tc == "unsafe" {
						return outboundReply(t, s, `{"error_code":1,"data":{"fileId":"42","amr":"https://evil.example/x","aac":"https://voice.zdn.vn/b.aac"}}`), nil
					}
					return outboundReply(t, s, `{"error_code":1,"data":{"fileId":"42","amr":"https://voice.zdn.vn/a","aac":"https://voice.zdn.vn/b.aac"}}`), nil
				case "/api/message/forward":
					forward++
					var info map[string]any
					if number(p["msgType"]) != 3 || json.Unmarshal([]byte(firstString(p, "msgInfo")), &info) != nil || info["voiceUrl"] != "https://voice.zdn.vn/a.aac" || info["m4aUrl"] != "https://voice.zdn.vn/b.aac" || number(info["duration"]) < 1000 {
						t.Fatal("wrong voice fields")
					}
					if tc == "unknown" {
						return netpolicy.Response{}, errors.New("response lost")
					}
					if tc == "rejected" {
						return outboundReply(t, s, `{"error_code":112}`), nil
					}
				case "/api/message/asyncfile/upload":
					if p["fileName"] != "original.m4a" || number(p["totalSize"]) != stat.Size() {
						t.Fatal("lost original")
					}
					return outboundReply(t, s, `{"error_code":0,"data":{"finished":1,"fileId":"43","url":"https://files.zdn.vn/recording"}}`), nil
				case "/api/message/asyncfile/msg":
					files++
				default:
					t.Fatal("unexpected send")
				}
				return outboundReply(t, s, `{"error_code":0,"data":{"msgId":"77"}}`), nil
			}
			m, err := s.SendMedia(t.Context(), zalolib.SendRequest{Kind: zalolib.SendVoice, ConversationID: "23", FileName: "original.m4a"}, f, stat.Size())
			if tc == "offline" {
				if !errors.Is(err, errUploadOffline) || forward != 0 || files != 0 {
					t.Fatal("interrupted native upload triggered fallback", err)
				}
				return
			}
			if (tc == "unknown") != (err != nil) || err == nil && m.ID != "77" || forward > 1 || files > 1 || (forward == 1) != (tc != "unsafe") || (files == 1) != (tc == "rejected" || tc == "unsafe") {
				t.Fatalf("forward=%d file=%d err=%v", forward, files, err)
			}
		})
	}
}
