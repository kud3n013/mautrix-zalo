// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// Beeper can only list and mention people who are in the Matrix room, so the
// room follows the group's member list. This runs beside message delivery, one
// small batch at a time, because every new person costs several requests.
const (
	memberBatchSize = 10
	memberSyncTries = 6
	// An older signal is probably a replay, and the person may have come back
	// since. The next check settles those from the member list.
	memberSignalMaxAge = 5 * time.Minute
	// A list may not have the changes of the last moment before the request.
	memberListLag = time.Minute
)

var (
	memberRoomDelay     = 5 * time.Second
	memberProfileDelay  = time.Minute
	memberBatchTimeout  = 2 * time.Minute
	memberCheckInterval = 15 * time.Minute
	memberCheckDelay    = time.Minute
)

// memberJob is one group to bring up to date. Without a roster it only applies
// the changes that Zalo has signalled.
type memberJob struct {
	chat   string
	roster GroupRoster
	tries  int

	added, removed, unnamed int
}

func (j memberJob) signalled() bool { return len(j.roster.IDs) == 0 }

// memberChange is one person who joined or left according to a signal.
type memberChange struct {
	joined bool
	// shown is set if the chat should say that this person joined or left.
	shown bool
	// removed is set if somebody else took them out.
	removed bool
	at      time.Time // According to Zalo.
}

type memberSync struct {
	mu      sync.Mutex
	pending []memberJob
	wake    chan struct{}
	poke    chan struct{}
	// changes holds what was signalled after the last applied list, by chat
	// and user ID.
	changes map[string]map[string]memberChange
	// synced is the last list that was applied in full.
	synced map[string]syncedRoster
	// states is what kind of list each group last had.
	states map[string]string
}

type syncedRoster struct {
	version string
	at      time.Time
}

func (m *memberSync) signals() (wake, poke chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.wake == nil {
		m.wake, m.poke = make(chan struct{}, 1), make(chan struct{}, 1)
	}
	return m.wake, m.poke
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// add queues a job in place of an older one of the same kind. Signalled changes
// go first, because the first import of a large group takes minutes.
func (m *memberSync) add(job memberJob) {
	wake, _ := m.signals()
	m.mu.Lock()
	for i, old := range m.pending {
		if old.chat == job.chat && old.signalled() == job.signalled() {
			m.pending = slices.Delete(m.pending, i, i+1)
			if old.roster.At.After(job.roster.At) {
				job = old
			}
			break
		}
	}
	if job.signalled() {
		m.pending = slices.Insert(m.pending, 0, job)
	} else {
		m.pending = append(m.pending, job)
	}
	m.mu.Unlock()
	notify(wake)
}

func (m *memberSync) next() (memberJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pending) == 0 {
		return memberJob{}, false
	}
	job := m.pending[0]
	m.pending = m.pending[1:]
	return job, true
}

// nextSignalled returns the next job only if it has signalled changes.
func (m *memberSync) nextSignalled() (memberJob, bool) {
	m.mu.Lock()
	waiting := len(m.pending) > 0 && m.pending[0].signalled()
	m.mu.Unlock()
	if !waiting {
		return memberJob{}, false
	}
	return m.next()
}

// change records a signal, unless a later one for the same person is known.
func (m *memberSync) change(chat, uid string, change memberChange) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.changes == nil {
		m.changes = make(map[string]map[string]memberChange)
	}
	if m.changes[chat] == nil {
		m.changes[chat] = make(map[string]memberChange)
	}
	if !m.changes[chat][uid].at.After(change.at) {
		m.changes[chat][uid] = change
	}
}

// newer returns the changes that a list requested at the given time may lack.
func (m *memberSync) newer(chat string, at time.Time) map[string]memberChange {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]memberChange)
	for uid, change := range m.changes[chat] {
		if at.IsZero() || change.at.After(at.Add(-memberListLag)) {
			out[uid] = change
		}
	}
	return out
}

// applied records that the room matches the list, which replaces the changes
// that were signalled before it.
func (m *memberSync) applied(chat string, roster GroupRoster) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.synced == nil {
		m.synced = make(map[string]syncedRoster)
	}
	m.synced[chat] = syncedRoster{roster.Version, roster.At}
	for uid, change := range m.changes[chat] {
		if !change.at.After(roster.At.Add(-memberListLag)) {
			delete(m.changes[chat], uid)
		}
	}
	if len(m.changes[chat]) == 0 {
		delete(m.changes, chat)
	}
}

