// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmime"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

var _ bridgev2.BackfillingNetworkAPIWithLimits = (*ZaloClient)(nil)

// GetBackfillMaxBatchCount lets backfill_queue.max_batches_override.dm (or
// .group or .group_dm for "g"-prefixed portals) control how much history the queue sends.
func (c *ZaloClient) GetBackfillMaxBatchCount(ctx context.Context, portal *bridgev2.Portal, task *database.BackfillTask) int {
	if c == nil || c.login == nil || c.login.Bridge == nil {
		return 0
	}
	if portal != nil && portal.Portal != nil && zalolib.IsGroupConversationID(string(portal.ID)) {
		return c.login.Bridge.Config.Backfill.Queue.GetOverride("group", "group_dm")
	}
	return c.login.Bridge.Config.Backfill.Queue.GetOverride("dm")
}

// FetchMessages serves history from two sources: messages imported from the
// phone (stored locally, paginated in both directions) and, for forward
// requests, the recent messages the server still returns.
func (c *ZaloClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	if c == nil || c.session == nil {
		return nil, ErrNotImplemented
	}
	if params.Portal == nil || params.Portal.Portal == nil || params.Portal.ID == "" {
		return nil, fmt.Errorf("zalo: backfill is missing a portal id")
	}
	if params.ThreadRoot != "" {
		return &bridgev2.FetchMessagesResponse{Forward: params.Forward}, nil
	}
	limit := params.Count
	if limit <= 0 {
		limit = 20
	}
	chatID := string(params.Portal.ID)
	store := c.history()
	loginID := c.loginID()
	if !params.Forward {
		return c.fetchOlder(ctx, store, loginID, chatID, params, limit)
	}

	var anchorTS int64
	if params.AnchorMessage != nil {
		anchorTS = params.AnchorMessage.Timestamp.UnixMilli()
		if _, live := c.session.(liveEventPoller); live && store != nil && c.canQueue() && params.Portal.Receiver == c.login.ID {
			return c.fetchCatchup(ctx, store, params.Portal, anchorTS, limit)
		}
	}
	byID := make(map[string]*bridgev2.BackfillMessage)
	if store != nil {
		// Include siblings at the anchor millisecond. IDs, not timestamps,
		// distinguish messages sent in the same burst.
		rows, err := store.Newer(ctx, loginID, chatID, anchorTS-1, limit+1)
		if err != nil {
			return nil, err
		}
		if params.AnchorMessage != nil {
			if room, id, err := ParseMessageID(params.AnchorMessage.ID); err == nil && string(room) == chatID {
				rows = slices.DeleteFunc(rows, func(row historyRow) bool { return row.MsgID == id })
			}
		}
		if len(rows) > limit {
			rows = rows[len(rows)-limit:]
		}
		page := &historyPage{}
		var stored []*bridgev2.BackfillMessage
		c.loadHistorySenders(ctx, rows)
		for i := range rows {
			msg, err := c.historyBackfillMessage(ctx, params.Portal, rows[i], page)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).Str("message_id", rows[i].MsgID).Msg("Skipping malformed phone history message")
				continue
			}
			if msg != nil {
				stored = append(stored, msg)
			}
		}
		if stored, err = store.keepStored(ctx, loginID, stored); err != nil {
			return nil, err
		}
		for _, msg := range stored {
			byID[string(msg.ID)] = msg
		}
	}
	// Live sessions already consume the account-wide stream. ListMessages
	// uses a single DM-only snapshot across the account. Issuing that request
	// for every room would both rate-limit sync and lose rich content.
	var recent []RemoteMessage
	var err error
	if _, live := c.session.(liveEventPoller); !live {
		recent, err = c.session.ListMessages(ctx, chatID, limit)
	}
	if err != nil {
		if len(byID) == 0 {
			return nil, err
		}
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to fetch recent Zalo messages; using phone history only")
	}
	for _, msg := range recent {
		if msg.ChatID != chatID || msg.TimestampUnixMillis < anchorTS {
			continue
		}
		backfill, err := c.backfillMessage(params.Portal.ID, msg)
		if err != nil {
			return nil, err
		}
		if params.AnchorMessage != nil && params.AnchorMessage.ID == backfill.ID {
			continue
		}
		if _, ok := byID[string(backfill.ID)]; !ok {
			byID[string(backfill.ID)] = backfill
		}
	}
	converted := sortedBackfill(byID)
	if len(converted) > limit {
		converted = converted[len(converted)-limit:]
	}
	resp := &bridgev2.FetchMessagesResponse{
		Messages:                converted,
		Forward:                 true,
		AggressiveDeduplication: true,
		MarkRead:                params.AnchorMessage == nil,
		// Seed the backward queue from the oldest phone message returned.
		UpdateBackfillTask: params.AnchorMessage == nil,
	}
	if params.AnchorMessage == nil && store != nil && len(converted) > 0 {
		first := converted[0]
		firstID := ""
		if _, id, err := ParseMessageID(first.ID); err == nil {
			firstID = id
		}
		resp.Cursor = networkid.PaginationCursor(historyCursor(first.Timestamp.UnixMilli(), firstID))
		resp.HasMore = store.HasOlder(ctx, loginID, chatID, first.Timestamp.UnixMilli(), firstID)
	}
	return resp, nil
}

