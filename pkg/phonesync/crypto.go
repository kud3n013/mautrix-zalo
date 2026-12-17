// SPDX-License-Identifier: Apache-2.0

// Sync V2 ("phone sync") cryptography for Zalo's libzproto_wasm wire contract.
//
// The format follows ctdozlite's docs/re-notes/45_phone_sync_v2_protocol.md and
// docs/adr/0004-pure-rust-sync-v2-crypto.md; this file is a byte-for-byte port of
// ctdozlite's src/sync_v2_crypto.rs: Curve25519 keys in the Signal 0x05||u[32]
// format, XEdDSA verification, PCG32+ChaCha20 AAD expansion, MetadataProto and
// MessageCipher AEAD, SessionProto encoding and [u32 LE len][frame] splitting.
//
// Private key material must never be logged or formatted.

package phonesync

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"

	"filippo.io/edwards25519"
	"filippo.io/edwards25519/field"
	"golang.org/x/crypto/chacha20"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
)

const (
	signalKeyPrefix     byte = 0x05
	sskTotalLen              = 125
	sskVersionSupported byte = 0x01
)

var (
	sskAEADAAD           = []byte("\x01ZaloTrustedSync")
	sessionKeyHKDFInfo   = []byte("ZaloSyncKey")
	messageKeyHKDFInfo   = []byte("ZaloSyncMsgSecure")
	errLowOrderMetadata  = errors.New("invalid MetadataProto: low-order sender or ephemeral public key")
	errMessageCipherAEAD = errors.New("MessageCipher AEAD decrypt failed")
)

// KeyPair is a Curve25519 keypair in Zalo/Signal format.
// Public is 0x05 || X25519 u-coordinate; Private is the clamped X25519 scalar.
type KeyPair struct {
	Public  [33]byte
	Private [32]byte
}

// String redacts the private key.
func (k *KeyPair) String() string {
	if k == nil {
		return "KeyPair(nil)"
	}
	return "KeyPair{pub=" + k.PublicBase64() + ", priv=[REDACTED]}"
}

// GoString redacts the private key for %#v.
func (k *KeyPair) GoString() string { return k.String() }

// GenerateKeyPair creates a fresh clamped X25519 keypair from crypto/rand.
func GenerateKeyPair() (*KeyPair, error) {
	var raw [32]byte
	if _, err := io.ReadFull(rand.Reader, raw[:]); err != nil {
		return nil, fmt.Errorf("sync2 keygen entropy error: %w", err)
	}
	kp, err := KeyPairFromPrivate(raw[:])
	clear(raw[:])
	return kp, err
}

// KeyPairFromPrivate clamps a 32-byte scalar (k[0] &= 248, k[31] = (k[31]&63)|64)
// and derives the 0x05-prefixed public key.
func KeyPairFromPrivate(priv []byte) (*KeyPair, error) {
	if len(priv) != 32 {
		return nil, fmt.Errorf("invalid Curve25519 private key length: %d", len(priv))
	}
	kp := &KeyPair{}
	copy(kp.Private[:], priv)
	kp.Private[0] &= 248
	kp.Private[31] = (kp.Private[31] & 63) | 64
	pub, err := curve25519.X25519(kp.Private[:], curve25519.Basepoint)
	if err != nil {
		kp.Wipe()
		return nil, fmt.Errorf("derive Curve25519 public key: %w", err)
	}
	kp.Public[0] = signalKeyPrefix
	copy(kp.Public[1:], pub)
	return kp, nil
}

// KeyPairFromParts builds a keypair from persisted bytes without re-deriving or
// clamping (like ctdozlite's from_raw_parts). pub may be 33 bytes with the 0x05
// prefix or a raw 32-byte u-coordinate; priv must be 32 bytes.
func KeyPairFromParts(pub, priv []byte) (*KeyPair, error) {
	u, err := stripCurveTypePrefix(pub)
	if err != nil {
		return nil, err
	}
	if len(priv) != 32 {
		return nil, fmt.Errorf("invalid Curve25519 private key length: %d", len(priv))
	}
	kp := &KeyPair{}
	kp.Public[0] = signalKeyPrefix
	copy(kp.Public[1:], u[:])
	copy(kp.Private[:], priv)
	return kp, nil
}

