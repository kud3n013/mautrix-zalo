// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// Group polls. The message poller is in poll.go.
//
// Beeper reads the results through the poll results API instead of response
// events. A poll can be anonymous or hide its results, which response events
// can't express, and Zalo gives exact totals in one request.

const (
	pollKindDisclosed   = "org.matrix.msc3381.poll.disclosed"
	pollKindUndisclosed = "org.matrix.msc3381.poll.undisclosed"

	// pollMessagePrefix marks a poll created in Beeper: Zalo's reply has the
	// poll id, but no message id. pollAnswerPrefix keeps the answer ids made
	// here apart from the ones that Beeper chose.
	pollMessagePrefix = "poll:"
	pollEndPrefix     = "poll-end:"
	pollAnswerPrefix  = "zalo-"

	pollDetailTimeout = 10 * time.Second
	// pollDetailWait is how long a poll waits for its options before it is
	// shown as text, and pollMessageWait how long an event waits for the poll
	// to reach Matrix.
	pollDetailWait  = 2 * time.Minute
	pollMessageWait = 10 * time.Minute
)

// zalo_poll links a poll to its message in Beeper. shown is false while there
// is only a text line. answers has the options in the order
// that Beeper shows, because Zalo returns them in another order after votes.
// For a poll created in Beeper, it also has the ids that Beeper chose.
const pollSchema = `CREATE TABLE IF NOT EXISTS zalo_poll (
 login_id TEXT NOT NULL, chat TEXT NOT NULL, poll_id TEXT NOT NULL, message TEXT NOT NULL,
 shown BOOLEAN NOT NULL, hidden BOOLEAN NOT NULL DEFAULT false, ended BOOLEAN NOT NULL DEFAULT false,
 answers TEXT NOT NULL DEFAULT '', expires BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(login_id,chat,poll_id))`

type pollAnswer struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Option string `json:"option,omitempty"` // Zalo's option_id once known.
}

type pollRow struct {
	chat, id, message string
	// hidden means that Beeper was told to keep the results hidden.
	shown, hidden, ended bool
	answers              []pollAnswer
	expires              int64 // The deadline in milliseconds, or 0.
}

type pollSession interface {
	pollDetail(ctx context.Context, pollID string) (zalolib.PollDetail, error)
	votePoll(ctx context.Context, pollID string, options []string) error
	createPoll(ctx context.Context, chatID string, poll newPoll) (string, error)
}

