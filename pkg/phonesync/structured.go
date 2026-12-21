// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
)

// History contains poll activity from individual senders. Use just the
// question, never a voter list, selected option, or remote format string.
func pollActivity(a Attach, content string) (string, string) {
	var params struct {
		Question   string                   `json:"question"`
		HighLights []struct{ Pos, Len int } `json:"highLights"`
	}
	if len(a.Params) > 256<<10 || json.Unmarshal([]byte(a.Params), &params) != nil {
		return "", ""
	}
	q := strings.TrimSpace(params.Question)
	// Phone sync can send a localized activity line instead of question.
	// Its final highlight spans the question in UTF-16 code units. Verify
	// both boundaries so no sender name or unrelated text is copied.
	if q == "" && len(params.HighLights) > 0 && len(content) <= 16<<10 {
		h := params.HighLights[len(params.HighLights)-1]
		prefix, question, ok := strings.Cut(content, ": ")
		if ok && h.Pos == len(utf16.Encode([]rune(prefix)))+2 && h.Len == len(utf16.Encode([]rune(question))) {
			q = previewText(question)
		}
	}
	if q == "" || len(q) > 8192 || strings.ContainsRune(q, 0) {
		return "", ""
	}
	switch a.Action {
	case "vote":
		return "system", "Voted in poll: " + q
	case "create":
		return "poll", q
	case "share":
		return "system", "Shared poll: " + q
	case "close":
		return "system", "Closed poll: " + q
	case "update":
		return "system", "Updated poll: " + q
	default:
		return "system", "Poll update: " + q
	}
}

// ZInstant cards may carry their preview inline or in an embedded
// bundle_data object. Never load a remote HTML document to render history.
type cardPreview struct {
	Title       string
	Description string
	Caption     string
}

func previewText(fields ...string) string {
	for _, field := range fields {
		s := strings.TrimSpace(field)
		if s == "" || len(s) > 8192 || strings.ContainsAny(s, "\x00<>") || strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") || strings.Contains(s, "://") || strings.HasPrefix(strings.ToLower(s), "javascript:") {
			continue
		}
		return s
	}
	return ""
}

func (p cardPreview) text() string {
	title, desc := previewText(p.Title), previewText(p.Description, p.Caption)
	if title == "" {
		return desc
	}
	if desc == "" || title == desc {
		return title
	}
	return title + "\n" + desc
}

type highlight struct{ DPN string }

var previewSlot = regexp.MustCompile(`%([1-9][0-9]*)\$s`)

func customPreview(raw json.RawMessage) string {
	var c struct {
		Msg                      struct{ VI, EN string }
		HighLightsV2, HighLights []highlight
	}
	if len(raw) == 0 || json.Unmarshal(raw, &c) != nil {
		return ""
	}
	names := c.HighLightsV2
	if names == nil {
		names = c.HighLights
	}
	text := previewText(c.Msg.VI, c.Msg.EN)
	missing := false
	if len(previewSlot.FindAllStringIndex(text, 33)) > 32 {
		return ""
	}
	text = previewSlot.ReplaceAllStringFunc(text, func(slot string) string {
		i, err := strconv.Atoi(slot[1 : len(slot)-2])
		if err != nil || i > len(names) || previewText(names[i-1].DPN) == "" {
			missing = true
			return ""
		}
		return names[i-1].DPN
	})
	if missing {
		return ""
	}
	return previewText(text)
}

func cardText(a Attach) string {
	for _, raw := range []string{a.ZinstantMsg, a.Params, a.ZinstantData} {
		if raw == "" || len(raw) > 256<<10 {
			continue
		}
		type item struct {
			Bundle json.RawMessage `json:"bundle_data"`
		}
		var card struct {
			cardPreview
			Item, PCItem item
			CustomMsg    json.RawMessage
		}
		if json.Unmarshal([]byte(raw), &card) != nil {
			continue
		}
		if text := customPreview(card.CustomMsg); text != "" {
			return text
		}
		for _, i := range []item{card.Item, card.PCItem} {
			data := i.Bundle
			if len(data) == 0 {
				continue
			}
			if data[0] == '"' {
				var embedded string
				if json.Unmarshal(data, &embedded) != nil {
					continue
				}
				data = []byte(embedded)
			}
			var bundle struct{ Post cardPreview }
			if json.Unmarshal(data, &bundle) == nil {
				if text := bundle.Post.text(); text != "" {
					return text
				}
			}
		}
		if text := card.text(); text != "" {
			return text
		}
	}
	return ""
}

// Some localized previews use a bracketed label or a literal <> separator.
// Accept these only when the attachment independently confirms the text.
func phoneCardPreview(content, params string) string {
	var card struct {
		Type      int
		CustomMsg struct{ Msg struct{ VI, EN string } }
		Item      struct {
			DataType int    `json:"data_type"`
			DataURL  string `json:"data_url"`
		}
	}
	if len(params) > 256<<10 || len(content) > 8192 || json.Unmarshal([]byte(params), &card) != nil {
		return ""
	}
	if card.Type == 34 && card.Item.DataType == 2 && card.Item.DataURL != "" && content == "" {
		// The phone supplies only a remote resource. Never publish its
		// signed URL or execute card scripts in the bridge.
		return "Zalo web card (preview unavailable)"
	}
	msg := card.CustomMsg.Msg
	if content == "" || (content != msg.VI && content != msg.EN) || previewSlot.MatchString(content) {
		return ""
	}
	s := strings.TrimSpace(content)
	check := strings.ReplaceAll(s, "<>", " ")
	if strings.HasPrefix(check, "[") {
		if json.Valid([]byte(check)) || !strings.Contains(check, "]") {
			return ""
		}
		check = strings.TrimPrefix(check, "[")
	}
	if previewText(check) == "" {
		return ""
	}
	return s
}

// Phone activity is historical. Keep coordinates, profile data and
// expiring friend-request text out of permanent Matrix events.
func phoneActivity(m Message, a Attach) string {
	if len(a.Params) > 256<<10 {
		return ""
	}
	switch m.MsgType {
	case 29:
		var p struct {
			Data struct{ BackgroundURL string }
		}
		if json.Unmarshal([]byte(a.Params), &p) == nil && p.Data.BackgroundURL != "" {
			if text := previewText(m.Content); text != "" {
				return text
			}
			return "Chat wallpaper changed"
		}
	case 32:
		var p struct {
			ID  uint64          `json:"live_location_id"`
			End json.RawMessage `json:"isEnd"`
		}
		if json.Unmarshal([]byte(a.Params), &p) == nil && p.ID != 0 {
			switch string(p.End) {
			case "1", "true":
				return "Live location sharing ended"
			default:
				return "Shared a live location"
			}
		}
	case 35:
		var p struct {
			UID, Desc string
			TTL       uint64
		}
		if json.Unmarshal([]byte(a.Params), &p) == nil && p.UID != "" && p.Desc != "" && p.Desc == m.Content && p.TTL > 0 && m.Meta != nil && p.TTL == m.Meta.TTL {
			return "Zalo friend notification (temporary)"
		}
		if m.Meta != nil && m.Meta.TTL > 0 {
			return ""
		}
	}
	return previewText(a.Title, a.Description)
}
