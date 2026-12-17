// SPDX-License-Identifier: Apache-2.0

// Golden vectors GV-055 / GV-056 and negative tests ported from ctdozlite's
// tests/sync_v2_crypto_regressions.rs.

package phonesync

import (
	"bytes"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"filippo.io/edwards25519"
	"golang.org/x/crypto/curve25519"
)

const (
	gv055SenderIKPubHex   = "05fd24ee78334b022be0b7975416303a90287876083e946a10e8c52de4a97a5244"
	gv055ReceiverIKPubHex = "05f79f8eec06523a2d2f36a7b21ed0b69e9a4a17c6e1c1494ccef333c83776a96d"
	gv055ReceiverIKPriv   = "1046031a351a98df07a10748f8b290af1456f51e5fe2c976e54a23bf5ba17a42"
	gv055ReceiverEKPubHex = "05a5bfc64d7d7aef38378a7e2e94a838025fa45b79f48238bf10bfefa4d9205732"
	gv055ReceiverEKPriv   = "f0edd5dbd22e2b974f28fedce80d82d70a74097aaee205ab528674b73ea55e5b"
	gv055MetadataCTHex    = "0a20d4ff4f2702ee6fdd2f3ec339217951a0888de8941b07898313be4d178b20238b127d31a615a2f31c9af1f1de20e5400c14bb28cd0b503144f8e528765826a4181e0a014ca78612b315c8845ece52a02910e01a7dc31457a2c285d2b032c3fc91a1b75b2033b5de7884e7f485db39f199be397937dd2700c0c7f0944255bf4256fa991fa88910b4679bf3a9144bb275479a1cf8eac29dedac8051ae230727b11a40620c5840e36513e7af7e8576ddc55a8609b6a3dbbbf92cf61907912e53c0cfb9b86ed3948e9085a0ddb4433c73b5bf62db5f6a966f2acea34f35c7fd06820702222105fd24ee78334b022be0b7975416303a90287876083e946a10e8c52de4a97a52442a355b194c4d46ecf34fe81fb0cbc15db21205a719ff6ad17472ae236457f928fdc47190afbbbd3f0cf7de944a292dc4f80025a0e705fb300138d2a1c4acf2ecd5ace201"
	gv055MessageCTHex     = "6be0b83b3251992be1359a4d852b10c23a15110aa3928083f88abbb030364ec67cd8857836825d30d03eefe99ead923a2cb0db8881b340e32a3fa74ab792f1928a052a409ac852ca9a8726c55466bb16f0710ece0fadf3"
	gv055SessionIDB64     = "1P9PJwLub90vPsM5IXlRoIiN6JQbB4mDE75NF4sgI4s="
	gv055SessionRecordHex = "0a20d4ff4f2702ee6fdd2f3ec339217951a0888de8941b07898313be4d178b20238b122010747c32bc39758d341fc93d35a54da860d694cea67f086d7fdcf272845c2e5418d2a1c4acf2ecd5ace201"
	gv056MsgGLFrameHex    = "5400000028b52ffd04583d0200c4030801124a0a0c67726f75705f393030303031123a0a063110e9ef94d6b8321801200128e8320c353530313a1058696e206368616f2053796e63205632030038d25cee6f5b9a86a13811"
)

func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex: %v", err)
	}
	return b
}

func gv055Keys(t testing.TB) (senderPub []byte, ik, ek *KeyPair) {
	t.Helper()
	var err error
	ik, err = KeyPairFromPrivate(mustHex(t, gv055ReceiverIKPriv))
	if err != nil {
		t.Fatal(err)
	}
	ek, err = KeyPairFromPrivate(mustHex(t, gv055ReceiverEKPriv))
	if err != nil {
		t.Fatal(err)
	}
	return mustHex(t, gv055SenderIKPubHex), ik, ek
}

type metaFields struct {
	sessionID, ssk, signature, identityKey, encryptedData []byte
	version, sessionAAD                                   uint64
}

