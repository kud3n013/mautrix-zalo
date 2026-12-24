// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// zalo_poll_send remembers each poll created in Beeper. The row is written as
// uncertain before the request, so a restart or a repeated Matrix event can't
// create a second poll in the group. settings has what the user chose with the
// poll command, until the poll in Zalo has been compared with it.
const pollSendSchema = `CREATE TABLE IF NOT EXISTS zalo_poll_send (
 login_id TEXT NOT NULL, mxid TEXT NOT NULL, chat TEXT NOT NULL, room TEXT NOT NULL,
 sender TEXT NOT NULL, txn TEXT NOT NULL, question TEXT NOT NULL, answers TEXT NOT NULL,
 multi BOOLEAN NOT NULL, state TEXT NOT NULL, poll_id TEXT NOT NULL DEFAULT '', ts BIGINT NOT NULL,
 settings TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(login_id,mxid))`

const (
	// pollSourceChatBar is CREATE_POLL_SRC_CHAT_BAR in the web client: the
	// poll button next to the message box.
	pollSourceChatBar = 1
	// pollClosed is the error for a poll that is closed or locked.
	pollClosed = 166

	pollMappingWait = 30 * time.Second
	pollAdoptWindow = 5 * time.Minute
	pollSendTimeout = 45 * time.Second
)

func pollError(text string, certain bool) error {
	return bridgev2.WrapErrorInStatus(errors.New(text)).WithStatus(event.MessageStatusFail).
		WithIsCertain(certain).WithErrorAsMessage().WithErrorReason(event.MessageStatusNetworkError)
}

func pollUnsupported(text string) error {
	return bridgev2.WrapErrorInStatus(errors.New(text)).WithStatus(event.MessageStatusFail).
		WithIsCertain(true).WithErrorAsMessage().WithErrorReason(event.MessageStatusUnsupported)
}

var (
	errPollGroupOnly  = pollUnsupported("Zalo only has polls in groups")
	errPollHiddenKind = pollUnsupported("Zalo can't hide the results until the poll ends")
	errPollLimit      = pollUnsupported("Zalo polls allow one choice or any number of choices, not a limit in between")
	errPollQuestion   = pollUnsupported(fmt.Sprintf("a Zalo poll needs a question of at most %d characters", zalolib.PollQuestionLength))
	errPollOptions    = pollUnsupported(fmt.Sprintf("a Zalo poll needs %d to %d different options of at most %d characters", zalolib.PollMinOptions, zalolib.PollMaxOptions, zalolib.PollOptionLength))
	errPollNotShown   = pollUnsupported("this message isn't a Zalo poll that the bridge can vote in")
	errPollOver       = pollUnsupported("this poll is closed")
	errPollFinalVote  = pollUnsupported("this poll hides its results until you vote, and Zalo doesn't let you change the vote afterwards")
	errPollOneChoice  = pollUnsupported("this poll allows only one choice")
	errPollOldOption  = pollUnsupported("this option is no longer in the Zalo poll")

	errPollNotSent       = pollError("the request could not be sent to Zalo", true)
	errPollNoReply       = pollError("Zalo didn't answer", false)
	errPollUnreadable    = pollError("the bridge couldn't read this poll from Zalo, so your vote was not sent", true)
	errPollVoteUnknown   = pollError("Zalo didn't confirm the vote. Check the poll in Zalo", false)
	errPollVoteIgnored   = pollError("Zalo accepted the request but didn't change your vote", true)
	errPollCreateUnknown = pollError("Zalo didn't confirm the poll. Check the group in Zalo before you create it again", false)

	errPollSettingsOld = pollError("the settings you chose for this poll are more than an hour old, so the poll was not created. Send them again with !zalo poll, or send !zalo poll reset for an ordinary poll", true)
	// The settings went with the first attempt.
	errPollCreateUnknownSettings = pollError("Zalo didn't confirm the poll. Check the group in Zalo before you create it again. In that case, choose its settings again first", false)
)

// pollRefused is an answer from Zalo with an error code.
type pollRefused struct{ code int64 }

func (e pollRefused) Error() string { return fmt.Sprintf("zalo: poll error %d", e.code) }

