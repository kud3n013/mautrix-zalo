// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

// The PC group directory is independent of the friend list.
func (s *liveSession) ListGroups(ctx context.Context) ([]RemoteChat, error) {
	versions, err := s.GroupVersions(ctx)
	if err != nil || len(versions) == 0 {
		return nil, err
	}
	return s.GroupProfiles(ctx, versions)
}

func (s *liveSession) groupService() (host, imei string, key []byte, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	host = firstOr(s.meta.ServiceMap.Group, "")
	if host != "" && !validMediaService(host) {
		return "", "", nil, errors.New("invalid group service")
	}
	return host, s.meta.IMEI, append([]byte(nil), s.secret...), nil
}

// GroupVersions returns the version of every group, by group id. A version
// changes with the group's name, settings or members, so the web client uses
// this one request to find the groups that it has to load again.
func (s *liveSession) GroupVersions(ctx context.Context) (map[string]string, error) {
	host, _, key, err := s.groupService()
	if err != nil || host == "" {
		return nil, err
	}
	query := url.Values{"zpw_ver": {transport.ZPWVer}, "zpw_type": {transport.ZPWType}}
	res, err := s.request(ctx, "GET", host+"/api/group/getlg/v4?"+query.Encode(), nil, key)
	if err != nil {
		return nil, err
	}
	listed, ok := responseData(responseData(res))["gridVerMap"].(map[string]any)
	if !ok || responseCode(res) != 0 {
		return nil, errors.New("group directory unavailable")
	}
	versions := make(map[string]string, len(listed))
	for id := range listed {
		if len(id) > 0 && id != "0" && strings.Trim(id, "0123456789") == "" {
			versions[id] = firstString(listed, id)
		}
	}
	return versions, nil
}

// GroupProfiles loads the name and members of each group in versions. The
// request itself asks for version zero, which returns the name even when an
// existing room has no title.
func (s *liveSession) GroupProfiles(ctx context.Context, versions map[string]string) ([]RemoteChat, error) {
	host, imei, _, err := s.groupService()
	if err != nil || host == "" {
		return nil, err
	}
	groups := make([]RemoteChat, 0, len(versions))
	var partial error
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(versions)), 50) {
		requested := map[string]int{}
		for _, id := range chunk {
			requested[id] = 0
		}
		raw, _ := json.Marshal(requested)
		at := time.Now()
		profiles, err := s.encryptedRequest(ctx, "POST", host, "/api/group/getmg-v2", map[string]any{"gridVerMap": string(raw), "imei": imei})
		data := responseData(responseData(profiles))
		info, ok := data["gridInfoMap"].(map[string]any)
		if err != nil || !ok || responseCode(profiles) != 0 {
			partial = errors.New("group profile lookup incomplete")
			info = nil
		}
		removed, _ := data["removedsGroup"].([]any)
		for _, entry := range removed {
			if id, ok := entry.(string); ok {
				delete(requested, id)
			}
		}
		for _, id := range chunk {
			if _, ok := requested[id]; !ok {
				continue
			}
			profile, _ := info[id].(map[string]any)
			roster := groupRoster(profile)
			roster.Version, roster.At = versions[id], at
			groups = append(groups, RemoteChat{ID: zalolib.GroupConversationID(id), Kind: ChatKindGroup, Title: firstString(profile, "name", "groupName", "displayName"), Roster: roster})
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return groups, partial
}

func mergeGroups(chats, groups []RemoteChat) []RemoteChat {
	index := make(map[string]int)
	for i, c := range chats {
		if c.Kind == ChatKindGroup {
			chats[i] = groupSafeChat(c)
			index[chats[i].ID] = i
		}
	}
	for _, g := range groups {
		if i, ok := index[g.ID]; ok {
			if g.Title != "" {
				chats[i].Title = g.Title
			}
			chats[i].Roster = g.Roster
			continue
		}
		index[g.ID] = len(chats)
		chats = append(chats, g)
	}
	return chats
}
