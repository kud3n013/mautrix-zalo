// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Frame is the unencrypted Zalo websocket frame envelope.
type Frame struct {
	Version uint8
	Cmd     uint16
	SubCmd  uint8
	Payload json.RawMessage
}

// EncodeFrame encodes version | command little-endian | sub-command | JSON.
// A nil payload follows ctdozlite and emits a header with no body.
func EncodeFrame(cmd uint16, subCmd, version uint8, payload any) ([]byte, error) {
	body := []byte(nil)
	if payload != nil {
		var err error
		if raw, ok := payload.(json.RawMessage); ok {
			if !json.Valid(raw) {
				return nil, errors.New("zalo: websocket payload is invalid JSON")
			}
			body = append([]byte(nil), raw...)
		} else {
			body, err = json.Marshal(payload)
			if err != nil {
				return nil, fmt.Errorf("zalo: encode websocket payload: %w", err)
			}
		}
	}
	frame := make([]byte, 4+len(body))
	frame[0] = version
	frame[1] = byte(cmd)
	frame[2] = byte(cmd >> 8)
	frame[3] = subCmd
	copy(frame[4:], body)
	return frame, nil
}

// DecodeFrame decodes one complete websocket message. Empty bodies are
// represented as JSON null, matching ctdozlite decode_frame.
func DecodeFrame(frame []byte) (Frame, error) {
	if len(frame) < 4 {
		return Frame{}, errors.New("zalo: websocket frame header is truncated")
	}
	payload := frame[4:]
	if len(payload) == 0 {
		payload = []byte("null")
	} else if !json.Valid(payload) {
		return Frame{}, errors.New("zalo: websocket frame body is invalid JSON")
	}
	return Frame{Version: frame[0], Cmd: uint16(frame[1]) | uint16(frame[2])<<8, SubCmd: frame[3], Payload: append([]byte(nil), payload...)}, nil
}

// EventRoute identifies the safe routing class of a decoded frame.
type EventRoute uint8

const (
	EventUnknown EventRoute = iota
	EventAuth
	EventPing
	EventChat
	EventControl
	EventReaction
)

const (
	CmdAuthen       uint16 = 1
	CmdPing         uint16 = 2
	CmdPingActive   uint16 = 4
	CmdPushMsg11    uint16 = 501
	CmdPullMsg11    uint16 = 510
	CmdPullMsgGroup uint16 = 511
	CmdPullMsg513   uint16 = 513
	CmdPullMsg514   uint16 = 514
	CmdPullMsg515   uint16 = 515
	CmdPullMsg517   uint16 = 517
	CmdPullMsg518   uint16 = 518
	CmdPushMsgGroup uint16 = 521
	CmdHasMsg       uint16 = 533
	CmdPushMissMsg  uint16 = 534
	CmdGetMsg       uint16 = 570
	CmdCtrlPush     uint16 = 601
	CmdCtrlAction   uint16 = 602
	CmdCtrlPull     uint16 = 603
	CmdCtrlPullVoIP uint16 = 604
	// CTRL_PULL_REACT, CTRL_PULL_REACT_BIG_GR and CTRL_PUSH_REACT in the web
	// client. Reactions never arrive on the chat queues.
	CmdPullReact      uint16 = 610
	CmdPullReactGroup uint16 = 611
	CmdPushReact      uint16 = 612
)

// RouteEvent maps only commands evidenced in ctdozlite socket.rs or, for
// reactions, in the web client. Unknown
// commands remain unknown rather than being treated as chat.
func RouteEvent(cmd uint16) EventRoute {
	switch cmd {
	case CmdAuthen:
		return EventAuth
	case CmdPing, CmdPingActive:
		return EventPing
	case CmdPushMsg11, CmdPushMsgGroup, CmdPullMsg11, CmdPullMsgGroup,
		CmdPullMsg513, CmdPullMsg514, CmdPullMsg515, CmdPullMsg517, CmdPullMsg518,
		CmdHasMsg, CmdPushMissMsg, CmdGetMsg:
		return EventChat
	case CmdCtrlPush, CmdCtrlAction, CmdCtrlPull, CmdCtrlPullVoIP:
		return EventControl
	case CmdPullReact, CmdPullReactGroup, CmdPushReact:
		return EventReaction
	default:
		return EventUnknown
	}
}