// pollRequest makes one attempt. Its errors never contain the request.
func (s *liveSession) pollRequest(ctx context.Context, method, path string, payload map[string]any) (map[string]any, error) {
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.GroupPoll, firstOr(s.meta.ServiceMap.Group, ""))
	payload["imei"] = s.meta.IMEI
	s.mu.RUnlock()
	return s.pollRequestTo(ctx, method, host, path, payload)
}

func (s *liveSession) pollRequestTo(ctx context.Context, method, host, path string, payload map[string]any) (map[string]any, error) {
	if host == "" {
		return nil, errPollNotSent
	}
	response, err := s.encryptedRequest(ctx, method, host, path, payload)
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" {
		return nil, errPollNotSent
	} else if err != nil {
		zerolog.Ctx(ctx).Warn().Str("path", path).Str("error", stripQuery(err.Error())).Msg("Zalo poll request failed")
		return nil, errPollNoReply
	}
	if code := responseCode(response); code != 0 {
		return nil, pollRefused{code}
	}
	return responseData(response), nil
}

func (s *liveSession) pollDetail(ctx context.Context, pollID string) (zalolib.PollDetail, error) {
	data, err := s.pollRequest(ctx, "GET", "/api/poll/detail", map[string]any{"poll_id": json.Number(pollID)})
	if err != nil {
		return zalolib.PollDetail{}, err
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return zalolib.PollDetail{}, err
	}
	return zalolib.ParsePollDetail(raw)
}

// votePoll replaces the whole selection. An empty one withdraws the vote.
func (s *liveSession) votePoll(ctx context.Context, pollID string, options []string) error {
	ids := make([]json.Number, len(options))
	for i, option := range options {
		ids[i] = json.Number(option)
	}
	_, err := s.pollRequest(ctx, "GET", "/api/poll/vote", map[string]any{"poll_id": json.Number(pollID), "option_ids": ids})
	return err
}

type newPoll struct {
	Question string
	Options  []string
	Multi    bool
	Settings pollSettings
}

// createPoll sends the web client's defaults, except that others can't add
// options unless the user asked for it, so the poll stays as written. The
// deadline is an absolute time in milliseconds. pinAct stays off, because the
// web client pins a poll with a request of its own as well: see pinPoll.
func (s *liveSession) createPoll(ctx context.Context, chatID string, poll newPoll) (string, error) {
	data, err := s.pollRequest(ctx, "POST", "/api/poll/create", map[string]any{
		"group_id": strings.TrimPrefix(chatID, zalolib.GroupIDPrefix),
		"question": poll.Question, "options": poll.Options, "expired_time": poll.Settings.Expires, "pinAct": false,
		"allow_multi_choices": poll.Multi, "allow_add_new_option": poll.Settings.AddOptions, "is_hide_vote_preview": poll.Settings.HideResults,
		"is_anonymous": poll.Settings.Anonymous, "poll_type": 0, "src": pollSourceChatBar,
	})
	if err != nil {
		return "", err
	}
	pollID := firstString(data, "poll_id")
	if strings.Trim(pollID, "0123456789") != "" || strings.Trim(pollID, "0") == "" {
		return "", errPollNoReply
	}
	return pollID, nil
}

var _ bridgev2.PollHandlingNetworkAPI = (*ZaloClient)(nil)