func (m *memberSync) upToDate(chat, version string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return version != "" && m.synced[chat].version == version
}

// outdated reports whether a newer list than this job's was already applied.
func (m *memberSync) outdated(job memberJob) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !job.signalled() && m.synced[job.chat].at.After(job.roster.At)
}

func (m *memberSync) setState(chat, state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.states == nil {
		m.states = make(map[string]string)
	}
	m.states[chat] = state
}

// countStates returns how many of the groups have each kind of list.
func (m *memberSync) countStates(groups []string) map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	counts := make(map[string]int)
	for _, group := range groups {
		state, ok := m.states[zalolib.GroupConversationID(group)]
		if !ok {
			state = "missing"
		}
		counts[state]++
	}
	return counts
}

func (c *ZaloClient) queueGroupMembers(chat RemoteChat) {
	if zalolib.IsGroupConversationID(chat.ID) {
		c.members.setState(chat.ID, chat.Roster.state(string(c.remoteUserID)))
	}
	if zalolib.IsGroupConversationID(chat.ID) && len(chat.Roster.IDs) > 0 {
		c.members.add(memberJob{chat: chat.ID, roster: chat.Roster})
	}
}

// groupMemberSignals reads one frame of controls. It runs in the socket's read
// loop, so it must not block.
func (c *ZaloClient) groupMemberSignals(cmd uint16, controls []any, now time.Time) {
	for _, item := range controls {
		ctrl, _ := item.(map[string]any)
		sig, ok := zalolib.ParseGroupMemberSignal(ctrl)
		if !ok {
			continue
		}
		var sent time.Time
		if sig.TimestampMillis != 0 {
			sent = time.UnixMilli(sig.TimestampMillis)
		}
		// This account's own joins and departures are not about a member list.
		self := slices.ContainsFunc(sig.Members, func(m zalolib.GroupMember) bool { return c.isSelf(m.UID) })
		apply := sig.Known && !self && !sent.IsZero() && now.Sub(sent) <= memberSignalMaxAge
		if sent.After(now) {
			sent = now
		}
		log := c.login.Log.Debug().Uint16("cmd", cmd).Str("act", sig.Act).Str("chat_id", sig.ChatID).
			Int("members", len(sig.Members)).Bool("self", self).Bool("applied", apply).Bool("hidden", sig.Hidden).
			Strs("data_keys", shapeKeys(wireObject(wireObject(ctrl["content"])["data"])))
		if !sent.IsZero() {
			log.Dur("age", now.Sub(sent))
		}
		log.Msg("Zalo group member signal")
		if !apply {
			_, poke := c.members.signals()
			notify(poke)
			continue
		}
		for _, member := range sig.Members {
			c.rememberName(member.UID, member.Name)
			c.members.change(sig.ChatID, member.UID, memberChange{
				joined: sig.Joined, shown: !sig.Hidden && len(sig.Members) == 1, removed: sig.Act == "remove_member", at: sent,
			})
		}
		c.members.add(memberJob{chat: sig.ChatID})
	}
}

func (c *ZaloClient) isSelf(uid string) bool {
	return uid == zalolib.SelfUID || uid == string(c.remoteUserID)
}

func (c *ZaloClient) runMemberSync(ctx context.Context) {
	wake, _ := c.members.signals()
	for ctx.Err() == nil {
		job, ok := c.members.next()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
			continue
		}
		c.runMemberJob(ctx, job)
	}
}

func (c *ZaloClient) runMemberJob(ctx context.Context, job memberJob) {
	if c.members.outdated(job) {
		return
	}
	before := job.added + job.removed
	delay := c.syncGroupMembers(ctx, &job)
	if job.added+job.removed > before {
		job.tries = 0
	}
	if delay > 0 && job.tries+1 < memberSyncTries {
		job.tries++
		time.AfterFunc(delay, func() { c.members.add(job) })
	}
}

// memberDirectory is the part of the group directory that shows which groups
// have changed.
type memberDirectory interface {
	GroupVersions(context.Context) (map[string]string, error)
	GroupProfiles(context.Context, map[string]string) ([]RemoteChat, error)
}

