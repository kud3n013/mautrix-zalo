// SPDX-License-Identifier: Apache-2.0
package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

func temporaryMediaError(err error) bool {
	var download *mediaDownloadError
	var status interface{ IsStatus(int) bool }
	var transport net.Error
	switch {
	case err == nil:
		return false
	case errors.As(err, &download):
		if download.status != 0 {
			return download.status == 408 || download.status == 429 || download.status >= 500 && download.status < 600
		}
		switch download.reason {
		case "network", "cancelled", downloadTimeout, downloadInterrupted:
			return true
		}
		return false
	case errors.As(err, &status):
		for _, code := range []int{408, 429, 500, 502, 503, 504} {
			if status.IsStatus(code) {
				return true
			}
		}
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.As(err, &transport)
}

// Track only transfer errors. Ordinary conversion notices (invalid formats,
// missing links, etc.) must still be delivered. A transient failure of the
// original photo must not permanently substitute a low-resolution preview.
type queuedTransfer struct {
	up      mediaUploader
	fetch   mediaFetcher
	pending error
}

func (q *queuedTransfer) download(ctx context.Context, link string) ([]byte, string, error) {
	if q.pending != nil {
		return nil, "", q.pending
	}
	data, mime, err := q.fetch(ctx, link)
	if temporaryMediaError(err) {
		q.pending = err
	}
	return data, mime, err
}

func (q *queuedTransfer) UploadMedia(ctx context.Context, room id.RoomID, data []byte, name, mime string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	uri, file, err := q.up.UploadMedia(ctx, room, data, name, mime)
	if temporaryMediaError(err) {
		q.pending = err
	}
	return uri, file, err
}

var errMediaDeferred = errors.New("zalo: attachment transfer deferred")

func (s *deliveryStore) convertQueuedMedia(ctx context.Context, login string, up mediaUploader, room id.RoomID, m zalolib.LiveMessage, fetch mediaFetcher) (*bridgev2.ConvertedMessage, error) {
	q := queuedTransfer{up: up, fetch: fetch}
	part := convertLivePart(ctx, &q, room, m, q.download)
	if q.pending == nil {
		return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{part}}, nil
	}
	// Ignoring conversion produces neither a Matrix notice nor a mapping.
	// The existing inbox lease still expires if shutdown interrupts this update.
	if err := s.deferMedia(ctx, login, m, time.Now().Unix()); err != nil && ctx.Err() == nil {
		zerolog.Ctx(ctx).Warn().Msg("Failed to extend Zalo media retry delay")
	}
	return nil, fmt.Errorf("%w: %w: %w", errMediaDeferred, bridgev2.ErrIgnoringRemoteEvent, q.pending)
}

// Keep the attempt count in the pending payload. Old rows start at zero,
// and clearing a mapped message also removes its retry state.
func (s *deliveryStore) deferMedia(ctx context.Context, login string, m zalolib.LiveMessage, now int64) error {
	var raw string
	var hold int64
	err := s.db.QueryRow(ctx, "SELECT payload,hold FROM zalo_inbox WHERE login_id=$1 AND chat=$2 AND mid=$3", login, m.ConversationID, m.ID()).Scan(&raw, &hold)
	if err != nil || raw == "" {
		return err
	}
	var item struct {
		zalolib.LiveMessage
		MediaAttempts int
	}
	if err = json.Unmarshal([]byte(raw), &item); err != nil {
		return err
	}
	delay := min(300, 15<<min(5, max(0, item.MediaAttempts)))
	if hold > 0 {
		delay = min(60, delay) // The rest of the chat is waiting.
	}
	item.MediaAttempts++
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, "UPDATE zalo_inbox SET retry=$4,payload=$5 WHERE login_id=$1 AND chat=$2 AND mid=$3 AND payload=$6", login, m.ConversationID, m.ID(), now+int64(delay), string(data), raw)
	return err
}

// A history import has no live inbox entry. Retry only the affected attachment,
// fetching fresh bytes each time because Matrix encryption mutates the buffer.
// Keep the notice available to forward imports, which have no retry cursor.
var errHistoryTransfer = errors.New("zalo: temporary attachment transfer failure")

// Cap extra sleep across a page so a large catch-up during an outage
// does not add ten seconds per attachment to the portal queue.
type historyPage struct {
	queued bool
	waited time.Duration
	// download is set when Zalo, not Matrix, failed the last transfer.
	download bool
	// down holds hosts a queued page could not reach (not a dropped transfer), so a run of
	// files on one broken server costs one set of timeouts instead of many.
	down map[string]error
}

const (
	// maxHistoryAttempts is how many page requests one recent attachment may
	// fail before the page is delivered with a notice in its place.
	maxHistoryAttempts = 3
	// Links older than this get no further page requests. The queue waits an
	// hour after a failure, so a chat full of old files would take days.
	historyRetryAge = 30 * 24 * time.Hour
)

// historyFailures counts failed downloads per stored message. Without a limit
// a link that always answers 502 hides every older message in its chat.
// repair-media can still replace the notice later. Counts reset on restart.
type historyFailures struct {
	mu    sync.Mutex
	count map[string]int
}

// An outage affects every link, so it never counts against one of them.
func (f *historyFailures) giveUp(ctx context.Context, row historyRow) bool {
	if !zaloReachable(ctx) {
		return false
	}
	if time.Since(time.UnixMilli(row.Timestamp)) > historyRetryAge {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.count == nil {
		f.count = make(map[string]int)
	}
	key := row.ChatID + "/" + row.MsgID
	f.count[key]++
	return f.count[key] >= maxHistoryAttempts
}

func (f *historyFailures) clear(row historyRow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.count, row.ChatID+"/"+row.MsgID)
}

func (p *historyPage) transfer(ctx context.Context, up mediaUploader, room id.RoomID, row historyRow, fetch mediaFetcher) (*bridgev2.ConvertedMessagePart, error) {
	kind := zalolib.LiveKind(row.Kind)
	if up == nil || fetch == nil || (!kind.IsMedia() && kind != zalolib.LiveKindSticker) {
		return convertHistoryRow(ctx, up, room, row, fetch), nil
	}
	host := mediaHost(row.MediaURL)
	if err := p.down[host]; err != nil {
		p.download = true
		part := convertHistoryRow(ctx, up, room, row, func(context.Context, string) ([]byte, string, error) { return nil, "", err })
		return part, errHistoryTransfer
	}
	var part *bridgev2.ConvertedMessagePart
	var unreachable error
	for _, delay := range [...]time.Duration{0, 2 * time.Second, 8 * time.Second} {
		if delay > 0 {
			if p.waited+delay > 20*time.Second {
				break
			}
			p.waited += delay
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		q := queuedTransfer{up: up, fetch: fetch}
		started := time.Now()
		part = convertHistoryRow(ctx, &q, room, row, q.download)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if q.pending == nil {
			return part, nil
		}
		var download *mediaDownloadError
		unreachable = nil
		if p.download = errors.As(q.pending, &download); p.download && p.queued && host != "" && (download.reason == downloadTimeout || download.reason == "network") {
			unreachable = download
		}
		// The page behind a slow link blocks the import of every other chat.
		if p.download && p.queued && slowMediaFailure(started, download.reason) {
			break
		}
	}
	if unreachable != nil {
		if p.down == nil {
			p.down = make(map[string]error)
		}
		p.down[host] = unreachable
	}
	return part, errHistoryTransfer
}

func mediaHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