func sameOptions(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// HandleMatrixPollVote sends the selection from Beeper, which is always the
// complete one.
func (c *ZaloClient) HandleMatrixPollVote(ctx context.Context, msg *bridgev2.MatrixPollVote) (*bridgev2.MatrixMessageResponse, error) {
	row, err := c.pollFor(ctx, msg.Portal, msg.VoteTo)
	if err != nil {
		return nil, err
	} else if row == nil {
		return nil, errPollNotShown
	}
	session, ok := c.session.(pollSession)
	if !ok {
		return nil, ErrNotImplemented
	}
	lock := c.outgoingLock(row.chat)
	lock.Lock()
	defer lock.Unlock()
	ctx, cancel := context.WithTimeout(ctx, pollSendTimeout)
	defer cancel()
	if err = c.vote(ctx, session, row, msg.Content.Response.Answers); err != nil {
		return nil, err
	}
	// The framework stores every handled event as a message. This one gets an
	// id of its own, so that deleting it can't recall the poll.
	voteID, err := MakeMessageID(msg.Portal.ID, "vote:"+nextClientID())
	if err != nil {
		return nil, err
	}
	now := time.Now()
	return &bridgev2.MatrixMessageResponse{
		DB:          &database.Message{ID: voteID, SenderID: c.remoteUserID, Timestamp: now, Metadata: &MessageMetadata{}},
		StreamOrder: now.UnixMilli(),
	}, nil
}

func (c *ZaloClient) vote(ctx context.Context, session pollSession, row *pollRow, answers []string) error {
	detail, err := c.fetchPoll(ctx, row.chat, row.id)
	if refused := (pollRefused{}); errors.As(err, &refused) && refused.code == pollClosed {
		return errPollOver
	} else if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to read a Zalo poll before voting")
		return errPollUnreadable
	}
	if detail.Over(time.Now()) {
		return errPollOver
	}
	if row.matchAnswers(detail) {
		if err = c.connector.delivery.savePoll(ctx, string(c.login.ID), row); err != nil {
			return err
		}
	}
	wanted := []string{}
	for _, answer := range answers {
		option := row.optionID(answer)
		if !slices.ContainsFunc(detail.Options, func(o zalolib.PollOption) bool { return o.ID == option }) {
			return errPollOldOption
		}
		if !slices.Contains(wanted, option) {
			wanted = append(wanted, option)
		}
	}
	if len(wanted) > 1 && !detail.MultiChoice {
		return errPollOneChoice
	}
	self := string(c.remoteUserID)
	if sameOptions(wanted, detail.Choice(self)) {
		return nil
	}
	if detail.HidePreview && detail.Joined {
		return errPollFinalVote
	}
	err = session.votePoll(ctx, row.id, wanted)
	var refused pollRefused
	switch {
	case errors.As(err, &refused) && refused.code == pollClosed:
		return errPollOver
	case errors.As(err, &refused):
		return pollError(fmt.Sprintf("Zalo refused the vote (error %d)", refused.code), true)
	case errors.Is(err, errPollNotSent):
		return errPollNotSent
	}
	// Zalo's error code 0 doesn't prove that the vote counts, and a lost reply
	// doesn't prove the opposite. The poll itself tells.
	after, readErr := c.fetchPoll(ctx, row.chat, row.id)
	switch {
	case readErr == nil && sameOptions(wanted, after.Choice(self)):
		return nil
	case err == nil && readErr == nil:
		return errPollVoteIgnored
	default:
		return errPollVoteUnknown
	}
}

// readNewPoll checks a poll from Beeper against what Zalo can represent.
func readNewPoll(start event.PollStart) (newPoll, []pollAnswer, error) {
	poll := newPoll{Question: strings.TrimSpace(start.Question.GetText())}
	if start.Kind == pollKindUndisclosed {
		return poll, nil, errPollHiddenKind
	}
	length := func(s string) int { return len(utf16.Encode([]rune(s))) }
	if n := length(poll.Question); n == 0 || n > zalolib.PollQuestionLength {
		return poll, nil, errPollQuestion
	}
	if n := len(start.Answers); n < zalolib.PollMinOptions || n > zalolib.PollMaxOptions {
		return poll, nil, errPollOptions
	}
	answers := make([]pollAnswer, 0, len(start.Answers))
	for _, a := range start.Answers {
		answer := pollAnswer{ID: a.ID, Text: strings.TrimSpace(a.GetText())}
		n := length(answer.Text)
		same := func(b pollAnswer) bool { return b.ID == answer.ID || b.Text == answer.Text }
		if answer.ID == "" || n == 0 || n > zalolib.PollOptionLength || slices.ContainsFunc(answers, same) {
			return poll, nil, errPollOptions
		}
		answers = append(answers, answer)
		poll.Options = append(poll.Options, answer.Text)
	}
	// max_selections is 1 if it is left out.
	poll.Multi = start.MaxSelections > 1
	if poll.Multi && start.MaxSelections < len(answers) {
		return poll, nil, errPollLimit
	}
	return poll, answers, nil
}