func (c *ZaloClient) fetchCatchup(ctx context.Context, store *historyStore, portal *bridgev2.Portal, anchorTS int64, limit int) (*bridgev2.FetchMessagesResponse, error) {
	key := portal.PortalKey
	rows, more, err := store.catchup(ctx, string(c.login.Bridge.ID), c.loginID(), string(key.ID), anchorTS, limit)
	if err != nil {
		return nil, err
	}
	resp := &bridgev2.FetchMessagesResponse{Forward: true, AggressiveDeduplication: true}
	page := &historyPage{}
	c.loadHistorySenders(ctx, rows)
	for _, row := range rows {
		msg, err := c.historyBackfillMessage(ctx, portal, row, page)
		if err != nil {
			return nil, fmt.Errorf("convert phone catch-up: %w", err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if msg != nil {
			resp.Messages = append(resp.Messages, msg)
		}
	}
	if resp.Messages, err = store.keepStored(ctx, c.loginID(), resp.Messages); err != nil {
		return nil, err
	}
	if more && len(resp.Messages) > 0 {
		// bridgev2 ignores HasMore for forward requests. It can also invoke
		// CompleteCallback on a deduplicated batch. Require durable progress
		// before requesting another page through the same portal queue.
		last := resp.Messages[len(resp.Messages)-1].ID
		resp.CompleteCallback = func() {
			part, err := c.login.Bridge.DB.Message.GetFirstPartByID(ctx, key.Receiver, last)
			if err != nil || part == nil || part.Room != key || part.MXID == "" || part.HasFakeMXID() {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Stopping phone catch-up without a confirmed page boundary")
				return
			}
			go c.login.QueueRemoteEvent(&simplevent.ChatResync{
				EventMeta:              simplevent.EventMeta{Type: bridgev2.RemoteEventChatResync, PortalKey: key},
				CheckNeedsBackfillFunc: func(context.Context, *database.Message) (bool, error) { return true, nil },
			})
		}
	}
	return resp, nil
}

func (c *ZaloClient) fetchOlder(ctx context.Context, store *historyStore, loginID, chatID string, params bridgev2.FetchMessagesParams, limit int) (*bridgev2.FetchMessagesResponse, error) {
	if store == nil {
		return &bridgev2.FetchMessagesResponse{Forward: false}, nil
	}
	beforeTS, beforeID, ok := parseHistoryCursor(string(params.Cursor))
	if !ok {
		beforeTS, beforeID = math.MaxInt64, ""
		if params.AnchorMessage != nil {
			beforeTS = params.AnchorMessage.Timestamp.UnixMilli()
			if _, id, err := ParseMessageID(params.AnchorMessage.ID); err == nil {
				beforeID = id
			}
		}
		// Without an anchor the queue got to an empty room before the forward
		// backfill. An empty answer would close the task for good, and the
		// forward backfill cannot reopen it, so start from the newest message.
		// The forward backfill then drops what this page already sent.
	}
	rows, more, err := store.Older(ctx, loginID, chatID, beforeTS, beforeID, limit)
	if err != nil {
		return nil, err
	}
	converted := make([]*bridgev2.BackfillMessage, 0, len(rows))
	page := &historyPage{queued: params.Task != nil}
	c.loadHistorySenders(ctx, rows)
	// Work backwards from the cursor. Only commit the contiguous newer
	// suffix if a queued transfer fails, leaving the failed row on the next page.
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		msg, err := c.historyBackfillMessage(ctx, params.Portal, row, page)
		if errors.Is(err, errHistoryTransfer) {
			if len(converted) == 0 {
				return nil, err
			}
			rows = rows[i+1:]
			more = true
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Str("message_id", row.MsgID).Msg("Skipping malformed phone history message")
			continue
		}
		if msg != nil {
			converted = append(converted, msg)
		}
	}
	if converted, err = store.keepStored(ctx, loginID, converted); err != nil {
		return nil, err
	}
	slices.Reverse(converted)
	resp := &bridgev2.FetchMessagesResponse{Messages: converted, HasMore: more, Forward: false, AggressiveDeduplication: true}
	// Like the first forward page, history in an empty room is not unread.
	resp.MarkRead = params.AnchorMessage == nil && params.Cursor == ""
	if len(rows) > 0 {
		resp.Cursor = networkid.PaginationCursor(historyCursor(rows[0].Timestamp, rows[0].MsgID))
	}
	return resp, nil
}

func sortedBackfill(byID map[string]*bridgev2.BackfillMessage) []*bridgev2.BackfillMessage {
	out := make([]*bridgev2.BackfillMessage, 0, len(byID))
	for _, msg := range byID {
		out = append(out, msg)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Timestamp.Equal(out[j].Timestamp) {
			return out[i].Timestamp.Before(out[j].Timestamp)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (c *ZaloClient) backfillMessage(chatID networkid.PortalID, msg RemoteMessage) (*bridgev2.BackfillMessage, error) {
	if msg.ID == "" || msg.TimestampUnixMillis == 0 {
		return nil, fmt.Errorf("zalo: history message is missing an id or timestamp")
	}
	messageID, err := MakeMessageID(chatID, msg.ID)
	if err != nil {
		return nil, err
	}
	sender, err := c.eventSender(msg.SenderID)
	if err != nil {
		return nil, err
	}
	part, err := convertRemoteMessage(msg)
	if err != nil {
		return nil, err
	}
	sentAt := unixMillis(msg.TimestampUnixMillis)
	return &bridgev2.BackfillMessage{
		ConvertedMessage: &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{part}},
		Sender:           sender,
		ID:               messageID,
		Timestamp:        sentAt,
		StreamOrder:      sentAt.UnixMilli(),
	}, nil
}

func (c *ZaloClient) historyBackfillMessage(ctx context.Context, portal *bridgev2.Portal, row historyRow, page *historyPage) (*bridgev2.BackfillMessage, error) {
	if row.MsgID == "" || row.Timestamp <= 0 {
		return nil, fmt.Errorf("zalo: phone history message is missing an id or timestamp")
	}
	messageID, err := MakeMessageID(networkid.PortalID(row.ChatID), row.MsgID)
	if err != nil {
		return nil, err
	}
	senderID := row.SenderID
	if row.FromSelf && c.remoteUserID != "" {
		senderID = string(c.remoteUserID)
	}
	sender, err := c.eventSender(senderID)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var up mediaUploader
	if c.login != nil && c.login.Bridge != nil && portalRoomID(portal) != "" {
		// Use the bot to upload to hungryserv. Passing the destination room
		// makes bridgev2 encrypt the attachment when needed.
		up = c.login.Bridge.Bot
	}
	// A phone import can overlap live recovery. Leave delivery to the inbox
	// so a history placeholder cannot consume a pending attachment's ID.
	kind := zalolib.LiveKind(row.Kind)
	if (kind.IsMedia() || kind == zalolib.LiveKindSticker) && c.connector != nil && c.connector.delivery != nil {
		var pending bool
		err := c.connector.delivery.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM zalo_inbox WHERE login_id=$1 AND chat=$2 AND mid=$3 AND payload<>'')", c.loginID(), row.ChatID, row.MsgID).Scan(&pending)
		if err != nil || pending {
			return nil, err
		}
	}
	part, err := page.transfer(ctx, up, portalRoomID(portal), row, c.mediaFetch(row.StickerCatID, row.StickerID))
	if err != nil && (!errors.Is(err, errHistoryTransfer) || page.queued && !(page.download && c.historyFailures.giveUp(ctx, row))) {
		return nil, err
	}
	c.historyFailures.clear(row)
	sentAt := unixMillis(row.Timestamp)
	converted := &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{part}}
	// Links only: imported messages must not notify anyone. The empty list says
	// so to clients that would otherwise look for names in the text.
	if users, all := c.renderMentions(part.Content, kind, decodeMentions(row.Mentions)); len(users) > 0 || all {
		part.Content.Mentions = &event.Mentions{}
	}
	if err = c.linkHistoryQuote(ctx, row, converted); err != nil {
		return nil, err
	}
	return &bridgev2.BackfillMessage{
		ConvertedMessage: converted,
		Sender:           sender,
		ID:               messageID,
		Timestamp:        sentAt,
		StreamOrder:      sentAt.UnixMilli(),
	}, nil
}

// Render attachments through the same trusted download/upload path as live
// messages. A signed CDN URL must never become the body of a media event.
func convertHistoryRow(ctx context.Context, up mediaUploader, roomID id.RoomID, row historyRow, fetch mediaFetcher) *bridgev2.ConvertedMessagePart {
	kind := zalolib.LiveKind(row.Kind)
	if kind.IsMedia() || kind == zalolib.LiveKindSticker {
		msg := zalolib.LiveMessage{Kind: kind, MsgID: row.MsgID, ConversationID: row.ChatID}
		if kind == zalolib.LiveKindSticker {
			msg.Sticker = &zalolib.LiveSticker{CatID: row.StickerCatID, ID: row.StickerID}
		} else {
			media := &zalolib.LiveMedia{URL: strings.TrimSpace(row.MediaURL), ThumbURL: strings.TrimSpace(row.ThumbURL), Title: row.Text}
			if kind == zalolib.LiveKindFile {
				media.Title = row.FileName
				media.FileExt = path.Ext(row.FileName)
			}
			msg.Media = media
		}
		part := convertLivePart(ctx, up, roomID, msg, fetch)
		if part.Content.MsgType == event.MsgNotice {
			part.Content.Body = historyNoticeBody(part.Content.Body, row)
		}
		return part
	}
	content := &event.MessageEventContent{MsgType: event.MsgText}
	text := strings.TrimSpace(row.Text)
	link := strings.TrimSpace(row.MediaURL)
	label := ""
	switch row.Kind {
	case "text":
		content.Body = row.Text
	case "link":
		label = "🔗"
	case "location":
		label = "📍 Location"
	case "poll":
		label = "📊 Poll"
	case "call", "system":
		content.MsgType = event.MsgNotice
		content.Body = text
	default:
		content.MsgType = event.MsgNotice
		content.Body = "Unsupported Zalo message: " + text
	}
	if content.Body == "" {
		var parts []string
		if label != "" {
			parts = append(parts, label)
		}
		if text != "" && text != label {
			parts = append(parts, text)
		}
		head := strings.Join(parts, ": ")
		if link != "" {
			if head != "" {
				head += "\n"
			}
			head += link
		}
		if head == "" {
			head = "Empty Zalo message"
			content.MsgType = event.MsgNotice
		}
		content.Body = head
	}
	return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: content}
}