// PublicBase64 is the standard base64 of the 33-byte 0x05||u public key (cmd=590).
func (k *KeyPair) PublicBase64() string {
	return base64.StdEncoding.EncodeToString(k.Public[:])
}

// Wipe zeroes the private key.
func (k *KeyPair) Wipe() {
	if k != nil {
		clear(k.Private[:])
	}
}

// SessionRecord is the decrypted Sync V2 session material (SessionProto).
type SessionRecord struct {
	SessionID  [32]byte
	SessionKey [32]byte
	SessionAAD uint64
}

// String redacts the session key.
func (s *SessionRecord) String() string {
	if s == nil {
		return "SessionRecord(nil)"
	}
	return fmt.Sprintf("SessionRecord{id=%s, key=[REDACTED], aad=%d}",
		base64.StdEncoding.EncodeToString(s.SessionID[:]), s.SessionAAD)
}

// GoString redacts the session key for %#v.
func (s *SessionRecord) GoString() string { return s.String() }

// SessionIDBase64 is the standard base64 of the 32-byte session id.
func (s *SessionRecord) SessionIDBase64() string {
	return base64.StdEncoding.EncodeToString(s.SessionID[:])
}

// Wipe zeroes the session key.
func (s *SessionRecord) Wipe() {
	if s != nil {
		clear(s.SessionKey[:])
	}
}

// EncodeProto serializes the record as SessionProto: field 1 session_id (bytes),
// field 2 session_key (bytes), field 3 session_aad (varint).
func (s *SessionRecord) EncodeProto() []byte {
	out := make([]byte, 0, 80)
	out = append(out, (1<<3)|2)
	out = pbAppendVarint(out, uint64(len(s.SessionID)))
	out = append(out, s.SessionID[:]...)
	out = append(out, (2<<3)|2)
	out = pbAppendVarint(out, uint64(len(s.SessionKey)))
	out = append(out, s.SessionKey[:]...)
	out = append(out, 3<<3)
	out = pbAppendVarint(out, s.SessionAAD)
	return out
}

// DecodeSessionProto parses a SessionProto buffer; all three fields are required.
func DecodeSessionProto(b []byte) (*SessionRecord, error) {
	var (
		rec                      SessionRecord
		haveID, haveKey, haveAAD bool
		pos                      int
	)
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return nil, err
		}
		field, wire := tag>>3, tag&7
		switch {
		case field == 1 && wire == 2:
			s, err := pbReadLenDelimited(b, &pos)
			if err != nil {
				return nil, err
			}
			if len(s) != 32 {
				return nil, errors.New("SessionProto invalid session_id length")
			}
			copy(rec.SessionID[:], s)
			haveID = true
		case field == 2 && wire == 2:
			s, err := pbReadLenDelimited(b, &pos)
			if err != nil {
				rec.Wipe()
				return nil, err
			}
			if len(s) != 32 {
				rec.Wipe()
				return nil, errors.New("SessionProto invalid session_key length")
			}
			copy(rec.SessionKey[:], s)
			haveKey = true
		case field == 3 && wire == 0:
			v, err := pbReadVarint(b, &pos)
			if err != nil {
				rec.Wipe()
				return nil, err
			}
			rec.SessionAAD = v
			haveAAD = true
		default:
			if err := pbSkipField(b, wire, &pos); err != nil {
				rec.Wipe()
				return nil, err
			}
		}
	}
	switch {
	case !haveID:
		rec.Wipe()
		return nil, errors.New("SessionProto missing session_id")
	case !haveKey:
		return nil, errors.New("SessionProto missing session_key")
	case !haveAAD:
		rec.Wipe()
		return nil, errors.New("SessionProto missing session_aad")
	}
	return &rec, nil
}

// stripCurveTypePrefix accepts a 33-byte 0x05-prefixed key or a raw 32-byte key.
func stripCurveTypePrefix(key []byte) ([32]byte, error) {
	var out [32]byte
	switch {
	case len(key) == 33 && key[0] == signalKeyPrefix:
		copy(out[:], key[1:])
	case len(key) == 32:
		copy(out[:], key)
	default:
		return out, fmt.Errorf("unexpected Curve25519 public key length: %d", len(key))
	}
	return out, nil
}

