// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// maxSeenMatches keeps the numbered list short enough for a phone.
const maxSeenMatches = 20

// seenAll is always the general setting and never a chat's name. A chat with
// this name can be changed with the command inside the chat.
const seenAll = "all"

// seenCommand hides or shows seen and typing, for one chat or in general. In a
// Zalo chat it means that chat. Anywhere else it takes a part of the chat's
// name, or "all".
var seenCommand = &commands.FullHandler{
	Name:          "seen",
	RequiresLogin: true,
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "Hide or show that you read and type. In the bot's chat, add a part of a chat's name, or all for the general setting. A chat's own setting wins until you reset it. Without anything, show the current setting.",
		Args:        "[on|off|reset] [chat name|all]",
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
	show := len(ce.Args) == 0
	if !show {
		switch word := strings.ToLower(ce.Args[0]); word {
		case "on", "off":
			choice = seenChoice(word)
		case "reset":
			choice = seenDefault
		default:
			seenUsage(ce)
			return
		}
	}
	all := len(ce.Args) == 2 && strings.EqualFold(ce.Args[1], seenAll)
	if ce.Portal != nil {
		if all {
			plainReply(ce, "Nothing changed. To change the general setting, send seen off all or seen on all to the bot's chat.")
			return
		} else if len(ce.Args) > 1 {
			plainReply(ce, "Inside a chat, the command is only for that chat. Leave out the name, or use the bot's chat.")
			return
		}
		target, ok := seenPortalTarget(ce)
		if !ok {
			plainReply(ce, "This chat doesn't belong to your Zalo login.")
		} else if show {
			showSeenChat(ce, target)
		} else {
			applySeen(ce, target, choice)
		}
		return
	}
	if show {
		listSeen(ce)
		return
	} else if all && choice == seenDefault {
		// It could mean the general setting or that of every chat, and the
		// wrong guess could show what the user wants to hide.
		plainReply(ce, "Nothing changed. Reset is for one chat. For the general setting, use seen off all or seen on all.")
		return
	} else if all {
		applySeenAll(ce, choice)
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
		plainReply(ce, "Use %s seen off, %s seen on, %s seen reset or %s seen.", prefix, prefix, prefix, prefix)
		return
	}
	plainReply(ce, "Use seen off <chat name>, seen on <chat name>, seen reset <chat name> or seen. For the general setting, use seen off all or seen on all.")
}

func seenClient(login *bridgev2.UserLogin) (*ZaloClient, bool) {
	if login == nil {
		return nil, false
	}
	c, ok := login.Client.(*ZaloClient)
	return c, ok && c.seenStore() != nil
}

func seenClients(ce *commands.Event) (out []*ZaloClient) {
	for _, login := range ce.User.GetUserLogins() {
		if c, ok := seenClient(login); ok {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b *ZaloClient) int { return cmp.Compare(a.login.ID, b.login.ID) })
	return
}

