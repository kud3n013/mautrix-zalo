// SPDX-License-Identifier: Apache-2.0

// Sync V2 protobuf decoders (Sync2.Conversation.SyncChunk / Sync2.Message.SyncChunk).
//
// The format follows ctdozlite's docs/re-notes/45_phone_sync_v2_protocol.md and
// docs/adr/0004-pure-rust-sync-v2-crypto.md; field numbers, wire types, element
// caps and integer conversions are ported byte-for-byte from ctdozlite's
// src/sync_proto.rs. Strings are decoded like Rust's String::from_utf8_lossy.

package phonesync

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Element caps enforced while decoding (same values as ctdozlite).
const (
	MaxConversationsPerChunk = 100_000
	MaxPartitionsPerChunk    = 65_536
	MaxMessagesPerChunk      = 500_000
	MaxAttachsPerMessage     = 1_024
	MaxMentionsPerMessage    = 2_048
	MaxAttachsPerChunk       = 500_000
	MaxMentionsPerChunk      = 500_000
)

// Conversation is Sync2.Conversation.Conversation.
type Conversation struct {
	ConvID        string
	ConvType      uint32 // 1 = 1-1, 2 = group
	RespondedByMe bool
	LastTS        uint64
	LastGlobalID  string
	LastClientID  uint64
}

// ConversationChunk is Sync2.Conversation.SyncChunk.
type ConversationChunk struct {
	Platform      uint32
	Conversations []Conversation
}

// Attach is Sync2.Message.Attach.
type Attach struct {
	Type, ExtInfo, Action, Params, Title, Href, Thumb, Description string
	CatID, ID, ChildNumber                                         int32
	Remains, ZinstantData, ZinstantMsg                             string
}

// Mention is Sync2.Message.Mention ("-1" UID means @All).
type Mention struct {
	UID            string
	Pos, Len, Type int32
}

// Reference is Sync2.Message.Reference.
type Reference struct {
	Type int32
	Data string
}

// Properties is Sync2.Message.Properties.
type Properties struct {
	Size, Color, Type, SubType int32
	Ext                        string
}

// Quote is Sync2.Message.Quote.
type Quote struct {
	Attach       string
	OwnerID      string
	TS           int64
	FromD        string
	CliMsgID     uint64
	GlobalMsgID  string
	Msg          string
	CliMsgType   int32
	TTL          uint64
	PartialQuote string
}

// MetaData is Sync2.Message.MetaData.
type MetaData struct {
	Attachs   []Attach
	Mentions  []Mention
	Reference *Reference
	Quote     *Quote
	Property  *Properties
	TTL       uint64
}

// Message is Sync2.Message.Message.
type Message struct {
	SenderID  string
	ClientID  uint64
	Status    uint32
	MsgType   int32
	Timestamp uint64
	GlobalID  string
	Content   string
	Meta      *MetaData
}

// Partition is Sync2.Message.Partition (id is oneone/<id>, group/<id>, group_<id>, ...).
type Partition struct {
	ID       string
	Messages []Message
}

// MessageChunk is Sync2.Message.SyncChunk.
type MessageChunk struct {
	Platform   uint32
	Partitions []Partition
}

// ---- wire helpers ----

