// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

// WireTypePoll is a change to a group poll. Its content has the same frame as
// a link: action, title, description, and params with the poll itself.
const WireTypePoll = "group.poll"

// Poll actions. The web client reads the poll again after each of them.
const (
	PollCreate = "create"
	PollVote   = "vote"
	PollUpdate = "update" // An option was added.
	PollShare  = "share"
	PollClose  = "close"
)

// Limits that the web client applies when the server names no others.
const (
	PollMinOptions     = 2
	PollMaxOptions     = 30
	PollQuestionLength = 200
	PollOptionLength   = 120
)

// LivePoll says that something happened to a poll. The options and votes are
// not in the event.
type LivePoll struct {
	ID       string
	Action   string
	Question string `json:",omitempty"`
}

// NamesSender reports whether the bridge may tell who caused the event. Votes
// can be anonymous, and an added option comes with its author's vote.
func (p LivePoll) NamesSender() bool {
	return p.Action == PollCreate || p.Action == PollShare || p.Action == PollClose
}

func parseLivePoll(obj map[string]json.RawMessage) *LivePoll {
	params := contentObject(obj["params"])
	id := positiveID(params["pollId"])
	if id == "" {
		return nil
	}
	return &LivePoll{ID: id, Action: wireString(obj, "action"), Question: strings.TrimSpace(wireString(params, "question"))}
}

func classifyLivePoll(msg *LiveMessage, obj map[string]json.RawMessage) {
	msg.Kind = LiveKindUnsupported
	if msg.Poll = parseLivePoll(obj); msg.Poll == nil {
		msg.Unsupported = "poll without an id"
		return
	}
	if !msg.IsGroup {
		msg.Poll = nil
		msg.Unsupported = "poll outside a group"
		return
	}
	msg.Kind = LiveKindPoll
	if !msg.Poll.NamesSender() {
		// Drop the voter here, so that no later step can show, store or log one.
		msg.FromUID, msg.SenderUID, msg.DisplayName, msg.FromSelf = "", "", "", false
	}
}

// ParsePollControl reads a control with act_type "poll". The web client hands
// it to the same function as a group.poll message, which reads idTo and
// content.action and content.params from it.
func ParsePollControl(ctrl map[string]any) (chat string, poll *LivePoll, ok bool) {
	content, _ := ctrl["content"].(map[string]any)
	if kind, _ := content["act_type"].(string); kind != "poll" {
		return "", nil, false
	}
	raw, err := json.Marshal(content)
	if err != nil {
		return "", nil, true
	}
	obj := contentObject(raw)
	group := positiveID(json.RawMessage(strings.Replace(string(obj["idTo"]), `"`+GroupIDPrefix, `"`, 1)))
	return GroupConversationID(group), parseLivePoll(contentObject(obj["content"])), true
}

// PollOption is one answer of a poll. Voters is empty in an anonymous poll.
type PollOption struct {
	ID     string
	Text   string
	Votes  int
	Voted  bool
	Voters []string
}

// Chosen reports whether this account picked the option. The voter list is
// the better source, but it can be missing.
func (o PollOption) Chosen(self string) bool {
	if len(o.Voters) > 0 {
		return slices.Contains(o.Voters, self) || slices.Contains(o.Voters, SelfUID)
	}
	return o.Voted
}

// PollDetail is a poll as /api/poll/detail returns it.
type PollDetail struct {
	ID            string
	GroupID       string // Empty if the server did not send it.
	Creator       string
	Question      string
	Options       []PollOption
	Joined        bool
	Closed        bool
	MultiChoice   bool
	Anonymous     bool
	HidePreview   bool // Results are hidden until this account has voted.
	AddOptions    bool // Others may add options.
	ExpiresMillis int64
	VoterCount    int // 0 if the server did not send it.
	// MissingFlags has the settings that the server did not send, and
	// OtherFields the names of fields that the bridge doesn't know.
	MissingFlags, OtherFields []string
}

// The settings of a poll that people choose when they create it.
const (
	PollFieldMultiChoice = "allow_multi_choices"
	PollFieldAnonymous   = "is_anonymous"
	PollFieldHidePreview = "is_hide_vote_preview"
	PollFieldAddOptions  = "allow_add_new_option"
)

