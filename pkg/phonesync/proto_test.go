// SPDX-License-Identifier: Apache-2.0

// Protobuf / decompression tests; GV-056 and GV-067 fixtures and element-cap
// cases are ported from ctdozlite's tests/sync_v2_protocol_regressions.rs.

package phonesync

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

const (
	gv056ConvChunkZstdHex = "28b52ffd04589101000801122e0a0c67726f75705f3930303030311002180120e8ef94d6b8322a0c35353030303030303030303130e9ef94d6b8323c37f1ed"
	gv067MsgGLFrameHex    = "fe01000028b52ffd04588d0f00261b684510adb60d2f5da3327f8f004a118098aa2a5755bf730478b04b3269d5fe0adfe26691ed51650dd24ddfd1329330b2a4a4bbaee8e5d5a1a03ac99e91ff9cc24d2a6482cdf60f5500520056001b73ac5bbc4989a5264543b17a626da7774fa6b65a0855af153023ac0d0c092ad384a8f0d6ede7237710e8cd6df136759610a05e2aa88b95999193955a565e4e501e0ba9a0f2504a2908c9d5fbea9d213720aa8811d7b3fa45d367a5961517139c6af414befec703717f1102b93f4e009c8c46d56bc74b30deb920eed9938b696eeb746a88f78e07641d2fc1b0b617d7886620f53beef2c59f8032c83cf571e772851711f8dd031145b5e900418a7cd764cb3d34490e2940bbc2b064c9f0c3826a74c1afd7e740fbf3a28c4b3323278661188631241289d2c09857bf9c671dfa00d9dc3fcb372264446208b84d9dbb45a548293cc494a02fd6e81d7cfd1e1668566a6151c1601d50492950a17cd6f3c0910badd31ceb76a7a366b7e791f960ba463fe17ef84506de446710c6dd8d0eee72fa7adedeee47c99841460d5af76d8ca37a90e8066b62b9c0218aa81a9070707fdd24031f0048cbd8ec2a024ed25ea4b092f02b682c1c6a6a18fa22defca10ce28fb4cb1d30c61235b8dd1b31ab4520326444f4569d38af00e980256aa52164b4014b4e9f6f40cbc011b2728e8bfc7a95317f96a900"
)

func pbField(out []byte, field uint64, data []byte) []byte {
	out = pbAppendVarint(out, field<<3|2)
	out = pbAppendVarint(out, uint64(len(data)))
	return append(out, data...)
}

func pbVarField(out []byte, field, v uint64) []byte {
	return pbAppendVarint(pbAppendVarint(out, field<<3), v)
}

func TestGV056MessageAndConversationChunk(t *testing.T) {
	frames, err := SplitFrames(mustHex(t, gv056MsgGLFrameHex))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := TryDecompress(frames[0], MaxDecompressedBytes)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(raw, frames[0]) {
		t.Fatal("GV-056 frame was not zstd-decompressed")
	}
	chunk, err := DecodeMessageChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	if chunk.Platform != 1 || len(chunk.Partitions) != 1 {
		t.Fatalf("chunk = %+v", chunk)
	}
	p := chunk.Partitions[0]
	if p.ID != "group_900001" || len(p.Messages) != 1 {
		t.Fatalf("partition = %+v", p)
	}
	m := p.Messages[0]
	if m.SenderID != "100001" || m.ClientID != 1_733_200_001_001 || m.GlobalID != "550000000001" ||
		m.Timestamp != 1_733_200_001_000 || m.Content != "Xin chao Sync V2" || m.MsgType != 1 || m.Status != 1 {
		t.Fatalf("message = %+v", m)
	}
	if IsGlobalNoisedID(p.ID) {
		t.Fatal("numeric partition flagged as noised")
	}

	// Same result through JoinPlaintexts (single compressed chunk).
	joined, err := JoinPlaintexts([][]byte{nil, frames[0], {}}, MaxDecompressedBytes)
	if err != nil || !bytes.Equal(joined, raw) {
		t.Fatalf("JoinPlaintexts: %v", err)
	}

	convRaw, err := TryDecompress(mustHex(t, gv056ConvChunkZstdHex), MaxDecompressedBytes)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := DecodeConversationChunk(convRaw)
	if err != nil {
		t.Fatal(err)
	}
	if len(conv.Conversations) != 1 {
		t.Fatalf("conv chunk = %+v", conv)
	}
	c := conv.Conversations[0]
	if c.ConvID != "group_900001" || c.ConvType != 2 || c.LastGlobalID != "550000000001" || c.LastTS == 0 {
		t.Fatalf("conversation = %+v", c)
	}
}

