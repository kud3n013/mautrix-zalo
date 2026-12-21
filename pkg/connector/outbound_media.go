// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime/multipart"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

// The RawFile contract is documented in study-zalo-web/MEDIA-SEND.md §§1–4,
// bundle SHA256 434193af19766fb1fb8fe796898b856241bbbf2f92f2088b98c51ac29404eea0.
// Use the HD photo_original endpoint and ordinary asyncfile for other files.
// Use the PC uploader's 1 MiB chunks (ctdozlite/src/chat.rs,
// send_attachment_ext). The legacy photo endpoint rejected the web
// default of 256000 bytes with code 112 on multi-chunk photos.
const uploadChunkSize = 1 << 20

// Called at the final publish boundary. An empty kind records a definite
// refusal before falling back to another format.
type mediaPublishHook func(zalolib.SendKind) error

type mediaUpload struct {
	publish                           mediaPublishHook
	session                           *liveSession
	request                           zalolib.SendRequest
	data                              io.ReaderAt
	size                              int64
	host, prefix, destKey, dest, kind string
	width, height                     int
}

var _ matrixMediaSender = (*liveSession)(nil)

func (s *liveSession) SendMedia(ctx context.Context, req zalolib.SendRequest, data io.ReaderAt, size int64) (RemoteMessage, error) {
	return s.sendMedia(ctx, req, data, size, nil)
}

func (s *liveSession) sendMedia(ctx context.Context, req zalolib.SendRequest, data io.ReaderAt, size int64, publish mediaPublishHook) (RemoteMessage, error) {
	if err := req.Validate(); err != nil {
		return RemoteMessage{}, err
	}
	if size > maxLiveMediaBytes {
		return RemoteMessage{}, bridgev2.ErrMediaTooLarge
	}
	if size <= 0 || data == nil {
		return RemoteMessage{}, errors.New("zalo: empty attachment")
	}
	if req.Group != zalolib.IsGroupConversationID(req.ConversationID) || !validOpaqueID(req.ConversationID) {
		return RemoteMessage{}, ErrInvalidID
	}
	meta := s.SessionMetadata()
	req.IMEI = meta.IMEI
	if req.ClientID == "" {
		req.ClientID = nextClientID()
	}
	u := mediaUpload{
		publish: publish, session: s, request: req, data: data, size: size, host: firstOr(meta.ServiceMap.File, ""),
		prefix: "/api/message/", destKey: "toid", dest: req.ConversationID, kind: "2",
	}
	if req.Group {
		u.prefix, u.destKey, u.dest, u.kind = "/api/group/", "grid", strings.TrimPrefix(u.dest, zalolib.GroupIDPrefix), "11"
	}
	if req.Kind == zalolib.SendSticker {
		if params, ok := u.stickerParams(ctx, meta); ok {
			host := firstOr(meta.ServiceMap.Chat, "")
			if req.Group {
				host = firstOr(meta.ServiceMap.Group, "")
			}
			return u.deliver(ctx, host, "sticker", params)
		}
	}
	switch req.Kind {
	case zalolib.SendSticker, zalolib.SendPhoto:
		cfg, format, err := image.DecodeConfig(io.NewSectionReader(data, 0, size))
		if err == nil && cfg.Width > 0 && cfg.Height > 0 {
			u.request.Kind = zalolib.SendPhoto
			u.width, u.height = cfg.Width, cfg.Height
			if req.Kind == zalolib.SendSticker {
				u.request.FileName = "sticker." + format
			}
		} else {
			// Preserve unfamiliar formats in the original file. Never silently lose a caption.
			if req.Text != "" {
				return RemoteMessage{}, bridgev2.ErrCaptionsNotAllowed
			}
			u.request.Kind = zalolib.SendFile
			if req.Kind == zalolib.SendSticker && req.MIMEType == "image/webp" {
				u.request.FileName = "sticker.webp"
			}
		}
	case zalolib.SendVoice, zalolib.SendVideo, zalolib.SendFile:
		// Keep the original file available for fallback.
	default:
		return RemoteMessage{}, bridgev2.ErrUnsupportedMessageType
	}
	name := path.Base(strings.ReplaceAll(u.request.FileName, "\\", "/"))
	if name == "" || name == "." || name == ".." || name == "/" || !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return RemoteMessage{}, errors.New("zalo: invalid attachment name")
	}
	u.request.FileName = name
	if !validMediaService(u.host) {
		return RemoteMessage{}, errors.New("zalo: missing file service")
	}
	if req.Kind == zalolib.SendVoice {
		if native, err := u.voiceParams(ctx); err != nil {
			return RemoteMessage{}, err
		} else if native != nil {
			sent, err := u.deliver(ctx, u.host, "forward", native)
			if !errors.Is(err, errMediaRejected) {
				return sent, err
			}
		}
		if err := ctx.Err(); err != nil {
			return RemoteMessage{}, err
		}
	}
	return u.upload(ctx)
}

