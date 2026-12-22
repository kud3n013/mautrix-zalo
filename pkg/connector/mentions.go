// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// mentionAllText is what Zalo's own clients write for a mention of everyone.
const mentionAllText = "@All"

func encodeMentions(mentions []zalolib.Mention) string {
	if len(mentions) == 0 {
		return ""
	}
	raw, err := json.Marshal(mentions)
	if err != nil {
		return ""
	}
	return string(raw)
}

// decodeMentions returns nothing for unreadable data. The text still matters.
func decodeMentions(raw string) []zalolib.Mention {
	var mentions []zalolib.Mention
	if raw == "" || json.Unmarshal([]byte(raw), &mentions) != nil {
		return nil
	}
	return mentions
}

// mentionRequest follows sendMentionMessage in the web client (command 11198),
// which differs from a plain group text only in these parameters.
func mentionRequest(payload map[string]any) string {
	payload["language"] = "vi"
	delete(payload, "imei")
	return "/api/group/mention"
}

// renderLiveMentions links the mentioned users and notifies this one.
func (c *ZaloClient) renderLiveMentions(msg zalolib.LiveMessage, converted *bridgev2.ConvertedMessage) {
	if len(msg.Mentions) == 0 || converted == nil || len(converted.Parts) == 0 {
		return
	}
	content := converted.Parts[0].Content
	users, all := c.renderMentions(content, msg.Kind, msg.Mentions)
	if len(users) == 0 && !all {
		return
	}
	content.Mentions = &event.Mentions{}
	for _, user := range users {
		// Nobody needs a notification for naming themselves.
		if !msg.FromSelf || user != c.login.UserMXID {
			content.Mentions.Add(user)
		}
	}
	// This user is the only real one in the room. Naming them works whatever
	// the room's power levels say about ghosts, unlike a room mention.
	if all && !msg.FromSelf && c != nil && c.login != nil && c.login.UserLogin != nil {
		content.Mentions.Add(c.login.UserMXID)
	}
}

// renderMentions adds links to the mentioned users, without notifying them. It
// returns who was linked and whether everyone was mentioned.
func (c *ZaloClient) renderMentions(content *event.MessageEventContent, kind zalolib.LiveKind, mentions []zalolib.Mention) (users []id.UserID, all bool) {
	if content == nil || content.MsgType == event.MsgNotice {
		return nil, false
	}
	var formatted strings.Builder
	last := 0
	for _, span := range zalolib.MentionSpans(content.Body, mentions) {
		name := content.Body[span.Start:span.End]
		// The body of a caption or a link is rebuilt from trimmed fields. The
		// "@" shows that the offsets still fit.
		if kind != zalolib.LiveKindText && !strings.HasPrefix(name, "@") {
			continue
		}
		if span.UID == zalolib.MentionAllUID {
			all = true
			continue
		}
		user := c.mentionedUser(span.UID)
		if user == "" {
			continue
		}
		users = append(users, user)
		formatted.WriteString(event.TextToHTML(content.Body[last:span.Start]))
		formatted.WriteString(`<a href="` + html.EscapeString(user.URI().MatrixToURL()) + `">` + event.TextToHTML(name) + `</a>`)
		last = span.End
	}
	if len(users) > 0 {
		formatted.WriteString(event.TextToHTML(content.Body[last:]))
		content.Format, content.FormattedBody = event.FormatHTML, formatted.String()
	}
	return users, all
}

func (c *ZaloClient) mentionedUser(uid string) id.UserID {
	if c == nil || c.login == nil || c.login.UserLogin == nil {
		return ""
	}
	if uid == zalolib.SelfUID || uid == string(c.remoteUserID) {
		return c.login.UserMXID
	}
	user, err := MakeUserID(uid)
	if err != nil || c.login.Bridge == nil || c.login.Bridge.Matrix == nil {
		return ""
	}
	return c.login.Bridge.Matrix.FormatGhostMXID(user)
}

// Unicode noncharacters mark the pills in the converted text.
const pillStart, pillEnd = "\uFDD0", "\uFDD1"

var pillMarks = strings.NewReplacer(pillStart, "", pillEnd, "")

// roomMention finds @room as a whole word.
var roomMention = regexp.MustCompile(`(?:^|[^\p{L}\p{M}\p{N}_])(@room)(?:$|[^\p{L}\p{M}\p{N}_])`)

// textRun is a piece of an outgoing message. uid is empty for ordinary text.
type textRun struct{ text, uid string }

