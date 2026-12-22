// SPDX-License-Identifier: Apache-2.0

package zalolib

import "testing"

func TestCallLogParams(t *testing.T) {
	for _, tc := range []struct {
		action, params, callType string
		outgoing, declined       bool
	}{
		{ActionMissCall, `{"reason":2,"isCaller":0,"calltype":0,"duration":0}`, CallTypeVoice, false, false},
		{ActionMissCall, `{"reason":4,"isCaller":0,"calltype":1}`, CallTypeVideo, false, false},
		{ActionMissCall, `{"reason":3,"isCaller":0,"calltype":0}`, CallTypeVoice, false, true},
		{ActionMissCall, `{"reason":3,"isCaller":1,"calltype":0}`, CallTypeVoice, true, false},
		{ActionMissCall, `{"reason":3,"isCaller":true}`, "", true, false},
		// Without isCaller it is not known who declined.
		{ActionMissCall, `{"reason":3}`, "", false, false},
		{ActionCallTime, `{"reason":3,"isCaller":0,"calltype":1}`, CallTypeVideo, false, false},
		{ActionMissCall, `broken`, "", false, false},
	} {
		msg := liveItem(t, WireTypeRecommended, map[string]any{"action": tc.action, "params": tc.params})
		n := msg.Notice
		if msg.Kind != LiveKindCall || n == nil || n.CallType != tc.callType || n.CallOutgoing != tc.outgoing || n.CallDeclined != tc.declined || n.Params != "" {
			t.Errorf("%s %s = %+v", tc.action, tc.params, n)
		}
	}
}
