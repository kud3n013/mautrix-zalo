// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"
)

// The Matrix download is a seekable temporary file. Restrict FFmpeg to
// this descriptor and a fixed demuxer. No paths or links from the sender
// are passed as command arguments. ReadAt still works after a seek.
func (u *mediaUpload) mediaTool(ctx context.Context, tool, format string, args ...string) []byte {
	input, ok := u.data.(*os.File)
	if !ok {
		return nil
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, tool, append([]string{"-v", "error", "-protocol_whitelist", "fd", "-f", format}, args...)...)
	cmd.Stdin = input
	var b bytes.Buffer
	cmd.Stdout = &b
	if cmd.Run() != nil {
		return nil
	}
	return b.Bytes()
}

type clipStream struct {
	Codec    string `json:"codec_name"`
	Type     string `json:"codec_type"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Duration string `json:"duration"`
	SideData []struct {
		Rotation int `json:"rotation"`
	} `json:"side_data_list"`
}

func (u *mediaUpload) probeClip(ctx context.Context) (clipStream, bool) {
	var header [12]byte
	if _, err := u.data.ReadAt(header[:], 0); err != nil || string(header[4:8]) != "ftyp" {
		return clipStream{}, false
	}
	raw := u.mediaTool(ctx, "ffprobe", "mov", "-show_entries", "stream=codec_name,codec_type,width,height,duration:stream_side_data=rotation", "-of", "json", "-i", "fd:")
	var result struct {
		Streams []clipStream `json:"streams"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return clipStream{}, false
	}
	var video clipStream
	for _, s := range result.Streams {
		switch s.Type {
		case "video":
			if s.Codec != "h264" || video.Codec != "" || s.Width <= 0 || s.Height <= 0 || s.Width > 8192 || s.Height > 8192 {
				return clipStream{}, false
			}
			video = s
			for _, side := range s.SideData {
				if side.Rotation%180 != 0 {
					video.Width, video.Height = video.Height, video.Width
					break
				}
			}
		case "audio":
			if s.Codec != "aac" {
				return clipStream{}, false
			}
		}
	}
	return video, video.Codec != ""
}

// Upload a preview under a distinct client ID without sending a photo.
func (u *mediaUpload) clipPreview(ctx context.Context) (string, error) {
	data := u.mediaTool(ctx, "ffmpeg", "mov", "-nostdin", "-threads", "1", "-i", "fd:", "-an", "-frames:v", "1", "-vf", "scale=320:320:force_original_aspect_ratio=decrease", "-c:v", "mjpeg", "-threads", "1", "-f", "image2pipe", "pipe:1")
	if len(data) > uploadChunkSize || sniffImageMIME(data) != "image/jpeg" {
		return "", nil
	}
	thumb := *u
	thumb.size = int64(len(data))
	thumb.request.ClientID, thumb.request.FileName = nextClientID(), "cover.jpg"
	d, _, err := thumb.postChunk(ctx, "photo_original/upload", 1, 1, data)
	if errors.Is(err, errUploadOffline) {
		return "", err
	}
	link := firstString(d, "normalUrl", "hdUrl", "thumbUrl")
	if err != nil || !trustedZaloHTTPS(link) {
		return "", nil
	}
	return link, nil
}

// Match the PC video forward contract in ctdozlite/src/chat.rs.
func (u *mediaUpload) videoParams(ctx context.Context, link string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stream, ok := u.probeClip(ctx)
	if !ok {
		return nil, nil
	}

	duration, err := strconv.ParseFloat(stream.Duration, 64)
	if err != nil || math.IsNaN(duration) || duration <= 0 || duration > 86400 {
		return nil, nil
	}
	preview, err := u.clipPreview(ctx)
	if err != nil {
		return nil, err
	}
	if preview == "" {
		return nil, nil
	}
	info := map[string]any{"videoUrl": link, "thumbUrl": preview, "duration": max(1, int(math.Round(duration*1000))), "width": stream.Width, "height": stream.Height, "fileSize": u.size, "title": "",
		"properties": map[string]any{"color": -1, "size": -1, "type": 1003, "subType": 0, "ext": map[string]any{"sSrcType": -1, "sSrcStr": "", "msg_warning_type": 0}}}
	return u.forwardParams(5, info), nil
}