func validMediaService(raw string) bool {
	host, err := url.Parse(raw)
	return err == nil && trustedZaloHTTPS(raw) && (host.Path == "" || host.Path == "/") && host.RawQuery == "" && host.Fragment == ""
}

// stickerParams only uses an identity verified against Zalo's own catalog and
// the image bytes. BridgedSticker is supplied by a Matrix client, not trusted.
// Built-in type 7 and sticker_detail are sourced in study-zalo-web/STICKERS.md.
func (u *mediaUpload) stickerParams(ctx context.Context, meta SessionMetadata) (map[string]any, bool) {
	sid, err := strconv.ParseInt(u.request.StickerID, 10, 64)
	if err != nil || sid <= 0 {
		return nil, false
	}
	cat, err := strconv.ParseInt(u.request.StickerCatID, 10, 64)
	if err != nil || cat < 0 {
		return nil, false
	}
	raw, ok := stickerImageURL(cat, sid)
	if !ok || !trustedZaloHTTPS(raw) {
		return nil, false
	}
	resp, err := u.session.do(ctx, netpolicy.Request{Method: "GET", URL: raw})
	if err != nil || resp.StatusCode != 200 || int64(len(resp.Body)) != u.size || !strings.HasPrefix(sniffImageMIME(resp.Body), "image/") {
		return nil, false
	}
	actual := make([]byte, len(resp.Body))
	if _, err = u.data.ReadAt(actual, 0); err != nil || !bytes.Equal(resp.Body, actual) {
		return nil, false
	}
	stickerType := int64(7)
	if cat != 0 || sid > 30 {
		d := u.session.stickerCatalog(ctx, cat, sid)
		if number(d["type"]) <= 0 {
			return nil, false
		}
		stickerType = number(d["type"])
	}
	return map[string]any{
		"stickerId": sid, "cateId": cat, "type": stickerType,
		"clientId": json.Number(u.request.ClientID), "imei": u.request.IMEI, "zsource": 101, u.destKey: u.dest,
	}, true
}

