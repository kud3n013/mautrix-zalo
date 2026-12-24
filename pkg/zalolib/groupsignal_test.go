// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestParseGroupMemberSignal(t *testing.T) {
	an := []GroupMember{{UID: "8", Name: "An"}}
	for _, tc := range []struct {
		name, raw string
		want      GroupMemberSignal
		ok        bool
	}{
		{"join", `{"act_type":"group","act":"join","data":{"groupId":"77","time":"1700000000000","sourceId":"5","updateMembers":[{"id":"8","dName":" An "},{"id":9007199254740993},{"id":"0"},{"id":"x"},{}]}}`,
			GroupMemberSignal{Act: "join", ChatID: "g77", Known: true, Joined: true, Members: []GroupMember{{UID: "8", Name: "An"}, {UID: "9007199254740993"}}, TimestampMillis: 1700000000000}, true},
		{"leave with JSON strings", `{"act_type":"group","act":"leave","ts":1700000000000,"data":"{\"group_id\":77,\"updateMembers\":\"[{\\\"id\\\":\\\"8\\\",\\\"dName\\\":\\\"An\\\"}]\"}"}`,
			GroupMemberSignal{Act: "leave", ChatID: "g77", Known: true, Members: an, TimestampMillis: 1700000000000}, true},
		{"silent leave", `{"act_type":"group","act":"leave","data":{"groupId":"77","hideGroupInfo":1,"updateMembers":[{"id":"8","dName":"An"}]}}`,
			GroupMemberSignal{Act: "leave", ChatID: "g77", Known: true, Members: an, Hidden: true}, true},
		{"open leave", `{"act_type":"group","act":"leave","data":{"groupId":"77","hideGroupInfo":0,"updateMembers":[{"id":"8","dName":"An"}]}}`,
			GroupMemberSignal{Act: "leave", ChatID: "g77", Known: true, Members: an}, true},
		{"removed", `{"act_type":"group","act":"remove_member","data":{"groupId":"77","updateMembers":[{"id":"8","dName":"An"}]}}`,
			GroupMemberSignal{Act: "remove_member", ChatID: "g77", Known: true, Members: an}, true},
		{"blocked", `{"act_type":"group","act":"block_member","data":{"groupId":"77","updateMembers":[{"id":"8","dName":"An"}]}}`,
			GroupMemberSignal{Act: "block_member", ChatID: "g77", Members: an}, true},
		{"nobody named", `{"act_type":"group","act":"leave","data":{"groupId":"77"}}`, GroupMemberSignal{Act: "leave", ChatID: "g77"}, true},
		{"no group", `{"act_type":"group","act":"leave","data":{"updateMembers":[{"id":"8","dName":"An"}]}}`, GroupMemberSignal{Act: "leave", Members: an}, true},
		{"other act", `{"act_type":"group","act":"update_avatar","data":{"groupId":"77"}}`, GroupMemberSignal{}, false},
		{"other type", `{"act_type":"voip","act":"join","data":{"groupId":"77"}}`, GroupMemberSignal{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var content map[string]any
			dec := json.NewDecoder(strings.NewReader(tc.raw))
			dec.UseNumber()
			if err := dec.Decode(&content); err != nil {
				t.Fatal(err)
			}
			got, ok := ParseGroupMemberSignal(map[string]any{"content": content})
			if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%v %+v", ok, got)
			}
		})
	}
	if _, ok := ParseGroupMemberSignal(nil); ok {
		t.Fatal("accepted nothing")
	}
}