// ComputeSessionID returns SHA256(sender_ik_32 || receiver_ik_32 || receiver_ek_32).
func ComputeSessionID(senderIK, receiverIK, receiverEK []byte) ([32]byte, error) {
	var sid [32]byte
	sIK, err := stripCurveTypePrefix(senderIK)
	if err != nil {
		return sid, err
	}
	rIK, err := stripCurveTypePrefix(receiverIK)
	if err != nil {
		return sid, err
	}
	rEK, err := stripCurveTypePrefix(receiverEK)
	if err != nil {
		return sid, err
	}
	h := sha256.New()
	h.Write(sIK[:])
	h.Write(rIK[:])
	h.Write(rEK[:])
	h.Sum(sid[:0])
	return sid, nil
}

var (
	feOne      = new(field.Element).One()
	feMinusOne = new(field.Element).Negate(feOne)
	edIdentity = edwards25519.NewIdentityPoint()
)

func isSmallOrder(p *edwards25519.Point) bool {
	return new(edwards25519.Point).MultByCofactor(p).Equal(edIdentity) == 1
}

// montgomeryToEdwards mirrors curve25519-dalek MontgomeryPoint::to_edwards:
// y = (u-1)/(u+1), sign bit from signBit, then point decompression. u = -1 is rejected.
func montgomeryToEdwards(u32 [32]byte, signBit byte) (*edwards25519.Point, bool) {
	u, err := new(field.Element).SetBytes(u32[:]) // ignores bit 255 like dalek
	if err != nil {
		return nil, false
	}
	if u.Equal(feMinusOne) == 1 {
		return nil, false
	}
	num := new(field.Element).Subtract(u, feOne)
	den := new(field.Element).Add(u, feOne)
	y := new(field.Element).Multiply(num, new(field.Element).Invert(den))
	yb := y.Bytes()
	yb[31] ^= signBit << 7
	p, err := new(edwards25519.Point).SetBytes(yb)
	if err != nil {
		return nil, false
	}
	return p, true
}

// XEdDSAVerify verifies a 64-byte Signal XEdDSA signature against a 0x05-prefixed
// or raw 32-byte Curve25519 public key.
func XEdDSAVerify(pub, msg, sig []byte) error {
	if len(sig) != 64 {
		return fmt.Errorf("invalid XEdDSA signature length: %d", len(sig))
	}
	u, err := stripCurveTypePrefix(pub)
	if err != nil {
		return err
	}
	signBit := (sig[63] >> 7) & 1
	aPoint, ok := montgomeryToEdwards(u, signBit)
	if !ok {
		return errors.New("invalid XEdDSA signature: Montgomery-to-Edwards conversion failed")
	}
	if isSmallOrder(aPoint) {
		return errors.New("invalid XEdDSA public key: small-order point")
	}
	aBytes := aPoint.Bytes()

	rBytes := sig[0:32]
	rPoint, err := new(edwards25519.Point).SetBytes(rBytes)
	if err != nil {
		return errors.New("invalid XEdDSA signature: R point decompression failed")
	}
	if isSmallOrder(rPoint) {
		return errors.New("invalid XEdDSA signature: small-order R point")
	}

	var sBytes [32]byte
	copy(sBytes[:], sig[32:64])
	sBytes[31] &= 0x7f
	sScalar, err := new(edwards25519.Scalar).SetCanonicalBytes(sBytes[:])
	if err != nil {
		return errors.New("invalid XEdDSA signature: non-canonical scalar")
	}

	h := sha512.New()
	h.Write(rBytes)
	h.Write(aBytes)
	h.Write(msg)
	hScalar, err := new(edwards25519.Scalar).SetUniformBytes(h.Sum(nil))
	if err != nil {
		return fmt.Errorf("invalid XEdDSA signature: %w", err)
	}

	lhs := new(edwards25519.Point).ScalarBaseMult(sScalar)
	rhs := new(edwards25519.Point).ScalarMult(hScalar, aPoint)
	rhs.Add(rPoint, rhs)
	if subtle.ConstantTimeCompare(lhs.Bytes(), rhs.Bytes()) != 1 {
		return errors.New("invalid XEdDSA signature")
	}
	return nil
}

