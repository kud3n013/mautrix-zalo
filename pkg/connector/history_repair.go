// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"strings"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// This command targets one existing event. Never replay a placeholder as a
// new message, redact the original, or send an edit through the Zalo session.
var historyRepairCommand = &commands.FullHandler{
	Name:          "repair-media",
	RequiresLogin: true,
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionAuth,
		Description: "Check one old Zalo attachment by replying to it or giving its Matrix event ID. Add apply to edit the placeholder if the original can be verified.",
		Args:        "[event ID] [apply]",
	},
	Func: func(ce *commands.Event) {
		target, apply := historyRepairArgs(ce.ReplyTo, ce.Args)
		if target == "" {
			ce.Reply("Reply to a placeholder or use `repair-media <event ID> [apply]`.")
			return
		}
		login := ce.User.GetDefaultLogin()
		if login == nil || login.Bridge == nil || login.Bridge.DB == nil {
			ce.Reply("No Zalo login is available.")
			return
		}
		c, ok := login.Client.(*ZaloClient)
		if !ok || c == nil || c.login != login || c.history() == nil || login.User != ce.User {
			ce.Reply("No Zalo history is available.")
			return
		}
		repair := c.inspectHistoryRepair(ce.Ctx, target, ce.OrigRoomID)
		if repair == nil {
			ce.Reply("Could not verify an unchanged placeholder with saved media for this login. Nothing changed.")
			return
		}
		if !apply {
			ce.Reply("Found a matching placeholder. To try restoring it, repeat the command with `apply`. Stickers in old text messages become images.")
			return
		}
		result := login.QueueRemoteEvent(repair)
		if result.Ignored || !result.Success {
			ce.Reply("The repair was not confirmed. Check the original message before retrying.")
		} else if result.Queued {
			ce.Reply("Queued one repair. The bridge will leave the original alone if the final checks or transfer fail.")
		} else {
			ce.Reply("The bridge sent one media edit. Check the original message in Beeper.")
		}
	},
}

func historyRepairArgs(reply id.EventID, args []string) (id.EventID, bool) {
	apply := len(args) > 0 && args[len(args)-1] == "apply"
	if apply {
		args = args[:len(args)-1]
	}
	if len(args) == 1 && reply == "" {
		reply = id.EventID(args[0])
	} else if len(args) != 0 {
		return "", false
	}
	if len(reply) < 2 || reply[0] != '$' {
		return "", false
	}
	return reply, apply
}

type historyRepair struct {
	row    historyRow
	room   id.RoomID
	target id.EventID
}

func (c *ZaloClient) inspectHistoryRepair(ctx context.Context, target id.EventID, commandRoom id.RoomID) *simplevent.Message[historyRepair] {
	br := c.login.Bridge
	part, err := br.DB.Message.GetPartByMXID(ctx, target)
	if err != nil || part == nil || part.Room.Receiver != c.login.ID || part.HasFakeMXID() || part.PartID != "" || part.EditCount != 0 {
		return nil
	}
	chatID, msgID, err := ParseMessageID(part.ID)
	if err != nil || chatID != part.Room.ID {
		return nil
	}
	room, err := br.DB.Portal.GetByKey(ctx, part.Room)
	if err != nil || room == nil || room.MXID == "" || (commandRoom != room.MXID && commandRoom != c.login.User.ManagementRoom) {
		return nil
	}
	rows, err := c.history().db.Query(ctx, `SELECT `+historyColumns+` FROM zalo_phone_history WHERE login_id=$1 AND chat_id=$2 AND msg_id=$3`, c.loginID(), chatID, msgID)
	if err != nil {
		return nil
	}
	found, err := scanHistory(rows)
	if err != nil || len(found) != 1 {
		return nil
	}
	row := found[0]
	sender, err := c.eventSender(row.SenderID)
	if err != nil || sender.Sender != part.SenderID || sender.IsFromMe != row.FromSelf {
		return nil
	}
	repair := historyRepair{row: row, room: room.MXID, target: target}
	if !repair.verify(ctx, br.Bot, room, part) {
		return nil
	}
	return &simplevent.Message[historyRepair]{
		EventMeta:       simplevent.EventMeta{Type: bridgev2.RemoteEventEdit, PortalKey: part.Room, Sender: sender},
		TargetMessage:   part.ID,
		Data:            repair,
		ConvertEditFunc: c.convertHistoryRepair,
	}
}