func (u *mediaUpload) upload(ctx context.Context) (RemoteMessage, error) {
	photo := u.request.Kind == zalolib.SendPhoto
	uploadPath, sendPath, idField := "asyncfile/upload", "asyncfile/msg", "fileId"
	if photo {
		uploadPath, sendPath, idField = "photo_original/upload", "photo_original/send", "photoId"
	}
	count := (u.size + uploadChunkSize - 1) / uploadChunkSize
	checksum := md5.New() // Zalo file metadata, not an authenticity check.
	ctrl, cancel := u.session.uploads.listen()
	defer cancel()
	chunk := make([]byte, min(u.size, uploadChunkSize))
	var d map[string]any
	for i := int64(1); i <= count; i++ {
		offset := (i - 1) * uploadChunkSize
		chunk = chunk[:min(uploadChunkSize, u.size-offset)]
		if _, err := u.data.ReadAt(chunk, offset); err != nil {
			return RemoteMessage{}, err
		}
		_, _ = checksum.Write(chunk)
		data, code, err := u.postChunk(ctx, uploadPath, i, count, chunk)
		if err != nil {
			return RemoteMessage{}, err
		}
		if id := firstString(data, "chunkId"); id != "" && id != strconv.FormatInt(i, 10) {
			return RemoteMessage{}, errors.New("zalo: wrong chunk acknowledgment")
		}
		done := boolValue(data["finished"]) || number(data["finished"]) == 1 || photo && (boolValue(data["isFinish"]) || number(data["isFinish"]) == 1)
		if i < count {
			if done || code == 1 {
				return RemoteMessage{}, errors.New("zalo: upload completed before final chunk")
			}
			continue
		}
		id := firstString(data, idField)
		if (!done && code != 1) || !validOpaqueID(id) || id == "0" || id == "-1" {
			return RemoteMessage{}, errors.New("zalo: upload completion not confirmed")
		}
		d = data
		if !hasMediaURL(d, photo) {
			if code == 1 {
				return RemoteMessage{}, errors.New("zalo: duplicate upload lacks file URL")
			}
			d, err = u.waitForURL(ctx, ctrl, uploadPath, idField, id, count, chunk)
			if err != nil {
				return RemoteMessage{}, err
			}
		}
	}
	params := map[string]any{u.destKey: u.dest, "clientId": json.Number(u.request.ClientID), "zsource": -1, "ttl": 0, idField: d[idField]}
	if photo || !u.request.Group {
		params["imei"] = u.request.IMEI
	}
	if photo {
		raw := firstString(d, "normalUrl", "hdUrl", "oriUrl", "url", "thumbUrl")
		hd := firstString(d, "hdUrl", "normalUrl", "oriUrl", "url", "thumbUrl")
		thumb := firstString(d, "thumbUrl", "hdUrl", "normalUrl", "oriUrl", "url")
		if !trustedZaloHTTPS(raw) || !trustedZaloHTTPS(hd) || !trustedZaloHTTPS(thumb) {
			return RemoteMessage{}, errors.New("zalo: untrusted photo URL")
		}
		key := "normalUrl"
		if u.request.Group {
			key = "oriUrl"
		}
		params["rawUrl"], params[key], params["hdUrl"], params["thumbUrl"] = raw, raw, hd, thumb
		params["width"], params["height"], params["desc"], params["language"] = u.width, u.height, u.request.Text, "vi"
		for _, k := range []string{"thumbSize", "hdSize", "fileSize"} {
			if n := number(d[k]); n > 0 {
				params[k] = n
			}
		}
	} else {
		fileURL := firstString(d, "url", "fileUrl", "normalUrl")
		if !trustedAttachmentURL(fileURL) {
			return RemoteMessage{}, errors.New("zalo: untrusted file URL")
		}
		ext := strings.TrimPrefix(path.Ext(u.request.FileName), ".")
		if utf8.RuneCountInString(ext) >= 7 {
			ext = ""
		}
		if u.request.Kind == zalolib.SendVideo {
			if native, err := u.videoParams(ctx, fileURL); err != nil {
				return RemoteMessage{}, err
			} else if native != nil {
				sent, err := u.deliver(ctx, u.host, "forward", native)
				// Only a definite refusal permits publishing the same upload as a file.
				if !errors.Is(err, errMediaRejected) {
					return sent, err
				}
			}
			if err := ctx.Err(); err != nil {
				return RemoteMessage{}, err
			}
		}
		params["extension"], params["fileName"], params["fileUrl"] = ext, norm.NFC.String(u.request.FileName), fileURL
		params["checksum"], params["checksumSha"], params["totalSize"] = hex.EncodeToString(checksum.Sum(nil)), "", u.size
		params["fType"], params["fileCount"], params["fdata"] = 1, 0, "{}"
	}
	return u.deliver(ctx, u.host, sendPath, params)
}

var errMediaRejected = errors.New("zalo: media send rejected")

