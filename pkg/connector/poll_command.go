// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2/commands"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// Beeper's poll window has only the question, the options and multiple choice.
// The command stores Zalo's other settings for the next poll that is created
// in the same group. The poll itself still comes from Beeper's window.

const (
	// pollSettingsLife is how long settings wait for their poll. Older ones
	// stop the next poll instead of being dropped: a poll that was meant to be
	// anonymous must never go out with visible voters.
	pollSettingsLife = time.Hour

	pollMinDuration = time.Minute
	pollMaxDuration = 365 * 24 * time.Hour
)

// zalo_poll_settings has the settings that wait for the next poll in a group.
const pollSettingsSchema = `CREATE TABLE IF NOT EXISTS zalo_poll_settings (
 login_id TEXT NOT NULL, chat TEXT NOT NULL, settings TEXT NOT NULL, ts BIGINT NOT NULL,
 PRIMARY KEY(login_id,chat))`

type pollSettings struct {
	Anonymous   bool `json:"anonymous,omitempty"`
	HideResults bool `json:"hide_results,omitempty"`
	AddOptions  bool `json:"add_options,omitempty"`
	Pin         bool `json:"pin,omitempty"`
	// Minutes counts from the creation of the poll. Expires is the resulting
	// time in milliseconds, set once a poll uses the settings.
	Minutes int64 `json:"minutes,omitempty"`
	Expires int64 `json:"expires,omitempty"`
	// Notice is what the user still has to hear about the finished poll.
	Notice string `json:"notice,omitempty"`
}

func (p pollSettings) encode() string {
	if p == (pollSettings{}) {
		return ""
	}
	raw, _ := json.Marshal(p) // Plain fields can't fail.
	return string(raw)
}

func decodePollSettings(raw string) (p pollSettings, err error) {
	if raw != "" {
		err = json.Unmarshal([]byte(raw), &p)
	}
	return
}

var pollCommand = &commands.FullHandler{
	Name:          "poll",
	RequiresLogin: true,
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "Choose Zalo's settings for the next poll that you create in this group. Send it in the group, then create the poll in Beeper as usual. The time is how long people can vote, such as 30m, 2h or 3d. Without anything, show the current choice.",
		Args:        "[anonymous] [hide-results] [add-options] [pin] [_time_] | reset",
	},
	Func: runPollCommand,
}

var (
	errPollWord     = errors.New("unknown word")
	errPollTwice    = errors.New("the same setting twice")
	errPollDuration = errors.New("duration out of range")
	errPollConflict = errors.New("hidden results and added options exclude each other")

	pollDurationFormat = regexp.MustCompile(`^(?:(\d{1,4})d)?(?:(\d{1,5})h)?(?:(\d{1,6})m)?$`)
)

// parsePollSettings reads all settings or none. The word it returns with an
// error is the one that it didn't accept.
func parsePollSettings(words []string) (p pollSettings, word string, err error) {
	for i := 0; i < len(words); i++ {
		word = strings.ToLower(words[i])
		if i+1 < len(words) {
			switch pair := word + "-" + strings.ToLower(words[i+1]); pair {
			case "hide-results", "add-options":
				word = pair
				i++
			}
		}
		var flag *bool
		switch word {
		case "anonymous":
			flag = &p.Anonymous
		case "hide-results":
			flag = &p.HideResults
		case "add-options":
			flag = &p.AddOptions
		case "pin":
			flag = &p.Pin
		default:
			parts := pollDurationFormat.FindStringSubmatch(word)
			if parts == nil || word == "" {
				return p, words[i], errPollWord
			} else if p.Minutes != 0 {
				return p, word, errPollTwice
			}
			for j, unit := range []int64{24 * 60, 60, 1} {
				n, _ := strconv.ParseInt("0"+parts[j+1], 10, 64)
				p.Minutes += n * unit
			}
			if d := time.Duration(p.Minutes) * time.Minute; d < pollMinDuration || d > pollMaxDuration {
				return p, word, errPollDuration
			}
			continue
		}
		if *flag {
			return p, word, errPollTwice
		}
		*flag = true
	}
	if p.HideResults && p.AddOptions {
		return p, "", errPollConflict
	}
	return p, "", nil
}