func pbAppendVarint(out []byte, v uint64) []byte {
	for v >= 0x80 {
		out = append(out, byte(v&0x7f)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

func pbReadVarint(buf []byte, pos *int) (uint64, error) {
	var res uint64
	var shift uint
	for *pos < len(buf) {
		b := buf[*pos]
		*pos++
		payload := uint64(b & 0x7f)
		if shift == 63 && payload > 1 {
			return 0, errors.New("protobuf varint overflow")
		}
		res |= payload << shift
		if b&0x80 == 0 {
			return res, nil
		}
		shift += 7
		if shift >= 64 {
			return 0, errors.New("protobuf varint exceeds 64 bits")
		}
	}
	return 0, errors.New("truncated protobuf varint")
}

func pbReadLenDelimited(buf []byte, pos *int) ([]byte, error) {
	n, err := pbReadVarint(buf, pos)
	if err != nil {
		return nil, err
	}
	remaining := uint64(len(buf) - *pos)
	if n > remaining {
		return nil, fmt.Errorf("truncated protobuf field: need %d bytes at offset %d, %d remaining", n, *pos, remaining)
	}
	end := *pos + int(n)
	s := buf[*pos:end:end]
	*pos = end
	return s, nil
}

func pbReadString(buf []byte, pos *int) (string, error) {
	s, err := pbReadLenDelimited(buf, pos)
	if err != nil {
		return "", err
	}
	return pbLossyString(s), nil
}

func pbSkipField(buf []byte, wire uint64, pos *int) error {
	switch wire {
	case 0:
		_, err := pbReadVarint(buf, pos)
		return err
	case 1:
		if len(buf)-*pos < 8 {
			return errors.New("truncated protobuf 64-bit field")
		}
		*pos += 8
		return nil
	case 2:
		_, err := pbReadLenDelimited(buf, pos)
		return err
	case 5:
		if len(buf)-*pos < 4 {
			return errors.New("truncated protobuf 32-bit field")
		}
		*pos += 4
		return nil
	default:
		return fmt.Errorf("unsupported protobuf wire type %d", wire)
	}
}

// pbLossyString matches Rust's String::from_utf8_lossy: each maximal invalid
// subpart (per the Unicode "substitution of maximal subparts" practice) becomes
// a single U+FFFD.
func pbLossyString(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b) + 8)
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if r != utf8.RuneError || size > 1 {
			sb.Write(b[i : i+size])
			i += size
			continue
		}
		sb.WriteRune(utf8.RuneError)
		i += pbInvalidSubpartLen(b[i:])
	}
	return sb.String()
}

// pbInvalidSubpartLen returns the length (>= 1) of the maximal invalid subpart at b[0].
func pbInvalidSubpartLen(b []byte) int {
	c := b[0]
	var need int
	lo, hi := byte(0x80), byte(0xbf)
	switch {
	case c >= 0xc2 && c <= 0xdf:
		need = 1
	case c == 0xe0:
		need, lo = 2, 0xa0
	case c >= 0xe1 && c <= 0xec, c == 0xee, c == 0xef:
		need = 2
	case c == 0xed:
		need, hi = 2, 0x9f
	case c == 0xf0:
		need, lo = 3, 0x90
	case c >= 0xf1 && c <= 0xf3:
		need = 3
	case c == 0xf4:
		need, hi = 3, 0x8f
	default:
		return 1
	}
	n := 1
	for k := 0; k < need && n < len(b); k++ {
		x := b[n]
		if k == 0 {
			if x < lo || x > hi {
				break
			}
		} else if x < 0x80 || x > 0xbf {
			break
		}
		n++
	}
	return n
}

func u32OrZero(v uint64) uint32 {
	if v > 0xffffffff {
		return 0
	}
	return uint32(v)
}

// ---- conversation chunk ----

// DecodeConversationChunk decodes Sync2.Conversation.SyncChunk.
func DecodeConversationChunk(b []byte) (*ConversationChunk, error) {
	chunk := &ConversationChunk{}
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return nil, err
		}
		field, wire := tag>>3, tag&7
		switch {
		case field == 1 && wire == 0:
			v, err := pbReadVarint(b, &pos)
			if err != nil {
				return nil, err
			}
			chunk.Platform = u32OrZero(v)
		case field == 2 && wire == 2:
			if len(chunk.Conversations) >= MaxConversationsPerChunk {
				return nil, fmt.Errorf("sync conversation chunk exceeded MAX_CONVERSATIONS_PER_CHUNK (%d)", MaxConversationsPerChunk)
			}
			s, err := pbReadLenDelimited(b, &pos)
			if err != nil {
				return nil, err
			}
			c, err := decodeConversation(s)
			if err != nil {
				return nil, err
			}
			chunk.Conversations = append(chunk.Conversations, c)
		default:
			if err := pbSkipField(b, wire, &pos); err != nil {
				return nil, err
			}
		}
	}
	return chunk, nil
}

