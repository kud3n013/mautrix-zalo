// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"bytes"
	"encoding/base64"
	"testing"
)

func TestSignKeySortsKeysAndUsesCompactValues(t *testing.T) {
	got := SignKey("tag", map[string]any{
		"b": "two",
		"a": 1,
		"c": true,
	})
	if got != "c0ea66f6b0277fb6bf5c994fd338a301" {
		t.Fatalf("sign key %q", got)
	}
}

func TestAESZeroIVPKCS7Base64Vector(t *testing.T) {
	got, err := EncodeAES(bytes.Repeat([]byte{0}, 16), "hello")
	if err != nil {
		t.Fatal(err)
	}
	if got != "mDTtUYy8j76a88bst164wA==" {
		t.Fatalf("ciphertext %q", got)
	}
	plain, err := DecodeAES(bytes.Repeat([]byte{0}, 16), got)
	if err != nil {
		t.Fatal(err)
	}
	if plain != "hello" {
		t.Fatalf("plaintext %q", plain)
	}
}

func TestParseSecretKeyAcceptsRawAndBase64OnlyAtSupportedWidths(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 32)
	encoded := base64.StdEncoding.EncodeToString(key)
	for name, input := range map[string]string{"raw": string(key), "base64": encoded} {
		got, err := ParseSecretKey(input)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(got, key) {
			t.Fatalf("%s: got %x", name, got)
		}
	}
	for _, input := range []string{"", "short", base64.StdEncoding.EncodeToString([]byte("bad"))} {
		if _, err := ParseSecretKey(input); err == nil {
			t.Fatalf("accepted invalid key %q", input)
		}
	}
}

func TestParamCipherV2DeterministicVector(t *testing.T) {
	cipher, err := NewParamCipherWithExtension("30", "imei", 1700000000000, "0123456789")
	if err != nil {
		t.Fatal(err)
	}
	if cipher.ZCID != "931A78E30272A5D60AD4E9CB45B7CE60A07F574650529D82D2998646C98F65A9" {
		t.Fatalf("zcid %q", cipher.ZCID)
	}
	if cipher.EncryptKey != "715256B6917E07AD0DEC95F966922D20" {
		t.Fatalf("encrypt key %q", cipher.EncryptKey)
	}
	body, err := cipher.BuildBody("30", "699", map[string]any{"imei": "x", "ts": 1}, "getlogininfo")
	if err != nil {
		t.Fatal(err)
	}
	if body.SignKey != "3d39f9dabd499ae623b6c0f2e576aa38" {
		t.Fatalf("sign key %q", body.SignKey)
	}
	if body.Params != "09nANkTFCbeelC9vammdf22EmxXRIbrOKoFC1ak5rPo=" {
		t.Fatalf("params %q", body.Params)
	}
	plain, err := cipher.DecryptPayload(body.Params)
	if err != nil {
		t.Fatal(err)
	}
	if plain != `{"imei":"x","ts":1}` {
		t.Fatalf("decrypted payload %q", plain)
	}
}