// findPoll looks a poll up by its id, or by the message that shows it.
func (s *deliveryStore) findPoll(ctx context.Context, login, chat, pollID, message string) (*pollRow, error) {
	row := pollRow{chat: chat}
	var answers string
	err := s.db.QueryRow(ctx, `SELECT poll_id,message,shown,hidden,ended,answers,expires FROM zalo_poll
 WHERE login_id=$1 AND chat=$2 AND (poll_id=$3 OR (message=$4 AND shown))`, login, chat, pollID, message).
		Scan(&row.id, &row.message, &row.shown, &row.hidden, &row.ended, &answers, &row.expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if answers != "" {
		err = json.Unmarshal([]byte(answers), &row.answers)
	}
	return &row, err
}

func (s *deliveryStore) savePoll(ctx context.Context, login string, row *pollRow) error {
	answers := ""
	if len(row.answers) > 0 {
		raw, err := json.Marshal(row.answers)
		if err != nil {
			return err
		}
		answers = string(raw)
	}
	_, err := s.db.Exec(ctx, `INSERT INTO zalo_poll(login_id,chat,poll_id,message,shown,hidden,ended,answers,expires)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT(login_id,chat,poll_id) DO UPDATE SET message=excluded.message,
 shown=excluded.shown,hidden=excluded.hidden,ended=excluded.ended,answers=excluded.answers,expires=excluded.expires`,
		login, row.chat, row.id, row.message, row.shown, row.hidden, row.ended, answers, row.expires)
	return err
}

// matchAnswers finds the option_id of each answer chosen in Beeper, and adds
// the options that are new. Creation rejects equal options, so the text
// identifies one.
func (row *pollRow) matchAnswers(detail zalolib.PollDetail) (changed bool) {
	taken := map[string]bool{}
	for _, a := range row.answers {
		taken[a.Option] = true
	}
	for i := range row.answers {
		a := &row.answers[i]
		for _, o := range detail.Options {
			if a.Option == "" && !taken[o.ID] && o.Text == a.Text {
				a.Option, taken[o.ID], changed = o.ID, true, true
			}
		}
	}
	// Option ids rise in the order the author typed them. The order of the
	// detail can follow the votes, which may have to stay hidden.
	added := slices.SortedFunc(slices.Values(detail.Options), func(a, b zalolib.PollOption) int {
		return cmp.Or(cmp.Compare(len(a.ID), len(b.ID)), cmp.Compare(a.ID, b.ID))
	})
	for _, o := range added {
		if !taken[o.ID] {
			row.answers = append(row.answers, pollAnswer{ID: pollAnswerPrefix + o.ID, Text: o.Text, Option: o.ID})
			changed = true
		}
	}
	return changed
}

// each calls f for every option of the poll in the order that Beeper shows.
// matchAnswers must have seen the detail.
func (row *pollRow) each(detail zalolib.PollDetail, f func(answerID string, o zalolib.PollOption)) {
	for _, a := range row.answers {
		for _, o := range detail.Options {
			if o.ID == a.Option {
				f(a.ID, o)
			}
		}
	}
}

func (row *pollRow) optionID(answer string) string {
	for _, a := range row.answers {
		if a.ID == answer {
			return a.Option
		}
	}
	option, _ := strings.CutPrefix(answer, pollAnswerPrefix)
	return option
}

func pollStart(question string, answers []pollAnswer, multi, hidden bool) event.PollStart {
	start := event.PollStart{Kind: pollKindDisclosed, MaxSelections: 1, Question: event.MSC1767Message{Text: question}}
	if hidden {
		start.Kind = pollKindUndisclosed
	}
	if multi {
		start.MaxSelections = max(2, len(answers))
	}
	for _, a := range answers {
		start.Answers = append(start.Answers, event.PollOption{ID: a.ID, MSC1767Message: event.MSC1767Message{Text: a.Text}})
	}
	return start
}

// pollCard identifies what Beeper shows, to find changes. It is kept with the
// message, which the framework updates only after an edit worked.
func pollCard(start event.PollStart) string {
	raw, _ := json.Marshal(start)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// render builds the poll for Beeper. A poll that hides its results is
// undisclosed until this account has voted.
func (row *pollRow) render(detail zalolib.PollDetail) event.PollStart {
	answers := make([]pollAnswer, 0, len(detail.Options))
	row.each(detail, func(id string, o zalolib.PollOption) {
		answers = append(answers, pollAnswer{ID: id, Text: o.Text})
	})
	return pollStart(detail.Question, answers, detail.MultiChoice, detail.Hidden())
}

func pollPart(start event.PollStart, remoteID string) *bridgev2.ConvertedMessagePart {
	question := start.Question.Text
	lines, items := []string{"📊 " + question}, ""
	for i, a := range start.Answers {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, a.Text))
		items += "<li>" + event.TextToHTML(a.Text) + "</li>"
	}
	return &bridgev2.ConvertedMessagePart{
		Type: event.EventUnstablePollStart,
		Content: &event.MessageEventContent{
			MsgType: event.MsgText, Body: strings.Join(lines, "\n"),
			Format: event.FormatHTML, FormattedBody: "<p>📊 " + event.TextToHTML(question) + "</p><ol>" + items + "</ol>",
		},
		Extra:      map[string]any{"org.matrix.msc3381.poll.start": start},
		DBMetadata: &MessageMetadata{RemoteID: remoteID, Preview: clipPreview(question), PollCard: pollCard(start)},
	}
}

// pollText is the text line for a poll event that Beeper can't show as a poll.
func pollText(p *zalolib.LivePoll) string {
	question := ""
	if p.Question != "" {
		question = ": " + p.Question
	}
	switch p.Action {
	case zalolib.PollCreate:
		return "📊 Poll" + question + "\nOpen Zalo to see the options and vote."
	case zalolib.PollShare:
		return "📊 Shared a poll" + question
	case zalolib.PollClose:
		return "📊 Closed a poll" + question
	default:
		return "📊 Poll activity" + question + "\nOpen Zalo to see it."
	}
}

