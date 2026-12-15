package zalolib

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
)

const (
	offlineCacheIVLen     = 12
	offlineCacheTagLen    = 16
	offlineCacheHeaderLen = offlineCacheIVLen + offlineCacheTagLen
	// offlineCacheMaxPlain is the 4 MiB cap in plugins/offline/store.ts.
	offlineCacheMaxPlain = 4 * 1024 * 1024
	// OfflineCacheFileName is the desktop cache file name.
	OfflineCacheFileName = "linux-offline-session.enc"
)

var bridgeMagic = []byte("ZLB1")

// SealOfflineCache encrypts plaintext in the desktop layout:
// 12-byte IV, 16-byte GCM tag, then ciphertext. The key must be 32 bytes.
// Plaintext larger than 4 MiB is rejected. The IV is random.
func SealOfflineCache(key, plain []byte) ([]byte, error) {
	return sealOfflineCache(key, plain, nil)
}

func sealOfflineCache(key, plain, iv []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, invalidf("offline cache key must be 32 bytes")
	}
	if len(plain) > offlineCacheMaxPlain {
		return nil, invalidf("offline cache plaintext exceeds 4 MiB")
	}
	if iv == nil {
		iv = make([]byte, offlineCacheIVLen)
		if _, err := rand.Read(iv); err != nil {
			return nil, err
		}
	} else if len(iv) != offlineCacheIVLen {
		return nil, invalidf("offline cache iv must be 12 bytes")
	}
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	sealed := aead.Seal(nil, iv, plain, nil)
	if len(sealed) < offlineCacheTagLen {
		return nil, invalidf("gcm seal was short")
	}
	ct := sealed[:len(sealed)-offlineCacheTagLen]
	tag := sealed[len(sealed)-offlineCacheTagLen:]
	out := make([]byte, 0, offlineCacheHeaderLen+len(ct))
	out = append(out, iv...)
	out = append(out, tag...)
	out = append(out, ct...)
	return out, nil
}

// OpenOfflineCache decrypts a desktop cache blob. Authentication failure
// and a short blob are errors. The desktop returns null for those cases.
func OpenOfflineCache(key, blob []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, invalidf("offline cache key must be 32 bytes")
	}
	if len(blob) < offlineCacheHeaderLen {
		return nil, invalidf("offline cache blob is shorter than 28 bytes")
	}
	if len(blob) > offlineCacheMaxPlain+offlineCacheHeaderLen {
		return nil, invalidf("offline cache blob exceeds 4 MiB")
	}
	iv := blob[:offlineCacheIVLen]
	tag := blob[offlineCacheIVLen:offlineCacheHeaderLen]
	ct := blob[offlineCacheHeaderLen:]
	sealed := make([]byte, 0, len(ct)+len(tag))
	sealed = append(sealed, ct...)
	sealed = append(sealed, tag...)
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, iv, sealed, nil)
	if err != nil {
		return nil, invalidf("offline cache authentication failed")
	}
	if len(plain) > offlineCacheMaxPlain {
		return nil, invalidf("offline cache plaintext exceeds 4 MiB")
	}
	return plain, nil
}

// ReadDesktopCache opens {dir}/linux-offline-session.enc with SessionKey.
// This reads a file the desktop already wrote. It does not contact Zalo and
// it is not the bridge's store.
func ReadDesktopCache(dir string, cookies []Cookie) (SessionRecord, error) {
	key, err := SessionKey(cookies)
	if err != nil {
		return SessionRecord{}, err
	}
	defer zero(key)
	blob, err := os.ReadFile(filepath.Join(dir, OfflineCacheFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return SessionRecord{}, ErrNotFound
		}
		return SessionRecord{}, err
	}
	plain, err := OpenOfflineCache(key, blob)
	if err != nil {
		return SessionRecord{}, err
	}
	var rec SessionRecord
	if err := json.Unmarshal(plain, &rec); err != nil {
		return SessionRecord{}, invalidf("offline cache json: %v", err)
	}
	if err := rec.Validate(); err != nil {
		return SessionRecord{}, err
	}
	return rec, nil
}

// WriteDesktopCache writes the desktop file layout with mode 0600.
// Unknown JSON fields are not preserved. Do not replace a live desktop
// cache with this output; the proprietary client stores more than this model.
func WriteDesktopCache(dir string, key []byte, rec SessionRecord) error {
	if err := rec.Validate(); err != nil {
		return err
	}
	plain, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	blob, err := SealOfflineCache(key, plain)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	return writePrivateAtomic(filepath.Join(dir, OfflineCacheFileName), blob)
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func sealBridge(key, plain []byte) ([]byte, error) {
	if len(plain) > offlineCacheMaxPlain {
		return nil, invalidf("store plaintext exceeds 4 MiB")
	}
	iv := make([]byte, offlineCacheIVLen)
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	sealed := aead.Seal(nil, iv, plain, nil)
	out := make([]byte, 0, len(bridgeMagic)+len(iv)+len(sealed))
	out = append(out, bridgeMagic...)
	out = append(out, iv...)
	out = append(out, sealed...)
	return out, nil
}

func openBridge(key, blob []byte) ([]byte, error) {
	if len(blob) < len(bridgeMagic)+offlineCacheIVLen+offlineCacheTagLen {
		return nil, invalidf("store blob is short")
	}
	if !bytes.Equal(blob[:len(bridgeMagic)], bridgeMagic) {
		return nil, invalidf("store blob magic")
	}
	rest := blob[len(bridgeMagic):]
	iv := rest[:offlineCacheIVLen]
	sealed := rest[offlineCacheIVLen:]
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, iv, sealed, nil)
	if err != nil {
		return nil, invalidf("store authentication failed")
	}
	return plain, nil
}

func writePrivateAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return os.Chmod(path, 0o600)
}
