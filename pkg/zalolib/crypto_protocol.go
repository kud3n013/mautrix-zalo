// SPDX-License-Identifier: Apache-2.0

package zalolib

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var zeroIV = make([]byte, aes.BlockSize)

// SignKey is the ctdozlite crypto::sign_key algorithm. Keys are sorted, string
// values are appended without JSON quotes, and other values use compact JSON.
func SignKey(tag string, params map[string]any) string {
	keys := make([]string, 0, len(params))
	for key := range params {
		keys = append(keys, key)
	}
	sortStrings(keys)
	var b strings.Builder
	b.WriteString("zsecure")
	b.WriteString(tag)
	for _, key := range keys {
		value := params[key]
		if text, ok := value.(string); ok {
			b.WriteString(text)
			continue
		}
		raw, err := json.Marshal(value)
		if err != nil {
			// json.Marshal errors are not possible for the protocol's scalar and
			// object values. Keep the signing function total without inventing a
			// second representation.
			b.WriteString("null")
			continue
		}
		b.Write(raw)
	}
	sum := md5.Sum([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// EncodeAES encrypts text using AES-CBC with a zero IV and PKCS#7 padding,
// matching ctdozlite crypto::encode_aes. Only 16- and 32-byte keys are valid.
func EncodeAES(key []byte, text string) (string, error) {
	block, err := newAESBlock(key)
	if err != nil {
		return "", err
	}
	padded := pkcs7Pad([]byte(text), block.BlockSize())
	cipher.NewCBCEncrypter(block, zeroIV).CryptBlocks(padded, padded)
	return base64.StdEncoding.EncodeToString(padded), nil
}

// DecodeAES is the inverse of EncodeAES.
func DecodeAES(key []byte, encoded string) (string, error) {
	block, err := newAESBlock(key)
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", fmt.Errorf("zalo: decode AES base64: %w", err)
	}
	if len(raw) == 0 || len(raw)%block.BlockSize() != 0 {
		return "", errors.New("zalo: AES ciphertext is not block aligned")
	}
	cipher.NewCBCDecrypter(block, zeroIV).CryptBlocks(raw, raw)
	plain, err := pkcs7Unpad(raw, block.BlockSize())
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func newAESBlock(key []byte) (cipher.Block, error) {
	if len(key) != 16 && len(key) != 32 {
		return nil, fmt.Errorf("zalo: invalid AES key length %d (want 16 or 32)", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("zalo: AES key: %w", err)
	}
	return block, nil
}

func pkcs7Pad(in []byte, size int) []byte {
	padding := size - len(in)%size
	out := make([]byte, len(in)+padding)
	copy(out, in)
	for i := len(in); i < len(out); i++ {
		out[i] = byte(padding)
	}
	return out
}

func pkcs7Unpad(in []byte, size int) ([]byte, error) {
	if len(in) == 0 || len(in)%size != 0 {
		return nil, errors.New("zalo: invalid PKCS#7 padding")
	}
	padding := int(in[len(in)-1])
	if padding == 0 || padding > size || padding > len(in) {
		return nil, errors.New("zalo: invalid PKCS#7 padding")
	}
	for _, value := range in[len(in)-padding:] {
		if int(value) != padding {
			return nil, errors.New("zalo: invalid PKCS#7 padding")
		}
	}
	return in[:len(in)-padding], nil
}

// ParseSecretKey parses zpw_enk as the raw 16/32-byte form or standard Base64
// encoding of a 16/32-byte key. Invalid material is rejected fail-closed.
func ParseSecretKey(zpwEnk string) ([]byte, error) {
	trimmed := strings.TrimSpace(zpwEnk)
	if trimmed == "" || trimmed != zpwEnk {
		return nil, errors.New("zalo: invalid zpw_enk")
	}
	if len(trimmed) == 16 || len(trimmed) == 32 {
		return []byte(trimmed), nil
	}
	raw, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil || (len(raw) != 16 && len(raw) != 32) {
		return nil, errors.New("zalo: invalid zpw_enk key length or encoding")
	}
	return raw, nil
}

// ParamCipher is one ParamCipher v2 request context.
type ParamCipher struct {
	ZCID       string
	ZCIDExt    string
	EncryptKey string
	EncVer     string
}

// ParamCipherBody is the wire body produced by BuildBody.
type ParamCipherBody struct {
	ZCID          string `json:"zcid"`
	ZCIDExt       string `json:"zcid_ext"`
	EncVer        string `json:"enc_ver"`
	Params        string `json:"params"`
	Type          string `json:"type"`
	ClientVersion string `json:"client_version"`
	SignKey       string `json:"signkey"`
}

const paramCipherKey = "3FC4F0D2AB50057BCE0D90D9187A22B1"

// NewParamCipher creates ParamCipher v2 material using a CSPRNG for zcid_ext.
func NewParamCipher(apiType, imei string, firstLaunchTime int64) (*ParamCipher, error) {
	raw := make([]byte, 5)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("zalo: generate zcid_ext: %w", err)
	}
	return NewParamCipherWithExtension(apiType, imei, firstLaunchTime, hex.EncodeToString(raw))
}

// NewParamCipherWithExtension is deterministic construction for offline vectors
// and tests. The production constructor uses crypto/rand.
func NewParamCipherWithExtension(apiType, imei string, firstLaunchTime int64, zcidExt string) (*ParamCipher, error) {
	if len(zcidExt) != 10 {
		return nil, errors.New("zalo: zcid_ext must contain 10 hex characters")
	}
	if _, err := hex.DecodeString(zcidExt); err != nil {
		return nil, errors.New("zalo: zcid_ext must be hexadecimal")
	}
	zcid, err := encodeHexUpper([]byte(paramCipherKey), fmt.Sprintf("%s,%s,%d", apiType, imei, firstLaunchTime))
	if err != nil {
		return nil, err
	}
	md5Upper := strings.ToUpper(md5Hex(zcidExt))
	evenMD5 := evenChars(md5Upper)
	evenZCID := evenChars(zcid)
	oddZCID := reverseString(oddChars(zcid))
	key := evenMD5[:8] + evenZCID[:12] + oddZCID[:12]
	return &ParamCipher{ZCID: zcid, ZCIDExt: zcidExt, EncryptKey: key, EncVer: "v2"}, nil
}

func (p *ParamCipher) EncryptPayload(payload any) (string, error) {
	if p == nil {
		return "", errors.New("zalo: nil ParamCipher")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("zalo: encode ParamCipher payload: %w", err)
	}
	return EncodeAES([]byte(p.EncryptKey), string(raw))
}

func (p *ParamCipher) DecryptPayload(encoded string) (string, error) {
	if p == nil {
		return "", errors.New("zalo: nil ParamCipher")
	}
	return DecodeAES([]byte(p.EncryptKey), encoded)
}

// BuildBody adds params encryption and signs the six evidence-backed fields.
func (p *ParamCipher) BuildBody(apiType, apiVersion string, payload any, tag string) (ParamCipherBody, error) {
	if p == nil {
		return ParamCipherBody{}, errors.New("zalo: nil ParamCipher")
	}
	params, err := p.EncryptPayload(payload)
	if err != nil {
		return ParamCipherBody{}, err
	}
	fields := map[string]any{
		"client_version": apiVersion,
		"enc_ver":        p.EncVer,
		"params":         params,
		"type":           apiType,
		"zcid":           p.ZCID,
		"zcid_ext":       p.ZCIDExt,
	}
	return ParamCipherBody{
		ZCID:          p.ZCID,
		ZCIDExt:       p.ZCIDExt,
		EncVer:        p.EncVer,
		Params:        params,
		Type:          apiType,
		ClientVersion: apiVersion,
		SignKey:       SignKey(tag, fields),
	}, nil
}

func encodeHexUpper(key []byte, text string) (string, error) {
	encoded, err := EncodeAES(key, text)
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(raw)), nil
}

func md5Hex(text string) string {
	sum := md5.Sum([]byte(text))
	return hex.EncodeToString(sum[:])
}

func evenChars(text string) string {
	out := make([]byte, 0, (len(text)+1)/2)
	for i := 0; i < len(text); i += 2 {
		out = append(out, text[i])
	}
	return string(out)
}

func oddChars(text string) string {
	out := make([]byte, 0, len(text)/2)
	for i := 1; i < len(text); i += 2 {
		out = append(out, text[i])
	}
	return string(out)
}

func reverseString(text string) string {
	values := []byte(text)
	for left, right := 0, len(values)-1; left < right; left, right = left+1, right-1 {
		values[left], values[right] = values[right], values[left]
	}
	return string(values)
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