func historyNoticeBody(body string, row historyRow) string {
	if name := strings.TrimSpace(row.FileName); name != "" && !strings.Contains(name, "://") {
		body += "\n" + name
	}
	if caption := strings.TrimSpace(row.Text); caption != "" && caption != row.FileName && !strings.Contains(caption, "://") {
		body += "\n" + caption
	}
	return body
}

// trustedZaloDomains mirrors the netpolicy AllowZalo host list.
var trustedZaloDomains = []string{"zalo.me", "zaloapp.com", "zdn.vn", "zadn.vn"}

// trustedAttachmentURL reports whether raw is an https URL on port 443 of a
// Zalo-owned host, without userinfo.
func trustedAttachmentURL(raw string) bool {
	return trustedZaloURL(raw, true)
}

func trustedZaloHTTPS(raw string) bool {
	return trustedZaloURL(raw, false)
}

func trustedZaloURL(raw string, allowFiles bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if allowFiles && netpolicy.IsZaloFileHost(u.Hostname()) {
		return true
	}
	for _, domain := range trustedZaloDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// stickerImageURL returns the static image URL the maintained reference
// client (ctdozlite chat.rs sticker_image_url, mirroring the desktop bundle)
// draws for a received sticker: the built-in set (catId 0, ids 1..30) is a
// stc-chat thumbnail, every other sticker id is the webpc rendition. No RPC
// is made. ok is false when the ids cannot name a sticker.
func stickerImageURL(catID, id int64) (string, bool) {
	if id <= 0 || catID < 0 {
		return "", false
	}
	sid := strconv.FormatInt(id, 10)
	if catID == 0 && id <= 30 {
		return "https://stc-chat.zdn.vn/images/stickers/default/thumb/" + sid + ".png", true
	}
	return "https://api.zaloapp.com/api/emoticon/sticker/webpc?eid=" + sid + "&size=130", true
}

func convertRemoteMessage(msg RemoteMessage) (*bridgev2.ConvertedMessagePart, error) {
	if msg.UnsupportedReason != "" {
		return &bridgev2.ConvertedMessagePart{
			Type: event.EventMessage,
			Content: &event.MessageEventContent{
				MsgType: event.MsgNotice,
				Body:    "Unsupported Zalo message: " + msg.UnsupportedReason,
			},
		}, nil
	}
	if msg.Text == "" {
		return nil, fmt.Errorf("zalo: history message %s has no text and no unsupported reason", msg.ID)
	}
	return &bridgev2.ConvertedMessagePart{
		Type: event.EventMessage,
		Content: &event.MessageEventContent{
			MsgType: event.MsgText,
			Body:    msg.Text,
		},
	}, nil
}

// mediaUploader is the part of bridgev2.MatrixAPI that live media needs.
type mediaUploader interface {
	UploadMedia(ctx context.Context, roomID id.RoomID, data []byte, fileName, mimeType string) (id.ContentURIString, *event.EncryptedFileInfo, error)
}

// ASIntent returns mutually exclusive media references. For encrypted rooms
// the MXC and the decryption metadata must stay together in file.
func uploadAttachment(ctx context.Context, up mediaUploader, roomID id.RoomID, data []byte, name, mimeType string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	uri, file, err := up.UploadMedia(ctx, roomID, data, name, mimeType)
	if err != nil {
		return "", nil, err
	}
	if file != nil && file.URL != "" {
		return "", file, nil
	}
	if file == nil && uri != "" {
		return uri, nil, nil
	}
	return "", nil, errors.New("Matrix upload returned no usable media reference")
}

// mediaFetcher downloads one Zalo media URL and returns the bytes and the
// server's content type (may be empty).
type mediaFetcher func(ctx context.Context, rawURL string) ([]byte, string, error)

// maxLiveMediaBytes caps one downloaded attachment.
const maxLiveMediaBytes = 100 << 20

var errLiveMediaTooLarge = errors.New("zalo: media is larger than the bridge limit")

// liveMediaFetch downloads through netpolicy: HTTPS on port 443 to
// Zalo-owned hosts only, dialed over IPv4. Errors never include the URL,
// because media links carry signed parameters.
var liveMediaFetch mediaFetcher = func(ctx context.Context, rawURL string) ([]byte, string, error) {
	policy := netpolicy.Policy{AllowZalo: true, AllowZaloFiles: true, Timeout: 2 * time.Minute, MaxBodyBytes: maxLiveMediaBytes + 1}
	resp, err := fetchMediaWithRetry(ctx, rawURL, policy.Do)
	if netpolicy.HostNotFound(err) && zaloReachable(ctx) {
		// Ask again after proving the network works, so an answer from a
		// resolver that was still coming up cannot discard an attachment.
		if resp, err = policy.Do(ctx, netpolicy.Request{Method: "GET", URL: rawURL}); netpolicy.HostNotFound(err) {
			return nil, "", &mediaDownloadError{reason: downloadHostGone}
		}
	}
	if err != nil {
		return nil, "", &mediaDownloadError{reason: downloadFailureReason(err)}
	}
	if resp.StatusCode != 200 {
		return nil, "", &mediaDownloadError{status: resp.StatusCode, reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	if len(resp.Body) > maxLiveMediaBytes {
		return nil, "", errLiveMediaTooLarge
	}
	contentType := ""
	for key, values := range resp.Headers {
		if strings.EqualFold(key, "Content-Type") && len(values) > 0 {
			contentType = values[0]
		}
	}
	return resp.Body, contentType, nil
}

// Never log the underlying request, redirect targets or signed path.
type mediaDownloadError struct {
	reason string
	status int
}

const (
	downloadTimeout     = "timeout"
	downloadInterrupted = "interrupted"
	// Zalo retires numbered CDN hosts. Their links can never work again.
	downloadHostGone = "host no longer exists"
)

// zaloReachable is replaced in tests, which must not dial.
var zaloReachable = netpolicy.Policy{AllowZalo: true}.Reachable

func (e *mediaDownloadError) Error() string { return "zalo: media download: " + e.reason }

func downloadFailureReason(err error) string {
	var netErr net.Error
	var download *mediaDownloadError
	switch {
	case errors.As(err, &download):
		return download.reason
	case errors.Is(err, errLiveMediaTooLarge):
		return "size limit"
	case errors.Is(err, netpolicy.ErrURLRejected) || errors.Is(err, netpolicy.ErrDisabled):
		return "policy"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.As(err, &netErr) && netErr.Timeout():
		return downloadTimeout
	case errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET):
		return downloadInterrupted
	default:
		return "network"
	}
}

// slowMediaAnswer separates a brief failure from a server that spends a long
// time on a file it cannot deliver. Zalo takes about 37 seconds to answer 502
// for some old photos, and asking again only repeats the wait.
const slowMediaAnswer = 10 * time.Second

// A dropped transfer may be a large file that was arriving, so it never counts.
func slowMediaFailure(started time.Time, reason string) bool {
	return reason != downloadInterrupted && time.Since(started) > slowMediaAnswer
}

// Only downloads are idempotent here. Retry once for short-lived network
// failures, never for a rejected URL, expired link, or cancelled job.
func fetchMediaWithRetry(ctx context.Context, rawURL string, do liveDoFunc) (netpolicy.Response, error) {
	req := netpolicy.Request{Method: "GET", URL: rawURL}
	started := time.Now()
	resp, err := do(ctx, req)
	reason := downloadFailureReason(err)
	if slowMediaFailure(started, reason) {
		return resp, err
	}
	if !(reason == downloadTimeout || reason == downloadInterrupted || resp.StatusCode == 408 || resp.StatusCode == 500 ||
		resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504) {
		return resp, err
	}
	select {
	case <-ctx.Done():
		return netpolicy.Response{}, ctx.Err()
	case <-time.After(500 * time.Millisecond):
		return do(ctx, req)
	}
}

func portalRoomID(portal *bridgev2.Portal) id.RoomID {
	if portal == nil || portal.Portal == nil {
		return ""
	}
	return portal.MXID
}

// liveMediaLabels are only used in notices when a file cannot be bridged.
var liveMediaLabels = map[zalolib.LiveKind]string{
	zalolib.LiveKindPhoto:  "📷 Photo",
	zalolib.LiveKindDoodle: "🖌️ Drawing",
	zalolib.LiveKindGIF:    "🎞️ GIF",
	zalolib.LiveKindVideo:  "🎬 Video",
	zalolib.LiveKindVoice:  "🎤 Voice message",
	zalolib.LiveKindFile:   "📎 File",
}

func noticePart(body string) *bridgev2.ConvertedMessagePart {
	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: &event.MessageEventContent{MsgType: event.MsgNotice, Body: body},
	}
}

// convertLivePart renders one live wire message. Media is downloaded and
// uploaded as a real Matrix file; when that fails the result is a notice
// that names the media kind, never a text line with the URL.
func convertLivePart(ctx context.Context, up mediaUploader, roomID id.RoomID, msg zalolib.LiveMessage, fetch mediaFetcher) *bridgev2.ConvertedMessagePart {
	switch msg.Kind {
	case zalolib.LiveKindText, zalolib.LiveKindLink:
		return &bridgev2.ConvertedMessagePart{
			Type:    event.EventMessage,
			Content: &event.MessageEventContent{MsgType: event.MsgText, Body: msg.Text},
		}
	case zalolib.LiveKindFriendRequest:
		return noticePart(friendRequestText(msg.Notice))
	case zalolib.LiveKindCall:
		return noticePart(callNoticeText(msg.Notice))
	case zalolib.LiveKindSticker:
		return convertLiveSticker(ctx, up, roomID, msg, fetch)
	case zalolib.LiveKindPoll:
		return noticePart(pollText(msg.Poll))
	case zalolib.LiveKindLocation:
		if msg.Location != nil {
			return locationPart(msg.Location)
		}
	}
	if msg.Kind.IsMedia() {
		return convertLiveMedia(ctx, up, roomID, msg, fetch)
	}
	reason := msg.Unsupported
	if reason == "" {
		reason = "message type " + msg.WireType
	}
	return noticePart("Unsupported Zalo message: " + reason)
}

func friendRequestText(n *zalolib.LiveNotice) string {
	body := "👤 Friend request"
	if n == nil {
		return body
	}
	if name := strings.TrimSpace(n.Title); name != "" {
		body += " from " + name
	}
	if n.Params != "" {
		body += " (Zalo user " + n.Params + ")"
	}
	if desc := strings.TrimSpace(n.Description); desc != "" {
		body += ": " + desc
	}
	return body
}

func callNoticeText(n *zalolib.LiveNotice) string {
	if n == nil {
		return "📞 Call"
	}
	call := "call"
	if n.CallType != "" {
		call = n.CallType + " call"
	}
	var body string
	switch n.Action {
	case zalolib.ActionMissCall:
		switch {
		case n.CallOutgoing:
			body = "📞 Outgoing " + call + ", not answered"
		case n.CallDeclined:
			body = "📞 Declined " + call
		default:
			body = "📞 Missed " + call
		}
	case zalolib.ActionCalling:
		body = "📞 Outgoing " + call
	case zalolib.ActionReceiveCall:
		body = "📞 Incoming " + call
	default:
		body = "📞 " + strings.ToUpper(call[:1]) + call[1:]
	}
	if n.DurationSeconds != nil && *n.DurationSeconds >= 0.5 {
		secs := int64(*n.DurationSeconds + 0.5)
		body += fmt.Sprintf(" (%d:%02d)", secs/60, secs%60)
	}
	return body
}

func convertLiveMedia(ctx context.Context, up mediaUploader, roomID id.RoomID, msg zalolib.LiveMessage, fetch mediaFetcher) *bridgev2.ConvertedMessagePart {
	label := liveMediaLabels[msg.Kind]
	noLink := noticePart(label + " was not bridged: Zalo sent no download link")
	if msg.Media == nil {
		return noLink
	}
	media := *msg.Media
	msg.Media = &media
	if !trustedAttachmentURL(media.URL) {
		media.URL = ""
	}
	// Only a photo's own preview can stand in for expired or absent media.
	// An unrelated preview must never be sent as a video, file, or voice note.
	canPreview := (msg.Kind == zalolib.LiveKindPhoto || msg.Kind == zalolib.LiveKindDoodle) &&
		trustedZaloHTTPS(media.ThumbURL) && media.URL != media.ThumbURL
	if media.URL == "" && !canPreview {
		return noLink
	}
	if up == nil || fetch == nil {
		return noticePart(label + " was not bridged: media upload is unavailable")
	}
	var data []byte
	var contentType string
	var err error
	if media.URL != "" {
		data, contentType, err = fetch(ctx, media.URL)
	}
	if canPreview && ctx.Err() == nil && (err != nil || len(data) == 0 || !strings.HasPrefix(liveMediaMIME(msg, contentType, data), "image/")) {
		media.URL = media.ThumbURL
		data, contentType, err = fetch(ctx, media.URL)
		if err == nil && !strings.HasPrefix(liveMediaMIME(msg, contentType, data), "image/") {
			return noLink
		}
	}
	mimeType := liveMediaMIME(msg, contentType, data)
	if err != nil || len(data) == 0 || !mediaTypeMatches(msg.Kind, mimeType) {
		reason := "unexpected media type"
		if err != nil {
			reason = downloadFailureReason(err)
		} else if len(data) == 0 {
			reason = "empty"
		}
		zerolog.Ctx(ctx).Warn().Str("wire_type", msg.WireType).Str("reason", reason).Msg("Failed to download Zalo media")
		return noticePart(label + " was not bridged: download from Zalo failed")
	}
	// Encryption may overwrite data during upload. Inspect the plaintext first.
	info := &event.FileInfo{MimeType: mimeType, Size: len(data)}
	if strings.HasPrefix(mimeType, "image/") {
		info.Width, info.Height = imageDimensions(data)
	}
	fileName := liveMediaFileName(msg, mimeType)
	mxc, file, err := uploadAttachment(ctx, up, roomID, data, fileName, mimeType)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Str("wire_type", msg.WireType).Msg("Failed to upload Zalo media to Matrix")
		return noticePart(label + " was not bridged: Matrix upload failed")
	}
	content := &event.MessageEventContent{
		MsgType:  liveMediaMsgType(msg.Kind, mimeType),
		Body:     fileName,
		FileName: fileName,
		Info:     info,
	}
	content.URL, content.File = mxc, file
	if msg.Kind == zalolib.LiveKindVoice {
		content.MSC1767Audio = &event.MSC1767Audio{}
		content.MSC3245Voice = &event.MSC3245Voice{}
	}
	if caption := liveMediaCaption(msg); caption != "" {
		content.Body = caption
	}
	return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: content}
}