func (c *ZaloClient) fetchPoll(ctx context.Context, chat, pollID string) (zalolib.PollDetail, error) {
	session, ok := c.session.(pollSession)
	if !ok {
		return zalolib.PollDetail{}, ErrNotImplemented
	}
	ctx, cancel := context.WithTimeout(ctx, pollDetailTimeout)
	defer cancel()
	detail, err := session.pollDetail(ctx, pollID)
	if err != nil {
		return detail, err
	}
	if detail.ID != pollID || (detail.GroupID != "" && zalolib.GroupConversationID(detail.GroupID) != chat) {
		return zalolib.PollDetail{}, errors.New("zalo: poll reply is about another poll")
	}
	return detail, nil
}

// bridgedPoll returns the Matrix message that shows a poll, or nil.
func (c *ZaloClient) bridgedPoll(ctx context.Context, row *pollRow) (*database.Message, error) {
	return c.bridgedPart(ctx, row.chat, row.message)
}

func (c *ZaloClient) bridgedPart(ctx context.Context, chat, remoteID string) (*database.Message, error) {
	key, err := c.portalKey(chat)
	if err != nil {
		return nil, err
	}
	id, err := MakeMessageID(key.ID, remoteID)
	if err != nil {
		return nil, err
	}
	part, err := c.login.Bridge.DB.Message.GetFirstPartByID(ctx, key.Receiver, id)
	if err != nil || part == nil || part.MXID == "" || part.HasFakeMXID() || part.Room != key {
		return nil, err
	}
	return part, nil
}

// dispatchPoll handles one stored poll event. It reports false if the event
// should be shown as a text line. Returning true without completing the event
// lets the inbox bring it back later.
func (c *ZaloClient) dispatchPoll(ctx context.Context, m zalolib.LiveMessage, turn inboxTurn) (bool, error) {
	s, login, chat, poll := c.connector.delivery, string(c.login.ID), m.ConversationID, m.Poll
	// This may be the echo of a poll that is being created in Beeper right now.
	// Look before reading the table, where the finished poll will be. Don't
	// hold a lock instead: queueing an event can wait for the portal, and the
	// portal waits for the creation.
	_, creating := c.pollCreating.Load(chat)
	row, err := s.findPoll(ctx, login, chat, poll.ID, "")
	if err != nil || (row == nil && creating) {
		return true, err
	}
	since := unixMillis(m.TimestampMillis)
	if since.Before(s.opened) {
		since = s.opened
	}
	if row != nil && !row.shown && row.message == m.ID() {
		return false, nil
	}
	// A later copy of the echo carries the id of the poll from Beeper.
	if row != nil && row.shown && (row.message != m.ID() || strings.HasPrefix(row.message, pollMessagePrefix)) {
		if poll.Action == zalolib.PollCreate {
			if err = s.linkPollMessage(ctx, login, row, m); err != nil {
				return true, err
			}
		}
		if part, err := c.bridgedPoll(ctx, row); err != nil {
			return true, err
		} else if part == nil {
			if done, err := c.restoreCreatedPoll(ctx, row); err != nil {
				return true, err
			} else if !done && time.Since(since) < pollMessageWait {
				return true, nil
			}
		}
		switch poll.Action {
		case zalolib.PollCreate:
			return true, s.complete(ctx, login, m)
		case zalolib.PollShare:
			return false, nil
		case zalolib.PollVote:
			// Beeper asks for the results itself.
			if !row.hidden {
				return true, s.complete(ctx, login, m)
			}
		}
		if err = c.refreshPoll(ctx, row); err != nil && time.Since(since) < pollDetailWait {
			return true, err
		}
		return true, s.complete(ctx, login, m)
	}
	own := row == nil || row.message == m.ID()
	if row != nil && row.shown {
		if part, err := c.bridgedPoll(ctx, row); err != nil {
			return true, err
		} else if part != nil {
			return true, s.complete(ctx, login, m)
		}
	}
	if state, err := recalled(ctx, s.db, login, liveIdentity(m)); err != nil {
		return true, err
	} else if state.found {
		return true, s.complete(ctx, login, m)
	}
	detail, err := c.fetchPoll(ctx, chat, poll.ID)
	if err != nil {
		if time.Since(since) < pollDetailWait && !errors.Is(err, ErrNotImplemented) {
			return true, err
		}
		c.login.Log.Warn().Err(err).Str("poll_id", poll.ID).Str("action", poll.Action).Msg("Showing a Zalo poll as text")
		if own {
			return false, s.savePoll(ctx, login, &pollRow{chat: chat, id: poll.ID, message: m.ID()})
		} else if poll.NamesSender() {
			return false, nil
		}
		// One line about activity in a poll that can't be read is enough.
		return true, s.complete(ctx, login, m)
	}
	if m.FromSelf && poll.Action == zalolib.PollCreate && row == nil {
		if adopted, err := c.adoptCreatedPoll(ctx, m, detail); err != nil {
			return true, err
		} else if adopted {
			return true, s.complete(ctx, login, m)
		}
	}
	return true, c.showPoll(ctx, m, detail, turn)
}