// runMemberCheck finds changes that were not signalled, or that came while the
// bridge was away. The first check is soon after the groups were loaded at
// connect, to report what kind of lists they have.
func (c *ZaloClient) runMemberCheck(ctx context.Context) {
	directory, ok := c.session.(memberDirectory)
	if !ok {
		return
	}
	_, poke := c.members.signals()
	notify(poke)
	for {
		timer := time.NewTimer(memberCheckInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-poke:
			timer.Stop()
			// Many signals can come together, and one check covers them all.
			select {
			case <-ctx.Done():
				return
			case <-time.After(memberCheckDelay):
			}
		}
		if err := c.checkGroupMembers(ctx, directory); err != nil && ctx.Err() == nil {
			zerolog.Ctx(ctx).Warn().Str("error", stripQuery(err.Error())).Msg("Could not check Zalo group members")
		}
	}
}

// checkGroupMembers costs one request if no group has changed.
func (c *ZaloClient) checkGroupMembers(ctx context.Context, directory memberDirectory) error {
	versions, err := directory.GroupVersions(ctx)
	if err != nil {
		return err
	}
	groups := slices.Collect(maps.Keys(versions))
	defer func() {
		counts := c.members.countStates(groups)
		zerolog.Ctx(ctx).Info().Int("groups", len(groups)).Int("changed", len(versions)).Int("complete", counts["complete"]).
			Int("short", counts["short"]).Int("hidden", counts["hidden"]).Int("missing", counts["missing"]).Msg("Checked Zalo group members")
	}()
	for group, version := range versions {
		if c.members.upToDate(zalolib.GroupConversationID(group), version) {
			delete(versions, group)
		}
	}
	if len(versions) == 0 {
		return nil
	}
	chats, err := directory.GroupProfiles(ctx, versions)
	for _, chat := range chats {
		c.queueGroupMembers(chat)
	}
	return err
}

// syncGroupMembers makes the room match the group. It returns how long to wait
// before trying again, or zero if there is nothing left to do.
func (c *ZaloClient) syncGroupMembers(ctx context.Context, job *memberJob) time.Duration {
	log := zerolog.Ctx(ctx).With().Str("chat_id", job.chat).Logger()
	key, err := c.portalKey(job.chat)
	if err != nil {
		return 0
	}
	portal, err := c.login.Bridge.GetExistingPortalByKey(ctx, key)
	if err != nil || portal == nil || portal.MXID == "" {
		return memberRoomDelay
	}
	current, err := c.login.Bridge.Matrix.GetMembers(ctx, portal.MXID)
	if err != nil {
		log.Warn().Err(err).Msg("Could not read room members")
		return memberProfileDelay
	}
	changes := c.members.newer(job.chat, job.roster.At)
	var batches [][]bridgev2.ChatMember
	var others []bridgev2.ChatMember
	for _, member := range c.goneMembers(job.roster, changes, current) {
		if change := changes[string(member.Sender)]; change.shown && !change.removed {
			batches = append(batches, []bridgev2.ChatMember{member})
		} else {
			others = append(others, member)
		}
	}
	left := len(batches)
	for i, batch := range slices.AppendSeq(batches, slices.Chunk(others, memberBatchSize)) {
		// Beeper says "left" only if the person is the sender of the change.
		var sender bridgev2.EventSender
		if i < left {
			sender = batch[0].EventSender
		}
		if !c.changeGroupMembers(ctx, key, sender, batch) {
			log.Warn().Msg("Removing Zalo group members was interrupted")
			return memberProfileDelay
		}
		job.removed += len(batch)
	}
	job.unnamed = 0
	for uids := range slices.Chunk(c.missingMembers(ctx, job.roster, changes, current), profileBatchSize) {
		// Somebody may have left while the people before them were added.
		changes = c.members.newer(job.chat, job.roster.At)
		uids = slices.DeleteFunc(uids, func(uid string) bool {
			change, ok := changes[uid]
			return ok && !change.joined
		})
		members, unnamed, loadErr := c.loadMembers(ctx, uids, changes)
		job.unnamed += unnamed
		for batch := range slices.Chunk(members, memberBatchSize) {
			if !c.changeGroupMembers(ctx, key, bridgev2.EventSender{}, batch) {
				log.Warn().Msg("Adding Zalo group members was interrupted")
				return memberProfileDelay
			}
			job.added += len(batch)
			for change, ok := c.members.nextSignalled(); ok; change, ok = c.members.nextSignalled() {
				c.runMemberJob(ctx, change)
			}
		}
		if loadErr != nil {
			log.Warn().Str("error", stripQuery(loadErr.Error())).Msg("Could not load all Zalo group members")
			return memberProfileDelay
		}
	}
	if !job.signalled() {
		c.members.applied(job.chat, job.roster)
	}
	if unlisted := max(0, job.roster.Total-len(job.roster.IDs)); job.added+job.removed+job.unnamed+unlisted > 0 {
		log.Info().Bool("signalled", job.signalled()).Int("listed", len(job.roster.IDs)).Int("total", job.roster.Total).
			Bool("complete", job.roster.complete(string(c.remoteUserID))).Bool("hidden", job.roster.Hidden).
			Str("group_type", job.roster.Type).Str("group_sub_type", job.roster.SubType).Int("added", job.added).Int("removed", job.removed).
			Int("skipped", job.unnamed).Int("unlisted", unlisted).Msg("Updated Zalo group members")
	}
	return 0
}

