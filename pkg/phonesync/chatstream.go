// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// ChatSink must persist the messages and checkpoint together before returning.
// It runs inline on the socket reader. Delivery to Matrix is a separate step.
type ChatSink func(context.Context, zalolib.LastMsgsBatch, string) error

// ReactionSink stores one page of reactions. It must ignore events it has
// already stored: the server replays retained reactions on every new socket.
type ReactionSink func(context.Context, zalolib.LastMsgsBatch) error

// EnableReactions also pulls the reaction queues the server lists. Call it
// after EnableChat and before Run.
func (s *Socket) EnableReactions(save ReactionSink) {
	s.saveReact = save
}

// commitReactions stores a reaction page. Reactions are secondary to chat, so
// the caller logs a failure and leaves the connection up.
func (s *Socket) commitReactions(ctx context.Context, payload map[string]any) error {
	raw, err := json.Marshal(payload["data"])
	if err != nil {
		return err
	}
	batch, err := zalolib.ParseReactions(raw, s.chatUID)
	if err != nil {
		return err
	}
	if batch.Dropped > 0 {
		s.log.Debug().Int("dropped", batch.Dropped).Msg("Skipped unsupported Zalo reactions")
	}
	if len(batch.Messages) == 0 {
		return nil
	}
	return s.saveReact(ctx, batch)
}

// A multi-page reply supplies both the cursor and the IDs needed for
// the next pull. Keep them together across reconnects and process restarts.
// Completed queues retain their original scalar checkpoint format.
type chatContinuation struct {
	LastID any   `json:"lastId"`
	PreIDs []any `json:"preIds"`
}

func queuePreIDs(data map[string]any, key queueKey) []any {
	qs, _ := data["queueStatus"].(map[string]any)
	status, _ := qs[key.name()].(map[string]any)
	ids, _ := status["ids"].([]any)
	return ids
}

// EnableChat opts a new socket into the server's chat queues. The normal
// phone-only socket must never consume the user's offline message queues.
func (s *Socket) EnableChat(self string, checkpoint string, save ChatSink) error {
	if self == "" || self == "0" || save == nil {
		return errors.New("missing chat stream identity or sink")
	}
	cursors := make(map[string]any)
	if checkpoint != "" {
		raw := []byte(checkpoint)
		if !json.Valid(raw) || decodeJSON(raw, &cursors) != nil || cursors == nil {
			return errors.New("invalid chat checkpoint")
		}
	}
	for name, id := range cursors {
		var key queueKey
		var preIDs []any
		if page, ok := id.(map[string]any); ok {
			preIDs, ok = page["preIds"].([]any)
			if !ok || len(preIDs) == 0 {
				return errors.New("invalid continuation IDs")
			}
			id = page["lastId"]
		}
		if _, err := fmt.Sscanf(name, "%d_%d", &key.cmd, &key.sub); err != nil ||
			name != key.name() || zalolib.RouteEvent(key.cmd) != zalolib.EventChat || !validQueueID(id) {
			return errors.New("invalid chat queue or resume position")
		}
		if preIDs != nil {
			id = chatContinuation{id, preIDs}
		}
		s.cursors[key] = id
	}
	s.chatUID, s.saveChat = self, save
	return nil
}

func (key queueKey) name() string {
	return fmt.Sprintf("%d_%d", key.cmd, key.sub)
}

// commitChat runs before any "more" request, and before advancing the
// in-memory cursor. A failed write must force a reconnect from the last
// committed page. Control cursors only live as long as this socket.
func (s *Socket) commitChat(ctx context.Context, key queueKey, payload map[string]any, next any) error {
	data, ok := payload["data"].(map[string]any)
	if !ok {
		return errors.New("missing chat frame data")
	}
	batch, err := parseChatData(data, s.chatUID, key.cmd)
	if err != nil {
		return err
	}
	checkpoint := make(map[string]any)
	for q, cursor := range s.cursors {
		if zalolib.RouteEvent(q.cmd) == zalolib.EventChat {
			checkpoint[q.name()] = cursor
		}
	}
	if next != nil {
		checkpoint[key.name()] = next
	}
	raw, err := json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	if err = s.saveChat(ctx, batch, string(raw)); err != nil {
		return fmt.Errorf("store chat page: %w", err)
	}
	return nil
}