// DeriveAADPair reproduces rand_chacha::ChaCha20Rng::seed_from_u64(seed): PCG32
// expansion into a 32-byte ChaCha20 key, zero 12-byte nonce, first 16 keystream bytes.
func DeriveAADPair(seed uint64) (aad1, aad2 [8]byte) {
	const (
		pcgMult uint64 = 6364136223846793005
		pcgInc  uint64 = 11634580027462260723
	)
	state := seed
	var key [32]byte
	for i := 0; i < 8; i++ {
		state = state*pcgMult + pcgInc
		xorshifted := uint32((((state >> 18) ^ state) >> 27) & 0xffffffff)
		rot := int(state >> 59)
		binary.LittleEndian.PutUint32(key[i*4:], bits.RotateLeft32(xorshifted, -rot))
	}
	var nonce [chacha20.NonceSize]byte
	c, err := chacha20.NewUnauthenticatedCipher(key[:], nonce[:])
	if err != nil {
		panic(err) // unreachable: fixed key/nonce sizes
	}
	var block [16]byte
	c.XORKeyStream(block[:], block[:])
	copy(aad1[:], block[0:8])
	copy(aad2[:], block[8:16])
	return aad1, aad2
}

type metadataProto struct {
	sessionID, ssk, signature, identityKey, encryptedData []byte
	version                                               uint32
	sessionAAD                                            uint64
}

func parseMetadataProto(b []byte) (*metadataProto, error) {
	var (
		mp                                                  metadataProto
		hasSID, hasSSK, hasSig, hasIK, hasEnc, hasV, hasAAD bool
		pos                                                 int
	)
	for pos < len(b) {
		tag, err := pbReadVarint(b, &pos)
		if err != nil {
			return nil, err
		}
		field, wire := tag>>3, tag&7
		if wire == 2 && field >= 1 && field <= 5 {
			s, err := pbReadLenDelimited(b, &pos)
			if err != nil {
				return nil, err
			}
			switch field {
			case 1:
				mp.sessionID, hasSID = s, true
			case 2:
				mp.ssk, hasSSK = s, true
			case 3:
				mp.signature, hasSig = s, true
			case 4:
				mp.identityKey, hasIK = s, true
			case 5:
				mp.encryptedData, hasEnc = s, true
			}
			continue
		}
		switch {
		case field == 6 && wire == 0:
			v, err := pbReadVarint(b, &pos)
			if err != nil {
				return nil, err
			}
			if v > 0xffffffff {
				return nil, errors.New("MetadataCipher version overflow")
			}
			mp.version, hasV = uint32(v), true
		case field == 7 && wire == 0:
			v, err := pbReadVarint(b, &pos)
			if err != nil {
				return nil, err
			}
			mp.sessionAAD, hasAAD = v, true
		default:
			if err := pbSkipField(b, wire, &pos); err != nil {
				return nil, err
			}
		}
	}
	switch {
	case !hasSID:
		return nil, errors.New("MetadataCipher missing session_id")
	case !hasSSK:
		return nil, errors.New("MetadataCipher missing ssk")
	case !hasSig:
		return nil, errors.New("MetadataCipher missing signature")
	case !hasIK:
		return nil, errors.New("MetadataCipher missing identity_key")
	case !hasEnc:
		return nil, errors.New("MetadataCipher missing encrypted_data")
	case !hasV:
		return nil, errors.New("MetadataCipher missing version")
	case !hasAAD:
		return nil, errors.New("MetadataCipher missing session_aad")
	}
	return &mp, nil
}

func hkdfSHA256(secret, salt, info []byte, out []byte) error {
	_, err := io.ReadFull(hkdf.New(sha256.New, secret, salt, info), out)
	return err
}