// goneMembers returns the people to take off the room's list: those Zalo said
// had left, and those a complete member list does not have. A list that is
// empty, partial or hidden removes nobody.
func (c *ZaloClient) goneMembers(roster GroupRoster, changes map[string]memberChange, current map[id.UserID]*event.MemberEventContent) (gone []bridgev2.ChatMember) {
	complete := roster.complete(string(c.remoteUserID))
	listed := make(map[string]bool, len(roster.IDs))
	for _, uid := range roster.IDs {
		listed[uid] = true
	}
	for mxid, member := range current {
		userID, ok := c.login.Bridge.Matrix.ParseGhostMXID(mxid)
		uid := string(userID)
		if !ok || uid == "" || c.isSelf(uid) || member == nil || member.Membership != event.MembershipJoin && member.Membership != event.MembershipInvite {
			continue
		}
		change, changed := changes[uid]
		if changed && change.joined || !changed && (!complete || listed[uid]) {
			continue
		}
		member := bridgev2.ChatMember{EventSender: bridgev2.EventSender{Sender: userID}, Membership: event.MembershipLeave}
		// A list does not tell whether the chat was told.
		if !change.shown {
			member.MemberEventExtra = hiddenMemberEvent()
		}
		gone = append(gone, member)
	}
	slices.SortFunc(gone, func(a, b bridgev2.ChatMember) int { return strings.Compare(string(a.Sender), string(b.Sender)) })
	return gone
}

func hiddenMemberEvent() map[string]any {
	return map[string]any{"com.beeper.exclude_from_timeline": true}
}

// missingMembers returns the people who are not in the room yet, or whose name
// there is only a user ID.
func (c *ZaloClient) missingMembers(ctx context.Context, roster GroupRoster, changes map[string]memberChange, current map[id.UserID]*event.MemberEventContent) (missing []string) {
	var uids []string
	for uid, change := range changes {
		if change.joined {
			uids = append(uids, uid)
		}
	}
	sort.Strings(uids)
	seen := make(map[string]bool)
	for _, uid := range append(uids, roster.IDs...) {
		userID, err := MakeUserID(uid)
		if err != nil || c.isSelf(uid) || seen[uid] {
			continue
		}
		seen[uid] = true
		if change, ok := changes[uid]; ok && !change.joined {
			continue
		}
		member := current[c.login.Bridge.Matrix.FormatGhostMXID(userID)]
		if member != nil && member.Membership == event.MembershipJoin {
			if ghost, err := c.login.Bridge.GetExistingGhostByID(ctx, userID); err != nil || c.hasRealName(ghost) {
				continue
			}
		}
		missing = append(missing, uid)
	}
	return missing
}

func (c *ZaloClient) hasRealName(ghost *bridgev2.Ghost) bool {
	return ghost != nil && ghost.Name != "" && ghost.Name != c.displayname("", string(ghost.ID))
}

