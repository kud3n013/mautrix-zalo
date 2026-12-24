// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

const (
	// maxSeenMessages is the web client's limit for one request.
	maxSeenMessages    = 50
	readReceiptTimeout = 15 * time.Second
)

// seenFinalCodes are the errors that the web client does not retry.
var seenFinalCodes = []int64{114, -69}

type seenSender interface {
	sendSeen(ctx context.Context, chatID string, items []*zalolib.SeenItem) error
}

func (c *ZaloClient) sendsReadReceipts() bool {
	return c != nil && c.connector != nil && c.connector.Config.SendReadReceipts
}

// HandleMatrixReadReceipt does nothing unless the chat's own choice, the general
// one or send_read_receipts shows it. After an error bridgev2 keeps the old read
// position, so the next receipt covers the same messages again.
func (c *ZaloClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	var rule seenRule
	hidden := false
	if msg != nil && msg.Portal != nil && msg.Portal.Portal != nil {
		var err error
		if rule, err = c.seenRule(ctx, string(msg.Portal.ID)); err != nil {
			return fmt.Errorf("zalo: read the seen choice: %w", err)
		}
		hidden = !c.showsSeen(rule) || rule.hidesReadAt(msg.Receipt.Timestamp)
		if store := c.seenStore(); hidden && store != nil && msg.Portal.ID != "" {
			// The read position of bridgev2 moves on as well, so a failure
			// here is no reason to keep the old one.
			if err = store.readWhileHidden(ctx, string(c.login.ID), string(msg.Portal.ID), msg.ReadUpTo); err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to save what was read in a hidden chat")
			}
		}
	}
	if hidden || !c.showsSeen(rule) {
		return nil
	}
	sender, ok := c.session.(seenSender)
	if !ok || !c.canQueue() {
		return ErrNotImplemented
	}
	if msg == nil || msg.Portal == nil || msg.Portal.Portal == nil || msg.Portal.ID == "" {
		return fmt.Errorf("zalo: read receipt is missing a portal id")
	}
	items, err := c.unseenMessages(ctx, msg, rule.readUntil)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		zerolog.Ctx(ctx).Debug().Msg("No stored Zalo message to mark as read")
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, readReceiptTimeout)
	defer cancel()
	return sender.sendSeen(ctx, string(msg.Portal.ID), items)
}

// unseenMessages lists what was read since the last receipt, oldest first.
// Without a last receipt only the exact message counts, so that turning the
// option on does not mark a whole history as read. Messages up to hiddenUntil
// were read while the chat was hidden and stay unreported.
func (c *ZaloClient) unseenMessages(ctx context.Context, msg *bridgev2.MatrixReadReceipt, hiddenUntil int64) ([]*zalolib.SeenItem, error) {
	var messages []*database.Message
	if !msg.LastRead.IsZero() && msg.LastRead.Before(msg.ReadUpTo) {
		var err error
		messages, err = c.login.Bridge.DB.Message.GetMessagesBetweenTimeQuery(ctx, msg.Portal.PortalKey, msg.LastRead, msg.ReadUpTo)
		if err != nil {
			return nil, err
		}
	} else if msg.ExactMessage != nil && msg.ExactMessage.Room == msg.Portal.PortalKey {
		messages = append(messages, msg.ExactMessage)
	}
	slices.SortStableFunc(messages, func(a, b *database.Message) int {
		return cmp.Or(a.Timestamp.Compare(b.Timestamp), cmp.Compare(a.RowID, b.RowID))
	})
	var items []*zalolib.SeenItem
	for _, m := range messages {
		if m.Timestamp.UnixNano() <= hiddenUntil {
			continue
		}
		if meta, ok := m.Metadata.(*MessageMetadata); ok && meta != nil && meta.Seen != nil {
			items = append(items, meta.Seen)
		}
	}
	return items[max(0, len(items)-maxSeenMessages):], nil
}

// sendSeen follows sendSeen in the web client: command 12118 for a direct chat
// and 12124 for a group. Like the client, it makes one attempt.
func (s *liveSession) sendSeen(ctx context.Context, chatID string, items []*zalolib.SeenItem) error {
	info := map[string]any{"data": items}
	s.mu.RLock()
	host, path := firstOr(s.meta.ServiceMap.Chat, transport.SMSStaleHost), "/api/message/seenv2"
	if zalolib.IsGroupConversationID(chatID) {
		host, path = firstOr(s.meta.ServiceMap.Group, ""), "/api/group/seenv2"
		info["grid"] = strings.TrimPrefix(chatID, zalolib.GroupIDPrefix)
	} else {
		info["senderId"] = chatID
	}
	imei := s.meta.IMEI
	s.mu.RUnlock()
	if host == "" {
		return errors.New("zalo: no service for read receipts")
	}
	encoded, err := json.Marshal(info)
	if err != nil {
		return err
	}
	response, err := s.encryptedRequest(ctx, "POST", host, path, map[string]any{"msgInfos": string(encoded), "imei": imei})
	if err != nil {
		return errors.New(stripQuery(err.Error()))
	}
	if code := responseCode(response); code != 0 && !slices.Contains(seenFinalCodes, code) {
		return fmt.Errorf("zalo: read receipt error %d", code)
	} else if code != 0 {
		zerolog.Ctx(ctx).Debug().Int64("code", code).Msg("Zalo refused a read receipt")
	}
	return nil
}