// showPoll queues the native poll for the event m. An older poll appears when
// something happens to it, from its creator: the event may be a vote.
func (c *ZaloClient) showPoll(ctx context.Context, m zalolib.LiveMessage, detail zalolib.PollDetail, turn inboxTurn) error {
	s, login := c.connector.delivery, string(c.login.ID)
	key, err := c.portalKey(m.ConversationID)
	if err != nil {
		return err
	}
	sender, err := c.liveSender(detail.Creator)
	if err != nil {
		return err
	}
	id, err := MakeMessageID(key.ID, m.ID())
	if err != nil {
		return err
	}
	row := &pollRow{chat: m.ConversationID, id: detail.ID, message: m.ID(), shown: true, hidden: detail.Hidden(), expires: detail.ExpiresMillis}
	row.matchAnswers(detail)
	start := row.render(detail)
	// Claim the poll before it is queued, so that the next event finds it.
	if err = s.savePoll(ctx, login, row); err != nil {
		return err
	}
	c.logPollFlags(detail)
	sentAt := liveTime(m.TimestampMillis)
	convert, posted := inTurn(c, m, turn, remoteSend{id, sender, sentAt}, func(_ context.Context, _ *bridgev2.Portal, _ bridgev2.MatrixAPI, part *bridgev2.ConvertedMessagePart) (*bridgev2.ConvertedMessage, error) {
		return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{part}}, nil
	})
	evt := &simplevent.Message[*bridgev2.ConvertedMessagePart]{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventMessage, PortalKey: key, CreatePortal: true, Sender: sender,
			Timestamp: sentAt, StreamOrder: sentAt.UnixMilli(), LogContext: pollLog(row, m.Poll.Action),
			PostHandleFunc: posted,
		},
		ID:                 id,
		Data:               pollPart(start, m.ID()),
		ConvertMessageFunc: convert,
	}
	if err = s.hold(ctx, login, m); err != nil {
		return err
	}
	if r := c.login.QueueRemoteEvent(evt); !r.Success || r.Ignored {
		return errors.New("poll rejected")
	}
	if detail.Over(time.Now()) {
		c.endPoll(row, sender)
	}
	return nil
}

func pollLog(row *pollRow, action string) func(zerolog.Context) zerolog.Context {
	chat, id := row.chat, row.id
	return func(log zerolog.Context) zerolog.Context {
		return log.Str("chat_id", chat).Str("poll_id", id).Str("poll_action", action)
	}
}

// logPollFlags records how a poll is set up. It must not name the poll, the
// group, the options or anybody.
func (c *ZaloClient) logPollFlags(detail zalolib.PollDetail) {
	c.login.Log.Info().
		Bool("hide_until_vote", detail.HidePreview).Bool("joined", detail.Joined).Bool("anonymous", detail.Anonymous).
		Bool("multiple", detail.MultiChoice).Bool("add_options", detail.AddOptions).Bool("closed", detail.Closed).
		Bool("deadline", detail.ExpiresMillis > 0).Strs("missing", detail.MissingFlags).Strs("other_fields", detail.OtherFields).
		Msg("Zalo poll settings")
}