func decodeConversation(b []byte) (Conversation, error) {
	var c Conversation
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return c, err
		}
		field, wire := tag>>3, tag&7
		var v uint64
		switch {
		case field == 1 && wire == 2:
			c.ConvID, err = pbReadString(b, &pos)
		case field == 2 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			c.ConvType = u32OrZero(v)
		case field == 3 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			c.RespondedByMe = v != 0
		case field == 4 && wire == 0:
			c.LastTS, err = pbReadVarint(b, &pos)
		case field == 5 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			c.LastGlobalID = strconv.FormatUint(v, 10)
		case field == 5 && wire == 2:
			c.LastGlobalID, err = pbReadString(b, &pos)
		case field == 6 && wire == 0:
			c.LastClientID, err = pbReadVarint(b, &pos)
		default:
			err = pbSkipField(b, wire, &pos)
		}
		if err != nil {
			return c, err
		}
	}
	return c, nil
}

// ---- message chunk ----

type msgBudget struct {
	messages, attachs, mentions int
}

func (bg *msgBudget) pushMessage() error {
	if bg.messages >= MaxMessagesPerChunk {
		return fmt.Errorf("sync message chunk exceeded MAX_MESSAGES_PER_CHUNK (%d)", MaxMessagesPerChunk)
	}
	bg.messages++
	return nil
}

func (bg *msgBudget) pushAttach(perMsg int) error {
	if perMsg >= MaxAttachsPerMessage {
		return fmt.Errorf("sync message exceeded MAX_ATTACHS_PER_MESSAGE (%d)", MaxAttachsPerMessage)
	}
	if bg.attachs >= MaxAttachsPerChunk {
		return fmt.Errorf("sync message chunk exceeded MAX_ATTACHS_PER_CHUNK (%d)", MaxAttachsPerChunk)
	}
	bg.attachs++
	return nil
}

func (bg *msgBudget) pushMention(perMsg int) error {
	if perMsg >= MaxMentionsPerMessage {
		return fmt.Errorf("sync message exceeded MAX_MENTIONS_PER_MESSAGE (%d)", MaxMentionsPerMessage)
	}
	if bg.mentions >= MaxMentionsPerChunk {
		return fmt.Errorf("sync message chunk exceeded MAX_MENTIONS_PER_CHUNK (%d)", MaxMentionsPerChunk)
	}
	bg.mentions++
	return nil
}

// DecodeMessageChunk decodes Sync2.Message.SyncChunk.
func DecodeMessageChunk(b []byte) (*MessageChunk, error) {
	chunk := &MessageChunk{}
	var budget msgBudget
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return nil, err
		}
		field, wire := tag>>3, tag&7
		switch {
		case field == 1 && wire == 0:
			v, err := pbReadVarint(b, &pos)
			if err != nil {
				return nil, err
			}
			chunk.Platform = u32OrZero(v)
		case field == 2 && wire == 2:
			if len(chunk.Partitions) >= MaxPartitionsPerChunk {
				return nil, fmt.Errorf("sync message chunk exceeded MAX_PARTITIONS_PER_CHUNK (%d)", MaxPartitionsPerChunk)
			}
			s, err := pbReadLenDelimited(b, &pos)
			if err != nil {
				return nil, err
			}
			p, err := decodePartition(s, &budget)
			if err != nil {
				return nil, err
			}
			chunk.Partitions = append(chunk.Partitions, p)
		default:
			if err := pbSkipField(b, wire, &pos); err != nil {
				return nil, err
			}
		}
	}
	return chunk, nil
}

func decodePartition(b []byte, budget *msgBudget) (Partition, error) {
	var p Partition
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return p, err
		}
		field, wire := tag>>3, tag&7
		switch {
		case field == 1 && wire == 2:
			p.ID, err = pbReadString(b, &pos)
		case field == 2 && wire == 2:
			if err = budget.pushMessage(); err != nil {
				break
			}
			var s []byte
			if s, err = pbReadLenDelimited(b, &pos); err != nil {
				break
			}
			var m Message
			if m, err = decodeMessage(s, budget); err == nil {
				p.Messages = append(p.Messages, m)
			}
		default:
			err = pbSkipField(b, wire, &pos)
		}
		if err != nil {
			return p, err
		}
	}
	return p, nil
}