func runPollCommand(ce *commands.Event) {
	prefix := ce.Bridge.Config.CommandPrefix
	if ce.Portal == nil {
		plainReply(ce, "Send this inside the Zalo group where you want the poll, for example %s poll anonymous 2h. Then create the poll there.", prefix)
		return
	}
	target, ok := seenPortalTarget(ce)
	if !ok {
		plainReply(ce, "This chat doesn't belong to your Zalo login.")
		return
	} else if !zalolib.IsGroupConversationID(string(target.chat)) {
		plainReply(ce, "Zalo only has polls in groups.")
		return
	}
	s, login, chat := target.client.connector.delivery, string(target.client.login.ID), string(target.chat)
	if len(ce.Args) == 0 {
		settings, at, err := s.pollSettings(ce.Ctx, login, chat)
		if err != nil {
			ce.Log.Err(err).Msg("Failed to read the poll settings")
			plainReply(ce, "The bridge couldn't read the settings.")
		} else if settings == (pollSettings{}) {
			plainReply(ce, "No settings are waiting. The next poll that you create in this group is an ordinary one.\n\n%s", pollUsage(prefix))
		} else if time.Since(at) > pollSettingsLife {
			plainReply(ce, "These settings are more than an hour old:\n%s\nThe bridge won't create a poll in this group until you send the settings again or send %s poll reset.", settings.describe(), prefix)
		} else {
			plainReply(ce, "%s", settings.promise(prefix))
		}
		return
	}
	if len(ce.Args) == 1 && strings.EqualFold(ce.Args[0], "reset") {
		if err := s.savePollSettings(ce.Ctx, login, chat, pollSettings{}); err != nil {
			ce.Log.Err(err).Msg("Failed to reset the poll settings")
			plainReply(ce, "The bridge couldn't save this. Nothing changed.")
			return
		}
		plainReply(ce, "The next poll that you create in this group is an ordinary one again.")
		return
	}
	settings, word, err := parsePollSettings(ce.Args)
	switch {
	case errors.Is(err, errPollConflict):
		plainReply(ce, "Nothing changed. Zalo doesn't let others add options to a poll that hides its results. Choose hide-results or add-options.")
		return
	case errors.Is(err, errPollDuration):
		plainReply(ce, "Nothing changed. Voting can last from 1 minute (1m) to 365 days (365d).")
		return
	case errors.Is(err, errPollTwice):
		plainReply(ce, "Nothing changed. Use each setting and one time only, for example 1d12h.")
		return
	case err != nil:
		plainReply(ce, "Nothing changed. The bridge doesn't know %q.\n\n%s", word, pollUsage(prefix))
		return
	}
	if err = s.savePollSettings(ce.Ctx, login, chat, settings); err != nil {
		ce.Log.Err(err).Msg("Failed to save the poll settings")
		plainReply(ce, "The bridge couldn't save this. Nothing changed.")
		return
	}
	plainReply(ce, "%s", settings.promise(prefix))
}

func pollUsage(prefix string) string {
	return fmt.Sprintf(`Send %s poll with one or more of these, then create the poll in Beeper:
- anonymous: people can't see who voted
- hide-results: people see the results only after they vote
- add-options: others can add options
- pin: pin the poll in the group
- a time such as 30m, 2h or 3d: voting ends that long after you create the poll

For example: %s poll anonymous 2h`, prefix, prefix)
}

// promise says what the next poll will be, including what stays off: each
// command replaces the one before it.
func (p pollSettings) promise(prefix string) string {
	return fmt.Sprintf(`The next poll that you create in this group within an hour:
%s
Choose one or several answers in Beeper's poll window. To cancel, send %s poll reset.`, p.describe(), prefix)
}

func (p pollSettings) describe() string {
	pick := func(on bool, yes, no string) string {
		if on {
			return yes
		}
		return no
	}
	ends := "no deadline"
	if p.Minutes > 0 {
		ends = "voting ends " + spellMinutes(p.Minutes) + " after you create it"
	}
	var text strings.Builder
	for _, line := range []string{
		pick(p.Anonymous, "anonymous: people can't see who voted", "not anonymous: people can see who voted"),
		pick(p.HideResults, "people see the results only after they vote, and can't change their vote then", "everyone sees the results at once"),
		pick(p.AddOptions, "others can add options", "others can't add options"),
		ends,
		pick(p.Pin, "pinned in the group", "not pinned"),
	} {
		text.WriteString("- " + line + "\n")
	}
	return text.String()
}

