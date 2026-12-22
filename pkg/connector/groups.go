// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
	"go.mau.fi/mautrix-zalo/pkg/zalolib/transport"
)

// The PC group directory is independent of the friend list. A version
// of zero requests the name even when an existing room has no title.
func (s *liveSession) ListGroups(ctx context.Context) ([]RemoteChat, error) {
	s.mu.RLock()
	host, imei := firstOr(s.meta.ServiceMap.Group, ""), s.meta.IMEI
	key := append([]byte(nil), s.secret...)
	s.mu.RUnlock()
	if host == "" {
		return nil, nil
	}
	if !validMediaService(host) {
		return nil, errors.New("invalid group service")
	}
	query := url.Values{"zpw_ver": {transport.ZPWVer}, "zpw_type": {transport.ZPWType}}
	res, err := s.request(ctx, "GET", host+"/api/group/getlg/v4?"+query.Encode(), nil, key)
	if err != nil {
		return nil, err
	}
	versions, ok := responseData(responseData(res))["gridVerMap"].(map[string]any)
	if !ok || responseCode(res) != 0 {
		return nil, errors.New("group directory unavailable")
	}
	var ids []string
	for id := range versions {
		if len(id) > 0 && id != "0" && strings.Trim(id, "0123456789") == "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	groups := make([]RemoteChat, 0, len(ids))
	var partial error
	for len(ids) > 0 {
		chunk := ids[:min(50, len(ids))]
		ids = ids[len(chunk):]
		requested := map[string]int{}
		for _, id := range chunk {
			requested[id] = 0
		}
		raw, _ := json.Marshal(requested)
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
			groups = append(groups, RemoteChat{ID: zalolib.GroupConversationID(id), Kind: ChatKindGroup, Title: firstString(profile, "name", "groupName", "displayName"), MemberIDs: groupMemberIDs(profile)})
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
			chats[i].MemberIDs = g.MemberIDs
			continue
		}
		index[g.ID] = len(chats)
		chats = append(chats, g)
	}
	return chats
}