type pollJob struct {
	mxid, chat, room, sender, txn, question, state, pollID string
	answers                                                []pollAnswer
	multi                                                  bool
	ts                                                     int64
	settings                                               pollSettings
}

const pollJobColumns = "mxid,chat,room,sender,txn,question,answers,multi,state,poll_id,ts,settings"

func scanPollJob(row interface{ Scan(...any) error }) (*pollJob, error) {
	var j pollJob
	var answers, settings string
	err := row.Scan(&j.mxid, &j.chat, &j.room, &j.sender, &j.txn, &j.question, &answers, &j.multi, &j.state, &j.pollID, &j.ts, &settings)
	if err == nil {
		err = json.Unmarshal([]byte(answers), &j.answers)
	}
	if err == nil {
		j.settings, err = decodePollSettings(settings)
	}
	return &j, err
}

// HandleMatrixPollStart creates a poll. It never repeats a request that may
// have worked: nobody can quietly take back a second poll in a group.
func (c *ZaloClient) HandleMatrixPollStart(ctx context.Context, msg *bridgev2.MatrixPollStart) (*bridgev2.MatrixMessageResponse, error) {
	if c == nil || c.login == nil || c.connector == nil || c.connector.delivery == nil || c.remoteUserID == "" || msg.Portal == nil || msg.Portal.Portal == nil {
		return nil, ErrNotImplemented
	}
	session, ok := c.session.(pollSession)
	if !ok {
		return nil, ErrNotImplemented
	}
	chat := string(msg.Portal.ID)
	if !zalolib.IsGroupConversationID(chat) {
		return nil, errPollGroupOnly
	}
	if msg.Event == nil || msg.Event.ID == "" || msg.Event.RoomID == "" || msg.Portal.MXID != msg.Event.RoomID {
		return nil, errors.New("zalo: missing outgoing event identity")
	}
	poll, answers, err := readNewPoll(msg.Content.PollStart)
	if err != nil {
		return nil, err
	}
	rawAnswers, err := json.Marshal(answers)
	if err != nil {
		return nil, err
	}
	lock := c.outgoingLock(chat)
	lock.Lock()
	defer lock.Unlock()
	c.pollCreating.Store(chat, true)
	defer c.pollCreating.Delete(chat)
	s, login := c.connector.delivery, string(c.login.ID)
	job := &pollJob{mxid: string(msg.Event.ID), chat: chat, room: string(msg.Event.RoomID), sender: string(msg.Event.Sender), txn: string(msg.InputTransactionID),
		question: poll.Question, answers: answers, multi: poll.Multi, ts: time.Now().UnixMilli()}
	fresh := false
	err = s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		var known int
		if err := s.db.QueryRow(ctx, "SELECT COUNT(*) FROM zalo_poll_send WHERE login_id=$1 AND mxid=$2", login, job.mxid).Scan(&known); err != nil || known > 0 {
			return err
		}
		var err error
		if job.settings, err = s.takePollSettings(ctx, login, chat, time.UnixMilli(job.ts)); err != nil {
			return err
		}
		_, err = s.db.Exec(ctx, `INSERT INTO zalo_poll_send(login_id,`+pollJobColumns+`) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,'uncertain','',$10,$11)`,
			login, job.mxid, job.chat, job.room, job.sender, job.txn, job.question, string(rawAnswers), job.multi, job.ts, job.settings.encode())
		fresh = err == nil
		return err
	})
	if err != nil {
		return nil, err
	}
	if !fresh {
		// Matrix delivered the same event again.
		old, err := scanPollJob(s.db.QueryRow(ctx, "SELECT "+pollJobColumns+" FROM zalo_poll_send WHERE login_id=$1 AND mxid=$2", login, job.mxid))
		if err != nil {
			return nil, err
		} else if old.pollID == "" || old.chat != chat {
			return nil, old.unknown()
		}
		return c.createdPollResponse(msg.Portal.ID, old)
	}
	sendCtx, cancel := context.WithTimeout(ctx, pollSendTimeout)
	defer cancel()
	poll.Settings = job.settings
	job.pollID, err = session.createPoll(sendCtx, chat, poll)
	// The poll may exist from here on, whatever happens to this request.
	ctx = context.WithoutCancel(ctx)
	var refused pollRefused
	if errors.As(err, &refused) || errors.Is(err, errPollNotSent) {
		dbErr := s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
			if _, err := s.db.Exec(ctx, "DELETE FROM zalo_poll_send WHERE login_id=$1 AND mxid=$2", login, job.mxid); err != nil {
				return err
			}
			return s.returnPollSettings(ctx, login, chat, job.settings)
		})
		if dbErr != nil {
			return nil, dbErr
		}
		if refused.code != 0 {
			return nil, pollError(fmt.Sprintf("Zalo refused to create the poll (error %d). You may not be allowed to create polls in this group", refused.code), true)
		}
		return nil, errPollNotSent
	} else if err != nil {
		return nil, job.unknown()
	}
	row, err := s.acceptPoll(ctx, login, job)
	if err != nil {
		c.login.Log.Err(err).Str("poll_id", job.pollID).Msg("Failed to record a poll created in Zalo")
		return nil, job.unknown()
	}
	// Learn the option ids now. If this fails, the next read does it.
	if detail, err := c.fetchPoll(ctx, chat, row.id); err != nil {
		c.login.Log.Warn().Err(err).Str("poll_id", row.id).Msg("Failed to read a new Zalo poll")
	} else if row.matchAnswers(detail) {
		if err = s.savePoll(ctx, login, row); err != nil {
			c.login.Log.Err(err).Msg("Failed to save the options of a new Zalo poll")
		}
	}
	return c.createdPollResponse(msg.Portal.ID, job)
}

