// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

// seenChoice is what the user chose with the seen command, for one chat or in
// general.
type seenChoice string

const (
	seenDefault seenChoice = "" // a chat follows the general choice, and that one the config
	seenOff     seenChoice = "off"
	seenOn      seenChoice = "on"
)

// The choice has its own table instead of the portal's metadata. The command
// runs outside the portal's event loop, and saving a whole portal there could
// overwrite a change that the loop is making.
//
// read_ts is the newest position, in nanoseconds, that was read while the chat
// was hidden. Nothing up to it is ever reported as seen. A chat without a
// choice can have it too. The column shown_ts was added later.
const seenSchema = `CREATE TABLE IF NOT EXISTS zalo_seen_choice (
	login_id TEXT NOT NULL, chat_id TEXT NOT NULL,
	choice TEXT NOT NULL DEFAULT '', read_ts BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY(login_id,chat_id))`

// The general choice has a separate table, because an older bridge would list a
// row without a chat as a chat.
const seenGeneralSchema = `CREATE TABLE IF NOT EXISTS zalo_seen_general (
	login_id TEXT PRIMARY KEY, choice TEXT NOT NULL, shown_ts BIGINT NOT NULL DEFAULT 0)`

// seenRule is everything that decides about seen and typing in one chat.
//
// The two shown times are when a choice last turned a hidden chat into a shown
// one. A receipt can wait in the chat's event loop while the command already
// runs, so the time of reading decides, not the time of handling.
type seenRule struct {
	choice, general         seenChoice
	readUntil               int64
	shownAt, generalShownAt int64
}

// hidesReadAt tells if something was read before the chat was shown again.
func (r seenRule) hidesReadAt(at time.Time) bool {
	since := r.shownAt
	if r.choice != seenOn {
		since = max(since, r.generalShownAt)
	}
	return !at.IsZero() && at.UnixNano() <= since
}

// seenRule reads both choices at once. Without a chat, it is the general rule.
func (s *deliveryStore) seenRule(ctx context.Context, login, chat string) (rule seenRule, err error) {
	err = s.db.QueryRow(ctx, `SELECT COALESCE(c.choice,''),COALESCE(c.read_ts,0),COALESCE(c.shown_ts,0),COALESCE(g.choice,''),COALESCE(g.shown_ts,0)
		FROM (SELECT 1 AS one) AS base
		LEFT JOIN zalo_seen_choice c ON c.login_id=$1 AND c.chat_id=$2
		LEFT JOIN zalo_seen_general g ON g.login_id=$1`, login, chat).
		Scan(&rule.choice, &rule.readUntil, &rule.shownAt, &rule.general, &rule.generalShownAt)
	return
}

func (s *deliveryStore) saveSeenRule(ctx context.Context, login, chat string, rule seenRule) error {
	_, err := s.db.Exec(ctx, `INSERT INTO zalo_seen_choice(login_id,chat_id,choice,read_ts,shown_ts) VALUES($1,$2,$3,$4,$5)
		ON CONFLICT(login_id,chat_id) DO UPDATE SET choice=excluded.choice,shown_ts=excluded.shown_ts,
		read_ts=CASE WHEN excluded.read_ts>zalo_seen_choice.read_ts THEN excluded.read_ts ELSE zalo_seen_choice.read_ts END`,
		login, chat, rule.choice, rule.readUntil, rule.shownAt)
	return err
}

func (s *deliveryStore) saveSeenGeneral(ctx context.Context, login string, rule seenRule) error {
	_, err := s.db.Exec(ctx, `INSERT INTO zalo_seen_general(login_id,choice,shown_ts) VALUES($1,$2,$3)
		ON CONFLICT(login_id) DO UPDATE SET choice=excluded.choice,shown_ts=excluded.shown_ts`, login, rule.general, rule.generalShownAt)
	return err
}

func (s *deliveryStore) readWhileHidden(ctx context.Context, login, chat string, until time.Time) error {
	_, err := s.db.Exec(ctx, `INSERT INTO zalo_seen_choice(login_id,chat_id,read_ts) VALUES($1,$2,$3)
		ON CONFLICT(login_id,chat_id) DO UPDATE SET read_ts=excluded.read_ts WHERE zalo_seen_choice.read_ts<excluded.read_ts`, login, chat, until.UnixNano())
	return err
}

func (s *deliveryStore) seenChoices(ctx context.Context, login string) (map[networkid.PortalID]seenChoice, error) {
	rows, err := s.db.Query(ctx, "SELECT chat_id,choice FROM zalo_seen_choice WHERE login_id=$1 AND choice<>''", login)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[networkid.PortalID]seenChoice)
	for rows.Next() {
		var chat networkid.PortalID
		var choice seenChoice
		if err = rows.Scan(&chat, &choice); err != nil {
			return nil, err
		}
		out[chat] = choice
	}
	return out, rows.Err()
}