// DecryptMetadata decrypts a Sync V2 MetadataProto frame (batchType == 2) and
// returns the session record, the (possibly empty) plaintext and the sender
// identity key bytes as carried on the wire.
//
// It validates version == 1, len(ssk) == 125, ssk[32] == 1, constant-time
// session_id equality, the XEdDSA signature over 0x06 0x03 || aad_le || ssk,
// rejects low-order DH results, then runs HKDF-SHA256 and ChaCha20-Poly1305.
func DecryptMetadata(frame []byte, ik, ek *KeyPair) (rec *SessionRecord, plaintext []byte, senderIK []byte, err error) {
	if ik == nil || ek == nil {
		return nil, nil, nil, errors.New("missing receiver keypair")
	}
	mp, err := parseMetadataProto(frame)
	if err != nil {
		return nil, nil, nil, err
	}
	if mp.version != uint32(sskVersionSupported) {
		return nil, nil, nil, fmt.Errorf("unsupported MetadataCipher version: %d", mp.version)
	}
	if len(mp.ssk) != sskTotalLen {
		return nil, nil, nil, fmt.Errorf("unexpected ssk length %d (expected %d)", len(mp.ssk), sskTotalLen)
	}
	if mp.ssk[32] != sskVersionSupported {
		return nil, nil, nil, fmt.Errorf("unsupported ssk version byte: %d", mp.ssk[32])
	}
	if len(mp.encryptedData) < 12+16 {
		return nil, nil, nil, errors.New("MetadataCipher encrypted_data too short")
	}

	expectedSID, err := ComputeSessionID(mp.identityKey, ik.Public[:], ek.Public[:])
	if err != nil {
		return nil, nil, nil, err
	}
	if len(mp.sessionID) != 32 || subtle.ConstantTimeCompare(mp.sessionID, expectedSID[:]) != 1 {
		return nil, nil, nil, errors.New("MetadataCipher session_id mismatch")
	}

	signed := make([]byte, 0, 2+8+sskTotalLen)
	signed = append(signed, 0x06, 0x03)
	signed = binary.LittleEndian.AppendUint64(signed, mp.sessionAAD)
	signed = append(signed, mp.ssk...)
	if err := XEdDSAVerify(mp.identityKey, signed, mp.signature); err != nil {
		return nil, nil, nil, fmt.Errorf("XEdDSA metadata signature verification failed: %w", err)
	}

	aad1, aad2 := DeriveAADPair(mp.sessionAAD)

	senderIK32, err := stripCurveTypePrefix(mp.identityKey)
	if err != nil {
		return nil, nil, nil, err
	}
	ephem := mp.ssk[33:65]

	// x/crypto's X25519 clamps the scalar and returns an error for an all-zero
	// output, which is exactly ctdozlite's low-order rejection.
	dh1, err1 := curve25519.X25519(ek.Private[:], senderIK32[:])
	dh2, err2 := curve25519.X25519(ik.Private[:], senderIK32[:])
	dh3, err3 := curve25519.X25519(ek.Private[:], ephem)
	defer func() { clear(dh1); clear(dh2); clear(dh3) }()
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, nil, nil, errLowOrderMetadata
	}

	ikmHash := sha256.New()
	ikmHash.Write(dh1)
	ikmHash.Write(dh2)
	ikmHash.Write(dh3)
	ikm := ikmHash.Sum(nil)
	defer clear(ikm)

	info := make([]byte, 0, 1+32*4+8)
	info = append(info, 0x01)
	info = append(info, senderIK32[:]...)
	info = append(info, ik.Public[1:]...)
	info = append(info, ek.Public[1:]...)
	info = append(info, ephem...)
	info = append(info, aad1[:]...)

	var zeroSalt [32]byte
	var sskKey [32]byte
	defer clear(sskKey[:])
	if err := hkdfSHA256(ikm, zeroSalt[:], info, sskKey[:]); err != nil {
		return nil, nil, nil, errors.New("HKDF expand failed for ssk_key")
	}
	sskAEAD, err := chacha20poly1305.New(sskKey[:])
	if err != nil {
		return nil, nil, nil, err
	}
	sessionSeed, err := sskAEAD.Open(nil, mp.ssk[65:77], mp.ssk[77:125], sskAEADAAD)
	if err != nil {
		return nil, nil, nil, errors.New("MetadataCipher ssk AEAD decrypt failed")
	}
	defer clear(sessionSeed)

	out := &SessionRecord{SessionID: expectedSID, SessionAAD: mp.sessionAAD}
	if err := hkdfSHA256(sessionSeed, mp.ssk[0:32], sessionKeyHKDFInfo, out.SessionKey[:]); err != nil {
		out.Wipe()
		return nil, nil, nil, errors.New("HKDF expand failed for session_key")
	}

	encAAD := make([]byte, 0, 32+8+1)
	encAAD = append(encAAD, expectedSID[:]...)
	encAAD = append(encAAD, aad2[:]...)
	encAAD = append(encAAD, 0x01)
	sessAEAD, err := chacha20poly1305.New(out.SessionKey[:])
	if err != nil {
		out.Wipe()
		return nil, nil, nil, err
	}
	pt, err := sessAEAD.Open(nil, mp.encryptedData[0:12], mp.encryptedData[12:], encAAD)
	if err != nil {
		out.Wipe()
		return nil, nil, nil, errors.New("MetadataCipher data AEAD decrypt failed")
	}
	if pt == nil {
		pt = []byte{}
	}
	return out, pt, append([]byte(nil), mp.identityKey...), nil
}

