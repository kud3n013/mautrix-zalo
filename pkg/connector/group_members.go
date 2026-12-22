// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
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

// Beeper can only mention people who are in the Matrix room, so group members
// are added before they write anything. This runs beside message delivery, one
// small batch at a time, because every new person costs several requests.
const (
	// A Zalo group can have up to 1000 members. The rest of a bigger group
	// still appears as they write.
	maxGroupMembers = 250
	memberBatchSize = 10
	memberSyncTries = 6
)

var (
	memberRoomDelay    = 5 * time.Second
	memberProfileDelay = time.Minute
	memberBatchTimeout = 2 * time.Minute
)

type memberJob struct {
	chat  string
	ids   []string
	tries int
}

type memberSync struct {
	mu      sync.Mutex
	pending []memberJob
	wake    chan struct{}
}

func (m *memberSync) signal() chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.wake == nil {
		m.wake = make(chan struct{}, 1)
	}
	return m.wake
}

func (m *memberSync) add(job memberJob) {
	wake := m.signal()
	m.mu.Lock()
	for i, old := range m.pending {
		if old.chat == job.chat {
			m.pending = append(m.pending[:i:i], m.pending[i+1:]...)
			break
		}
	}
	m.pending = append(m.pending, job)
	m.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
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

func (c *ZaloClient) queueGroupMembers(chat RemoteChat) {
	if zalolib.IsGroupConversationID(chat.ID) && len(chat.MemberIDs) > 0 {
		c.members.add(memberJob{chat: chat.ID, ids: chat.MemberIDs})
	}
}

func (c *ZaloClient) runMemberSync(ctx context.Context) {
	wake := c.members.signal()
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
		if delay := c.syncGroupMembers(ctx, job); delay > 0 && job.tries+1 < memberSyncTries {
			job.tries++
			time.AfterFunc(delay, func() { c.members.add(job) })
		}
	}
}

// syncGroupMembers adds the members that the room is missing. It returns how
// long to wait before trying again, or zero if there is nothing left to do.
func (c *ZaloClient) syncGroupMembers(ctx context.Context, job memberJob) time.Duration {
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
	members, skipped, err := c.missingMembers(ctx, job.ids, current)
	if err != nil {
		log.Warn().Str("error", stripQuery(err.Error())).Msg("Could not load all Zalo group members")
	}
	for start := 0; start < len(members); start += memberBatchSize {
		if !c.addGroupMembers(ctx, key, members[start:min(start+memberBatchSize, len(members))]) {
			log.Warn().Msg("Adding Zalo group members was interrupted")
			return memberProfileDelay
		}
	}
	if len(members) > 0 || skipped > 0 {
		log.Info().Int("listed", len(job.ids)).Int("added", len(members)).Int("skipped", skipped).Msg("Added Zalo group members")
	}
	if err != nil {
		return memberProfileDelay
	}
	return 0
}

// missingMembers returns the members who are not in the room yet. People whose
// name is unknown are left out: they could not be found in a list anyway.
func (c *ZaloClient) missingMembers(ctx context.Context, ids []string, current map[id.UserID]*event.MemberEventContent) (members []bridgev2.ChatMember, skipped int, err error) {
	br := c.login.Bridge
	var missing, load []string
	named, loading := make(map[string]bool), make(map[string]bool)
	for _, uid := range ids[:min(len(ids), maxGroupMembers)] {
		userID, idErr := MakeUserID(uid)
		if idErr != nil || userID == c.remoteUserID || uid == zalolib.SelfUID {
			continue
		}
		if member := current[br.Matrix.FormatGhostMXID(userID)]; member != nil && member.Membership == event.MembershipJoin {
			continue
		}
		missing = append(missing, uid)
		ghost, ghostErr := br.GetExistingGhostByID(ctx, userID)
		named[uid] = ghostErr == nil && ghost != nil && ghost.Name != ""
		// bridgev2 asks for the profile of any other ghost, one at a time.
		if !named[uid] || !ghost.NameSet || !ghost.AvatarSet {
			loading[uid] = true
			load = append(load, uid)
		}
	}
	if loader, ok := c.session.(userLoader); ok && len(load) > 0 {
		err = loader.LoadUsers(ctx, load)
	}
	for _, uid := range missing {
		// After a failed request, each one would be asked for alone.
		if err != nil && loading[uid] {
			skipped++
			continue
		}
		member := bridgev2.ChatMember{
			EventSender: bridgev2.EventSender{Sender: networkid.UserID(uid)},
			Membership:  event.MembershipJoin,
			// Nobody joined just now, so the chat must not say so.
			MemberEventExtra: map[string]any{"com.beeper.exclude_from_timeline": true},
		}
		if !named[uid] {
			user, userErr := c.session.GetUser(ctx, uid)
			if userErr != nil || user.DisplayName == "" {
				skipped++
				continue
			}
			if member.UserInfo, userErr = c.userInfo(user); userErr != nil {
				skipped++
				continue
			}
		}
		members = append(members, member)
	}
	return members, skipped, err
}

// addGroupMembers waits for the batch, so that messages in the same chat get
// their turn between two batches.
func (c *ZaloClient) addGroupMembers(ctx context.Context, key networkid.PortalKey, members []bridgev2.ChatMember) bool {
	list := &bridgev2.ChatMemberList{ExcludeChangesFromTimeline: true, MemberMap: make(bridgev2.ChatMemberMap, len(members))}
	for _, member := range members {
		list.MemberMap[member.Sender] = member
	}
	done := make(chan struct{})
	res := c.login.QueueRemoteEvent(&simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:           bridgev2.RemoteEventChatInfoChange,
			PortalKey:      key,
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

// groupMemberIDs reads the member list of a getmg-v2 profile, which holds
// "<uid>_<version>" strings or, in an older form, a map keyed by user ID. The
// owner and the admins come first, as in the web client.
func groupMemberIDs(profile map[string]any) []string {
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
	ordered := make([]string, 0, len(ids))
	for _, uid := range append(first, ids...) {
		if listed[uid] {
			delete(listed, uid)
			ordered = append(ordered, uid)
		}
	}
	return ordered
}