func (c *ZaloClient) seenStore() *deliveryStore {
	if c == nil || c.connector == nil || c.login == nil || c.login.UserLogin == nil {
		return nil
	}
	return c.connector.delivery
}

func (c *ZaloClient) seenRule(ctx context.Context, chat string) (seenRule, error) {
	store := c.seenStore()
	if store == nil {
		return seenRule{}, nil
	}
	return store.seenRule(ctx, string(c.login.ID), chat)
}

// chooseSeen saves the choice for one chat and returns the new rule. With open,
// the user is looking at the chat, so everything in it counts as read by now.
func (c *ZaloClient) chooseSeen(ctx context.Context, chat string, choice seenChoice, open bool) (rule seenRule, err error) {
	store, login := c.seenStore(), string(c.login.ID)
	err = store.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		if rule, err = store.seenRule(ctx, login, chat); err != nil {
			return err
		}
		hidden := !c.showsSeen(rule)
		if rule.choice = choice; hidden && c.showsSeen(rule) {
			rule.shownAt = time.Now().UnixNano()
			if open {
				// The receipt for the bot's answer would report it.
				rule.readUntil = max(rule.readUntil, rule.shownAt)
			}
		}
		return store.saveSeenRule(ctx, login, chat, rule)
	})
	return
}

// chooseSeenGeneral saves the general choice for all the logins or for none.
func chooseSeenGeneral(ctx context.Context, clients []*ZaloClient, choice seenChoice) error {
	store := clients[0].seenStore()
	return store.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		for _, c := range clients {
			login := string(c.login.ID)
			rule, err := store.seenRule(ctx, login, "")
			if err != nil {
				return err
			}
			hidden := !c.showsSeen(rule)
			if rule.general = choice; hidden && c.showsSeen(rule) {
				rule.generalShownAt = time.Now().UnixNano()
			}
			if err = store.saveSeenGeneral(ctx, login, rule); err != nil {
				return err
			}
		}
		return nil
	})
}

// showsSeen and showsTyping combine the choices with the options in the config.
// The chat's own choice comes first, then the general one, then the config.
func (c *ZaloClient) showsSeen(rule seenRule) bool {
	choice := rule.choice
	if choice == seenDefault {
		choice = rule.general
	}
	return choice == seenOn || (choice == seenDefault && c.sendsReadReceipts())
}

// "on" is about seen only. Typing also needs its own option, and no "off".
func (c *ZaloClient) showsTyping(rule seenRule) bool {
	return rule.choice != seenOff && rule.general != seenOff && c.sendsTyping()
}

// keepsSeen tells if a new message needs the fields for a later receipt. A
// hidden chat keeps them too, for messages that are read after it is shown. So
// a general choice keeps them whatever it is, because it can change at any time.
func (c *ZaloClient) keepsSeen(ctx context.Context, chat string) bool {
	if c.sendsReadReceipts() {
		return true
	}
	rule, err := c.seenRule(ctx, chat)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to read the seen choice")
	}
	return err == nil && (rule.choice == seenOn || rule.general != seenDefault)
}

var errMistypedCommand = bridgev2.WrapErrorInStatus(errors.New("this looks like a bridge command, so it was not sent to Zalo. Start it with the prefix in small letters and without a space before it")).
	WithStatus(event.MessageStatusFail).WithIsCertain(true).WithErrorAsMessage().WithSendNotice(true).WithErrorReason(event.MessageStatusUnsupported)

// mistypedCommand finds texts that bridgev2 did not take as a command only
// because of capitals or space before the prefix, such as "!Zalo seen off".
// Phone keyboards write such things, and the contact would get them.
func mistypedCommand(body, prefix string) bool {
	body = strings.TrimLeftFunc(body, unicode.IsSpace)
	if prefix == "" || len(body) < len(prefix) || !strings.EqualFold(body[:len(prefix)], prefix) {
		return false
	}
	rest := body[len(prefix):]
	return rest == "" || strings.IndexFunc(rest, unicode.IsSpace) == 0
}

func (c *ZaloClient) commandPrefix() string {
	if c.connector != nil && c.connector.Bridge != nil && c.connector.Bridge.Config != nil && c.connector.Bridge.Config.CommandPrefix != "" {
		return c.connector.Bridge.Config.CommandPrefix
	}
	return (&ZaloConnector{}).GetName().DefaultCommandPrefix
}