func TestGV067MultiPartitionChunk(t *testing.T) {
	frames, err := SplitFrames(mustHex(t, gv067MsgGLFrameHex))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := TryDecompress(frames[0], MaxDecompressedBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 695 {
		t.Fatalf("GV-067 decompressed len = %d", len(raw))
	}
	chunk, err := DecodeMessageChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunk.Partitions) != 2 || chunk.Partitions[0].ID != "oneone_700001" || len(chunk.Partitions[0].Messages) != 3 ||
		chunk.Partitions[1].ID != "group_900001" || len(chunk.Partitions[1].Messages) != 2 {
		t.Fatalf("GV-067 partitions wrong: %+v", chunk.Partitions)
	}
	p0 := chunk.Partitions[0].Messages
	if p0[0].MsgType != 0 || p0[0].Content != "Xin chao multi-batch" {
		t.Fatalf("p0m0 = %+v", p0[0])
	}
	if t3 := p0[1].MsgType; t3 != 3 && t3 != 4 && t3 != 31 {
		t.Fatalf("p0m1 msgType = %d, want a photo type", t3)
	}
	md := p0[1].Meta
	if md == nil || md.Quote == nil || md.Quote.PartialQuote != "partial-snippet" || md.Property == nil ||
		len(md.Mentions) == 0 || md.Mentions[0].Len != 4 {
		t.Fatalf("p0m1 meta = %+v", md)
	}
	if p0[2].MsgType != 10 {
		t.Fatalf("p0m2 msgType = %d, want sticker (10)", p0[2].MsgType)
	}
	p1 := chunk.Partitions[1].Messages
	if p1[0].MsgType != 12 || p1[1].MsgType != 36 {
		t.Fatalf("p1 msgTypes = %d,%d, want 12,36", p1[0].MsgType, p1[1].MsgType)
	}
}