var (
	pollFlagFields  = []string{PollFieldMultiChoice, PollFieldAnonymous, PollFieldHidePreview, PollFieldAddOptions, "joined", "closed"}
	pollOtherFields = []string{"poll_id", "group_id", "creator", "question", "options", "expired_time", "num_vote"}
	pollFieldName   = regexp.MustCompile(`^[A-Za-z_]{1,40}$`)
)

// Over reports whether voting has ended.
func (p PollDetail) Over(now time.Time) bool {
	return p.Closed || (p.ExpiresMillis > 0 && p.ExpiresMillis < now.UnixMilli())
}

// Hidden reports whether this account may not see the results yet.
func (p PollDetail) Hidden() bool { return p.HidePreview && !p.Joined }

// Voters is the number of people who voted. Without num_vote, it is at least
// the number of known voters, and at least what the votes prove.
func (p PollDetail) Voters() int {
	if p.VoterCount > 0 {
		return p.VoterCount
	}
	known := map[string]bool{}
	sum, most := 0, 0
	for _, o := range p.Options {
		for _, uid := range o.Voters {
			known[uid] = true
		}
		sum += o.Votes
		most = max(most, o.Votes)
	}
	if !p.MultiChoice {
		most = sum
	}
	return max(len(known), most)
}

// Choice lists the options this account picked.
func (p PollDetail) Choice(self string) []string {
	var out []string
	for _, o := range p.Options {
		if o.Chosen(self) {
			out = append(out, o.ID)
		}
	}
	return out
}

func wireBool(raw json.RawMessage) bool {
	if s, ok := jsonStringValue(raw); ok {
		return s == "1" || strings.EqualFold(s, "true")
	}
	return !jsonFalsy(raw)
}

func wireCount(raw json.RawMessage) int {
	n, ok := jsonInteger(raw)
	if !ok || n < 0 || n > 1<<30 {
		return 0
	}
	return int(n)
}

// ParsePollDetail reads the data object of a detail reply. Without an id, a
// creator, a question and valid options there is no poll to show.
func ParsePollDetail(raw json.RawMessage) (PollDetail, error) {
	obj := contentObject(raw)
	poll := PollDetail{
		ID:            positiveID(obj["poll_id"]),
		GroupID:       positiveID(obj["group_id"]),
		Creator:       positiveID(obj["creator"]),
		Question:      strings.TrimSpace(wireString(obj, "question")),
		Joined:        wireBool(obj["joined"]),
		Closed:        wireBool(obj["closed"]),
		MultiChoice:   wireBool(obj[PollFieldMultiChoice]),
		Anonymous:     wireBool(obj[PollFieldAnonymous]),
		HidePreview:   wireBool(obj[PollFieldHidePreview]),
		AddOptions:    wireBool(obj[PollFieldAddOptions]),
		ExpiresMillis: wireTimestamp(obj["expired_time"]),
		VoterCount:    wireCount(obj["num_vote"]),
	}
	if poll.ID == "" || poll.Creator == "" || poll.Question == "" {
		return PollDetail{}, invalidf("poll detail is incomplete")
	}
	for _, field := range pollFlagFields {
		if raw, ok := obj[field]; !ok || string(raw) == "null" {
			poll.MissingFlags = append(poll.MissingFlags, field)
		}
	}
	for field := range obj {
		if !slices.Contains(pollFlagFields, field) && !slices.Contains(pollOtherFields, field) && pollFieldName.MatchString(field) {
			poll.OtherFields = append(poll.OtherFields, field)
		}
	}
	slices.Sort(poll.OtherFields)
	items, err := rawArray(obj["options"])
	if err != nil {
		return PollDetail{}, err
	}
	seen := map[string]bool{}
	for _, item := range items {
		o := contentObject(item)
		option := PollOption{ID: positiveID(o["option_id"]), Text: strings.TrimSpace(wireString(o, "content")), Voted: wireBool(o["voted"])}
		if option.ID == "" || option.Text == "" || seen[option.ID] {
			return PollDetail{}, invalidf("poll option is incomplete")
		}
		seen[option.ID] = true
		// An anonymous poll should have no voters. Never keep any.
		if !poll.Anonymous {
			option.Voters = wireIDList(o["voters"])
		}
		option.Votes = max(wireCount(o["votes"]), len(option.Voters))
		poll.Options = append(poll.Options, option)
	}
	if len(poll.Options) == 0 {
		return PollDetail{}, invalidf("poll has no options")
	}
	return poll, nil
}