func decodeMessage(b []byte, budget *msgBudget) (Message, error) {
	var m Message
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return m, err
		}
		field, wire := tag>>3, tag&7
		var v uint64
		switch {
		case field == 1 && wire == 2:
			m.SenderID, err = pbReadString(b, &pos)
		case field == 2 && wire == 0:
			m.ClientID, err = pbReadVarint(b, &pos)
		case field == 3 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			m.Status = u32OrZero(v)
		case field == 4 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			m.MsgType = int32(v)
		case field == 5 && wire == 0:
			m.Timestamp, err = pbReadVarint(b, &pos)
		case field == 6 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			m.GlobalID = strconv.FormatInt(int64(v), 10) // Rust: (v as i64).to_string()
		case field == 6 && wire == 2:
			m.GlobalID, err = pbReadString(b, &pos)
		case field == 7 && wire == 2:
			m.Content, err = pbReadString(b, &pos)
		case field == 8 && wire == 2:
			var s []byte
			if s, err = pbReadLenDelimited(b, &pos); err != nil {
				break
			}
			var md *MetaData
			if md, err = decodeMetaData(s, budget); err == nil {
				m.Meta = md
			}
		default:
			err = pbSkipField(b, wire, &pos)
		}
		if err != nil {
			return m, err
		}
	}
	return m, nil
}

func decodeMetaData(b []byte, budget *msgBudget) (*MetaData, error) {
	md := &MetaData{}
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return nil, err
		}
		field, wire := tag>>3, tag&7
		var s []byte
		switch {
		case field == 1 && wire == 2:
			if err = budget.pushAttach(len(md.Attachs)); err != nil {
				break
			}
			if s, err = pbReadLenDelimited(b, &pos); err != nil {
				break
			}
			var a Attach
			if a, err = decodeAttach(s); err == nil {
				md.Attachs = append(md.Attachs, a)
			}
		case field == 2 && wire == 2:
			if err = budget.pushMention(len(md.Mentions)); err != nil {
				break
			}
			if s, err = pbReadLenDelimited(b, &pos); err != nil {
				break
			}
			var mn Mention
			if mn, err = decodeMention(s); err == nil {
				md.Mentions = append(md.Mentions, mn)
			}
		case field == 3 && wire == 2:
			if s, err = pbReadLenDelimited(b, &pos); err != nil {
				break
			}
			var r Reference
			if r, err = decodeReference(s); err == nil {
				md.Reference = &r
			}
		case field == 4 && wire == 2:
			if s, err = pbReadLenDelimited(b, &pos); err != nil {
				break
			}
			var q Quote
			if q, err = decodeQuote(s); err == nil {
				md.Quote = &q
			}
		case field == 5 && wire == 2:
			if s, err = pbReadLenDelimited(b, &pos); err != nil {
				break
			}
			var pr Properties
			if pr, err = decodeProperties(s); err == nil {
				md.Property = &pr
			}
		case field == 6 && wire == 0:
			md.TTL, err = pbReadVarint(b, &pos)
		default:
			err = pbSkipField(b, wire, &pos)
		}
		if err != nil {
			return nil, err
		}
	}
	return md, nil
}

func decodeAttach(b []byte) (Attach, error) {
	var a Attach
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return a, err
		}
		field, wire := tag>>3, tag&7
		var v uint64
		switch {
		case wire == 2 && field == 1:
			a.Type, err = pbReadString(b, &pos)
		case wire == 2 && field == 2:
			a.ExtInfo, err = pbReadString(b, &pos)
		case wire == 2 && field == 3:
			a.Action, err = pbReadString(b, &pos)
		case wire == 2 && field == 4:
			a.Params, err = pbReadString(b, &pos)
		case wire == 2 && field == 5:
			a.Title, err = pbReadString(b, &pos)
		case wire == 2 && field == 6:
			a.Href, err = pbReadString(b, &pos)
		case wire == 2 && field == 7:
			a.Thumb, err = pbReadString(b, &pos)
		case wire == 2 && field == 8:
			a.Description, err = pbReadString(b, &pos)
		case wire == 0 && field == 9:
			v, err = pbReadVarint(b, &pos)
			a.CatID = int32(v)
		case wire == 0 && field == 10:
			v, err = pbReadVarint(b, &pos)
			a.ID = int32(v)
		case wire == 0 && field == 11:
			v, err = pbReadVarint(b, &pos)
			a.ChildNumber = int32(v)
		case wire == 2 && field == 12:
			a.Remains, err = pbReadString(b, &pos)
		case wire == 2 && field == 13:
			a.ZinstantData, err = pbReadString(b, &pos)
		case wire == 2 && field == 14:
			a.ZinstantMsg, err = pbReadString(b, &pos)
		default:
			err = pbSkipField(b, wire, &pos)
		}
		if err != nil {
			return a, err
		}
	}
	return a, nil
}

