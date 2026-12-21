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