func decodeMetaFields(t testing.TB, b []byte) *metaFields {
	t.Helper()
	f := &metaFields{}
	pos := 0
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			t.Fatal(err)
		}
		field, wire := tag>>3, tag&7
		switch {
		case wire == 2 && field >= 1 && field <= 5:
			s, err := pbReadLenDelimited(b, &pos)
			if err != nil {
				t.Fatal(err)
			}
			s = bytes.Clone(s)
			switch field {
			case 1:
				f.sessionID = s
			case 2:
				f.ssk = s
			case 3:
				f.signature = s
			case 4:
				f.identityKey = s
			case 5:
				f.encryptedData = s
			}
		case field == 6 && wire == 0:
			f.version, _ = pbReadVarint(b, &pos)
		case field == 7 && wire == 0:
			f.sessionAAD, _ = pbReadVarint(b, &pos)
		default:
			t.Fatalf("unexpected metadata field %d/%d", field, wire)
		}
	}
	return f
}

func (f *metaFields) encode() []byte {
	var out []byte
	put := func(field uint64, data []byte) {
		out = pbAppendVarint(out, field<<3|2)
		out = pbAppendVarint(out, uint64(len(data)))
		out = append(out, data...)
	}
	put(1, f.sessionID)
	put(2, f.ssk)
	put(3, f.signature)
	put(4, f.identityKey)
	put(5, f.encryptedData)
	out = pbAppendVarint(out, 6<<3)
	out = pbAppendVarint(out, f.version)
	out = pbAppendVarint(out, 7<<3)
	out = pbAppendVarint(out, f.sessionAAD)
	return out
}

func TestCryptoKeyPairClampAndGV055PublicKeys(t *testing.T) {
	_, ik, ek := gv055Keys(t)
	if hex.EncodeToString(ik.Public[:]) != gv055ReceiverIKPubHex {
		t.Fatalf("receiver IK public mismatch")
	}
	if hex.EncodeToString(ek.Public[:]) != gv055ReceiverEKPubHex {
		t.Fatalf("receiver EK public mismatch")
	}
	if ik.Private[0]&0x07 != 0 || ik.Private[31]&0xc0 != 0x40 {
		t.Fatal("IK private not clamped")
	}
	ff := bytes.Repeat([]byte{0xff}, 32)
	c, err := KeyPairFromPrivate(ff)
	if err != nil {
		t.Fatal(err)
	}
	if c.Private[0] != 0xf8 || c.Private[31] != 0x7f || c.Public[0] != 0x05 {
		t.Fatal("clamping of 0xff.. wrong")
	}
	if ff[0] != 0xff {
		t.Fatal("KeyPairFromPrivate mutated its input")
	}

	fromParts, err := KeyPairFromParts(ik.Public[1:], ik.Private[:])
	if err != nil {
		t.Fatal(err)
	}
	if *fromParts != *ik {
		t.Fatal("KeyPairFromParts(raw32) != original")
	}
	fromParts33, err := KeyPairFromParts(ik.Public[:], ik.Private[:])
	if err != nil || *fromParts33 != *ik {
		t.Fatal("KeyPairFromParts(33) != original")
	}
	bad33 := bytes.Clone(ik.Public[:])
	bad33[0] = 0x06
	if _, err := KeyPairFromParts(bad33, ik.Private[:]); err == nil {
		t.Fatal("expected error for 33-byte key without 0x05 prefix")
	}
	if _, err := KeyPairFromParts(ik.Public[:], ik.Private[:31]); err == nil {
		t.Fatal("expected error for short private key")
	}
	if _, err := KeyPairFromPrivate(make([]byte, 31)); err == nil {
		t.Fatal("expected error for short private key")
	}

	if got := ik.PublicBase64(); got != base64.StdEncoding.EncodeToString(mustHex(t, gv055ReceiverIKPubHex)) {
		t.Fatalf("PublicBase64 = %s", got)
	}
	for _, s := range []string{fmt.Sprint(ik), fmt.Sprintf("%v", ik), fmt.Sprintf("%+v", ik), fmt.Sprintf("%#v", ik)} {
		if strings.Contains(s, gv055ReceiverIKPriv) || !strings.Contains(s, "REDACTED") {
			t.Fatal("formatted KeyPair leaks private key")
		}
	}

	g, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if g.Private[0]&7 != 0 || g.Private[31]&0xc0 != 0x40 || g.Public[0] != 0x05 {
		t.Fatal("generated key not clamped / prefixed")
	}
	pub, _ := curve25519.X25519(g.Private[:], curve25519.Basepoint)
	if !bytes.Equal(pub, g.Public[1:]) {
		t.Fatal("generated public key mismatch")
	}
	g.Wipe()
	if g.Private != [32]byte{} {
		t.Fatal("Wipe did not zero private key")
	}
}

