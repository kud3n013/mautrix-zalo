// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-zalo/pkg/phonesync"
	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// The call signal is known only from other clients, so its shape is logged at
// debug level: commands, action codes, small numbers and key names. No other
// value is logged, because the rest of a signal has names, relay addresses and
// session keys.

const (
	shapeMaxKeys  = 60
	shapeMaxKinds = 200
)

var (
	shapeName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,31}$`)
	shapeNumber = regexp.MustCompile(`^-?[0-9]{1,4}$`)
)

// safeName returns a wire name that looks like an identifier.
func safeName(v any) string {
	s, ok := v.(string)
	switch {
	case !ok || s == "":
		return ""
	case !shapeName.MatchString(s):
		return "(other)"
	}
	return s
}

// safeNumber returns a small code, and hides ids and anything else.
func safeNumber(v any) string {
	if v == nil {
		return ""
	}
	if s := fmt.Sprint(v); shapeNumber.MatchString(s) {
		return s
	}
	return "(other)"
}

// wireObject reads an object that Zalo may send as a JSON string.
func wireObject(v any) map[string]any {
	if s, ok := v.(string); ok {
		var obj map[string]any
		if json.Valid([]byte(s)) && decodeJSON([]byte(s), &obj) == nil {
			return obj
		}
		return nil
	}
	obj, _ := v.(map[string]any)
	return obj
}

func shapeKeys(obj map[string]any) []string {
	keys := make([]string, 0, len(obj))
	for key := range obj {
		if key = safeName(key); key == "" {
			key = "(other)"
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	return keys[:min(len(keys), shapeMaxKeys)]
}

// addCallShape describes a voip control without its private values.
func addCallShape(log *zerolog.Event, ctrl map[string]any, mediaUID string) {
	content := wireObject(ctrl["content"])
	data := wireObject(content["data"])
	log.Str("act", safeName(content["act"])).Strs("data_keys", shapeKeys(data))
	callType := data["callType"]
	for _, name := range []string{"params", "extraData"} {
		obj := wireObject(data[name])
		if obj == nil {
			continue
		}
		log.Strs(name+"_keys", shapeKeys(obj))
		if extend := wireObject(obj["extendData"]); extend != nil {
			log.Strs("extend_data_keys", shapeKeys(extend))
			if callType == nil {
				callType = extend["callType"]
			}
		}
		if status := safeNumber(obj["status"]); status != "" {
			log.Str(name+"_status", status)
		}
	}
	if raw := safeNumber(callType); raw != "" {
		log.Str("raw_call_type", raw)
	}
	if status := safeNumber(data["status"]); status != "" {
		log.Str("status", status)
	}
	if reason := safeNumber(data["reason"]); reason != "" {
		log.Str("reason", reason)
	}
	if noise, ok := data["groupNoiseId"]; ok {
		log.Str("group_noise_id", idForm(noise))
	}
	if ids, ok := data["mapNoiseId"]; ok {
		log.Str("map_noise_id", idMapForm(ids))
	}
	if partners := wireList(data["partnerInfo"]); len(partners) > 0 {
		log.Int("partners", len(partners)).Strs("partner_keys", shapeKeys(wireObject(partners[0])))
	}
	// Who ended a group call tells an answered call from a missed one.
	for _, name := range []string{"fromId", "userId"} {
		if who, ok := data[name]; ok {
			log.Str(name+"_is", callRole(fmt.Sprint(who), fmt.Sprint(data["hostCall"]), mediaUID))
		}
	}
}

func wireList(v any) []any {
	if s, ok := v.(string); ok {
		var list []any
		if decodeJSON([]byte(s), &list) != nil {
			return nil
		}
		return list
	}
	list, _ := v.([]any)
	return list
}

// idMapForm describes a map between ids without showing one.
func idMapForm(v any) string {
	if list := wireList(v); list != nil {
		if len(list) == 0 {
			return "empty list"
		}
		if item := wireObject(list[0]); item != nil {
			return fmt.Sprintf("list of %d with %v", len(list), shapeKeys(item))
		}
		return fmt.Sprintf("list of %d, %s", len(list), idForm(list[0]))
	}
	obj := wireObject(v)
	if obj == nil {
		return "not an object"
	}
	for key, value := range obj {
		return fmt.Sprintf("object of %d, %s to %s", len(obj), idForm(key), idForm(value))
	}
	return "empty object"
}

// idForm describes an id without showing it.
func idForm(v any) string {
	s := fmt.Sprint(v)
	if s != "" && strings.Trim(s, "0123456789") == "" {
		return fmt.Sprintf("%d digits", len(s))
	}
	return fmt.Sprintf("%d characters", len(s))
}

func callRole(uid, host, self string) string {
	switch uid {
	case "", "0":
		return "server"
	case self:
		return "self"
	case host:
		return "host"
	}
	return "other"
}

// frameTrace logs the first frame of each kind that is not a call signal, in
// case a call arrives in a form that the other clients do not know. One runner
// uses it from its read loop only.
type frameTrace map[string]struct{}

func (t frameTrace) first(kind string) bool {
	if _, ok := t[kind]; ok || len(t) >= shapeMaxKinds {
		return false
	}
	t[kind] = struct{}{}
	return true
}

func (t frameTrace) log(log *zerolog.Logger, evt phonesync.Event, controls []any) {
	route := zalolib.RouteEvent(evt.Cmd)
	if route != zalolib.EventControl && route != zalolib.EventUnknown {
		return
	}
	if len(controls) == 0 {
		if t.first(fmt.Sprintf("%d/%d", evt.Cmd, evt.SubCmd)) {
			log.Debug().Uint16("cmd", evt.Cmd).Uint8("sub_cmd", evt.SubCmd).
				Strs("frame_keys", shapeKeys(evt.Payload)).Strs("data_keys", shapeKeys(wireObject(evt.Payload["data"]))).
				Msg("First Zalo frame of this kind without controls")
		}
		return
	}
	for _, item := range controls {
		ctrl, _ := item.(map[string]any)
		content := wireObject(ctrl["content"])
		kind, act := safeName(content["act_type"]), safeName(content["act"])
		if kind == "voip" || !t.first(fmt.Sprintf("%d %s %s", evt.Cmd, kind, act)) {
			continue
		}
		log.Debug().Uint16("cmd", evt.Cmd).Str("act_type", kind).Str("act", act).
			Strs("content_keys", shapeKeys(content)).Msg("First Zalo control of this kind")
	}
}