func (c *ZaloClient) refreshPoll(ctx context.Context, row *pollRow) error {
	detail, err := c.fetchPoll(ctx, row.chat, row.id)
	if err != nil {
		return err
	}
	return c.syncPoll(ctx, row, detail)
}

// syncPoll brings the poll in Beeper up to date: added options, results that
// are no longer hidden, and the end of the poll. It doesn't touch the votes.
func (c *ZaloClient) syncPoll(ctx context.Context, row *pollRow, detail zalolib.PollDetail) error {
	part, err := c.bridgedPoll(ctx, row)
	if err != nil || part == nil {
		return err
	}
	changed := row.matchAnswers(detail) || row.hidden != detail.Hidden() || row.expires != detail.ExpiresMillis
	row.hidden, row.expires = detail.Hidden(), detail.ExpiresMillis
	if changed {
		if err = c.connector.delivery.savePoll(ctx, string(c.login.ID), row); err != nil {
			return err
		}
	}
	start := row.render(detail)
	current := func(part *database.Message) bool {
		meta, ok := part.Metadata.(*MessageMetadata)
		return ok && meta != nil && meta.PollCard == pollCard(start)
	}
	if !current(part) {
		c.login.QueueRemoteEvent(&simplevent.Message[*bridgev2.ConvertedMessagePart]{
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventEdit, PortalKey: part.Room, Timestamp: time.Now(),
				Sender: bridgev2.EventSender{ForceEditOrigSender: true}, LogContext: pollLog(row, "edit"),
			},
			Data: pollPart(start, row.message), ID: part.ID, TargetMessage: part.ID,
			ConvertEditFunc: func(_ context.Context, _ *bridgev2.Portal, _ bridgev2.MatrixAPI, existing []*database.Message, data *bridgev2.ConvertedMessagePart) (*bridgev2.ConvertedEdit, error) {
				if current(existing[0]) {
					return nil, bridgev2.ErrIgnoringRemoteEvent
				}
				edit := data.ToEditPart(existing[0])
				edit.TopLevelExtra = map[string]any{"com.beeper.dont_render_edited": true}
				return &bridgev2.ConvertedEdit{ModifiedParts: []*bridgev2.ConvertedEditPart{edit}}, nil
			},
		})
	}
	if detail.Over(time.Now()) && !row.ended {
		sender, err := c.liveSender(string(part.SenderID))
		if err != nil {
			return err
		}
		c.endPoll(row, sender)
	}
	return nil
}

// endPoll marks the poll as ended in the timeline. It comes from the poll's
// sender, because clients ignore other people who end a poll.
func (c *ZaloClient) endPoll(row *pollRow, sender bridgev2.EventSender) {
	key, err := c.portalKey(row.chat)
	if err != nil {
		return
	}
	ended := *row
	ended.ended = true
	remoteID := pollEndPrefix + row.id
	id, err := MakeMessageID(key.ID, remoteID)
	if err != nil {
		return
	}
	now := time.Now()
	c.login.QueueRemoteEvent(&simplevent.Message[*pollRow]{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventMessage, PortalKey: key, Sender: sender,
			Timestamp: now, StreamOrder: now.UnixMilli(), LogContext: pollLog(row, "end"),
			PostHandleFunc: func(ctx context.Context, _ *bridgev2.Portal) {
				if part, err := c.bridgedPart(ctx, ended.chat, remoteID); err == nil && part != nil {
					_, _ = c.connector.delivery.db.Exec(ctx, "UPDATE zalo_poll SET ended=true WHERE login_id=$1 AND chat=$2 AND poll_id=$3", c.login.ID, ended.chat, ended.id)
				}
			},
		},
		Data: &ended, ID: id,
		ConvertMessageFunc: func(ctx context.Context, _ *bridgev2.Portal, _ bridgev2.MatrixAPI, row *pollRow) (*bridgev2.ConvertedMessage, error) {
			start, err := c.bridgedPoll(ctx, row)
			if err != nil {
				return nil, err
			} else if start == nil {
				return nil, bridgev2.ErrIgnoringRemoteEvent
			}
			return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{{
				Type: event.EventUnstablePollEnd,
				Content: &event.MessageEventContent{MsgType: event.MsgNotice, Body: "Poll ended",
					RelatesTo: &event.RelatesTo{Type: event.RelReference, EventID: start.MXID}},
				Extra: map[string]any{"org.matrix.msc3381.poll.end": map[string]any{}},
			}}}, nil
		},
	})
}

