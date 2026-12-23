// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// maxSeenMatches keeps the numbered list short enough for a phone.
const maxSeenMatches = 20

// seenCommand hides or shows seen and typing for one chat. In a Zalo chat it
// means that chat. Anywhere else it takes a part of the chat's name.
var seenCommand = &commands.FullHandler{
	Name:          "seen",
	RequiresLogin: true,
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "Hide or show in one Zalo chat that you read and type. In the bot's chat, add a part of the chat's name. Without anything, show the current setting.",
		Args:        "[on|off] [chat name]",
	},
	Func: runSeenCommand,
}

type seenTarget struct {
	client *ZaloClient
	chat   networkid.PortalID
	name   string
}

// seenPick waits for the number of a chat from a list.
type seenPick struct {
	choice  seenChoice
	targets []seenTarget
}

func plainReply(ce *commands.Event, format string, args ...any) {
	// Names come from other people, so they must not be read as markdown.
	ce.ReplyAdvanced(fmt.Sprintf(format, args...), false, false)
}

// waitingSeenPick returns our own waiting list, and whether the user's next
// answer belongs to something else, such as a sign-in.
func waitingSeenPick(user *bridgev2.User) (pick *seenPick, taken bool) {
	state := commands.LoadCommandState(user)
	if state == nil {
		return nil, false
	}
	pick, ok := state.Meta.(*seenPick)
	return pick, !ok
}

func runSeenCommand(ce *commands.Event) {
	pick, taken := waitingSeenPick(ce.User)
	if pick != nil {
		commands.StoreCommandState(ce.User, nil) // A new command replaces the old list.
	}
	var choice seenChoice
	if len(ce.Args) > 0 {
		choice = seenChoice(strings.ToLower(ce.Args[0]))
		if choice != seenOn && choice != seenOff {
			seenUsage(ce)
			return
		}
	}
	if ce.Portal != nil {
		if len(ce.Args) > 1 {
			plainReply(ce, "Inside a chat, the command is only for that chat. Leave out the name, or use the bot's chat.")
			return
		}
		target, ok := seenPortalTarget(ce)
		if !ok {
			plainReply(ce, "This chat doesn't belong to your Zalo login.")
		} else if choice == seenGeneral {
			showSeenChat(ce, target)
		} else {
			applySeen(ce, target, choice)
		}
		return
	}
	if choice == seenGeneral {
		listSeen(ce)
		return
	}
	query := foldChatName(strings.Join(ce.Args[1:], " "))
	if query == "" {
		seenUsage(ce)
		return
	}
	targets, err := findSeenTargets(ce, query)
	if err != nil {
		ce.Log.Err(err).Msg("Failed to look for a chat")
		plainReply(ce, "The bridge couldn't look through your chats. Nothing changed.")
		return
	}
	switch {
	case len(targets) == 0:
		plainReply(ce, "No Zalo chat in Beeper has that name. Try a shorter part of it.")
	case len(targets) == 1:
		applySeen(ce, targets[0], choice)
	default:
		var list strings.Builder
		heading := "Several chats match:"
		if len(targets) > maxSeenMatches {
			// A short name such as "An" is a part of many others, and there is
			// no more of it to type. The best matches come first.
			heading = fmt.Sprintf("%d chats match. These are the closest %d:", len(targets), maxSeenMatches)
			targets = targets[:maxSeenMatches]
		}
		for i, name := range seenLabels(targets) {
			fmt.Fprintf(&list, "%d. %s\n", i+1, name)
		}
		if taken {
			plainReply(ce, "%s\n%s\nType more of the name. Numbers don't work now, because another command, such as a sign-in, is waiting for your answer.", heading, list.String())
			return
		}
		next := &seenPick{choice, targets}
		commands.StoreCommandState(ce.User, &commands.CommandState{Next: next, Action: "Choosing a chat", Meta: next})
		plainReply(ce, "%s\n%s\nAnswer with the number, or with cancel.", heading, list.String())
	}
}

// Run gets the answer to the numbered list.
func (p *seenPick) Run(ce *commands.Event) {
	n := 0
	if len(ce.Args) == 1 {
		n, _ = strconv.Atoi(strings.TrimSuffix(ce.Args[0], "."))
	}
	if n < 1 || n > len(p.targets) {
		plainReply(ce, "Answer with a number from 1 to %d, or with cancel.", len(p.targets))
		return
	}
	if current, _ := waitingSeenPick(ce.User); current == p {
		commands.StoreCommandState(ce.User, nil)
	}
	applySeen(ce, p.targets[n-1], p.choice)
}