func seenPortalTarget(ce *commands.Event) (seenTarget, bool) {
	for _, c := range seenClients(ce) {
		if c.login.ID == ce.Portal.Receiver {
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
	for _, c := range seenClients(ce) {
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
	open := ce.Portal != nil && ce.Portal.ID == target.chat && ce.Portal.Receiver == c.login.ID
	rule, err := c.chooseSeen(ce.Ctx, string(target.chat), choice, open)
	if err != nil {
		ce.Log.Err(err).Msg("Failed to save the seen choice")
		plainReply(ce, "The bridge couldn't save this. Nothing changed.")
	} else if choice == seenDefault {
		plainReply(ce, "The general setting now applies to %s. %s", target.name, c.describeSeen(rule))
	} else {
		plainReply(ce, "Seen is %s for %s. %s", choice, target.name, c.describeSeen(rule))
	}
}

// applySeenAll changes the general setting of all the user's Zalo logins.
func applySeenAll(ce *commands.Event, choice seenChoice) {
	clients := seenClients(ce)
	if len(clients) == 0 {
		plainReply(ce, "No Zalo login is available. Nothing changed.")
		return
	}
	if err := chooseSeenGeneral(ce.Ctx, clients, choice); err != nil {
		ce.Log.Err(err).Msg("Failed to save the general seen choice")
		plainReply(ce, "The bridge couldn't save this. Nothing changed.")
		return
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Seen is %s for all chats that don't have their own setting. %s\n", choice, clients[0].describeSeen(seenRule{general: choice}))
	if hidden, shown, err := differentSeenTargets(ce.Ctx, clients); err != nil {
		ce.Log.Err(err).Msg("Failed to list the seen choices")
		text.WriteString("\nThe bridge couldn't list the chats with their own setting. Send seen to try again.")
	} else if len(hidden)+len(shown) > 0 {
		writeSeenTargets(&text, hidden, shown)
		text.WriteString("\nThese chats keep their own setting. To change that, send seen reset with a part of the name.")
	}
	plainReply(ce, "%s", strings.TrimSpace(text.String()))
}

func (c *ZaloClient) describeSeen(rule seenRule) string {
	switch seen, typing := c.showsSeen(rule), c.showsTyping(rule); {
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
	if rule.choice == seenDefault {
		source = "This is your general setting."
	}
	plainReply(ce, "%s %s", target.client.describeSeen(rule), source)
}

func listSeen(ce *commands.Event) {
	clients := seenClients(ce)
	if len(clients) == 0 {
		plainReply(ce, "No Zalo login is available.")
		return
	}
	general, same := make([]string, len(clients)), true
	hidden, shown, err := differentSeenTargets(ce.Ctx, clients)
	for i, c := range clients {
		if err != nil {
			break
		}
		var rule seenRule
		rule, err = c.seenRule(ce.Ctx, "")
		general[i] = c.describeSeen(rule)
		same = same && general[i] == general[0]
	}
	if err != nil {
		ce.Log.Err(err).Msg("Failed to list the seen choices")
		plainReply(ce, "The bridge couldn't read the settings.")
		return
	}
	var text strings.Builder
	if same {
		fmt.Fprintf(&text, "General setting: %s\n", general[0])
	} else {
		for i, c := range clients {
			fmt.Fprintf(&text, "General setting for %s: %s\n", cmp.Or(c.login.RemoteName, string(c.login.ID)), general[i])
		}
	}
	if len(hidden)+len(shown) == 0 {
		text.WriteString("\nNo chat is different.\n")
	}
	writeSeenTargets(&text, hidden, shown)
	text.WriteString("\nTo change one chat, send seen off, seen on or seen reset with a part of its name. To change the general setting, send seen off all or seen on all.")
	plainReply(ce, "%s", text.String())
}

func writeSeenTargets(text *strings.Builder, hidden, shown []seenTarget) {
	for _, part := range []struct {
		title   string
		targets []seenTarget
	}{{"Seen is off for:", hidden}, {"Seen is on for:", shown}} {
		if len(part.targets) == 0 {
			continue
		}
		fmt.Fprintf(text, "\n%s\n", part.title)
		names := seenLabels(part.targets)
		slices.Sort(names)
		for _, name := range names {
			fmt.Fprintf(text, "- %s\n", name)
		}
	}
}

// differentSeenTargets lists the chats whose own choice makes a difference now.
func differentSeenTargets(ctx context.Context, clients []*ZaloClient) (hidden, shown []seenTarget, err error) {
	for _, c := range clients {
		off, on, err := c.differentSeenTargets(ctx)
		if err != nil {
			return nil, nil, err
		}
		hidden, shown = append(hidden, off...), append(shown, on...)
	}
	return hidden, shown, nil
}

func (c *ZaloClient) differentSeenTargets(ctx context.Context) (hidden, shown []seenTarget, err error) {
	general, err := c.seenRule(ctx, "")
	if err != nil {
		return nil, nil, err
	}
	choices, err := c.seenStore().seenChoices(ctx, string(c.login.ID))
	if err != nil {
		return nil, nil, err
	}
	for chat, choice := range choices {
		if c.describeSeen(seenRule{choice: choice, general: general.general}) == c.describeSeen(general) {
			delete(choices, chat)
		}
	}
	if len(choices) == 0 {
		return nil, nil, nil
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