func TestAADPairDeterministicAndDistinct(t *testing.T) {
	a1, a2 := DeriveAADPair(0)
	b1, b2 := DeriveAADPair(0)
	if a1 != b1 || a2 != b2 {
		t.Fatal("not deterministic")
	}
	if a1 == a2 || a1 == [8]byte{} || a2 == [8]byte{} {
		t.Fatal("degenerate AAD pair")
	}
	c1, c2 := DeriveAADPair(1)
	if a1 == c1 && a2 == c2 {
		t.Fatal("seeds 0 and 1 gave same pair")
	}
}

func TestGV055MetadataMessageAndSessionProto(t *testing.T) {
	senderPub, ik, ek := gv055Keys(t)

	sid, err := ComputeSessionID(senderPub, ik.Public[:], ek.Public[:])
	if err != nil {
		t.Fatal(err)
	}
	if base64.StdEncoding.EncodeToString(sid[:]) != gv055SessionIDB64 {
		t.Fatal("ComputeSessionID mismatch")
	}

	metaCT := mustHex(t, gv055MetadataCTHex)
	sess, pt, sender, err := DecryptMetadata(metaCT, ik, ek)
	if err != nil {
		t.Fatalf("DecryptMetadata: %v", err)
	}
	if sess.SessionIDBase64() != gv055SessionIDB64 {
		t.Fatal("session id mismatch")
	}
	if hex.EncodeToString(sess.EncodeProto()) != gv055SessionRecordHex {
		t.Fatal("SessionProto encoding mismatch")
	}
	if string(pt) != "ZALO_SYNC2_META_VECTOR_V1" {
		t.Fatalf("metadata plaintext = %q", pt)
	}
	if !bytes.Equal(sender, senderPub) {
		t.Fatal("sender IK mismatch")
	}
	if s := fmt.Sprintf("%v %+v %#v", sess, sess, sess); strings.Contains(s, hex.EncodeToString(sess.SessionKey[:])) {
		t.Fatal("formatted SessionRecord leaks session key")
	}

	dec, err := DecodeSessionProto(sess.EncodeProto())
	if err != nil {
		t.Fatal(err)
	}
	if *dec != *sess {
		t.Fatal("SessionProto round-trip mismatch")
	}

	msgCT := mustHex(t, gv055MessageCTHex)
	msgPT, err := DecryptMessage(msgCT, sess)
	if err != nil {
		t.Fatalf("DecryptMessage: %v", err)
	}
	if string(msgPT) != "ZALO_SYNC2_MESSAGE_CHUNK_V1" {
		t.Fatalf("message plaintext = %q", msgPT)
	}
	var salt [32]byte
	var nonce [12]byte
	copy(salt[:], msgCT[0:32])
	copy(nonce[:], msgCT[32:44])
	re, err := EncryptMessage(msgPT, sess, salt, nonce)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(re, msgCT) {
		t.Fatal("EncryptMessage did not reproduce GV-055 ciphertext")
	}

	custom := []byte("custom sync v2 message chunk payload")
	var cs [32]byte
	var cn [12]byte
	for i := range cs {
		cs[i] = 0x42
	}
	for i := range cn {
		cn[i] = 0x24
	}
	cct, err := EncryptMessage(custom, sess, cs, cn)
	if err != nil {
		t.Fatal(err)
	}
	cpt, err := DecryptMessage(cct, sess)
	if err != nil || !bytes.Equal(cpt, custom) {
		t.Fatalf("custom round-trip failed: %v", err)
	}
	empty, err := EncryptMessage(nil, sess, cs, cn)
	if err != nil {
		t.Fatal(err)
	}
	if ept, err := DecryptMessage(empty, sess); err != nil || len(ept) != 0 {
		t.Fatalf("empty round-trip failed: %v", err)
	}
}

