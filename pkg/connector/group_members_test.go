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

	"github.com/rs/zerolog"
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

func TestGroupRoster(t *testing.T) {
	for raw, want := range map[string]string{
		`{"memVerList":["5_1","7_0","9_12","7_3","0_1","x_1",4],"creatorId":"9","adminIds":["7","404"],"totalMember":3}`: "9 7 5 complete",
		`{"memVerList":["5_1","7_0"],"totalMember":"2"}`:                                                                 "5 7 complete",
		`{"memVerList":["5_1","7_0"],"totalMember":3}`:                                                                   "5 7",
		`{"memVerList":["5_1","7_0"]}`:                                                                                   "5 7",
		`{"memVerList":["5_1","7_0"],"totalMember":2,"setting":{"lockViewMember":1}}`:                                    "5 7",
		`{"memVerList":["5_1","7_0"],"totalMember":2,"setting":{"lockViewMember":0}}`:                                    "5 7 complete",
		`{"memVerList":["7_0"],"totalMember":1}`:                                                                         "7",
		`{"memberVerMap":{"8":1,"5":2},"totalMember":2}`:                                                                 "5 8 complete",
		`{"memVerList":[],"totalMember":0}`:                                                                              "",
		`{"memVerList":"5_1"}`:                                                                                           "",
		`{"creatorId":"9"}`:                                                                                              "",
		`{}`:                                                                                                             "",
	} {
		var profile map[string]any
		if err := decodeJSON([]byte(raw), &profile); err != nil {
			t.Fatal(err)
		}
		roster := groupRoster(profile)
		got := strings.Join(roster.IDs, " ")
		if roster.complete("5") {
			got += " complete"
		}
		if got != want {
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
		return outboundReply(t, s, `{"error_code":0,"data":{"gridInfoMap":{"77":{"name":"x","memVerList":["5_1","8_0"],"totalMember":2}}}}`), nil
	}
	groups, err := s.ListGroups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The group may already be known from another list.
	for _, chats := range [][]RemoteChat{mergeGroups(nil, groups), mergeGroups([]RemoteChat{{ID: "77", Kind: ChatKindGroup}}, groups)} {
		if len(chats) != 1 {
			t.Fatalf("%+v", chats)
		}
		roster := groupSafeChat(chats[0]).Roster
		if !slices.Equal(roster.IDs, []string{"5", "8"}) || roster.Total != 2 || roster.Version != "3" || roster.At.IsZero() {
			t.Fatalf("%+v", roster)
		}
	}
}

func TestLoadGroupMembers(t *testing.T) {
	c, _, session := newTestHistoryClient(t)
	addMentionBridge(t, c)
	for uid, name := range map[networkid.UserID]string{"9": "Ba", "61": "61"} {
		ghost, err := c.login.Bridge.GetGhostByID(t.Context(), uid)
		if err != nil {
			t.Fatal(err)
		}
		ghost.Name, ghost.NameSet, ghost.AvatarSet = name, true, true
	}
	loader := &memberSession{historySession: session, users: map[string]RemoteUser{"61": {ID: "61", DisplayName: "Sáu"}, "70": {ID: "70", DisplayName: "New"}, "71": {ID: "71", DisplayName: " "}}}
	c.session = loader
	c.rememberName("73", "Bảy")
	current := map[id.UserID]*event.MemberEventContent{
		"@zalo_8:test":  {Membership: event.MembershipJoin},
		"@zalo_9:test":  {Membership: event.MembershipLeave},
		"@zalo_61:test": {Membership: event.MembershipJoin},
	}
	// 8 is in the room, and so is 61, but under its user ID. 9 left the room,
	// 71 and 72 have no name, 73 has one from its messages, and 9999 is this
	// account.
	roster := GroupRoster{IDs: []string{"8", "9", "61", "70", "71", "72", "73", "9999", "0"}}
	uids := c.missingMembers(t.Context(), roster, nil, current)
	if !slices.Equal(uids, []string{"9", "61", "70", "71", "72", "73"}) {
		t.Fatal(uids)
	}
	changes := map[string]memberChange{"70": {joined: true, shown: true}}
	members, unnamed, err := c.loadMembers(t.Context(), uids, changes)
	var got []string
	for _, member := range members {
		got = append(got, string(member.Sender))
		hidden := member.MemberEventExtra["com.beeper.exclude_from_timeline"] == true
		if member.IsFromMe || member.Membership != event.MembershipJoin || hidden == (member.Sender == "70") || (member.UserInfo == nil) != (member.Sender == "9") {
			t.Errorf("%+v", member)
		}
	}
	if err != nil || unnamed != 2 || !slices.Equal(got, []string{"9", "61", "70", "73"}) {
		t.Fatal(got, unnamed, err)
	}
	if len(loader.loads) != 1 || !slices.Equal(loader.loads[0], []string{"61", "70", "71", "72", "73"}) {
		t.Fatal("profiles not loaded together", loader.loads)
	}
	// Zalo limits these requests, so a failure must not become many of them.
	loader.fail = errors.New("too many requests")
	members, unnamed, err = c.loadMembers(t.Context(), uids, nil)
	if err == nil || len(members) != 1 || members[0].Sender != "9" || unnamed != 5 || loader.alone != 0 {
		t.Fatal(members, unnamed, loader.alone, err)
	}
}

func TestGoneMembers(t *testing.T) {
	c, _, _ := newTestHistoryClient(t)
	addMentionBridge(t, c)
	joined := func() *event.MemberEventContent { return &event.MemberEventContent{Membership: event.MembershipJoin} }
	current := map[id.UserID]*event.MemberEventContent{
		"@zalo_7:test": joined(), "@zalo_8:test": joined(), "@zalo_9:test": {Membership: event.MembershipInvite},
		"@zalo_10:test": {Membership: event.MembershipLeave},
		// This account, its Beeper user and the bot are never removed.
		"@zalo_9999:test": joined(), "@me:test": joined(), "@bot:test": joined(),
	}
	for _, tc := range []struct {
		name    string
		roster  GroupRoster
		changes map[string]memberChange
		want    string
	}{
		{"complete", GroupRoster{IDs: []string{"7", "9999"}, Total: 2}, nil, "8 9"},
		{"empty", GroupRoster{}, nil, ""},
		{"empty with a total", GroupRoster{Total: 2}, nil, ""},
		{"partial", GroupRoster{IDs: []string{"7", "9999"}, Total: 5}, nil, ""},
		{"no total", GroupRoster{IDs: []string{"7", "9999"}}, nil, ""},
		{"hidden", GroupRoster{IDs: []string{"7", "9999"}, Total: 2, Hidden: true}, nil, ""},
		{"without this account", GroupRoster{IDs: []string{"7", "6"}, Total: 2}, nil, ""},
		{"signalled", GroupRoster{}, map[string]memberChange{"8": {}, "10": {}, "404": {}}, "8"},
		{"shown", GroupRoster{IDs: []string{"9999"}, Total: 1}, map[string]memberChange{"8": {shown: true}}, "7 8 9"},
		{"signalled after the list", GroupRoster{IDs: []string{"7", "8", "9999"}, Total: 3}, map[string]memberChange{"8": {}, "9": {joined: true}}, "8"},
		{"this account signalled", GroupRoster{}, map[string]memberChange{"9999": {}, "0": {}}, ""},
	} {
		var got []string
		for _, member := range c.goneMembers(tc.roster, tc.changes, current) {
			got = append(got, string(member.Sender))
			if member.Membership != event.MembershipLeave || (member.MemberEventExtra["com.beeper.exclude_from_timeline"] == true) == tc.changes[string(member.Sender)].shown {
				t.Errorf("%+v", member)
			}
		}
		if strings.Join(got, " ") != tc.want {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}

// memberMatrix is a room that records who joins it.
type memberMatrix struct {
	mentionMatrix
	members map[id.UserID]*event.MemberEventContent
	shown   []string
	names   map[id.UserID]string
	onJoin  func(id.UserID)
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
	if member := i.matrix.members[i.user]; member == nil || member.Membership != event.MembershipJoin {
		i.matrix.members[i.user] = &event.MemberEventContent{Membership: event.MembershipJoin}
	}
	return nil
}

func (i *memberIntent) SendState(_ context.Context, _ id.RoomID, kind event.Type, key string, content *event.Content, _ time.Time) (*mautrix.RespSendEvent, error) {
	if kind == event.StateMember {
		member := *content.Parsed.(*event.MemberEventContent)
		if member.Displayname == "" {
			member.Displayname = i.matrix.names[id.UserID(key)]
		}
		i.matrix.members[id.UserID(key)] = &member
		if content.Raw["com.beeper.exclude_from_timeline"] != true {
			line := key + " " + string(member.Membership)
			if member.Membership == event.MembershipLeave {
				line += " by " + string(i.user)
			}
			i.matrix.shown = append(i.matrix.shown, line)
		}
		if member.Membership == event.MembershipJoin && i.matrix.onJoin != nil {
			i.matrix.onJoin(id.UserID(key))
		}
	}
	return &mautrix.RespSendEvent{}, nil
}

func (m *memberMatrix) joined() (uids []string) {
	for mxid, member := range m.members {
		if user, ok := m.ParseGhostMXID(mxid); ok && member.Membership == event.MembershipJoin {
			uids = append(uids, string(user))
		}
	}
	slices.Sort(uids)
	return uids
}

// newMemberRoom returns a client with the group g77. Users 7000 and up have
// profiles.
func newMemberRoom(t *testing.T, profiles int) (*ZaloClient, *memberMatrix, *memberSession, func()) {
	t.Helper()
	c, _, session := newTestHistoryClient(t)
	matrix := &memberMatrix{members: map[id.UserID]*event.MemberEventContent{}, names: map[id.UserID]string{}}
	addTestBridge(t, c, matrix)
	c.login.Bridge.Bot = matrix.BotIntent()
	loader := &memberSession{historySession: session, users: map[string]RemoteUser{}}
	for i := range profiles {
		uid := fmt.Sprint(7000 + i)
		loader.users[uid] = RemoteUser{ID: uid, DisplayName: "Người " + uid}
	}
	c.session = loader
	c.login.Client, c.login.User = c, &bridgev2.User{Bridge: c.login.Bridge, User: &database.User{MXID: "@me:test"}}
	return c, matrix, loader, func() {
		key, err := c.portalKey("g77")
		if err != nil {
			t.Fatal(err)
		}
		if err = c.login.Bridge.DB.Portal.Insert(t.Context(), &database.Portal{BridgeID: "test", PortalKey: key, MXID: "!r:test"}); err != nil {
			t.Fatal(err)
		}
	}
}

// fullRoster lists this account and the first n users with profiles.
func fullRoster(n int, at time.Time) GroupRoster {
	roster := GroupRoster{IDs: []string{"9999"}, Total: n + 1, Version: fmt.Sprint(n), At: at}
	for i := range n {
		roster.IDs = append(roster.IDs, fmt.Sprint(7000+i))
	}
	return roster
}

func (c *ZaloClient) syncAll(ctx context.Context) {
	for job, ok := c.members.next(); ok; job, ok = c.members.next() {
		c.runMemberJob(ctx, job)
	}
}

func groupControl(act string, at time.Time, uids ...string) any {
	var members []any
	for _, uid := range uids {
		members = append(members, map[string]any{"id": uid, "dName": "Tên " + uid})
	}
	return map[string]any{"content": map[string]any{"act_type": "group", "act": act, "data": map[string]any{
		"groupId": "77", "time": fmt.Sprint(at.UnixMilli()), "updateMembers": members,
	}}}
}

func TestMemberSyncFillsTheRoom(t *testing.T) {
	const size = 999
	c, matrix, loader, createRoom := newMemberRoom(t, size)
	job := memberJob{chat: "g77", roster: fullRoster(size, time.Now())}
	if delay := c.syncGroupMembers(t.Context(), &job); delay != memberRoomDelay {
		t.Fatal(delay)
	}
	createRoom()
	// Someone new is not kept waiting by the import of a large group.
	matrix.onJoin = func(user id.UserID) {
		if user == "@zalo_7100:test" {
			c.groupMemberSignals(601, []any{groupControl("join", time.Now(), "8")}, time.Now())
		}
		if user == "@zalo_8:test" && len(matrix.joined()) > 200 {
			t.Error("the new member had to wait")
		}
	}
	c.queueGroupMembers(RemoteChat{ID: "g77", Roster: job.roster})
	c.syncAll(t.Context())
	matrix.onJoin = nil
	if joined := matrix.joined(); len(joined) != size+1 || matrix.names["@zalo_7998:test"] != "Người 7998" {
		t.Fatal(len(joined))
	}
	if !slices.Equal(matrix.shown, []string{"@zalo_8:test invite", "@zalo_8:test join"}) {
		t.Fatal(matrix.shown)
	}
	for _, load := range loader.loads {
		if len(load) > profileBatchSize {
			t.Fatal("too many profiles at once", len(load))
		}
	}
	// The same list again asks Zalo for nobody.
	loads := len(loader.loads)
	c.queueGroupMembers(RemoteChat{ID: "g77", Roster: job.roster})
	c.syncAll(t.Context())
	if len(loader.loads) != loads || len(matrix.joined()) != size+1 {
		t.Fatal(len(loader.loads), loads)
	}
	// A person who was added can now be mentioned from Beeper.
	text, got := c.outgoingMentions(t.Context(), mentionMessage(1, "g77", "@Người 7003", pill("@zalo_7003:test", "@Người 7003"), users("@zalo_7003:test")))
	if text != "@Người 7003" || len(got) != 1 || got[0].UID != "7003" {
		t.Fatal(text, got)
	}
}

func TestMembersLeaveAndRejoin(t *testing.T) {
	c, matrix, _, createRoom := newMemberRoom(t, 4)
	createRoom()
	start := time.Now().Add(-time.Hour)
	list := func(roster GroupRoster) {
		c.queueGroupMembers(RemoteChat{ID: "g77", Roster: roster})
		c.syncAll(t.Context())
	}
	signal := func(act string, at time.Time, uids ...string) {
		c.groupMemberSignals(601, []any{groupControl(act, at, uids...)}, time.Now())
		c.syncAll(t.Context())
	}
	want := func(step, uids string) {
		t.Helper()
		if got := strings.Join(matrix.joined(), " "); got != uids {
			t.Fatalf("%s: %s", step, got)
		}
	}
	list(fullRoster(3, start))
	want("import", "7000 7001 7002")
	list(fullRoster(2, start.Add(10*time.Minute)))
	want("complete list", "7000 7001")
	if left := matrix.members["@zalo_7002:test"]; left.Membership != event.MembershipLeave || left.Displayname != "Người 7002" {
		t.Fatalf("a person who left lost their name: %+v", left)
	}
	partial := fullRoster(1, start.Add(20*time.Minute))
	partial.Total = 9
	list(partial)
	list(GroupRoster{At: start.Add(20 * time.Minute)})
	want("partial and empty lists", "7000 7001")
	list(fullRoster(3, start.Add(5*time.Minute)))
	want("a list older than the last one", "7000 7001")
	if len(matrix.shown) != 0 {
		t.Fatal(matrix.shown)
	}

	now := time.Now().Add(-30 * time.Second)
	signal("leave", now, "7001")
	want("leave", "7000")
	list(fullRoster(2, now.Add(10*time.Second)))
	want("a list from the same moment", "7000")
	signal("join", now.Add(-time.Second), "7001")
	want("a replay from before the departure", "7000")
	signal("join", now.Add(time.Millisecond), "7001")
	want("rejoin", "7000 7001")
	signal("remove_member", now.Add(-time.Hour), "7000")
	signal("block_member", now, "7000")
	want("old and unclear signals", "7000 7001")
	signal("remove_member", time.Now(), "7000", "7001")
	want("two removed", "")
	signal("join", time.Now(), "7000", "7003")
	want("two added", "7000 7003")
	// Only a person who came or went alone is announced.
	if !slices.Equal(matrix.shown, []string{"@zalo_7001:test leave by @zalo_7001:test", "@zalo_7001:test invite", "@zalo_7001:test join"}) {
		t.Fatal(matrix.shown)
	}
	matrix.shown = nil
	signal("remove_member", time.Now(), "7003")
	want("removed by somebody", "7000")
	if !slices.Equal(matrix.shown, []string{"@zalo_7003:test leave by @bot:test"}) {
		t.Fatal(matrix.shown)
	}
	// The same as Zalo's web client, which keeps these quiet.
	matrix.shown = nil
	for _, act := range []string{"join", "leave", "join"} {
		ctrl := groupControl(act, time.Now(), "7003").(map[string]any)
		ctrl["content"].(map[string]any)["data"].(map[string]any)["hideGroupInfo"] = json.Number("1")
		c.groupMemberSignals(601, []any{ctrl}, time.Now())
		c.syncAll(t.Context())
	}
	want("silent changes", "7000 7003")
	if len(matrix.shown) != 0 {
		t.Fatal(matrix.shown)
	}
	signal("leave", time.Now(), "9999", "7000")
	want("this account left", "7000 7003")
	list(fullRoster(1, time.Now().Add(time.Hour)))
	want("a later list", "7000")
	if len(c.members.changes) != 0 {
		t.Fatal("kept settled changes", c.members.changes)
	}
}

// A community can limit its list to the leaders. Turning that on must not empty
// the room, and it is not a reason to ask Zalo again and again.
func TestShortListRemovesNobody(t *testing.T) {
	c, matrix, loader, createRoom := newMemberRoom(t, 120)
	createRoom()
	at := time.Now()
	c.queueGroupMembers(RemoteChat{ID: "g77", Roster: fullRoster(120, at)})
	c.syncAll(t.Context())
	loads := len(loader.loads)
	for i, raw := range []string{
		`{"memVerList":["7000_1","9999_1"],"creatorId":"7000","totalMember":121,"type":2,"subType":1,"setting":{"lockViewMember":1}}`,
		`{"memVerList":["7000_1","9999_1"],"creatorId":"7000","totalMember":121}`,
		`{"memVerList":["7000_1","9999_1"],"creatorId":"7000","totalMember":2,"setting":{"lockViewMember":true}}`,
		`{"memVerList":["7000_1","9999_1"],"creatorId":"7000"}`,
		`{"memVerList":[],"totalMember":121}`,
		`{}`,
	} {
		var profile map[string]any
		if err := decodeJSON([]byte(raw), &profile); err != nil {
			t.Fatal(err)
		}
		roster := groupRoster(profile)
		if i == 0 && (roster.Type != "2" || roster.SubType != "1" || !roster.Hidden) {
			t.Fatalf("%+v", roster)
		}
		roster.Version, roster.At = fmt.Sprint("short", i), at.Add(time.Duration(i+1)*time.Minute)
		c.queueGroupMembers(RemoteChat{ID: "g77", Roster: roster})
		c.syncAll(t.Context())
		if joined := matrix.joined(); len(joined) != 120 {
			t.Fatal(raw, len(joined))
		}
		if len(roster.IDs) > 0 && !c.members.upToDate("g77", roster.Version) {
			t.Fatal("the short list would be loaded at every check", raw)
		}
	}
	if len(loader.loads) != loads {
		t.Fatal("asked for profiles again")
	}
}

func TestMemberCheckSummary(t *testing.T) {
	c, _, _, _ := newMemberRoom(t, 0)
	directory := &memberDirectoryStub{versions: map[string]string{}}
	for group, roster := range map[string]GroupRoster{
		"1": {IDs: []string{"9999", "8"}, Total: 2, Version: "1"},
		"2": {IDs: []string{"9999"}, Total: 1, Version: "1"},
		"3": {IDs: []string{"9999", "8"}, Total: 600, Version: "1"},
		"4": {IDs: []string{"9999", "8"}, Total: 600, Hidden: true, Version: "1"},
		"5": {Version: "1"},
		"6": {IDs: []string{"9999"}, Total: 1, Version: "1"}, // No longer in the directory.
	} {
		c.queueGroupMembers(RemoteChat{ID: "g" + group, Roster: roster})
		c.members.applied("g"+group, roster)
		if group != "6" {
			directory.versions[group] = "1"
		}
	}
	directory.versions["7"] = "1"
	c.members.applied("g7", GroupRoster{Version: "1"})
	var out strings.Builder
	log := zerolog.New(&out)
	if err := c.checkGroupMembers(log.WithContext(t.Context()), directory); err != nil {
		t.Fatal(err)
	}
	want := `{"level":"info","groups":6,"changed":0,"complete":2,"short":1,"hidden":1,"missing":2,"message":"Checked Zalo group members"}`
	if got := strings.TrimSpace(out.String()); got != want {
		t.Fatal(got)
	}
}

func TestMemberSyncRetries(t *testing.T) {
	c, matrix, loader, createRoom := newMemberRoom(t, 60)
	createRoom()
	loader.fail = errors.New("too many requests")
	job := memberJob{chat: "g77", roster: fullRoster(60, time.Now())}
	if delay := c.syncGroupMembers(t.Context(), &job); delay != memberProfileDelay || len(loader.loads) != 1 {
		t.Fatal(delay, len(loader.loads))
	}
	// An unfinished list must be loaded again by the next check.
	if c.members.upToDate("g77", "60") || len(matrix.joined()) != 0 {
		t.Fatal("a failed import counts as done")
	}
	loader.fail = nil
	if delay := c.syncGroupMembers(t.Context(), &job); delay != 0 || job.unnamed != 0 || len(matrix.joined()) != 60 || !c.members.upToDate("g77", "60") {
		t.Fatal(delay, job.unnamed, len(matrix.joined()))
	}
}

type memberDirectoryStub struct {
	versions map[string]string
	loaded   []string
	fail     error
}

func (d *memberDirectoryStub) GroupVersions(context.Context) (map[string]string, error) {
	return maps.Clone(d.versions), d.fail
}

func (d *memberDirectoryStub) GroupProfiles(_ context.Context, versions map[string]string) (chats []RemoteChat, err error) {
	for _, group := range slices.Sorted(maps.Keys(versions)) {
		d.loaded = append(d.loaded, group)
		chats = append(chats, RemoteChat{ID: "g" + group, Kind: ChatKindGroup, Roster: GroupRoster{IDs: []string{"9999"}, Total: 1, Version: versions[group], At: time.Now()}})
	}
	return chats, nil
}

func TestMemberCheckLoadsOnlyChangedGroups(t *testing.T) {
	c, _, _, createRoom := newMemberRoom(t, 0)
	createRoom()
	directory := &memberDirectoryStub{versions: map[string]string{"77": "1", "78": "5"}}
	c.members.applied("g78", GroupRoster{Version: "5", At: time.Now()})
	for _, step := range []struct{ version, want string }{{"1", "77"}, {"1", "77"}, {"2", "77 77"}} {
		directory.versions["77"] = step.version
		if err := c.checkGroupMembers(t.Context(), directory); err != nil {
			t.Fatal(err)
		}
		c.syncAll(t.Context())
		if got := strings.Join(directory.loaded, " "); got != step.want {
			t.Fatal(got)
		}
	}
	directory.fail = errors.New("offline")
	if err := c.checkGroupMembers(t.Context(), directory); err == nil {
		t.Fatal("failure hidden")
	}
	if _, ok := c.members.next(); ok {
		t.Fatal("a failed check queued work")
	}
}

func TestMemberQueue(t *testing.T) {
	c := &ZaloClient{}
	roster := func(at int64, ids ...string) GroupRoster { return GroupRoster{IDs: ids, At: time.Unix(at, 0)} }
	c.queueGroupMembers(RemoteChat{ID: "2002", Roster: roster(1, "1")})
	c.queueGroupMembers(RemoteChat{ID: "g1"})
	if _, ok := c.members.next(); ok {
		t.Fatal("queued a chat without a member list")
	}
	c.queueGroupMembers(RemoteChat{ID: "g1", Roster: roster(1, "1")})
	c.queueGroupMembers(RemoteChat{ID: "g2", Roster: roster(1, "1")})
	c.queueGroupMembers(RemoteChat{ID: "g1", Roster: roster(2, "1", "2")})
	c.queueGroupMembers(RemoteChat{ID: "g1", Roster: roster(1, "1")})
	c.members.add(memberJob{chat: "g1"})
	c.members.add(memberJob{chat: "g1"})
	var got []string
	for job, ok := c.members.next(); ok; job, ok = c.members.next() {
		got = append(got, fmt.Sprint(job.chat, len(job.roster.IDs)))
	}
	if strings.Join(got, " ") != "g10 g21 g12" {
		t.Fatal(got)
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
	evt, err := c.chatResync(t.Context(), RemoteChat{ID: "g77", Kind: ChatKindGroup, Roster: GroupRoster{IDs: []string{"8"}}})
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