func decodeMention(b []byte) (Mention, error) {
	var m Mention
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return m, err
		}
		field, wire := tag>>3, tag&7
		var v uint64
		switch {
		case field == 1 && wire == 2:
			m.UID, err = pbReadString(b, &pos)
		case field == 2 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			m.Pos = int32(v)
		case field == 3 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			m.Len = int32(v)
		case field == 4 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			m.Type = int32(v)
		default:
			err = pbSkipField(b, wire, &pos)
		}
		if err != nil {
			return m, err
		}
	}
	return m, nil
}

func decodeReference(b []byte) (Reference, error) {
	var r Reference
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return r, err
		}
		field, wire := tag>>3, tag&7
		var v uint64
		switch {
		case field == 1 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			r.Type = int32(v)
		case field == 2 && wire == 2:
			r.Data, err = pbReadString(b, &pos)
		default:
			err = pbSkipField(b, wire, &pos)
		}
		if err != nil {
			return r, err
		}
	}
	return r, nil
}

func decodeProperties(b []byte) (Properties, error) {
	var p Properties
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return p, err
		}
		field, wire := tag>>3, tag&7
		var v uint64
		switch {
		case field == 1 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			p.Size = int32(v)
		case field == 2 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			p.Color = int32(v)
		case field == 3 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			p.Type = int32(v)
		case field == 4 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			p.SubType = int32(v)
		case field == 5 && wire == 2:
			p.Ext, err = pbReadString(b, &pos)
		default:
			err = pbSkipField(b, wire, &pos)
		}
		if err != nil {
			return p, err
		}
	}
	return p, nil
}

func decodeQuote(b []byte) (Quote, error) {
	var q Quote
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return q, err
		}
		field, wire := tag>>3, tag&7
		var v uint64
		switch {
		case field == 1 && wire == 2:
			q.Attach, err = pbReadString(b, &pos)
		case field == 2 && wire == 2:
			q.OwnerID, err = pbReadString(b, &pos)
		case field == 3 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			q.TS = int64(v)
		case field == 4 && wire == 2:
			q.FromD, err = pbReadString(b, &pos)
		case field == 5 && wire == 0:
			q.CliMsgID, err = pbReadVarint(b, &pos)
		case field == 6 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			q.GlobalMsgID = strconv.FormatUint(v, 10)
		case field == 6 && wire == 2:
			q.GlobalMsgID, err = pbReadString(b, &pos)
		case field == 7 && wire == 2:
			q.Msg, err = pbReadString(b, &pos)
		case field == 8 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			q.CliMsgType = int32(v)
		case field == 9 && wire == 0:
			q.TTL, err = pbReadVarint(b, &pos)
		case field == 10 && wire == 2:
			q.PartialQuote, err = pbReadString(b, &pos)
		case field == 10 && wire == 0:
			v, err = pbReadVarint(b, &pos)
			q.PartialQuote = strconv.FormatUint(v, 10)
		default:
			err = pbSkipField(b, wire, &pos)
		}
		if err != nil {
			return q, err
		}
	}
	return q, nil
}

// IsGlobalNoisedID reports whether raw looks like an unresolved alphanumeric /
// base32 Sync V2 globalNoisedId (GV-065): after stripping one of the prefixes
// group/, group_, oneone/, oneone_ or g, at least 12 ASCII [A-Za-z0-9_-] bytes
// with at least one letter.
func IsGlobalNoisedID(raw string) bool {
	s := strings.TrimSpace(raw)
	for _, prefix := range []string{"group/", "group_", "oneone/", "oneone_", "g"} {
		if rest, ok := strings.CutPrefix(s, prefix); ok {
			s = rest
			break
		}
	}
	if len(s) < 12 {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
			hasAlpha = true
		case c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return hasAlpha
}