func (j *pollJob) unknown() error {
	if j.settings == (pollSettings{}) {
		return errPollCreateUnknown
	}
	return errPollCreateUnknownSettings
}

func (c *ZaloClient) createdPollResponse(chat networkid.PortalID, job *pollJob) (*bridgev2.MatrixMessageResponse, error) {
	part, err := c.createdPollMessage(chat, job)
	if err != nil {
		return nil, err
	}
	return &bridgev2.MatrixMessageResponse{DB: part, StreamOrder: job.ts}, nil
}

func (c *ZaloClient) createdPollMessage(chat networkid.PortalID, job *pollJob) (*database.Message, error) {
	remoteID := pollMessagePrefix + job.pollID
	mid, err := MakeMessageID(chat, remoteID)
	return &database.Message{ID: mid, SenderID: c.remoteUserID, Timestamp: time.UnixMilli(job.ts),
		Metadata: &MessageMetadata{RemoteID: remoteID, Preview: clipPreview(job.question), PollCard: pollCard(pollStart(job.question, job.answers, job.multi, false))}}, err
}

// acceptPoll records the poll id of a new poll and links it to its message.
func (s *deliveryStore) acceptPoll(ctx context.Context, login string, job *pollJob) (*pollRow, error) {
	row := &pollRow{chat: job.chat, id: job.pollID, message: pollMessagePrefix + job.pollID, shown: true, answers: job.answers, expires: job.settings.Expires}
	return row, s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		if _, err := s.db.Exec(ctx, "UPDATE zalo_poll_send SET state='accepted',poll_id=$3 WHERE login_id=$1 AND mxid=$2", login, job.mxid, job.pollID); err != nil {
			return err
		}
		return s.savePoll(ctx, login, row)
	})
}

// linkPollMessage lets replies, reactions and recalls find a poll created in
// Beeper by the message ids that arrive with its echo.
func (s *deliveryStore) linkPollMessage(ctx context.Context, login string, row *pollRow, m zalolib.LiveMessage) error {
	if m.MsgID == "" || !strings.HasPrefix(row.message, pollMessagePrefix) {
		return nil
	}
	_, err := s.db.Exec(ctx, "UPDATE zalo_message_alias SET canonical=$4 WHERE login_id=$1 AND chat=$2 AND server_id=$3", login, row.chat, m.MsgID, row.message)
	return err
}