func seenUsage(ce *commands.Event) {
	if ce.Portal != nil {
		prefix := ce.Bridge.Config.CommandPrefix
		plainReply(ce, "Use %s seen off, %s seen on or %s seen.", prefix, prefix, prefix)
		return
	}
	plainReply(ce, "Use seen off <chat name>, seen on <chat name> or seen.")
}

func seenClient(login *bridgev2.UserLogin) (*ZaloClient, bool) {
	if login == nil {
		return nil, false
	}
	c, ok := login.Client.(*ZaloClient)
	return c, ok && c.seenStore() != nil
}

func seenPortalTarget(ce *commands.Event) (seenTarget, bool) {
	for _, login := range ce.User.GetUserLogins() {
		if c, ok := seenClient(login); ok && login.ID == ce.Portal.Receiver {
			return seenTarget{c, ce.Portal.ID, "this chat"}, true
		}
	}
	return seenTarget{}, false
}

// seenTargets lists the login's chats that have a room. It reads the database,
// because the event loops may be changing the loaded portals.
func (c *ZaloClient) seenTargets(ctx context.Context) ([]seenTarget, error) {
	portals, err := c.login.Bridge.DB.Portal.GetAllWithMXID(ctx)
	if err != nil {
		return nil, err
	}
	var out []seenTarget
	for _, portal := range portals {
		if portal.Receiver != c.login.ID {
			continue
		}
		name, err := c.seenChatName(ctx, portal.ID, portal.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, seenTarget{c, portal.ID, name})
	}
	return out, nil
}

func (c *ZaloClient) seenChatName(ctx context.Context, chat networkid.PortalID, name string) (string, error) {
	if name != "" {
		return name, nil
	} else if zalolib.IsGroupConversationID(string(chat)) {
		return "Group without a name", nil
	}
	ghost, err := c.login.Bridge.DB.Ghost.GetByID(ctx, networkid.UserID(chat))
	if err != nil {
		return "", err
	} else if ghost != nil && ghost.Name != "" {
		return ghost.Name, nil
	}
	return c.displayname("", string(chat)), nil
}

func foldChatName(name string) string {
	return strings.Join(strings.Fields(foldName(name)), " ")
}

func findSeenTargets(ce *commands.Event, query string) (found []seenTarget, err error) {
	for _, login := range ce.User.GetUserLogins() {
		c, ok := seenClient(login)
		if !ok {
			continue
		}
		targets, err := c.seenTargets(ce.Ctx)
		if err != nil {
			return nil, err
		}
		for _, target := range targets {
			if strings.Contains(foldChatName(target.name), query) {
				found = append(found, target)
			}
		}
	}
	slices.SortFunc(found, func(a, b seenTarget) int {
		x, y := foldChatName(a.name), foldChatName(b.name)
		return cmp.Or(cmp.Compare(seenMatchRank(x, query), seenMatchRank(y, query)), cmp.Compare(x, y), cmp.Compare(a.chat, b.chat))
	})
	return found, nil
}

// seenMatchRank puts the full name first, then names that have the query as
// whole words, then those that only contain its letters.
func seenMatchRank(name, query string) int {
	switch {
	case name == query:
		return 0
	case strings.Contains(chatNameWords(name), chatNameWords(query)):
		return 1
	}
	return 2
}

// chatNameWords leaves out punctuation and emoji, so "*Lan*" has the word "lan".
func chatNameWords(name string) string {
	return " " + strings.Join(strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }), " ") + " "
}

// seenLabels marks groups, and tells chats with the same name apart.
func seenLabels(targets []seenTarget) []string {
	out, count := make([]string, len(targets)), make(map[string]int)
	for i, target := range targets {
		out[i] = target.name
		if zalolib.IsGroupConversationID(string(target.chat)) {
			out[i] += " (group)"
		}
		count[out[i]]++
	}
	for i, target := range targets {
		if count[out[i]] > 1 {
			chat := string(target.chat)
			out[i] += ", Zalo ID ending in " + chat[max(0, len(chat)-4):]
		}
	}
	return out
}

