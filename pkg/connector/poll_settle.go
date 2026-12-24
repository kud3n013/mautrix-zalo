// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// What a poll still needs after it was created: a look at whether Zalo took
// over the settings, the pin, and its end in Beeper when the deadline passes.

const (
	pollCheckInterval = 5 * time.Second
	// pollEndWindow is how long the bridge keeps trying to end a poll in
	// Beeper after its deadline. Results that Beeper asks for later also do it.
	pollEndWindow = 7 * 24 * time.Hour

	// pollTopicType is POLL_TOPIC in the web client, the kind of a pinned item.
	pollTopicType = "3"
	// pinNotAllowed is NOT_ALLOW in the web client's list of pin errors.
	pinNotAllowed = 166
	// pinListUnchanged is UP_TO_DATE there: the group's pins still have the
	// version of the request.
	pinListUnchanged = 265
	// defaultGroupBoardHost is for sessions stored before the bridge kept the
	// host of the pin service.
	defaultGroupBoardHost = "https://groupboard-wpa.chat.zalo.me"
)

var (
	errPinFull    = errors.New("the group has no room for another pin")
	errPinIgnored = errors.New("Zalo accepted the pin but doesn't list it")
)

type pollPinner interface {
	pinPoll(ctx context.Context, chatID, pollID string) error
}

func (s *liveSession) boardRequest(ctx context.Context, path string, payload map[string]any) (map[string]any, error) {
	s.mu.RLock()
	host := firstOr(s.meta.ServiceMap.GroupBoard, defaultGroupBoardHost)
	s.mu.RUnlock()
	return s.pollRequestTo(ctx, "GET", host, path, payload)
}

// pinned reads the group's pins and looks for the poll.
func (s *liveSession) pinned(ctx context.Context, group, pollID string) (found, full bool, err error) {
	s.mu.RLock()
	imei := s.meta.IMEI
	s.mu.RUnlock()
	data, err := s.boardRequest(ctx, "/api/board/pin/list", map[string]any{"groupId": group, "boardVersion": 0, "imei": imei})
	if refused := (pollRefused{}); errors.As(err, &refused) && refused.code == pinListUnchanged {
		// Version 0 is a group that never had a pin.
		return false, false, nil
	} else if err != nil {
		return false, false, err
	}
	items := mapSlice(data["items"])
	for _, item := range items {
		if firstString(item, "id") == pollID && firstString(item, "type") == pollTopicType {
			found = true
		}
	}
	limit := number(data["pinLimit"])
	return found, limit > 0 && int64(len(items)) >= limit, nil
}

// pinPoll pins an existing poll like the web client, which also counts the pins
// itself. Reading the list first makes a repetition harmless.
func (s *liveSession) pinPoll(ctx context.Context, chatID, pollID string) error {
	group := strings.TrimPrefix(chatID, zalolib.GroupIDPrefix)
	if found, full, err := s.pinned(ctx, group, pollID); err != nil || found {
		return err
	} else if full {
		return errPinFull
	}
	_, pinErr := s.boardRequest(ctx, "/api/board/pinv2", map[string]any{"grid": group, "topicId": json.Number(pollID), "type": json.Number(pollTopicType)})
	if refused := (pollRefused{}); errors.As(pinErr, &refused) {
		return pinErr
	}
	// Neither error code 0 nor a lost reply proves anything. The list does.
	found, _, err := s.pinned(ctx, group, pollID)
	switch {
	case err == nil && found:
		return nil
	case pinErr != nil:
		return pinErr
	case err != nil:
		return err
	}
	return errPinIgnored
}

func pinProblem(err error) string {
	var refused pollRefused
	switch {
	case errors.Is(err, errPinFull):
		return "the poll is not pinned, because the group already has as many pins as Zalo allows"
	case errors.As(err, &refused) && refused.code == pinNotAllowed:
		return "the poll is not pinned, because Zalo doesn't let you pin in this group"
	case errors.As(err, &refused):
		return fmt.Sprintf("the poll is not pinned (Zalo error %d)", refused.code)
	case errors.Is(err, errPinIgnored), errors.Is(err, errPollNotSent):
		return "the poll is not pinned"
	}
	return "the bridge couldn't confirm that the poll is pinned"
}