func expectErrContains(t *testing.T, err error, sub string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", sub)
	}
	if !strings.Contains(err.Error(), sub) {
		t.Fatalf("expected error containing %q, got %q", sub, err)
	}
}

func TestCryptoMetadataTamperRejections(t *testing.T) {
	_, ik, ek := gv055Keys(t)
	metaCT := mustHex(t, gv055MetadataCTHex)

	f := decodeMetaFields(t, metaCT)
	f.signature[0] ^= 0x01
	_, _, _, err := DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "XEdDSA")

	if XEdDSAVerify(ik.Public[:], []byte("msg"), make([]byte, 63)) == nil {
		t.Fatal("63-byte signature accepted")
	}
	if XEdDSAVerify(ik.Public[:], []byte("msg"), make([]byte, 64)) == nil {
		t.Fatal("zero signature accepted")
	}

	f = decodeMetaFields(t, metaCT)
	f.encryptedData[len(f.encryptedData)-1] ^= 0x80
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "AEAD")

	f = decodeMetaFields(t, metaCT)
	f.ssk[100] ^= 0x01 // inside the ssk ciphertext; signature covers ssk so XEdDSA fails first
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "XEdDSA")

	f = decodeMetaFields(t, metaCT)
	f.sessionID[0] ^= 0xff
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "session_id")

	f = decodeMetaFields(t, metaCT)
	f.sessionID = f.sessionID[:31]
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "session_id")

	wrongEK, _ := KeyPairFromPrivate(bytes.Repeat([]byte{0x33}, 32))
	if _, _, _, err := DecryptMetadata(metaCT, ik, wrongEK); err == nil {
		t.Fatal("wrong EK accepted")
	}

	f = decodeMetaFields(t, metaCT)
	f.version = 2
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "version")

	f = decodeMetaFields(t, metaCT)
	f.version = 1 << 33
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "version overflow")

	f = decodeMetaFields(t, metaCT)
	f.ssk[32] = 0x02
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "ssk version")

	f = decodeMetaFields(t, metaCT)
	f.ssk = f.ssk[:124]
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "ssk length")

	f = decodeMetaFields(t, metaCT)
	f.encryptedData = f.encryptedData[:27]
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "too short")

	// Missing fields / truncation.
	_, _, _, err = DecryptMetadata(nil, ik, ek)
	expectErrContains(t, err, "missing session_id")
	for _, n := range []int{1, 2, 10, 40, len(metaCT) - 1} {
		if _, _, _, err := DecryptMetadata(metaCT[:n], ik, ek); err == nil {
			t.Fatalf("truncated metadata (%d bytes) accepted", n)
		}
	}
}

func TestCryptoMessageTamperRejections(t *testing.T) {
	_, ik, ek := gv055Keys(t)
	sess, _, _, err := DecryptMetadata(mustHex(t, gv055MetadataCTHex), ik, ek)
	if err != nil {
		t.Fatal(err)
	}
	msgCT := mustHex(t, gv055MessageCTHex)

	bad := bytes.Clone(msgCT)
	bad[len(bad)-1] ^= 0x01
	if _, err := DecryptMessage(bad, sess); err == nil {
		t.Fatal("tampered tag accepted")
	}
	bad = bytes.Clone(msgCT)
	bad[0] ^= 0x01 // salt feeds both HKDF and AAD
	if _, err := DecryptMessage(bad, sess); err == nil {
		t.Fatal("tampered salt accepted")
	}
	wrong := *sess
	wrong.SessionID[0] ^= 0x01
	if _, err := DecryptMessage(msgCT, &wrong); err == nil {
		t.Fatal("wrong session id accepted")
	}
	wrong = *sess
	wrong.SessionAAD++
	if _, err := DecryptMessage(msgCT, &wrong); err == nil {
		t.Fatal("wrong session aad accepted")
	}
	_, err = DecryptMessage(msgCT[:59], sess)
	expectErrContains(t, err, "too short")

	if _, err := DecodeSessionProto(nil); err == nil {
		t.Fatal("empty SessionProto accepted")
	}
	enc := sess.EncodeProto()
	if _, err := DecodeSessionProto(enc[:len(enc)-1]); err == nil {
		t.Fatal("truncated SessionProto accepted")
	}
	if _, err := DecodeSessionProto(enc[:34]); err == nil {
		t.Fatal("SessionProto without key accepted")
	}
	short := append([]byte{0x0a, 0x1f}, make([]byte, 31)...)
	_, err = DecodeSessionProto(short)
	expectErrContains(t, err, "session_id length")
	// Unknown fields are skipped.
	withUnknown := append(pbAppendVarint(nil, 9<<3), 7)
	withUnknown = append(withUnknown, enc...)
	if d, err := DecodeSessionProto(withUnknown); err != nil || *d != *sess {
		t.Fatalf("SessionProto with unknown field: %v", err)
	}

	if _, err := ComputeSessionID(make([]byte, 31), ik.Public[:], ek.Public[:]); err == nil {
		t.Fatal("31-byte key accepted")
	}
	// DH symmetry with x/crypto (sanity for the agreement path).
	ab, _ := curve25519.X25519(ik.Private[:], ek.Public[1:])
	ba, _ := curve25519.X25519(ek.Private[:], ik.Public[1:])
	if !bytes.Equal(ab, ba) {
		t.Fatal("X25519 not commutative")
	}
}