// chatPayload follows ctdozlite chat.rs merge_previews_for_account. Keep the
// outer cursor metadata when the inner data is stringified or nested.
func chatPayload(payload map[string]any) (map[string]any, error) {
	if code, _ := i64(first(payload, "error_code", "errorCode")); code != 0 {
		return nil, fmt.Errorf("chat frame rejected with error_code=%d", code)
	}
	data, ok := payload["data"]
	if !ok {
		data = payload
	}
	if raw, ok := data.(string); ok {
		if decodeJSON([]byte(raw), &data) != nil {
			return nil, errors.New("invalid chat frame data")
		}
	}
	if msgs, ok := data.([]any); ok {
		data = map[string]any{"msgs": msgs}
	}
	if _, ok := data.(map[string]any); !ok {
		return nil, errors.New("unsupported chat frame data")
	}
	return map[string]any{"data": data}, nil
}

// parseChatData projects the socket's DM and group buckets into the existing
// live parser. A tagged group inside msgs must not become a direct chat.
func parseChatData(data map[string]any, self string, cmd uint16) (zalolib.LastMsgsBatch, error) {
	switch d := data["data"].(type) {
	case map[string]any:
		data = d
	case []any:
		data = map[string]any{"msgs": d}
	}
	var dm, groups []any
	normalized := make(map[string]any)
	for _, field := range []string{"pageMsgs", "delivereds", "groupSeens"} {
		if value, ok := data[field]; ok {
			normalized[field] = value
		}
	}
	if data["msgs"] == nil && data["groupMsgs"] == nil && data["allmsgs"] == nil && len(normalized) == 0 {
		// In particular, never accept a new single-message wrapper as an
		// empty page just because it has a valid lastActionId.
		for field := range data {
			switch field {
			case "lastActionId", "queueStatus", "clearUnreads", "reqId", "more":
			default:
				return zalolib.LastMsgsBatch{}, errors.New("unknown chat frame shape")
			}
		}
	}
	for _, field := range []string{"conversations", "threads"} {
		if rows, ok := data[field].([]any); ok && len(rows) > 0 {
			return zalolib.LastMsgsBatch{}, errors.New("unsupported conversation wrapper in chat frame")
		}
	}
	for _, field := range []string{"msgs", "groupMsgs", "allmsgs"} {
		if data[field] == nil {
			continue
		}
		rows, ok := data[field].([]any)
		if !ok {
			return zalolib.LastMsgsBatch{}, errors.New("invalid chat message list")
		}
		for _, row := range rows {
			item, _ := row.(map[string]any)
			grid := strings.TrimSpace(str(first(item, "grid", "groupId")))
			group := field == "groupMsgs" || flag(item["isGroup"]) || cmd == zalolib.CmdPushMsgGroup || cmd == zalolib.CmdPullMsgGroup
			if grid != "" && grid != "0" {
				group = true
				item["idTo"] = grid
			}
			if !group {
				dm = append(dm, item)
				continue
			}
			dest := strings.TrimPrefix(str(item["idTo"]), zalolib.GroupIDPrefix)
			if dest == "" || dest == "0" || dest == self || strings.Trim(dest, "0123456789") != "" {
				return zalolib.LastMsgsBatch{}, errors.New("invalid group destination in chat frame")
			}
			groups = append(groups, item)
		}
	}
	normalized["msgs"], normalized["groupMsgs"] = dm, groups
	raw, err := json.Marshal(normalized)
	if err != nil {
		return zalolib.LastMsgsBatch{}, err
	}
	batch, err := zalolib.ParseLastMsgs(raw, self)
	if err != nil {
		return batch, err
	}
	if batch.Dropped > 0 {
		return batch, fmt.Errorf("refusing to advance chat cursor past %d unroutable messages", batch.Dropped)
	}
	for _, msg := range batch.Messages {
		if (msg.WireType == zalolib.WireTypeText || msg.WireType == "") && msg.Text == "" {
			return batch, errors.New("refusing to advance chat cursor past an incomplete text message")
		}
	}
	return batch, nil
}