// Never retry a potentially accepted send. Losing the response
// doesn't establish that Zalo failed to publish the message.
func (u *mediaUpload) deliver(ctx context.Context, host, endpoint string, params map[string]any) (RemoteMessage, error) {
	if !validMediaService(host) {
		return RemoteMessage{}, errors.New("zalo: invalid media service")
	}
	account, err := u.session.Account(ctx)
	if err != nil {
		return RemoteMessage{}, err
	}
	if err := ctx.Err(); err != nil {
		return RemoteMessage{}, err
	}
	if u.publish != nil {
		kind := u.request.Kind
		if endpoint == "asyncfile/msg" {
			kind = zalolib.SendFile
		}
		if err := u.publish(kind); err != nil {
			return RemoteMessage{}, err
		}
	}
	resp, key, err := u.session.encryptedRawRequest(ctx, "POST", host, u.prefix+endpoint, params)
	var dial *net.OpError
	// A redirect can fail to connect after the original request succeeded.
	var reqErr *url.Error
	if errors.As(err, &dial) && dial.Op == "dial" && (!errors.As(err, &reqErr) || strings.SplitN(reqErr.URL, "?", 2)[0] == strings.TrimRight(host, "/")+u.prefix+endpoint) {
		return RemoteMessage{}, errUploadOffline
	}
	if err == nil {
		data, code, decodeErr := mediaEnvelope(resp.Body, key)
		if decodeErr == nil && code == 0 {
			if mid := firstString(data, "msgId"); validOpaqueID(mid) && mid != "0" && mid != "-1" {
				return RemoteMessage{ID: mid, ChatID: u.request.ConversationID, SenderID: account.UserID, TimestampUnixMillis: time.Now().UnixMilli()}, nil
			}
		}
		if decodeErr == nil && code != 0 && code != 1 && firstString(data, "msgId") == "" {
			if u.publish != nil && endpoint == "forward" {
				if err := u.publish(""); err != nil {
					return RemoteMessage{}, err
				}
			}
			return RemoteMessage{}, fmt.Errorf("%w (%d)", errMediaRejected, code)
		}
	}
	return RemoteMessage{}, bridgev2.WrapErrorInStatus(errors.New("zalo: media delivery unconfirmed")).
		WithStatus(event.MessageStatusFail).WithIsCertain(false).
		WithMessage("Zalo did not confirm delivery. Check the conversation before resending.")
}

func mediaEnvelope(body, key []byte) (map[string]any, int64, error) {
	var outer struct {
		Code *int64 `json:"error_code"`
		Data string `json:"data"`
	}
	if json.Unmarshal(body, &outer) != nil || outer.Code == nil || *outer.Code != 0 {
		return nil, 0, errors.New("zalo: invalid media response")
	}
	plain, err := zalolib.DecodeAES(key, outer.Data)
	var inner struct {
		Code *int64         `json:"error_code"`
		Data map[string]any `json:"data"`
	}
	if err != nil || !json.Valid([]byte(plain)) || decodeJSON([]byte(plain), &inner) != nil || inner.Code == nil {
		return nil, 0, errors.New("zalo: invalid media response payload")
	}
	return inner.Data, *inner.Code, nil
}

func (u *mediaUpload) postChunk(ctx context.Context, endpoint string, index, count int64, chunk []byte) (map[string]any, int64, error) {
	s := u.session
	params := map[string]any{
		"totalChunk": count, "fileName": u.request.FileName, "clientId": json.Number(u.request.ClientID),
		"totalSize": u.size, "imei": u.request.IMEI, "chunkId": index, u.destKey: u.dest,
	}
	if endpoint == "voice/upload" {
		params["fileType"] = "aac"
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, 0, err
	}
	s.mu.RLock()
	key := bytes.Clone(s.secret)
	cookie := s.cookies[SessionCookieName]
	s.mu.RUnlock()
	encrypted, err := zalolib.EncodeAES(key, string(raw))
	if err != nil {
		return nil, 0, err
	}
	query := url.Values{"zpw_ver": {transport.ZPWVer}, "zpw_type": {transport.ZPWType}, "type": {u.kind}, "params": {encrypted}}
	body := new(bytes.Buffer)
	w := multipart.NewWriter(body)
	part, err := w.CreateFormFile("chunkContent", u.request.FileName)
	if err != nil {
		return nil, 0, err
	}
	if _, err = part.Write(chunk); err != nil {
		return nil, 0, err
	}
	if err = w.Close(); err != nil {
		return nil, 0, err
	}
	headers := map[string]string{
		"Content-Type": w.FormDataContentType(), "Origin": "https://chat.zalo.me", "Referer": "https://chat.zalo.me/", "User-Agent": zaloUserAgent,
		"Cookie": SessionCookieName + "=" + cookie + "; _zlang=vi", SessionCookieName: cookie,
	}
	resp, err := s.do(ctx, netpolicy.Request{Method: "POST", URL: strings.TrimRight(u.host, "/") + u.prefix + endpoint + "?" + query.Encode(), Headers: headers, Body: body.Bytes()})
	if err != nil || resp.StatusCode == 408 || resp.StatusCode == 429 || resp.StatusCode >= 500 {
		return nil, 0, errUploadOffline
	}
	if resp.StatusCode != 200 {
		return nil, 0, errors.New("zalo: chunk upload failed")
	}
	data, code, err := mediaEnvelope(resp.Body, key)
	if err != nil {
		return nil, 0, err
	}
	if code != 0 && code != 1 {
		return nil, 0, fmt.Errorf("%w (code %d)", errChunkRejected, code)
	}
	if data == nil {
		return nil, 0, errors.New("zalo: missing chunk response")
	}
	return data, code, nil
}

