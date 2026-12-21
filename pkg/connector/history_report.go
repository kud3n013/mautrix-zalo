// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// Bound the number of Matrix reads even when the phone contains years of
// history. Local mapping checks still cover every stored message.
const historySampleLimit = 25

// HistoryRepairReport checks stored phone messages without changing events,
// downloading attachments or joining rooms. A missing mapping is a candidate
// for investigation, not proof that a Matrix event is missing.
func (c *ZaloClient) HistoryRepairReport(ctx context.Context) (string, error) {
	if c == nil || c.history() == nil || c.login == nil || c.login.Bridge == nil || c.login.Bridge.DB == nil || c.login.Bridge.Bot == nil {
		return "", errors.New("history report is unavailable")
	}
	store, br := c.history(), c.login.Bridge
	latest, err := store.latestByChat(ctx, c.loginID())
	if err != nil {
		return "", err
	}
	var middle int
	var total, missingRooms, missingMappings, media, checked, placeholders, unknown int
	for _, chat := range slices.Sorted(maps.Keys(latest)) {
		key, err := c.portalKey(chat)
		if err != nil {
			return "", err
		}
		room, err := br.DB.Portal.GetByKey(ctx, key)
		if err != nil {
			return "", err
		}
		if room == nil || room.MXID == "" {
			missingRooms++
			continue
		}
		first, err := br.DB.Message.GetFirstPortalMessage(ctx, key)
		if err != nil {
			return "", err
		}
		last, err := br.DB.Message.GetLastPartAtOrBeforeTime(ctx, key, time.Now())
		if err != nil {
			return "", err
		}
		before, beforeID := int64(math.MaxInt64), ""
		for {
			rows, more, err := store.Older(ctx, c.loginID(), chat, before, beforeID, 250)
			if err != nil {
				return "", err
			}
			for _, row := range rows {
				total++
				id, err := MakeMessageID(key.ID, row.MsgID)
				if err != nil {
					unknown++
					continue
				}
				part, err := br.DB.Message.GetFirstPartByID(ctx, key.Receiver, id)
				if err != nil {
					return "", err
				}
				if part == nil {
					missingMappings++
					if first != nil && last != nil && row.Timestamp > first.Timestamp.UnixMilli() && row.Timestamp < last.Timestamp.UnixMilli() {
						middle++
					}
					continue
				}
				if part.Room != key || string(part.SenderID) != row.SenderID || part.HasFakeMXID() || part.MXID == "" {
					unknown++
					continue
				}
				if !zalolib.LiveKind(row.Kind).IsMedia() && row.Kind != "sticker" {
					continue
				}
				media++
				if checked >= historySampleLimit {
					continue
				}
				checked++
				evt, err := br.Bot.GetEvent(ctx, room.MXID, part.MXID)
				if err != nil || !historyOriginalMatches(room, part, evt) {
					unknown++
					continue
				}
				if historyPlaceholder(row, evt) {
					placeholders++
				}
			}
			if !more {
				break
			}
			before, beforeID = rows[0].Timestamp, rows[0].MsgID
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var queue string
	if s := c.connector.delivery; s != nil {
		var pending, queued, uncertain, accepted int
		err = s.db.QueryRow(ctx, `SELECT
		 (SELECT COUNT(*) FROM zalo_inbox WHERE login_id=$1 AND payload<>''),
		 (SELECT COUNT(*) FROM zalo_outbox WHERE login_id=$1 AND state='queued'),
		 (SELECT COUNT(*) FROM zalo_outbox WHERE login_id=$1 AND state='uncertain'),
		 (SELECT COUNT(*) FROM zalo_outbox WHERE login_id=$1 AND state='accepted')`, c.loginID()).Scan(&pending, &queued, &uncertain, &accepted)
		if err != nil {
			return "", err
		}
		queue = fmt.Sprintf(" Pending incoming messages %d. Outgoing messages include %d queued, %d unconfirmed and %d awaiting mapping.", pending, queued, uncertain, accepted)
	}
	return fmt.Sprintf("History check only. %d saved chats, %d without a room. In existing rooms, %d of %d saved messages lack a bridge mapping, including %d inside existing timelines. Found %d possible placeholders in a sample of %d of %d mapped attachments. %d records could not be verified. No changes made.%s",
		len(latest), missingRooms, missingMappings, total, middle, placeholders, checked, media, unknown, queue), nil
}

func historyOriginalMatches(room *database.Portal, part *database.Message, evt *event.Event) bool {
	return evt != nil && evt.ID == part.MXID && evt.RoomID == room.MXID && evt.Sender == part.SenderMXID &&
		part.SenderMXID != "" && part.EditCount == 0 && evt.Unsigned.RedactedBecause == nil &&
		evt.Unsigned.Relations.GetLatestEdit() == nil && evt.Mautrix.LastEditID == "" &&
		(evt.Type == event.EventMessage || evt.Type == event.EventSticker) &&
		evt.Content.AsMessage().NewContent == nil
}

// Old versions emitted a label followed by a Zalo link, or a failure notice.
func historyPlaceholder(row historyRow, evt *event.Event) bool {
	if evt.Type != event.EventMessage {
		return false
	}
	label := liveMediaLabels[zalolib.LiveKind(row.Kind)]
	if row.Kind == "sticker" {
		label = "Sticker"
	}
	msg := evt.Content.AsMessage()
	if label == "" || msg.File != nil || msg.URL != "" {
		return false
	}
	if msg.MsgType == event.MsgNotice {
		return (strings.HasPrefix(msg.Body, label) || (row.Kind == "sticker" && strings.HasPrefix(msg.Body, liveStickerLabel))) &&
			strings.Contains(msg.Body, " was not bridged:")
	}
	if msg.MsgType != event.MsgText {
		return false
	}
	if row.Kind == "sticker" && msg.Body == label {
		return true
	}
	idx := strings.LastIndexByte(msg.Body, '\n')
	return idx > 0 && strings.HasPrefix(msg.Body, label) && trustedAttachmentURL(msg.Body[idx+1:])
}