// pollControls looks for poll changes in one frame of controls. It runs in the
// socket's read loop, so it must not block. The web client treats a poll
// control like the message; no real one has been seen, so it only refreshes a
// poll that Beeper already shows.
func (c *ZaloClient) pollControls(items []any) {
	if c.connector == nil || c.connector.delivery == nil {
		return
	}
	for _, item := range items {
		ctrl, _ := item.(map[string]any)
		chat, poll, ok := zalolib.ParsePollControl(ctrl)
		if !ok {
			continue
		}
		log := c.login.Log.Debug().Bool("readable", chat != "" && poll != nil)
		if poll != nil {
			log.Str("action", poll.Action)
		}
		log.Msg("Zalo poll control")
		if chat == "" || poll == nil {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(c.login.Log.WithContext(context.Background()), 2*pollDetailTimeout)
			defer cancel()
			if err := c.pollControl(ctx, chat, poll.ID); err != nil {
				c.login.Log.Warn().Err(err).Msg("Failed to refresh a Zalo poll")
			}
		}()
	}
}

func (c *ZaloClient) pollControl(ctx context.Context, chat, pollID string) error {
	row, err := c.connector.delivery.findPoll(ctx, string(c.login.ID), chat, pollID, "")
	if err != nil || row == nil || !row.shown {
		return err
	}
	return c.refreshPoll(ctx, row)
}

var _ bridgev2.PollResultsFetchingNetworkAPI = (*ZaloClient)(nil)

// pollFor finds the poll that a Matrix message shows.
func (c *ZaloClient) pollFor(ctx context.Context, portal *bridgev2.Portal, msg *database.Message) (*pollRow, error) {
	if c == nil || c.login == nil || c.connector == nil || c.connector.delivery == nil || portal == nil || portal.Portal == nil || msg == nil {
		return nil, ErrNotImplemented
	}
	chat, remoteID, err := ParseMessageID(msg.ID)
	if err != nil || chat != portal.ID || msg.Room != portal.PortalKey {
		return nil, nil
	}
	return c.connector.delivery.findPoll(ctx, string(c.login.ID), string(chat), "", remoteID)
}

// FetchPollResults answers Beeper, which asks every minute while a poll is on
// the screen and after each vote.
func (c *ZaloClient) FetchPollResults(ctx context.Context, portal *bridgev2.Portal, msg *database.Message) (*bridgev2.PollResults, error) {
	row, err := c.pollFor(ctx, portal, msg)
	if err != nil || row == nil {
		return nil, err
	}
	detail, err := c.fetchPoll(ctx, row.chat, row.id)
	if err != nil {
		return nil, err
	}
	// An event may have been missed. The results are still right without it.
	if err = c.syncPoll(ctx, row, detail); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to update a Zalo poll")
	}
	return c.pollResults(row, detail), nil
}

func (c *ZaloClient) pollResults(row *pollRow, detail zalolib.PollDetail) *bridgev2.PollResults {
	results := &bridgev2.PollResults{Closed: detail.Over(time.Now())}
	hidden := detail.Hidden()
	row.matchAnswers(detail)
	if !hidden {
		results.TotalVoters = detail.Voters()
	}
	row.each(detail, func(id string, o zalolib.PollOption) {
		answer := &bridgev2.PollAnswerResult{ID: id}
		if !hidden {
			answer.Voters, answer.Chosen = o.Votes, o.Chosen(string(c.remoteUserID))
			for _, uid := range o.Voters {
				if sender, err := c.liveSender(uid); err == nil {
					answer.RecentVoters = append(answer.RecentVoters, sender.Sender)
				}
			}
		}
		results.Answers = append(results.Answers, answer)
	})
	return results
}