// A missing aggregation alone cannot prove there were no edits. If the
// homeserver cannot answer a relations query, leave this event unchanged.
func (r historyRepair) verify(ctx context.Context, bot bridgev2.MatrixAPI, room *database.Portal, part *database.Message) bool {
	as, ok := bot.(*matrix.ASIntent)
	if !ok || !r.matchesTarget(room, part) {
		return false
	}
	evt, err := bot.GetEvent(ctx, r.room, r.target)
	if err != nil || !historyOriginalMatches(room, part, evt) || !exactHistoryPlaceholder(r.row, evt) || evt.Timestamp != r.row.Timestamp {
		return false
	}
	resp, err := as.Matrix().Client.GetRelations(ctx, r.room, r.target, &mautrix.ReqGetRelations{RelationType: event.RelReplace, Limit: 1})
	return confirmsNoEdits(resp, err)
}

func confirmsNoEdits(resp *mautrix.RespGetRelations, err error) bool {
	return err == nil && resp != nil && resp.Chunk != nil && len(resp.Chunk) == 0 && resp.NextBatch == ""
}

func (r historyRepair) matchesTarget(room *database.Portal, part *database.Message) bool {
	if room == nil || part == nil || part.PartID != "" || part.EditCount != 0 || part.HasFakeMXID() {
		return false
	}
	msgID, err := MakeMessageID(room.ID, r.row.MsgID)
	return err == nil && part.ID == msgID && string(room.ID) == r.row.ChatID && room.MXID == r.room &&
		part.Room == room.PortalKey && part.MXID == r.target && string(part.SenderID) == r.row.SenderID &&
		part.Timestamp.UnixMilli() == r.row.Timestamp
}

// Require a complete match to the historical formatter. A label prefix
// or similar filename is insufficient evidence to edit an existing event.
func exactHistoryPlaceholder(row historyRow, evt *event.Event) bool {
	if !historyPlaceholder(row, evt) {
		return false
	}
	kind := zalolib.LiveKind(row.Kind)
	label := liveMediaLabels[kind]
	link := strings.TrimSpace(row.MediaURL)
	if kind == zalolib.LiveKindSticker {
		var ok bool
		link, ok = stickerImageURL(row.StickerCatID, row.StickerID)
		if !ok {
			return false
		}
		label = "Sticker"
	} else if kind == zalolib.LiveKindPhoto && link == "" {
		link = strings.TrimSpace(row.ThumbURL)
	}
	if !trustedAttachmentURL(link) {
		return false
	}
	if kind == zalolib.LiveKindFile && strings.TrimSpace(row.FileName) != "" {
		label += ": " + strings.TrimSpace(row.FileName)
	}
	content := evt.Content.AsMessage()
	if content.RelatesTo != nil || content.FormattedBody != "" {
		return false
	}
	if content.MsgType == event.MsgNotice {
		// Current history notices keep the filename and caption on separate
		// lines. Match the exact rendering before trying the older format.
		current := liveMediaLabels[kind]
		if kind == zalolib.LiveKindSticker {
			current = liveStickerLabel
		}
		for _, reason := range []string{"download from Zalo failed", "Matrix upload failed", "media upload is unavailable", "Zalo sent no download link"} {
			body := current + " was not bridged: " + reason
			if content.Body == historyNoticeBody(body, row) {
				return true
			}
		}
		body := label + " was not bridged: Zalo sent no download link"
		if kind == zalolib.LiveKindSticker {
			body = label + " was not bridged: Zalo sent no sticker id"
		}
		if text := strings.TrimSpace(row.Text); text != "" && text != label {
			body += "\n" + text
		}
		return content.Body == body
	}
	if text := strings.TrimSpace(row.Text); text != "" && text != label {
		label += ": " + text
	}
	return content.Body == label+"\n"+link
}

func (c *ZaloClient) convertHistoryRepair(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, r historyRepair) (*bridgev2.ConvertedEdit, error) {
	if len(existing) != 1 || !r.matchesTarget(portal.Portal, existing[0]) || existing[0].SenderMXID != intent.GetMXID() {
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	bot := c.login.Bridge.Bot
	part := convertHistoryRow(ctx, bot, r.room, r.row, c.mediaFetch(r.row.StickerCatID, r.row.StickerID))
	if !r.verify(ctx, bot, portal.Portal, existing[0]) {
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	return historyMediaEdit(existing[0], part)
}

func historyMediaEdit(original *database.Message, part *bridgev2.ConvertedMessagePart) (*bridgev2.ConvertedEdit, error) {
	if original.EditCount != 0 || part.Content.MsgType == event.MsgNotice || (part.Content.URL == "" && (part.Content.File == nil || part.Content.File.URL == "")) {
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	// Replacements must retain the original m.room.message event type.
	if part.Type == event.EventSticker {
		part.Type = event.EventMessage
		part.Content.MsgType = event.MsgImage
	}
	updated := *original
	updated.EditCount++
	return &bridgev2.ConvertedEdit{ModifiedParts: []*bridgev2.ConvertedEditPart{part.ToEditPart(&updated)}}, nil
}