func TestSplitFramesGV056AndMalformed(t *testing.T) {
	blob := mustHex(t, gv056MsgGLFrameHex)
	frames, err := SplitFrames(blob)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 || len(frames[0]) != 0x54 || !bytes.Equal(frames[0][:4], []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		t.Fatalf("GV-056 split wrong: %d frames", len(frames))
	}

	var multi []byte
	multi = binary.LittleEndian.AppendUint32(multi, 3)
	multi = append(multi, "abc"...)
	multi = binary.LittleEndian.AppendUint32(multi, 2)
	multi = append(multi, "de"...)
	mf, err := SplitFrames(multi)
	if err != nil || len(mf) != 2 || string(mf[0]) != "abc" || string(mf[1]) != "de" {
		t.Fatalf("multi split wrong: %v %q", err, mf)
	}
	if ef, err := SplitFrames(nil); err != nil || len(ef) != 0 {
		t.Fatal("empty blob must yield no frames")
	}
	if _, err := SplitFrames([]byte{1, 2, 3}); err == nil {
		t.Fatal("truncated header accepted")
	}
	if _, err := SplitFrames(binary.LittleEndian.AppendUint32(nil, 0)); err == nil {
		t.Fatal("zero-length frame accepted")
	}
	over := append(binary.LittleEndian.AppendUint32(nil, 10), "short"...)
	if _, err := SplitFrames(over); err == nil {
		t.Fatal("overlong frame accepted")
	}
	huge := append(binary.LittleEndian.AppendUint32(nil, 0xffffffff), "x"...)
	if _, err := SplitFrames(huge); err == nil {
		t.Fatal("0xffffffff frame length accepted")
	}
	trailing := append(bytes.Clone(multi), 0x01, 0x00)
	if _, err := SplitFrames(trailing); err == nil {
		t.Fatal("trailing partial header accepted")
	}
}