// loadMembers prepares people to be added. Those whose name is unknown are
// left out: they could not be found in a list anyway.
func (c *ZaloClient) loadMembers(ctx context.Context, uids []string, changes map[string]memberChange) (members []bridgev2.ChatMember, unnamed int, err error) {
	var load []string
	named, loading := make(map[string]bool), make(map[string]bool)
	for _, uid := range uids {
		ghost, ghostErr := c.login.Bridge.GetExistingGhostByID(ctx, networkid.UserID(uid))
		named[uid] = ghostErr == nil && c.hasRealName(ghost)
		// bridgev2 asks for the profile of any other ghost, one at a time.
		if !named[uid] || !ghost.NameSet || !ghost.AvatarSet {
			loading[uid] = true
			load = append(load, uid)
		}
	}
	if loader, ok := c.session.(userLoader); ok && len(load) > 0 {
		err = loader.LoadUsers(ctx, load)
	}
	for _, uid := range uids {
		// After a failed request, each one would be asked for alone.
		if err != nil && loading[uid] {
			unnamed++
			continue
		}
		member := bridgev2.ChatMember{
			EventSender: bridgev2.EventSender{Sender: networkid.UserID(uid)},
			Membership:  event.MembershipJoin,
		}
		// Zalo tells the chat when a person joins, but not who is in it.
		if !changes[uid].shown {
			member.MemberEventExtra = hiddenMemberEvent()
		}
		if !named[uid] {
			user, userErr := c.session.GetUser(ctx, uid)
			if userErr != nil || strings.TrimSpace(user.DisplayName) == "" {
				user.ID, user.DisplayName = uid, c.knownName(uid)
			}
			if user.DisplayName == "" {
				unnamed++
				continue
			}
			if member.UserInfo, userErr = c.userInfo(user); userErr != nil {
				unnamed++
				continue
			}
		}
		members = append(members, member)
	}
	return members, unnamed, err
}

// changeGroupMembers waits for the batch, so that messages in the same chat
// get their turn between two batches.
//
// The bot makes the change if there is no sender.
func (c *ZaloClient) changeGroupMembers(ctx context.Context, key networkid.PortalKey, sender bridgev2.EventSender, members []bridgev2.ChatMember) bool {
	list := &bridgev2.ChatMemberList{MemberMap: make(bridgev2.ChatMemberMap, len(members))}
	for _, member := range members {
		list.MemberMap[member.Sender] = member
	}
	done := make(chan struct{})
	res := c.login.QueueRemoteEvent(&simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:           bridgev2.RemoteEventChatInfoChange,
			PortalKey:      key,
			Sender:         sender,
			PostHandleFunc: func(context.Context, *bridgev2.Portal) { close(done) },
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{MemberChanges: list},
	})
	if !res.Success || res.Ignored {
		return false
	}
	timeout := time.NewTimer(memberBatchTimeout)
	defer timeout.Stop()
	select {
	case <-done:
		return true
	case <-ctx.Done():
	case <-timeout.C:
	}
	return false
}

// groupRoster reads the member list of a getmg-v2 profile, which holds
// "<uid>_<version>" strings or, in an older form, a map keyed by user ID. The
// owner and the admins come first, as in the web client.
func groupRoster(profile map[string]any) GroupRoster {
	listed := make(map[string]bool)
	var ids []string
	add := func(uid string) {
		uid, _, _ = strings.Cut(uid, "_")
		if n, err := strconv.ParseUint(uid, 10, 64); err == nil && n > 0 && !listed[uid] {
			listed[uid] = true
			ids = append(ids, uid)
		}
	}
	list, _ := profile["memVerList"].([]any)
	for _, entry := range list {
		uid, _ := entry.(string)
		add(uid)
	}
	if len(ids) == 0 {
		versions, _ := profile["memberVerMap"].(map[string]any)
		for uid := range versions {
			add(uid)
		}
		sort.Strings(ids)
	}
	first := []string{firstString(profile, "creatorId")}
	admins, _ := profile["adminIds"].([]any)
	for _, admin := range admins {
		uid, _ := admin.(string)
		first = append(first, uid)
	}
	roster := GroupRoster{IDs: make([]string, 0, len(ids))}
	for _, uid := range append(first, ids...) {
		if listed[uid] {
			delete(listed, uid)
			roster.IDs = append(roster.IDs, uid)
		}
	}
	roster.Total, _ = strconv.Atoi(firstString(profile, "totalMember"))
	roster.Type, roster.SubType = safeNumber(profile["type"]), safeNumber(profile["subType"])
	setting, _ := profile["setting"].(map[string]any)
	hidden := setting["lockViewMember"]
	roster.Hidden = boolValue(hidden) || firstString(setting, "lockViewMember") == "1"
	return roster
}
