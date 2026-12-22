// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// MentionAllUID is MENTION_ALL_ID in the web client: everyone in the group.
const MentionAllUID = "-1"

const (
	MentionTypeUser = 0
	MentionTypeAll  = 1
)

// Mention marks part of a group message as someone's name. Pos and Len count
// UTF-16 code units, and the range includes the "@". The field names are the
// ones Zalo uses, in incoming messages and in mentionInfo.
type Mention struct {
	Pos  int    `json:"pos"`
	Len  int    `json:"len"`
	UID  string `json:"uid"`
	Type int    `json:"type"`
}

func parseMentions(raw json.RawMessage) []Mention {
	if s, ok := jsonStringValue(raw); ok {
		raw = json.RawMessage(s)
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	number := func(raw json.RawMessage) (int, bool) {
		if s, ok := jsonStringValue(raw); ok {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			return n, err == nil
		}
		n, ok := jsonInteger(raw)
		return int(n), ok && int64(int(n)) == n
	}
	var out []Mention
	for _, item := range items {
		pos, posOK := number(item["pos"])
		length, lenOK := number(item["len"])
		m := Mention{Pos: pos, Len: length, UID: wireID(item["uid"])}
		if kind, ok := number(item["type"]); ok && kind == MentionTypeAll {
			m.UID = MentionAllUID
		}
		if m.UID == MentionAllUID {
			m.Type = MentionTypeAll
		}
		if posOK && lenOK && m.UID != "" {
			out = append(out, m)
		}
	}
	return out
}

// MentionSpan is a Mention as a byte range of its message.
type MentionSpan struct {
	Start, End int
	UID        string
}

// MentionSpans finds the mentioned ranges of text, in order. The offsets come
// from someone else's client. A range that is outside the text, splits a
// surrogate pair or overlaps a different one is left out, so that part of the
// message stays plain text.
func MentionSpans(text string, mentions []Mention) []MentionSpan {
	if len(mentions) == 0 {
		return nil
	}
	// offsets maps each UTF-16 position to a byte position.
	offsets := make([]int, 0, len(text)+1)
	for i, r := range text {
		offsets = append(offsets, i)
		if r > 0xFFFF {
			offsets = append(offsets, -1)
		}
	}
	offsets = append(offsets, len(text))
	var spans []MentionSpan
	for _, m := range mentions {
		if m.Pos < 0 || m.Len <= 0 || m.Pos >= len(offsets) || m.Len >= len(offsets)-m.Pos {
			continue
		}
		span := MentionSpan{Start: offsets[m.Pos], End: offsets[m.Pos+m.Len], UID: m.UID}
		if span.Start >= 0 && span.End >= 0 && !slices.Contains(spans, span) {
			spans = append(spans, span)
		}
	}
	slices.SortFunc(spans, func(a, b MentionSpan) int { return a.Start - b.Start })
	var out []MentionSpan
	for i := 0; i < len(spans); {
		next, end := i+1, spans[i].End
		for ; next < len(spans) && spans[next].Start < end; next++ {
			end = max(end, spans[next].End)
		}
		if next == i+1 {
			out = append(out, spans[i])
		}
		i = next
	}
	return out
}