func mediaTypeMatches(kind zalolib.LiveKind, mimeType string) bool {
	switch kind {
	case zalolib.LiveKindPhoto, zalolib.LiveKindDoodle:
		return strings.HasPrefix(mimeType, "image/")
	case zalolib.LiveKindGIF:
		return strings.HasPrefix(mimeType, "image/") || strings.HasPrefix(mimeType, "video/")
	case zalolib.LiveKindVideo:
		return strings.HasPrefix(mimeType, "video/")
	case zalolib.LiveKindVoice:
		return strings.HasPrefix(mimeType, "audio/") || mimeType == "video/mp4"
	default:
		return true
	}
}

func liveMediaMsgType(kind zalolib.LiveKind, mimeType string) event.MessageType {
	switch kind {
	case zalolib.LiveKindPhoto, zalolib.LiveKindDoodle:
		return event.MsgImage
	case zalolib.LiveKindGIF:
		if strings.HasPrefix(mimeType, "video/") {
			return event.MsgVideo
		}
		return event.MsgImage
	case zalolib.LiveKindVideo:
		return event.MsgVideo
	case zalolib.LiveKindFile:
		if strings.HasPrefix(mimeType, "audio/") {
			return event.MsgAudio
		}
		return event.MsgFile
	case zalolib.LiveKindVoice:
		return event.MsgAudio
	default:
		return event.MsgFile
	}
}