// runPolls also picks up what a restart interrupted.
func (c *ZaloClient) runPolls(ctx context.Context) {
	ends := pollEnds{}
	ticker := time.NewTicker(pollCheckInterval)
	defer ticker.Stop()
	for {
		if err := c.settlePolls(ctx); err != nil && ctx.Err() == nil {
			c.login.Log.Err(err).Msg("Failed to check the settings of a new Zalo poll")
		}
		if err := c.endDuePolls(ctx, ends, time.Now()); err != nil && ctx.Err() == nil {
			c.login.Log.Err(err).Msg("Failed to look for Zalo polls that ended")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// settlePolls handles the new polls that have settings from the command.
func (c *ZaloClient) settlePolls(ctx context.Context) error {
	s, login := c.connector.delivery, c.loginID()
	rows, err := s.db.Query(ctx, "SELECT "+pollJobColumns+" FROM zalo_poll_send WHERE login_id=$1 AND state='accepted' AND settings<>'' ORDER BY ts", login)
	if err != nil {
		return err
	}
	defer rows.Close()
	var jobs []*pollJob
	for rows.Next() {
		job, err := scanPollJob(rows)
		if err != nil {
			return err
		}
		jobs = append(jobs, job)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	var firstErr error
	for _, job := range jobs {
		if done, err := c.settlePoll(ctx, job); err != nil {
			firstErr = errors.Join(firstErr, err)
		} else if done {
			if _, err = s.db.Exec(ctx, "UPDATE zalo_poll_send SET settings='' WHERE login_id=$1 AND mxid=$2", login, job.mxid); err != nil {
				firstErr = errors.Join(firstErr, err)
			}
		}
	}
	return firstErr
}

// settlePoll reads the poll back, because error code 0 doesn't prove that Zalo
// took over a setting. It reports false if it has to try again later.
func (c *ZaloClient) settlePoll(ctx context.Context, job *pollJob) (bool, error) {
	if job.settings.Notice != "" {
		return c.pollNotice(ctx, job), nil
	}
	early := time.Since(time.UnixMilli(job.ts)) < pollDetailWait
	row, err := c.connector.delivery.findPoll(ctx, c.loginID(), job.chat, job.pollID, "")
	if err != nil {
		return false, err
	}
	if row != nil && early {
		// Beeper needs the message before it can show that results are hidden.
		if part, err := c.bridgedPoll(ctx, row); err != nil || part == nil {
			return false, err
		}
	}
	detail, err := c.fetchPoll(ctx, job.chat, job.pollID)
	if ctx.Err() != nil || (err != nil && early) {
		return false, ctx.Err()
	}
	var problems []string
	if err != nil {
		c.login.Log.Warn().Err(err).Msg("Failed to read a new Zalo poll to check its settings")
		problems = append(problems, "the bridge couldn't check the settings")
	} else {
		c.logPollFlags(detail)
		problems = job.settings.different(detail)
		if row != nil {
			if err = c.syncPoll(ctx, row, detail); err != nil && early {
				return false, err
			} else if err != nil {
				c.login.Log.Err(err).Msg("Failed to update a new Zalo poll in Beeper")
			}
		}
	}
	if job.settings.Pin {
		if pinner, ok := c.session.(pollPinner); ok {
			pinCtx, cancel := context.WithTimeout(ctx, pollSendTimeout)
			err = pinner.pinPoll(pinCtx, job.chat, job.pollID)
			cancel()
		} else {
			err = ErrNotImplemented
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		} else if err != nil {
			c.login.Log.Warn().Err(err).Msg("Failed to pin a new Zalo poll")
			problems = append(problems, pinProblem(err))
		}
	}
	if len(problems) == 0 {
		return true, nil
	}
	// Keep the result, so that a failed notice doesn't ask Zalo again.
	job.settings.Notice = "⚠️ Your poll is in the group, but not quite as you chose: " + strings.Join(problems, "; ") + ". Check it in Zalo."
	if _, err = c.connector.delivery.db.Exec(ctx, "UPDATE zalo_poll_send SET settings=$3 WHERE login_id=$1 AND mxid=$2", c.loginID(), job.mxid, job.settings.encode()); err != nil {
		return false, err
	}
	return c.pollNotice(ctx, job), nil
}

// pollNotice reports whether Beeper has the notice.
func (c *ZaloClient) pollNotice(ctx context.Context, job *pollJob) bool {
	if c.login.Bridge == nil || c.login.Bridge.Bot == nil {
		return false
	}
	content := &event.Content{Parsed: &event.MessageEventContent{MsgType: event.MsgNotice, Body: job.settings.Notice}}
	extra := &bridgev2.MatrixSendExtra{TransactionID: steadyTxnID("poll-notice", job.room, c.loginID(), job.mxid)}
	if _, err := c.login.Bridge.Bot.SendMessage(ctx, id.RoomID(job.room), event.EventMessage, content, extra); err != nil {
		c.login.Log.Warn().Err(err).Msg("Failed to send a notice about a new Zalo poll")
		return false
	}
	return true
}

// pollEnds remembers when to try again to end a poll.
type pollEnds map[[2]string]pollEnd

type pollEnd struct {
	next time.Time
	wait time.Duration
}

// endDuePolls ends the polls in Beeper whose deadline has passed. Zalo sends no
// event for that, and Beeper asks only while the poll is on the screen.
func (c *ZaloClient) endDuePolls(ctx context.Context, ends pollEnds, now time.Time) error {
	s, login := c.connector.delivery, c.loginID()
	rows, err := s.db.Query(ctx, "SELECT chat,poll_id FROM zalo_poll WHERE login_id=$1 AND shown AND NOT ended AND expires>$2 AND expires<$3",
		login, now.Add(-pollEndWindow).UnixMilli(), now.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	var due [][2]string
	for rows.Next() {
		var poll [2]string
		if err = rows.Scan(&poll[0], &poll[1]); err != nil {
			return err
		}
		due = append(due, poll)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	maps.DeleteFunc(ends, func(poll [2]string, _ pollEnd) bool { return !slices.Contains(due, poll) })
	for _, poll := range due {
		try := ends[poll]
		if now.Before(try.next) {
			continue
		}
		try.wait = min(max(2*try.wait, 30*time.Second), 6*time.Hour)
		try.next = now.Add(try.wait)
		ends[poll] = try
		row, err := s.findPoll(ctx, login, poll[0], poll[1], "")
		if err != nil {
			return err
		} else if row == nil {
			continue
		}
		if err = c.refreshPoll(ctx, row); err != nil && ctx.Err() == nil {
			c.login.Log.Warn().Err(err).Msg("Failed to read a Zalo poll after its deadline")
		}
	}
	return nil
}
