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
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
)

type memberSession struct {
	*historySession
	users map[string]RemoteUser
	loads [][]string
	fail  error
	alone int
}

func (s *memberSession) LoadUsers(_ context.Context, ids []string) error {
	s.loads = append(s.loads, slices.Clone(ids))
	return s.fail
}

func (s *memberSession) GetUser(_ context.Context, uid string) (RemoteUser, error) {
	if len(s.loads) == 0 || s.fail != nil {
		s.alone++
	}
	if user, ok := s.users[uid]; ok {
		return user, nil
	}
	return RemoteUser{}, errors.New("not found")
}

func TestGroupMemberIDs(t *testing.T) {
	for raw, want := range map[string]string{
		`{"memVerList":["5_1","7_0","9_12","7_3","0_1","x_1",4],"creatorId":"9","adminIds":["7","404"]}`: "9 7 5",
		`{"memberVerMap":{"8":1,"5":2}}`: "5 8",
		`{"memVerList":"5_1"}`:           "",
		`{"creatorId":"9"}`:              "",
		`{}`:                             "",
	} {
		var profile map[string]any
		if err := json.Unmarshal([]byte(raw), &profile); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(groupMemberIDs(profile), " "); got != want {
			t.Errorf("%s: %q", raw, got)
		}
	}
}

func TestGroupDirectoryKeepsMembers(t *testing.T) {
	s := outboundSession()
	s.do = func(_ context.Context, r netpolicy.Request) (netpolicy.Response, error) {
		if r.Method == "GET" {
			return outboundReply(t, s, `{"error_code":0,"data":{"gridVerMap":{"77":3}}}`), nil
		}
		return outboundReply(t, s, `{"error_code":0,"data":{"gridInfoMap":{"77":{"name":"x","memVerList":["5_1","8_0"]}}}}`), nil
	}
	groups, err := s.ListGroups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The group may already be known from another list.
	for _, chats := range [][]RemoteChat{mergeGroups(nil, groups), mergeGroups([]RemoteChat{{ID: "77", Kind: ChatKindGroup}}, groups)} {
		if len(chats) != 1 || !slices.Equal(groupSafeChat(chats[0]).MemberIDs, []string{"5", "8"}) {
			t.Fatalf("%+v", chats)
		}
	}
}

func TestMissingGroupMembers(t *testing.T) {
	c, _, session := newTestHistoryClient(t)
	addMentionBridge(t, c)
	ghost, err := c.login.Bridge.GetExistingGhostByID(t.Context(), "9")
	if err != nil {
		t.Fatal(err)
	}
	ghost.NameSet, ghost.AvatarSet = true, true
	loader := &memberSession{historySession: session, users: map[string]RemoteUser{"70": {ID: "70", DisplayName: "New"}, "71": {ID: "71"}}}
	c.session = loader
	joined := map[id.UserID]*event.MemberEventContent{
		"@zalo_60:test": {Membership: event.MembershipJoin},
		"@zalo_9:test":  {Membership: event.MembershipLeave},
	}
	// 8 has a name but no avatar yet, 9 is complete, 60 is in the room, 71 and
	// 72 have no name, and 9999 is this account.
	ids := []string{"8", "9", "60", "70", "71", "72", "9999", "0"}
	members, skipped, err := c.missingMembers(t.Context(), ids, joined)
	var got []string
	for _, member := range members {
		got = append(got, string(member.Sender))
		if member.IsFromMe || member.Membership != event.MembershipJoin || member.MemberEventExtra["com.beeper.exclude_from_timeline"] != true || (member.UserInfo != nil) != (member.Sender == "70") {
			t.Errorf("%+v", member)
		}
	}
	if err != nil || skipped != 2 || !slices.Equal(got, []string{"8", "9", "70"}) {
		t.Fatal(got, skipped, err)
	}
	if len(loader.loads) != 1 || !slices.Equal(loader.loads[0], []string{"8", "70", "71", "72"}) {
		t.Fatal("profiles not loaded together", loader.loads)
	}
	// Zalo limits these requests, so a failure must not become many of them.
	loader.fail = errors.New("too many requests")
	members, skipped, err = c.missingMembers(t.Context(), ids, joined)
	if err == nil || len(members) != 1 || members[0].Sender != "9" || skipped != 4 || loader.alone != 0 {
		t.Fatal(members, skipped, loader.alone, err)
	}
	var many []string
	for i := range maxGroupMembers + 50 {
		many = append(many, fmt.Sprint(100000+i))
	}
	loader.fail, loader.loads = nil, nil
	if _, skipped, _ = c.missingMembers(t.Context(), many, nil); skipped != maxGroupMembers {
		t.Fatal("no limit for big groups", skipped)
	}
}

// memberMatrix is a room that records who joins it.
type memberMatrix struct {
	mentionMatrix
	members map[id.UserID]*event.MemberEventContent
	shown   int
	names   map[id.UserID]string
}

func (m *memberMatrix) GetMembers(context.Context, id.RoomID) (map[id.UserID]*event.MemberEventContent, error) {
	return maps.Clone(m.members), nil
}

func (m *memberMatrix) GetPowerLevels(context.Context, id.RoomID) (*event.PowerLevelsEventContent, error) {
	return &event.PowerLevelsEventContent{}, nil
}

func (m *memberMatrix) GetCapabilities() *bridgev2.MatrixCapabilities {
	return &bridgev2.MatrixCapabilities{}
}

func (m *memberMatrix) NewUserIntent(context.Context, id.UserID, string) (bridgev2.MatrixAPI, string, error) {
	return nil, "", errors.New("no double puppet")
}