// outgoingMentions returns the text for Zalo and the mentions in it. A message
// without a usable mention keeps the plain body that Beeper sent.
func (c *ZaloClient) outgoingMentions(ctx context.Context, msg *bridgev2.MatrixMessage) (string, []zalolib.Mention) {
	content := msg.Content
	if content.MsgType != event.MsgText || !zalolib.IsGroupConversationID(string(msg.Portal.ID)) {
		return content.Body, nil
	}
	runs := c.pillRuns(ctx, content)
	if runs == nil {
		runs = []textRun{{text: content.Body}}
	}
	if content.Mentions != nil && content.Mentions.Room {
		var found bool
		if runs, found = markRoomMention(runs); !found {
			zerolog.Ctx(ctx).Warn().Msg("Room mention has no @room in the text, sending it without notifying everyone")
		}
	}
	var text strings.Builder
	var mentions []zalolib.Mention
	pos := 0
	for _, run := range runs {
		length := len(utf16.Encode([]rune(run.text)))
		if run.uid != "" {
			mention := zalolib.Mention{Pos: pos, Len: length, UID: run.uid, Type: zalolib.MentionTypeUser}
			if run.uid == zalolib.MentionAllUID {
				mention.Type = zalolib.MentionTypeAll
			}
			mentions = append(mentions, mention)
		}
		text.WriteString(run.text)
		pos += length
	}
	if len(mentions) == 0 {
		return content.Body, nil
	}
	return text.String(), mentions
}

// pillRuns splits a message at its user links, or returns nil if none of them
// is a mention that Zalo understands.
func (c *ZaloClient) pillRuns(ctx context.Context, content *event.MessageEventContent) []textRun {
	if content.Format != event.FormatHTML || content.FormattedBody == "" {
		return nil
	}
	var uids []string
	used := make(map[string]bool)
	parser := &format.HTMLParser{
		TabsToSpaces: 4, Newline: "\n", HorizontalLine: "\n---\n",
		TextConverter: func(text string, _ format.Context) string { return pillMarks.Replace(text) },
		PillConverter: func(label, mxid, eventID string, fctx format.Context) string {
			user := id.UserID(mxid)
			if !strings.HasPrefix(mxid, "@") || eventID != "" || fctx.TagStack.Has("code") || fctx.TagStack.Has("pre") {
				return format.DefaultPillConverter(label, mxid, eventID, fctx)
			}
			if content.Mentions != nil && !content.Mentions.Has(user) {
				return label
			}
			uid, name := c.mentionTarget(ctx, user)
			// Zalo's own editor offers each person only once per message.
			if uid == "" || used[uid] {
				return label
			}
			// Some clients label the link with the Matrix ID.
			if clean := strings.TrimLeft(label, "@"); clean != "" && label != mxid {
				name = clean
			}
			name = strings.Join(strings.Fields(pillMarks.Replace(name)), " ")
			if name == "" {
				return label
			}
			used[uid] = true
			uids = append(uids, uid)
			return pillStart + "@" + name + pillEnd
		},
	}
	text := parser.Parse(content.FormattedBody, format.NewContext(ctx))
	if len(uids) == 0 || strings.Count(text, pillStart) != len(uids) || strings.Count(text, pillEnd) != len(uids) {
		return nil
	}
	var runs []textRun
	for _, uid := range uids {
		before, rest, _ := strings.Cut(text, pillStart)
		name, after, ok := strings.Cut(rest, pillEnd)
		if !ok {
			return nil
		}
		runs = append(runs, textRun{text: before}, textRun{text: name, uid: uid})
		text = after
	}
	return append(runs, textRun{text: text})
}

// mentionTarget resolves a Matrix user to a Zalo user. Zalo's own editor does
// not let people mention themselves, so that stays ordinary text.
func (c *ZaloClient) mentionTarget(ctx context.Context, user id.UserID) (uid, name string) {
	if c.login == nil || c.login.Bridge == nil || c.login.Bridge.Matrix == nil {
		return "", ""
	}
	ghostID, ok := c.login.Bridge.Matrix.ParseGhostMXID(user)
	if n, err := strconv.ParseUint(string(ghostID), 10, 64); !ok || err != nil || n == 0 || ghostID == c.remoteUserID {
		return "", ""
	}
	ghost, err := c.login.Bridge.GetExistingGhostByID(ctx, ghostID)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to look up a mentioned user, sending the name as text")
		return "", ""
	} else if ghost == nil {
		return "", ""
	}
	return string(ghostID), ghost.Name
}

// markRoomMention replaces the first @room outside the names. The caller has
// checked that the message really mentions the room.
func markRoomMention(runs []textRun) ([]textRun, bool) {
	for i, run := range runs {
		if run.uid != "" {
			continue
		}
		if at := roomMention.FindStringSubmatchIndex(run.text); at != nil {
			out := append([]textRun(nil), runs[:i]...)
			out = append(out, textRun{text: run.text[:at[2]]}, textRun{text: mentionAllText, uid: zalolib.MentionAllUID}, textRun{text: run.text[at[3]:]})
			return append(out, runs[i+1:]...), true
		}
	}
	return runs, false
}