func sha512Sum(parts ...[]byte) []byte {
	h := sha512.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// xeddsaTestSign ports ctdozlite's xeddsa_test_sign helper (deterministic r).
func xeddsaTestSign(t *testing.T, signer *KeyPair, msg []byte) [64]byte {
	t.Helper()
	priv, err := new(edwards25519.Scalar).SetBytesWithClamping(signer.Private[:])
	if err != nil {
		t.Fatal(err)
	}
	a := new(edwards25519.Point).ScalarBaseMult(priv)
	if a.Bytes()[31]>>7 != 0 {
		priv.Negate(priv)
		a.Negate(a)
	}
	var u [32]byte
	copy(u[:], signer.Public[1:])
	conv, ok := montgomeryToEdwards(u, 0)
	if !ok || conv.Equal(a) != 1 {
		t.Fatal("Montgomery->Edwards conversion mismatch in test signer")
	}
	aBytes := a.Bytes()

	var rb [32]byte
	binary.LittleEndian.PutUint64(rb[:], 123_456_789)
	r, _ := new(edwards25519.Scalar).SetCanonicalBytes(rb[:])
	rBytes := new(edwards25519.Point).ScalarBaseMult(r).Bytes()

	hm := sha512Sum(rBytes, aBytes, msg)
	h, _ := new(edwards25519.Scalar).SetUniformBytes(hm)
	s := new(edwards25519.Scalar).MultiplyAdd(h, priv, r)

	var sig [64]byte
	copy(sig[:32], rBytes)
	copy(sig[32:], s.Bytes())
	sig[63] &= 0x7f
	return sig
}

func TestXEdDSASmallOrderAndLowOrderDH(t *testing.T) {
	msg := []byte("test_xeddsa_small_order_msg")
	sender, _ := KeyPairFromPrivate(bytes.Repeat([]byte{0x33}, 32))
	sig := xeddsaTestSign(t, sender, msg)
	if err := XEdDSAVerify(sender.Public[:], msg, sig[:]); err != nil {
		t.Fatalf("control signature rejected: %v", err)
	}
	if err := XEdDSAVerify(sender.Public[1:], msg, sig[:]); err != nil {
		t.Fatalf("control signature with raw 32-byte key rejected: %v", err)
	}
	if XEdDSAVerify(sender.Public[:], []byte("other"), sig[:]) == nil {
		t.Fatal("signature verified for wrong message")
	}

	lowZero := make([]byte, 33)
	lowZero[0] = 0x05
	expectErrContains(t, XEdDSAVerify(lowZero, msg, sig[:]), "small-order")

	smallR := sig
	copy(smallR[:32], append([]byte{1}, make([]byte, 31)...))
	expectErrContains(t, XEdDSAVerify(sender.Public[:], msg, smallR[:]), "small-order")

	// u = -1 (p-1) cannot be converted to Edwards.
	minusOne := make([]byte, 32)
	minusOne[0] = 0xec
	for i := 1; i < 31; i++ {
		minusOne[i] = 0xff
	}
	minusOne[31] = 0x7f
	expectErrContains(t, XEdDSAVerify(minusOne, msg, sig[:]), "Montgomery-to-Edwards")

	// Non-canonical s (s + l) must be rejected.
	nonCanon := sig
	l := [32]byte{0xed, 0xd3, 0xf5, 0x5c, 0x1a, 0x63, 0x12, 0x58, 0xd6, 0x9c, 0xf7, 0xa2, 0xde, 0xf9, 0xde, 0x14,
		0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x10}
	var carry uint16
	for i := 0; i < 32; i++ {
		v := uint16(nonCanon[32+i]) + uint16(l[i]) + carry
		nonCanon[32+i] = byte(v)
		carry = v >> 8
	}
	if nonCanon[63]&0x80 == 0 {
		expectErrContains(t, XEdDSAVerify(sender.Public[:], msg, nonCanon[:]), "non-canonical")
	}

	// Crafted MetadataProto with a validly signed but all-zero ephemeral key.
	_, ik, ek := gv055Keys(t)
	f := decodeMetaFields(t, mustHex(t, gv055MetadataCTHex))
	f.identityKey = bytes.Clone(sender.Public[:])
	sid, err := ComputeSessionID(f.identityKey, ik.Public[:], ek.Public[:])
	if err != nil {
		t.Fatal(err)
	}
	f.sessionID = sid[:]
	clear(f.ssk[33:65])
	signed := append([]byte{0x06, 0x03}, binary.LittleEndian.AppendUint64(nil, f.sessionAAD)...)
	signed = append(signed, f.ssk...)
	msig := xeddsaTestSign(t, sender, signed)
	f.signature = msig[:]
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "low-order")

	// Same crafted frame with a valid ephemeral gets past DH and fails at the ssk AEAD.
	f.ssk = bytes.Clone(decodeMetaFields(t, mustHex(t, gv055MetadataCTHex)).ssk)
	signed = append([]byte{0x06, 0x03}, binary.LittleEndian.AppendUint64(nil, f.sessionAAD)...)
	signed = append(signed, f.ssk...)
	msig = xeddsaTestSign(t, sender, signed)
	f.signature = msig[:]
	_, _, _, err = DecryptMetadata(f.encode(), ik, ek)
	expectErrContains(t, err, "ssk AEAD")
}