func TestProtoFieldSemantics(t *testing.T) {
	// Message: varint global_id is signed (Rust `as i64`), msg_type truncates to i32.
	var msg []byte
	msg = pbField(msg, 1, []byte("200002"))
	msg = pbVarField(msg, 2, 1_733_200_000_001)
	msg = pbVarField(msg, 3, 1<<32) // u32 overflow -> 0
	msg = pbVarField(msg, 4, 0xffffffff)
	msg = pbVarField(msg, 5, 1_733_200_000_000)
	msg = pbVarField(msg, 6, ^uint64(0))
	msg = pbField(msg, 7, []byte("ok\xe2\x82"))
	var att []byte
	att = pbField(att, 1, []byte("photo"))
	att = pbField(att, 6, []byte("https://x/y.jpg"))
	att = pbVarField(att, 9, 7)
	att = pbVarField(att, 10, 0x1_0000_0005) // truncates to 5
	att = pbField(att, 14, []byte("zmsg"))
	var men []byte
	men = pbField(men, 1, []byte("-1"))
	men = pbVarField(men, 2, 3)
	men = pbVarField(men, 3, 4)
	men = pbVarField(men, 4, 1)
	var quote []byte
	quote = pbVarField(quote, 3, ^uint64(0)) // ts as i64 = -1
	quote = pbVarField(quote, 6, ^uint64(0)) // unsigned string
	quote = pbVarField(quote, 9, 99)
	quote = pbVarField(quote, 10, 42) // varint partial_quote
	var props []byte
	props = pbVarField(props, 2, 0xff0000)
	props = pbField(props, 5, []byte(`{"a":1}`))
	var ref []byte
	ref = pbVarField(ref, 1, 2)
	ref = pbField(ref, 2, []byte("refdata"))
	var meta []byte
	meta = pbField(meta, 1, att)
	meta = pbField(meta, 2, men)
	meta = pbField(meta, 3, ref)
	meta = pbField(meta, 4, quote)
	meta = pbField(meta, 5, props)
	meta = pbVarField(meta, 6, 86_400_000)
	meta = pbAppendVarint(meta, 15<<3|5) // unknown fixed32
	meta = append(meta, 1, 2, 3, 4)
	msg = pbField(msg, 8, meta)
	msg = pbAppendVarint(msg, 20<<3|1) // unknown fixed64
	msg = append(msg, make([]byte, 8)...)
	var part []byte
	part = pbField(part, 1, []byte("oneone_700001"))
	part = pbField(part, 2, msg)
	var chunk []byte
	chunk = pbVarField(chunk, 1, 3)
	chunk = pbField(chunk, 2, part)

	got, err := DecodeMessageChunk(chunk)
	if err != nil {
		t.Fatal(err)
	}
	m := got.Partitions[0].Messages[0]
	if got.Platform != 3 || m.Status != 0 || m.MsgType != -1 || m.GlobalID != "-1" || m.Content != "ok\uFFFD" {
		t.Fatalf("message = %+v", m)
	}
	md := m.Meta
	if md == nil || md.TTL != 86_400_000 || len(md.Attachs) != 1 || len(md.Mentions) != 1 {
		t.Fatalf("meta = %+v", md)
	}
	a := md.Attachs[0]
	if a.Type != "photo" || a.Href != "https://x/y.jpg" || a.CatID != 7 || a.ID != 5 || a.ZinstantMsg != "zmsg" {
		t.Fatalf("attach = %+v", a)
	}
	if mn := md.Mentions[0]; mn.UID != "-1" || mn.Pos != 3 || mn.Len != 4 || mn.Type != 1 {
		t.Fatalf("mention = %+v", mn)
	}
	if md.Reference == nil || md.Reference.Type != 2 || md.Reference.Data != "refdata" {
		t.Fatalf("reference = %+v", md.Reference)
	}
	q := md.Quote
	if q == nil || q.TS != -1 || q.GlobalMsgID != "18446744073709551615" || q.TTL != 99 || q.PartialQuote != "42" {
		t.Fatalf("quote = %+v", q)
	}
	if md.Property == nil || md.Property.Color != 0xff0000 || md.Property.Ext != `{"a":1}` {
		t.Fatalf("property = %+v", md.Property)
	}

	// Conversation: varint last_global_id is unsigned.
	var c []byte
	c = pbField(c, 1, []byte("gK83N04RPFH5K6UOE4IMFHCRK2BJ0CBG0"))
	c = pbVarField(c, 2, 1)
	c = pbVarField(c, 3, 5)
	c = pbVarField(c, 4, 123)
	c = pbVarField(c, 5, ^uint64(0))
	c = pbVarField(c, 6, 77)
	cc, err := DecodeConversationChunk(pbField(pbVarField(nil, 1, 2), 2, c))
	if err != nil {
		t.Fatal(err)
	}
	cv := cc.Conversations[0]
	if cc.Platform != 2 || cv.ConvType != 1 || !cv.RespondedByMe || cv.LastTS != 123 ||
		cv.LastGlobalID != "18446744073709551615" || cv.LastClientID != 77 {
		t.Fatalf("conversation = %+v", cv)
	}
	if !IsGlobalNoisedID(cv.ConvID) {
		t.Fatal("noised conv id not detected")
	}
}

