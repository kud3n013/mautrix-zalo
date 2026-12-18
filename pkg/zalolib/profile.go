// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"strconv"
	"strings"
)

// Profile command IDs are the command numbers used by the Zalo PC client.
const (
	ProfileMeCommand           = 11139
	FriendProfilesCommand      = 11140
	ProfileAvatarCommand       = 11860
	ProfileAvatarURLCommand    = 12153
	FriendProfilesMultiCommand = 11440
)

// Profile contains only the fields used by the identity/profile endpoints.
// Keep this list aligned with the verified Zalo PC response fields.
type Profile struct {
	DisplayName string `json:"displayName,omitempty"`
	ZaloName    string `json:"zaloName,omitempty"`
	DName       string `json:"dName,omitempty"`
	Avatar      string `json:"avatar,omitempty"`
	AvatarURL   string `json:"avatarUrl,omitempty"`
	PhoneNumber string `json:"phoneNumber,omitempty"`
	UID         string `json:"uid,omitempty"`
}

// OwnProfileRequest is the encrypted payload for me-v2 and avatar lookups.
type OwnProfileRequest struct {
	AvatarSize int    `json:"avatar_size"`
	IMEI       string `json:"imei"`
}

// FriendProfilesRequest is the encrypted payload for getprofiles/v2.
type FriendProfilesRequest struct {
	PhonebookVersion  int      `json:"phonebook_version"`
	FriendPVersionMap []string `json:"friend_pversion_map"`
	AvatarSize        int      `json:"avatar_size"`
	Language          string   `json:"language"`
	ShowOnlineStatus  int      `json:"show_online_status"`
	IMEI              string   `json:"imei"`
}

// ParseProfile extracts one profile from a decrypted API response. Envelope
// and collection keys are protocol structure, not profile fields.
func ParseProfile(response map[string]any) (Profile, bool) {
	for _, candidate := range profileCandidates(response) {
		profile := profileFromObject(candidate)
		if profile != (Profile{}) {
			return profile, true
		}
	}
	return Profile{}, false
}

// ParseProfiles extracts all profiles from a getprofiles/v2 response.
func ParseProfiles(response map[string]any) map[string]Profile {
	out := make(map[string]Profile)
	for _, root := range profileRoots(response) {
		for key, value := range root {
			object, ok := value.(map[string]any)
			if !ok {
				continue
			}
			profile := profileFromObject(object)
			if profile.UID == "" {
				profile.UID = profileID(key)
			}
			if profile.UID == "" || profile.UID == "0" {
				continue
			}
			if previous, exists := out[profile.UID]; exists {
				profile = mergeProfile(previous, profile)
			}
			out[profile.UID] = profile
		}
	}
	return out
}

func profileCandidates(response map[string]any) []map[string]any {
	var candidates []map[string]any
	for _, data := range mapValues(response, "data") {
		if object, ok := data.(map[string]any); ok {
			for _, key := range []string{"profile", "info", "user"} {
				if nested, ok := object[key].(map[string]any); ok {
					candidates = append(candidates, nested)
				}
			}
			candidates = append(candidates, object)
		}
	}
	candidates = append(candidates, response)
	return candidates
}

func profileRoots(response map[string]any) []map[string]any {
	var roots []map[string]any
	for _, candidate := range profileCandidates(response) {
		for _, key := range []string{"changed_profiles", "unchanged_profiles", "profiles"} {
			if root, ok := candidate[key].(map[string]any); ok {
				roots = append(roots, root)
			}
		}
	}
	if len(roots) == 0 {
		for _, candidate := range profileCandidates(response) {
			roots = append(roots, candidate)
		}
	}
	return roots
}

func mapValues(object map[string]any, keys ...string) []any {
	values := make([]any, 0, len(keys))
	for _, key := range keys {
		if value, ok := object[key]; ok {
			values = append(values, value)
		}
	}
	return values
}

func profileFromObject(object map[string]any) Profile {
	return Profile{
		DisplayName: profileString(object["displayName"]),
		ZaloName:    profileString(object["zaloName"]),
		DName:       profileString(object["dName"]),
		Avatar:      profileString(object["avatar"]),
		AvatarURL:   profileString(object["avatarUrl"]),
		PhoneNumber: profileString(object["phoneNumber"]),
		UID:         profileString(object["uid"]),
	}
}

func profileString(value any) string {
	switch value := value.(type) {
	case string:
		return strings.TrimSpace(value)
	case json.Number:
		return value.String()
	case float64:
		return strconv.FormatInt(int64(value), 10)
	default:
		return ""
	}
}

func profileID(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexByte(raw, '_'); i >= 0 {
		raw = raw[:i]
	}
	return raw
}

func mergeProfile(old, newer Profile) Profile {
	if newer.DisplayName == "" {
		newer.DisplayName = old.DisplayName
	}
	if newer.ZaloName == "" {
		newer.ZaloName = old.ZaloName
	}
	if newer.DName == "" {
		newer.DName = old.DName
	}
	if newer.Avatar == "" {
		newer.Avatar = old.Avatar
	}
	if newer.AvatarURL == "" {
		newer.AvatarURL = old.AvatarURL
	}
	if newer.PhoneNumber == "" {
		newer.PhoneNumber = old.PhoneNumber
	}
	if newer.UID == "" {
		newer.UID = old.UID
	}
	return newer
}
