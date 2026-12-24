// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

// seenChoice is what the user chose for one chat with the seen command.
type seenChoice string

const (
	seenGeneral seenChoice = "" // follow the options in the config
	seenOff     seenChoice = "off"
	seenOn      seenChoice = "on"
)

// The choice has its own table instead of the portal's metadata. The command
// runs outside the portal's event loop, and saving a whole portal there could
// overwrite a change that the loop is making.
//
// read_ts is the newest position, in nanoseconds, that was read while the chat
// was hidden. Nothing up to it is ever reported as seen.
const seenSchema = `CREATE TABLE IF NOT EXISTS zalo_seen_choice (
	login_id TEXT NOT NULL, chat_id TEXT NOT NULL,
	choice TEXT NOT NULL DEFAULT '', read_ts BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY(login_id,chat_id))`

type seenRule struct {
	choice    seenChoice
	readUntil int64
}

func (s *deliveryStore) seenRule(ctx context.Context, login, chat string) (rule seenRule, err error) {
	err = s.db.QueryRow(ctx, "SELECT choice,read_ts FROM zalo_seen_choice WHERE login_id=$1 AND chat_id=$2", login, chat).Scan(&rule.choice, &rule.readUntil)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

func (s *deliveryStore) setSeenChoice(ctx context.Context, login, chat string, choice seenChoice) error {
	_, err := s.db.Exec(ctx, `INSERT INTO zalo_seen_choice(login_id,chat_id,choice) VALUES($1,$2,$3)
		ON CONFLICT(login_id,chat_id) DO UPDATE SET choice=excluded.choice`, login, chat, choice)
	return err
}

func (s *deliveryStore) readWhileHidden(ctx context.Context, login, chat string, until time.Time) error {
	_, err := s.db.Exec(ctx, "UPDATE zalo_seen_choice SET read_ts=$3 WHERE login_id=$1 AND chat_id=$2 AND read_ts<$3", login, chat, until.UnixNano())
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

// showsSeen and showsTyping combine the choice with the options in the config.
// "on" is about seen only: typing still needs its own option.
func (c *ZaloClient) showsSeen(choice seenChoice) bool {
	return choice == seenOn || (choice != seenOff && c.sendsReadReceipts())
}

func (c *ZaloClient) showsTyping(choice seenChoice) bool {
	return choice != seenOff && c.sendsTyping()
}

// keepsSeen tells if a new message needs the fields for a later receipt. A
// hidden chat keeps them too, for messages that are read after it is shown.
func (c *ZaloClient) keepsSeen(ctx context.Context, chat string) bool {
	if c.sendsReadReceipts() {
		return true
	}
	rule, err := c.seenRule(ctx, chat)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to read the seen choice")
	}
	return err == nil && rule.choice == seenOn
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