func applySeen(ce *commands.Event, target seenTarget, choice seenChoice) {
	c := target.client
	// Keep "off" even if the option is off too, so that turning the option on
	// later doesn't show this chat. "on" needs no choice if the option is on.
	stored := choice
	if choice == seenOn && c.sendsReadReceipts() {
		stored = seenGeneral
	}
	store, login, chat := c.seenStore(), string(c.login.ID), string(target.chat)
	rule, err := store.seenRule(ce.Ctx, login, chat)
	if err == nil && ce.Portal != nil && rule.choice == seenOff && choice == seenOn {
		// The chat is open, so what is in it was read while it was hidden. The
		// receipt for the bot's answer would report it.
		err = store.readWhileHidden(ce.Ctx, login, chat, time.Now())
	}
	if err == nil {
		err = store.setSeenChoice(ce.Ctx, login, chat, stored)
	}
	if err != nil {
		ce.Log.Err(err).Msg("Failed to save the seen choice")
		plainReply(ce, "The bridge couldn't save this. Nothing changed.")
		return
	}
	plainReply(ce, "Seen is %s for %s. %s", choice, target.name, c.describeSeen(stored))
}

func (c *ZaloClient) describeSeen(choice seenChoice) string {
	switch seen, typing := c.showsSeen(choice), c.showsTyping(choice); {
	case seen && typing:
		return "Others can see when you read and type in Beeper."
	case seen:
		return "Others can see when you read in Beeper, but not when you type."
	case typing:
		return "Others can't see when you read in Beeper, but they can see when you type."
	default:
		return "Others can't see when you read or type in Beeper."
	}
}

func showSeenChat(ce *commands.Event, target seenTarget) {
	rule, err := target.client.seenRule(ce.Ctx, string(target.chat))
	if err != nil {
		ce.Log.Err(err).Msg("Failed to read the seen choice")
		plainReply(ce, "The bridge couldn't read the setting.")
		return
	}
	source := "You chose this for this chat."
	if rule.choice == seenGeneral {
		source = "This is your general setting."
	}
	plainReply(ce, "%s %s", target.client.describeSeen(rule.choice), source)
}

func listSeen(ce *commands.Event) {
	var hidden, shown []seenTarget
	var general string
	for _, login := range ce.User.GetUserLogins() {
		c, ok := seenClient(login)
		if !ok {
			continue
		}
		general = c.describeSeen(seenGeneral)
		off, on, err := c.chosenSeenTargets(ce.Ctx)
		if err != nil {
			ce.Log.Err(err).Msg("Failed to list the seen choices")
			plainReply(ce, "The bridge couldn't read the settings.")
			return
		}
		hidden, shown = append(hidden, off...), append(shown, on...)
	}
	if general == "" {
		plainReply(ce, "No Zalo login is available.")
		return
	}
	var text strings.Builder
	fmt.Fprintf(&text, "General setting: %s\n", general)
	for _, part := range []struct {
		title   string
		targets []seenTarget
	}{{"Seen is off for:", hidden}, {"Seen is on for:", shown}} {
		if len(part.targets) == 0 {
			continue
		}
		fmt.Fprintf(&text, "\n%s\n", part.title)
		names := seenLabels(part.targets)
		slices.Sort(names)
		for _, name := range names {
			fmt.Fprintf(&text, "- %s\n", name)
		}
	}
	if len(hidden)+len(shown) == 0 {
		text.WriteString("\nNo chat has its own setting.\n")
	}
	text.WriteString("\nTo change one, send seen off or seen on with a part of its name.")
	plainReply(ce, "%s", text.String())
}

func (c *ZaloClient) chosenSeenTargets(ctx context.Context) (hidden, shown []seenTarget, err error) {
	store := c.seenStore()
	if store == nil {
		return nil, nil, errors.New("zalo: no store for the seen choice")
	}
	choices, err := store.seenChoices(ctx, string(c.login.ID))
	if err != nil || len(choices) == 0 {
		return nil, nil, err
	}
	targets, err := c.seenTargets(ctx)
	if err != nil {
		return nil, nil, err
	}
	names := make(map[networkid.PortalID]string, len(targets))
	for _, target := range targets {
		names[target.chat] = target.name
	}
	for chat, choice := range choices {
		// A chat without a room keeps its choice for when it comes back.
		name, err := c.seenChatName(ctx, chat, names[chat])
		if err != nil {
			return nil, nil, err
		}
		if target := (seenTarget{c, chat, name}); choice == seenOff {
			hidden = append(hidden, target)
		} else {
			shown = append(shown, target)
		}
	}
	return hidden, shown, nil
}