var liveDefaultMIME = map[zalolib.LiveKind]string{
	zalolib.LiveKindPhoto:  "image/jpeg",
	zalolib.LiveKindDoodle: "image/png",
	zalolib.LiveKindGIF:    "image/gif",
	zalolib.LiveKindVideo:  "video/mp4",
	zalolib.LiveKindVoice:  "audio/mp4",
	zalolib.LiveKindFile:   "application/octet-stream",
}

// Zalo may label a JPEG image/jpg or return generic binary data. Inspect
// photos before choosing the filename, then fall back to CDN metadata.
func liveMediaMIME(msg zalolib.LiveMessage, contentType string, data []byte) string {
	if msg.Kind == zalolib.LiveKindPhoto || msg.Kind == zalolib.LiveKindDoodle {
		if detected := sniffImageMIME(data); detected != "application/octet-stream" {
			return detected
		}
	}
	if mediaType, _, err := mime.ParseMediaType(contentType); err == nil && mediaType != "" && mediaType != "application/octet-stream" {
		if mediaType == "image/jpg" {
			return "image/jpeg"
		}
		return mediaType
	}
	ext := ""
	if msg.Media != nil {
		if msg.Media.FileExt != "" {
			ext = "." + strings.TrimPrefix(strings.ToLower(msg.Media.FileExt), ".")
		} else if msg.Kind == zalolib.LiveKindFile {
			ext = strings.ToLower(path.Ext(strings.TrimSpace(msg.Media.Title)))
		}
		if u, err := url.Parse(msg.Media.URL); ext == "" && err == nil {
			ext = strings.ToLower(path.Ext(u.Path))
		}
	}
	if ext != "" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			if mediaType, _, err := mime.ParseMediaType(byExt); err == nil {
				return mediaType
			}
		}
	}
	return liveDefaultMIME[msg.Kind]
}

func liveMediaFileName(msg zalolib.LiveMessage, mimeType string) string {
	if msg.Kind == zalolib.LiveKindFile && msg.Media != nil {
		if name := strings.TrimSpace(msg.Media.Title); name != "" && !strings.ContainsAny(name, "/\\") {
			return name
		}
	}
	ext := exmime.ExtensionFromMimetype(mimeType)
	return string(msg.Kind) + "-" + sanitizeFilePart(msg.ID()) + ext
}

func sanitizeFilePart(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return strconv.Itoa(0)
	}
	return b.String()
}

// liveMediaCaption returns a caption for photo/video/gif when the content
// object's title is human text rather than a link.
func liveMediaCaption(msg zalolib.LiveMessage) string {
	if msg.Media == nil {
		return ""
	}
	switch msg.Kind {
	case zalolib.LiveKindPhoto, zalolib.LiveKindVideo, zalolib.LiveKindGIF:
	default:
		return ""
	}
	title := strings.TrimSpace(msg.Media.Title)
	if title == "" || strings.Contains(title, "://") {
		return ""
	}
	return title
}