func TestProtoLossyUTF8MatchesRust(t *testing.T) {
	cases := map[string]string{
		"abc":                  "abc",
		"a\xffb":               "a\uFFFDb",
		"\xe2\x82":             "\uFFFD",             // truncated 3-byte seq = one maximal subpart
		"\xed\xa0\x80":         "\uFFFD\uFFFD\uFFFD", // surrogate
		"\xf0\x9f\x98":         "\uFFFD",
		"\xf0\x9f\x98\x80x":    "\U0001F600x",
		"\xc0\xaf":             "\uFFFD\uFFFD",
		"\xf4\x90\x80\x80":     "\uFFFD\uFFFD\uFFFD\uFFFD",
		"\xe0\x80\x80":         "\uFFFD\uFFFD\uFFFD",
		"x\xe1\x80y":           "x\uFFFDy",
		"\xef\xbf\xbd literal": "\uFFFD literal",
	}
	for in, want := range cases {
		if got := pbLossyString([]byte(in)); got != want {
			t.Errorf("lossy(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProtoTruncatedAndOverflowInputs(t *testing.T) {
	frames, _ := SplitFrames(mustHex(t, gv056MsgGLFrameHex))
	raw, err := TryDecompress(frames[0], MaxDecompressedBytes)
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n < len(raw); n++ {
		// Must never panic; a cut at an outer field boundary is legal protobuf.
		_, _ = DecodeMessageChunk(raw[:n])
	}
	bad := [][]byte{
		{0x80},             // truncated tag varint
		{0x12, 0x05, 0x01}, // length beyond buffer
		{0x12, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01},       // huge length
		{0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x02},       // varint overflow (shift 63 payload > 1)
		{0x08, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01}, // > 10 bytes
		{0x0b},                   // wire type 3 (group) unsupported
		{0x0c},                   // wire type 4 unsupported
		{0x19, 1, 2, 3},          // truncated fixed64
		{0x1d, 1, 2},             // truncated fixed32
		{0x12, 0x02, 0x80, 0x80}, // nested truncated varint
	}
	for i, b := range bad {
		if _, err := DecodeMessageChunk(b); err == nil {
			t.Errorf("message case %d accepted", i)
		}
		if _, err := DecodeConversationChunk(b); err == nil {
			t.Errorf("conversation case %d accepted", i)
		}
	}
	// Max valid 10-byte varint (u64 max) is accepted.
	ok := []byte{0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}
	if c, err := DecodeMessageChunk(ok); err != nil || c.Platform != 0 {
		t.Fatalf("u64 max platform: %v %+v", err, c)
	}
	// Truncation deep inside nested metadata propagates.
	var meta []byte
	meta = pbField(meta, 4, []byte{0x1a, 0x05, 'a'})
	msg := pbField(nil, 8, meta)
	chunk := pbField(nil, 2, pbField(nil, 2, msg))
	if _, err := DecodeMessageChunk(chunk); err == nil {
		t.Fatal("truncated nested quote accepted")
	}
	// Empty input decodes to an empty chunk.
	if c, err := DecodeMessageChunk(nil); err != nil || len(c.Partitions) != 0 {
		t.Fatal("empty message chunk")
	}
	if c, err := DecodeConversationChunk(nil); err != nil || len(c.Conversations) != 0 {
		t.Fatal("empty conversation chunk")
	}
}

func wrapLen(field byte, payload []byte) []byte {
	return pbField(nil, uint64(field), payload)
}

func TestProtoElementCaps(t *testing.T) {
	overConvs := bytes.Repeat([]byte{0x12, 0x00}, MaxConversationsPerChunk+1)
	_, err := DecodeConversationChunk(overConvs)
	expectErrContains(t, err, "MAX_CONVERSATIONS_PER_CHUNK")
	if c, err := DecodeConversationChunk(overConvs[:2*MaxConversationsPerChunk]); err != nil || len(c.Conversations) != MaxConversationsPerChunk {
		t.Fatalf("exactly-at-cap conversations: %v", err)
	}

	overParts := bytes.Repeat([]byte{0x12, 0x00}, MaxPartitionsPerChunk+1)
	_, err = DecodeMessageChunk(overParts)
	expectErrContains(t, err, "MAX_PARTITIONS_PER_CHUNK")

	overMsgs := wrapLen(2, bytes.Repeat([]byte{0x12, 0x00}, MaxMessagesPerChunk+1))
	_, err = DecodeMessageChunk(overMsgs)
	expectErrContains(t, err, "MAX_MESSAGES_PER_CHUNK")

	// Message cap is per chunk, across partitions.
	half := wrapLen(2, bytes.Repeat([]byte{0x12, 0x00}, MaxMessagesPerChunk/2+1))
	_, err = DecodeMessageChunk(append(bytes.Clone(half), half...))
	expectErrContains(t, err, "MAX_MESSAGES_PER_CHUNK")

	overAtt := wrapLen(2, wrapLen(2, wrapLen(8, bytes.Repeat([]byte{0x0a, 0x00}, MaxAttachsPerMessage+1))))
	_, err = DecodeMessageChunk(overAtt)
	expectErrContains(t, err, "MAX_ATTACHS_PER_MESSAGE")

	overMen := wrapLen(2, wrapLen(2, wrapLen(8, bytes.Repeat([]byte{0x12, 0x00}, MaxMentionsPerMessage+1))))
	_, err = DecodeMessageChunk(overMen)
	expectErrContains(t, err, "MAX_MENTIONS_PER_MESSAGE")

	atCap := wrapLen(2, wrapLen(2, wrapLen(8, bytes.Repeat([]byte{0x0a, 0x00}, MaxAttachsPerMessage))))
	if c, err := DecodeMessageChunk(atCap); err != nil || len(c.Partitions[0].Messages[0].Meta.Attachs) != MaxAttachsPerMessage {
		t.Fatalf("exactly-at-cap attachs: %v", err)
	}
}

func TestIsGlobalNoisedID(t *testing.T) {
	yes := []string{
		"SI3CK9AF63A7AJAI2BO5GLABA8IAQQ80",
		"gK83N04RPFH5K6UOE4IMFHCRK2BJ0CBG0",
		"oneone/SI3CK9AF63A7AJAI2BO5GLABA8IAQQ80",
		"group/K83N04RPFH5K6UOE4IMFHCRK2BJ0CBG0",
		"group_abc-def_12345",
		"  oneone_ABCDEFGHIJKL  ",
	}
	no := []string{
		"", "900001", "g900001", "group_900001", "oneone_700001", "2227094117515267641",
		"ABCDEFGHIJK", // 11 chars
		"ABCDEFGHIJK!X", "ABC DEF GHIJKL", "Ä" + strings.Repeat("a", 12),
		"g" + strings.Repeat("1", 20),
	}
	for _, s := range yes {
		if !IsGlobalNoisedID(s) {
			t.Errorf("IsGlobalNoisedID(%q) = false", s)
		}
	}
	for _, s := range no {
		if IsGlobalNoisedID(s) {
			t.Errorf("IsGlobalNoisedID(%q) = true", s)
		}
	}
}

func zstdCompress(t *testing.T, b []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(b, nil)
}

func gzipCompress(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zlibCompress(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDecompressFormatsAndLimits(t *testing.T) {
	raw := []byte("plain_sync_payload")
	out, err := TryDecompress(raw, len(raw))
	if err != nil || !bytes.Equal(out, raw) {
		t.Fatalf("passthrough: %v", err)
	}
	if _, err := TryDecompress(raw, len(raw)-1); err == nil {
		t.Fatal("raw above limit accepted")
	}

	for name, comp := range map[string][]byte{
		"zstd": zstdCompress(t, raw),
		"gzip": gzipCompress(t, raw),
		"zlib": zlibCompress(t, raw),
	} {
		out, err := TryDecompress(comp, len(raw))
		if err != nil || !bytes.Equal(out, raw) {
			t.Fatalf("%s within limit: %v", name, err)
		}
		_, err = TryDecompress(comp, len(raw)-1)
		expectErrContains(t, err, "decompression limit")
	}

	// Decompression bombs: 32 MiB of zeros under a 1 MiB cap.
	bomb := make([]byte, 32<<20)
	for name, comp := range map[string][]byte{
		"zstd": zstdCompress(t, bomb),
		"gzip": gzipCompress(t, bomb),
		"zlib": zlibCompress(t, bomb),
	} {
		if len(comp) > 1<<20 {
			t.Fatalf("%s bomb not compact (%d)", name, len(comp))
		}
		_, err := TryDecompress(comp, 1<<20)
		expectErrContains(t, err, "decompression limit")
	}

	// Corrupt streams with a valid magic fall back to raw passthrough (within limit).
	for _, b := range [][]byte{
		{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x01, 0x02},
		{0x1f, 0x8b, 0x00, 0x00},
		{0x78, 0x00, 0x01},
		{0x78, 0x9c, 0xff, 0xff, 0xff},
	} {
		out, err := TryDecompress(b, 64)
		if err != nil || !bytes.Equal(out, b) {
			t.Fatalf("corrupt %x: %v", b, err)
		}
		if _, err := TryDecompress(b, len(b)-1); err == nil {
			t.Fatalf("corrupt %x above limit accepted", b)
		}
	}
	// Corrupted zstd checksum must not be accepted as decoded output.
	zc := zstdCompress(t, bytes.Repeat([]byte("abc"), 100))
	zc[len(zc)-1] ^= 0xff
	if out, err := TryDecompress(zc, 1<<20); err != nil || !bytes.Equal(out, zc) {
		t.Fatalf("bad-checksum zstd should pass through raw: %v", err)
	}
	// gzip: only the first member is read (flate2 GzDecoder semantics).
	two := append(gzipCompress(t, []byte("one")), gzipCompress(t, []byte("two"))...)
	if out, err := TryDecompress(two, 64); err != nil || string(out) != "one" {
		t.Fatalf("gzip multi-member = %q, %v", out, err)
	}
	// Short buffers / empty.
	for _, b := range [][]byte{nil, {0x28}, {0x1f}, {0x78}} {
		if out, err := TryDecompress(b, 8); err != nil || !bytes.Equal(out, b) {
			t.Fatalf("short %x: %v", b, err)
		}
	}
}

func TestDecompressJoinPlaintexts(t *testing.T) {
	// Chunks: one zstd-compressed, one raw; concatenation is then itself a gzip stream.
	payload := []byte(strings.Repeat("sync-v2-message-chunk ", 50))
	gz := gzipCompress(t, payload)
	a, b := gz[:len(gz)/2], gz[len(gz)/2:]
	out, err := JoinPlaintexts([][]byte{zstdCompress(t, a), nil, b}, MaxDecompressedBytes)
	if err != nil || !bytes.Equal(out, payload) {
		t.Fatalf("join+outer decompress: %v", err)
	}

	// Raw chunks are concatenated.
	out, err = JoinPlaintexts([][]byte{[]byte("ab"), []byte("cd")}, 4)
	if err != nil || string(out) != "abcd" {
		t.Fatalf("raw join = %q %v", out, err)
	}
	if _, err := JoinPlaintexts([][]byte{[]byte("ab"), []byte("cde")}, 4); err == nil {
		t.Fatal("total above limit accepted")
	}
	// A compressed chunk is decompressed within the remaining budget only.
	if _, err := JoinPlaintexts([][]byte{[]byte("abc"), zstdCompress(t, []byte("defgh"))}, 7); err == nil {
		t.Fatal("chunk over remaining budget accepted")
	}
	if out, err := JoinPlaintexts([][]byte{nil, {}}, 10); err != nil || len(out) != 0 {
		t.Fatalf("all-empty: %q %v", out, err)
	}
	// Joining must not alias/mutate the inputs.
	c1 := []byte("xy")
	out, _ = JoinPlaintexts([][]byte{c1, []byte("z")}, 10)
	out[0] = 'Q'
	if string(c1) != "xy" {
		t.Fatal("JoinPlaintexts aliases its input")
	}
}