// Subscribe before uploading. A completion may precede the HTTP response
// giving us the file ID. Limit retention to active uploads and drop unrelated
// controls on overflow; replaying the final chunk can recover a missed URL.
type mediaCompletions struct {
	mu        sync.Mutex
	listeners map[chan map[string]any]struct{}
}

func (m *mediaCompletions) listen() (<-chan map[string]any, func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := make(chan map[string]any, 16)
	if m.listeners == nil {
		m.listeners = make(map[chan map[string]any]struct{})
	}
	m.listeners[ch] = struct{}{}
	return ch, func() { m.mu.Lock(); delete(m.listeners, ch); m.mu.Unlock() }
}

func (s *liveSession) recordMediaControl(ctrl map[string]any) {
	content, _ := ctrl["content"].(map[string]any)
	kind := firstString(content, "act_type")
	if kind != "file_done" && kind != "voice_aac_success" && !(kind == "photo_success" && content["act"] == "photo") {
		return
	}
	d, _ := content["data"].(map[string]any)
	if raw, ok := content["data"].(string); ok && decodeJSON([]byte(raw), &d) != nil {
		return
	}
	item := map[string]any{"fileId": content["fileId"], "url": d["url"]}
	if kind == "voice_aac_success" {
		item = map[string]any{"fileId": content["fileId"], "amr": d["5"], "aac": d["6"]}
	}
	if kind == "photo_success" {
		item = map[string]any{"photoId": content["fileId"], "normalUrl": d["org"], "thumbUrl": d["thumb"], "hdUrl": d["hd"], "fileSize": d["fileSize"], "hdSize": d["hdSize"], "thumbSize": d["thumbSize"]}
	}
	s.uploads.mu.Lock()
	defer s.uploads.mu.Unlock()
	for ch := range s.uploads.listeners {
		select {
		case ch <- item:
		default:
		}
	}
}

// The PC client also sees fileUrl and oriUrl (ctdozlite/src/chat.rs,
// send_attachment_ext). Prefer a URL returned in the upload response.
func hasMediaURL(d map[string]any, photo bool) bool {
	if photo {
		return firstString(d, "normalUrl", "thumbUrl", "hdUrl", "oriUrl", "url") != ""
	}
	return firstString(d, "url", "fileUrl", "normalUrl") != ""
}

func (u *mediaUpload) waitForURL(ctx context.Context, controls <-chan map[string]any, endpoint, idField, id string, count int64, last []byte) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	delays := []time.Duration{30, 35, 40, 45, 50, 60}
	replay := time.NewTimer(delays[min(int(u.size/(30<<20)), len(delays)-1)] * time.Second)
	defer replay.Stop()
	for {
		var data map[string]any
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("zalo: waiting for media URL: %w", ctx.Err())
		case data = <-controls:
		case <-replay.C:
			// Only replay the last upload chunk. Never repeat the final send.
			var err error
			data, _, err = u.postChunk(ctx, endpoint, count, count, last)
			if err != nil {
				continue
			}
		}
		if firstString(data, idField) == id && hasMediaURL(data, idField == "photoId") {
			return data, nil
		}
	}
}