func messageKeyAndAAD(sess *SessionRecord, salt []byte) (key [32]byte, aad []byte, err error) {
	if err = hkdfSHA256(sess.SessionKey[:], salt, messageKeyHKDFInfo, key[:]); err != nil {
		return key, nil, errors.New("HKDF expand failed for msg_key")
	}
	aad = make([]byte, 0, 32+8+1+32)
	aad = append(aad, sess.SessionID[:]...)
	aad = binary.LittleEndian.AppendUint64(aad, sess.SessionAAD)
	aad = append(aad, 0x01)
	aad = append(aad, salt...)
	return key, aad, nil
}

// DecryptMessage decrypts a Sync V2 Message frame (batchType == 1):
// salt[0:32] || nonce[32:44] || ciphertext+tag[44:].
func DecryptMessage(frame []byte, sess *SessionRecord) ([]byte, error) {
	if sess == nil {
		return nil, errors.New("missing session record")
	}
	if len(frame) < 32+12+16 {
		return nil, fmt.Errorf("MessageCipher frame too short: %d bytes", len(frame))
	}
	salt, nonce, ct := frame[0:32], frame[32:44], frame[44:]
	key, aad, err := messageKeyAndAAD(sess, salt)
	defer clear(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.New(key[:])
	if err != nil {
		return nil, err
	}
	pt, err := aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, errMessageCipherAEAD
	}
	if pt == nil {
		pt = []byte{}
	}
	return pt, nil
}

// EncryptMessage seals a Sync V2 Message frame with the given salt and nonce.
func EncryptMessage(plain []byte, sess *SessionRecord, salt [32]byte, nonce [12]byte) ([]byte, error) {
	if sess == nil {
		return nil, errors.New("missing session record")
	}
	key, aad, err := messageKeyAndAAD(sess, salt[:])
	defer clear(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.New(key[:])
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, 32+12+len(plain)+aead.Overhead())
	out = append(out, salt[:]...)
	out = append(out, nonce[:]...)
	return aead.Seal(out, nonce[:], plain, aad), nil
}

// SplitFrames splits a [u32 LE len][frame]... blob into frames (sub-slices of
// blob). Truncated headers, zero-length frames and overlong lengths are errors.
func SplitFrames(blob []byte) ([][]byte, error) {
	frames := [][]byte{}
	pos := 0
	for pos < len(blob) {
		if len(blob)-pos < 4 {
			return nil, errors.New("truncated Sync V2 frame header")
		}
		n := uint64(binary.LittleEndian.Uint32(blob[pos:]))
		pos += 4
		if n == 0 || n > uint64(len(blob)-pos) {
			return nil, fmt.Errorf("invalid Sync V2 frame length: %d", n)
		}
		frames = append(frames, blob[pos:pos+int(n):pos+int(n)])
		pos += int(n)
	}
	return frames, nil
}