// adoptCreatedPoll links the echo of a poll whose creation was not confirmed.
// The echo has nothing from the request except its content, so the question,
// every option and the time have to match exactly one attempt. The settings
// don't take part: Zalo may ignore one, and the user has to hear about that.
func (c *ZaloClient) adoptCreatedPoll(ctx context.Context, m zalolib.LiveMessage, detail zalolib.PollDetail) (bool, error) {
	s, login := c.connector.delivery, string(c.login.ID)
	window := pollAdoptWindow.Milliseconds()
	rows, err := s.db.Query(ctx, "SELECT "+pollJobColumns+" FROM zalo_poll_send WHERE login_id=$1 AND chat=$2 AND state='uncertain' AND ts BETWEEN $3 AND $4",
		login, m.ConversationID, m.TimestampMillis-window, m.TimestampMillis+window)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var match *pollJob
	for rows.Next() {
		job, err := scanPollJob(rows)
		if err != nil {
			return false, err
		}
		// The order can have changed already.
		var sent, found []string
		for _, a := range job.answers {
			sent = append(sent, a.Text)
		}
		for _, o := range detail.Options {
			found = append(found, o.Text)
		}
		same := sameOptions(sent, found)
		if job.settings.AddOptions {
			// Somebody may have added one already.
			same = !slices.ContainsFunc(sent, func(o string) bool { return !slices.Contains(found, o) })
		}
		if job.question != detail.Question || job.multi != detail.MultiChoice || !same {
			continue
		}
		if match != nil {
			return false, nil
		}
		match = job
	}
	if err = rows.Err(); err != nil || match == nil {
		return false, err
	}
	_ = rows.Close()
	match.pollID = detail.ID
	row, err := s.acceptPoll(ctx, login, match)
	if err != nil {
		return false, err
	}
	if row.matchAnswers(detail) {
		if err = s.savePoll(ctx, login, row); err != nil {
			return false, err
		}
	}
	if err = s.linkPollMessage(ctx, login, row, m); err != nil {
		return false, err
	}
	return true, c.insertCreatedPoll(ctx, match)
}

// restoreCreatedPoll adds the Matrix message of a poll from Beeper if a crash
// kept the framework from saving it. It reports false if there is none to add.
func (c *ZaloClient) restoreCreatedPoll(ctx context.Context, row *pollRow) (bool, error) {
	if !strings.HasPrefix(row.message, pollMessagePrefix) {
		return false, nil
	}
	job, err := scanPollJob(c.connector.delivery.db.QueryRow(ctx, "SELECT "+pollJobColumns+" FROM zalo_poll_send WHERE login_id=$1 AND chat=$2 AND poll_id=$3", c.login.ID, row.chat, row.id))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if time.Since(time.UnixMilli(job.ts)) < pollMappingWait {
		// The framework is probably about to save it.
		return false, nil
	}
	return true, c.insertCreatedPoll(ctx, job)
}

func (c *ZaloClient) insertCreatedPoll(ctx context.Context, job *pollJob) error {
	br := c.login.Bridge
	key, err := c.portalKey(job.chat)
	if err != nil {
		return err
	}
	portal, err := br.GetExistingPortalByKey(ctx, key)
	if err != nil {
		return err
	} else if portal == nil || portal.MXID != id.RoomID(job.room) {
		return errors.New("zalo: the room of a new poll changed")
	}
	if _, err = br.GetGhostByID(ctx, c.remoteUserID); err != nil {
		return err
	}
	part, err := c.createdPollMessage(key.ID, job)
	if err != nil {
		return err
	}
	part.MXID, part.Room, part.SenderMXID, part.SendTxnID = id.EventID(job.mxid), key, id.UserID(job.sender), networkid.RawTransactionID(job.txn)
	if err = br.DB.Message.Insert(ctx, part); err != nil {
		return err
	}
	br.Matrix.SendMessageStatus(ctx, &bridgev2.MessageStatus{Status: event.MessageStatusSuccess}, &bridgev2.MessageStatusEventInfo{
		RoomID: portal.MXID, SourceEventID: part.MXID, Sender: part.SenderMXID, EventType: event.EventUnstablePollStart, StreamOrder: job.ts})
	return nil
}