func (u *mediaUpload) forwardParams(typ int, info map[string]any) map[string]any {
	raw, err := json.Marshal(info)
	if err != nil {
		return nil
	}
	p := map[string]any{"clientId": u.request.ClientID, "imei": u.request.IMEI, "ttl": 0, "zsource": 704, "msgType": typ, "msgInfo": string(raw)}
	if u.request.Group {
		p["grid"], p["visibility"] = u.dest, 0
	} else {
		p["toId"] = u.dest
	}
	return p
}

// Zalo recordings use mono 44.1 kHz AAC in an ADTS stream. Count actual
// samples in complete encoded frames so the duration includes encoder delay.
func voiceDuration(b []byte) int {
	var samples int64
	for len(b) > 0 {
		if len(b) < 7 || b[0] != 0xff || b[1]&0xf6 != 0xf0 || (b[2]>>2)&15 != 4 {
			return 0
		}
		size := int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5]>>5)
		if size <= 7 || size > len(b) {
			return 0
		}
		samples += 1024 * (1 + int64(b[6]&3))
		b = b[size:]
	}
	return int((samples*1000 + 22050) / 44100)
}

func (u *mediaUpload) encodeNote(ctx context.Context) []byte {
	var header [12]byte
	if _, err := u.data.ReadAt(header[:], 0); err != nil {
		return nil
	}
	var format string
	switch {
	case string(header[4:8]) == "ftyp":
		format = "mov"
	case string(header[:4]) == "OggS":
		format = "ogg"
	case header[0] == 255 && header[1]&0xf6 == 0xf0:
		format = "aac"
	default:
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	b := u.mediaTool(ctx, "ffmpeg", format, "-nostdin", "-threads", "1", "-i", "fd:", "-vn", "-ac", "1", "-ar", "44100", "-b:a", "64k", "-c:a", "aac", "-f", "adts", "-fs", strconv.Itoa(uploadChunkSize+1), "pipe:1")
	if len(b) > uploadChunkSize {
		return nil
	}
	return b
}

// A voice upload only stores bytes. The socket supplies two renditions
// (Zalo Web VOICE_TYPE 5 and 6). Replaying the same upload once recovers
// both links if the control was lost. Never replay a publication.
func (u *mediaUpload) voiceLinks(ctx context.Context, data []byte) (string, string, error) {
	v := *u
	v.size = int64(len(data))
	v.request.FileName = "recording.aac"
	ch, stop := u.session.uploads.listen()
	defer stop()
	d, code, err := v.postChunk(ctx, "voice/upload", 1, 1, data)
	if errors.Is(err, errUploadOffline) {
		return "", "", err
	}
	id := firstString(d, "fileId")
	if err != nil || !validOpaqueID(id) || id == "0" || id == "-1" || (!boolValue(d["finished"]) && number(d["finished"]) != 1 && code != 1) {
		return "", "", nil
	}
	replayed := false
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	for {
		if firstString(d, "fileId") == id {
			amr, aac := firstString(d, "amr"), firstString(d, "aac")
			if trustedAttachmentURL(amr) && trustedAttachmentURL(aac) {
				return amr, aac, nil
			}
		}
		if replayed || code == 1 {
			return "", "", nil
		}
		select {
		case <-ctx.Done():
			return "", "", nil
		case d = <-ch:
		case <-timer.C:
			d, _, err = v.postChunk(ctx, "voice/upload", 1, 1, data)
			if errors.Is(err, errUploadOffline) {
				return "", "", err
			}
			if err != nil {
				return "", "", nil
			}
			replayed = true
		}
	}
}

// Zalo returns extensionless links for AAC uploads. The native app could
// download the bytes but only played the .aac URLs used by phone recordings.
// Only adjust plain CDN paths. Do not rewrite signed query strings.
func voiceLink(raw string) string {
	if !trustedAttachmentURL(raw) {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Path == "" || strings.HasSuffix(u.Path, "/") || u.Fragment != "" {
		return ""
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".aac":
		return raw
	case "":
		if u.RawQuery == "" && !u.ForceQuery {
			return raw + ".aac"
		}
	}
	return ""
}

func (u *mediaUpload) voiceParams(ctx context.Context) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	data := u.encodeNote(ctx)
	duration := voiceDuration(data)
	if duration == 0 {
		return nil, nil
	}
	first, second, err := u.voiceLinks(ctx, data)
	if err != nil {
		return nil, err
	}
	primary, aac := voiceLink(first), voiceLink(second)
	if primary == "" || aac == "" {
		return nil, nil
	}
	return u.forwardParams(3, map[string]any{"voiceUrl": primary, "m4aUrl": aac, "fileSize": len(data), "duration": duration}), nil
}