func spellMinutes(minutes int64) string {
	var parts []string
	for _, unit := range []struct {
		name string
		size int64
	}{{"day", 24 * 60}, {"hour", 60}, {"minute", 1}} {
		n := minutes / unit.size
		minutes %= unit.size
		if n == 1 {
			parts = append(parts, "1 "+unit.name)
		} else if n > 1 {
			parts = append(parts, fmt.Sprintf("%d %ss", n, unit.name))
		}
	}
	return strings.Join(parts, " ")
}

// pollSettings returns the settings that wait for a poll, if there are any.
func (s *deliveryStore) pollSettings(ctx context.Context, login, chat string) (pollSettings, time.Time, error) {
	var raw string
	var ts int64
	err := s.db.QueryRow(ctx, "SELECT settings,ts FROM zalo_poll_settings WHERE login_id=$1 AND chat=$2", login, chat).Scan(&raw, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return pollSettings{}, time.Time{}, nil
	} else if err != nil {
		return pollSettings{}, time.Time{}, err
	}
	settings, err := decodePollSettings(raw)
	return settings, time.UnixMilli(ts), err
}

func (s *deliveryStore) savePollSettings(ctx context.Context, login, chat string, settings pollSettings) error {
	if settings == (pollSettings{}) {
		_, err := s.db.Exec(ctx, "DELETE FROM zalo_poll_settings WHERE login_id=$1 AND chat=$2", login, chat)
		return err
	}
	_, err := s.db.Exec(ctx, `INSERT INTO zalo_poll_settings(login_id,chat,settings,ts) VALUES($1,$2,$3,$4)
 ON CONFLICT(login_id,chat) DO UPDATE SET settings=excluded.settings,ts=excluded.ts`, login, chat, settings.encode(), time.Now().UnixMilli())
	return err
}

// takePollSettings removes the waiting settings for a poll that is about to be
// created. The caller runs it in the transaction that records the poll.
func (s *deliveryStore) takePollSettings(ctx context.Context, login, chat string, now time.Time) (pollSettings, error) {
	settings, at, err := s.pollSettings(ctx, login, chat)
	if err != nil || settings == (pollSettings{}) {
		return pollSettings{}, err
	} else if now.Sub(at) > pollSettingsLife {
		return pollSettings{}, errPollSettingsOld
	}
	if settings.Minutes > 0 {
		// Zalo cuts off the seconds. Round up, so that nobody gets less time.
		end := now.Add(time.Duration(settings.Minutes) * time.Minute)
		if full := end.Truncate(time.Minute); full.Before(end) {
			end = full.Add(time.Minute)
		}
		settings.Expires = end.UnixMilli()
	}
	return settings, s.savePollSettings(ctx, login, chat, pollSettings{})
}

// returnPollSettings undoes takePollSettings for a poll that Zalo certainly
// didn't create, unless the user has chosen something else meanwhile.
func (s *deliveryStore) returnPollSettings(ctx context.Context, login, chat string, settings pollSettings) error {
	if settings.Expires = 0; settings == (pollSettings{}) {
		return nil
	}
	_, err := s.db.Exec(ctx, "INSERT INTO zalo_poll_settings(login_id,chat,settings,ts) VALUES($1,$2,$3,$4) ON CONFLICT(login_id,chat) DO NOTHING",
		login, chat, settings.encode(), time.Now().UnixMilli())
	return err
}

// different lists what Zalo did not take over from the settings.
func (p pollSettings) different(detail zalolib.PollDetail) (out []string) {
	unsure := func(field string) bool { return slices.Contains(detail.MissingFlags, field) }
	check := func(want, got bool, field, off, on string) {
		switch {
		case want && unsure(field):
			out = append(out, "Zalo doesn't say whether "+on)
		case want && !got:
			out = append(out, off)
		case !want && got:
			out = append(out, on)
		}
	}
	check(p.Anonymous, detail.Anonymous, zalolib.PollFieldAnonymous, "people can see who voted", "the poll is anonymous")
	check(p.HideResults, detail.HidePreview, zalolib.PollFieldHidePreview, "people see the results before they vote", "the results are hidden until people vote")
	check(p.AddOptions, detail.AddOptions, zalolib.PollFieldAddOptions, "others can't add options", "others can add options")
	switch gap := time.Duration(detail.ExpiresMillis-p.Expires) * time.Millisecond; {
	case p.Expires == 0 && detail.ExpiresMillis == 0:
	case p.Expires == 0:
		out = append(out, "the poll has a deadline")
	case detail.ExpiresMillis == 0:
		out = append(out, "the poll has no deadline")
	case gap.Abs() > time.Minute:
		out = append(out, "the deadline is at another time")
	}
	return out
}