func (m *memberMatrix) BotIntent() bridgev2.MatrixAPI {
	return &memberIntent{matrix: m, user: "@bot:test"}
}

func (m *memberMatrix) GhostIntent(user networkid.UserID) bridgev2.MatrixAPI {
	return &memberIntent{matrix: m, user: m.FormatGhostMXID(user)}
}

type memberIntent struct {
	bridgev2.MatrixAPI
	matrix *memberMatrix
	user   id.UserID
}

func (i *memberIntent) GetMXID() id.UserID   { return i.user }
func (i *memberIntent) IsDoublePuppet() bool { return false }

func (i *memberIntent) EnsureInvited(context.Context, id.RoomID, id.UserID) error { return nil }

func (i *memberIntent) SetDisplayName(_ context.Context, name string) error {
	i.matrix.names[i.user] = name
	return nil
}

func (i *memberIntent) EnsureJoined(context.Context, id.RoomID, ...bridgev2.EnsureJoinedParams) error {
	i.matrix.members[i.user] = &event.MemberEventContent{Membership: event.MembershipJoin}
	return nil
}

func (i *memberIntent) SendState(_ context.Context, _ id.RoomID, kind event.Type, key string, content *event.Content, _ time.Time) (*mautrix.RespSendEvent, error) {
	if kind == event.StateMember {
		i.matrix.members[id.UserID(key)] = content.Parsed.(*event.MemberEventContent)
		if content.Raw["com.beeper.exclude_from_timeline"] != true {
			i.matrix.shown++
		}
	}
	return &mautrix.RespSendEvent{}, nil
}

func TestMemberSyncFillsTheRoom(t *testing.T) {
	c, _, session := newTestHistoryClient(t)
	matrix := &memberMatrix{members: map[id.UserID]*event.MemberEventContent{}, names: map[id.UserID]string{}}
	addTestBridge(t, c, matrix)
	c.login.Bridge.Bot = matrix.BotIntent()
	loader := &memberSession{historySession: session, users: map[string]RemoteUser{}}
	c.session = loader
	c.login.Client, c.login.User = c, &bridgev2.User{Bridge: c.login.Bridge, User: &database.User{MXID: "@me:test"}}
	job := memberJob{chat: "g77", ids: []string{"8", "9999"}}
	for i := range memberBatchSize * 2 {
		uid := fmt.Sprint(7000 + i)
		loader.users[uid] = RemoteUser{ID: uid, DisplayName: "Người " + uid}
		job.ids = append(job.ids, uid)
	}
	if delay := c.syncGroupMembers(t.Context(), job); delay != memberRoomDelay {
		t.Fatal(delay)
	}
	key, err := c.portalKey("g77")
	if err != nil {
		t.Fatal(err)
	}
	if err = c.login.Bridge.DB.Portal.Insert(t.Context(), &database.Portal{BridgeID: "test", PortalKey: key, MXID: "!r:test"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if delay := c.syncGroupMembers(t.Context(), job); delay != 0 {
			t.Fatal(delay)
		}
		joined := 0
		for _, member := range matrix.members {
			if member.Membership == event.MembershipJoin {
				joined++
			}
		}
		if joined != memberBatchSize*2+1 || matrix.shown != 0 || matrix.names["@zalo_7003:test"] != "Người 7003" {
			t.Fatal(joined, matrix.shown, len(matrix.names))
		}
		if len(loader.loads) != 1 {
			t.Fatal("asked again for people who are in the room")
		}
	}
	// A person who was added can now be mentioned from Beeper.
	text, got := c.outgoingMentions(t.Context(), mentionMessage(1, "g77", "@Người 7003", pill("@zalo_7003:test", "@Người 7003"), users("@zalo_7003:test")))
	if text != "@Người 7003" || len(got) != 1 || got[0].UID != "7003" {
		t.Fatal(text, got)
	}
}

func TestMemberQueue(t *testing.T) {
	c := &ZaloClient{}
	c.queueGroupMembers(RemoteChat{ID: "2002", MemberIDs: []string{"1"}})
	c.queueGroupMembers(RemoteChat{ID: "g1"})
	if _, ok := c.members.next(); ok {
		t.Fatal("queued a chat without a member list")
	}
	c.queueGroupMembers(RemoteChat{ID: "g1", MemberIDs: []string{"1"}})
	c.queueGroupMembers(RemoteChat{ID: "g2", MemberIDs: []string{"1"}})
	c.queueGroupMembers(RemoteChat{ID: "g1", MemberIDs: []string{"1", "2"}})
	first, _ := c.members.next()
	second, _ := c.members.next()
	if _, more := c.members.next(); more || first.chat != "g2" || second.chat != "g1" || len(second.ids) != 2 {
		t.Fatal(first, second)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { c.runMemberSync(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("member sync did not stop")
	}
}

func TestGroupEventsQueueMembers(t *testing.T) {
	c, _, _ := newTestHistoryClient(t)
	evt, err := c.chatResync(t.Context(), RemoteChat{ID: "g77", Kind: ChatKindGroup, MemberIDs: []string{"8"}})
	if err != nil {
		t.Fatal(err)
	}
	// Creating the room must not wait for hundreds of profiles.
	if _, ok := evt.ChatInfo.Members.MemberMap[networkid.UserID("8")]; ok {
		t.Fatal("member added while the room is created")
	}
	evt.PostHandle(t.Context(), nil)
	if job, ok := c.members.next(); !ok || job.chat != "g77" {
		t.Fatal(job)
	}
}
