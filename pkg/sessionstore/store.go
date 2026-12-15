// SPDX-License-Identifier: AGPL-3.0-or-later

// Package sessionstore persists opaque login checkpoints for one bridge process.
//
// The file is mode 0600 in a directory that is not group- or world-writable.
// Symlinks are refused. Writes are temp-file plus rename. A future schema
// version is refused without rewriting the file. Credential bytes are kept in
// the file and redacted from fmt, GoString, and encoding/json.
//
// This is not a Zalo client. Login IDs and cursors are opaque strings. The
// store does not interpret them and does not open a network connection.
package sessionstore

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"
)

const (
	currentVersion = 2
	maxSecret      = 64 << 10
	maxCursor      = 2048
	maxLoginID     = 128
)

var (
	// ErrFutureVersion means the file was written by a newer build. It is not modified.
	ErrFutureVersion = errors.New("session store schema is newer than this build")
	// ErrCorrupt means the file cannot be migrated safely. It is not modified.
	ErrCorrupt = errors.New("session store is corrupt")
	// ErrInsecurePermissions means the file or its directory is group/world accessible.
	ErrInsecurePermissions = errors.New("session store permissions are too open")
	// ErrSymlink means the path or its parent is a symlink.
	ErrSymlink = errors.New("session store path is a symlink")
	// ErrLocked means another process holds the store lock.
	ErrLocked = errors.New("session store is locked")
	// ErrNotFound means the login id is not in the store.
	ErrNotFound = errors.New("session not found")
	// ErrCursorRewind means a checkpoint would forget a saved cursor.
	ErrCursorRewind = errors.New("cursor rewind rejected")
	// ErrInvalid means a caller-supplied field failed validation.
	ErrInvalid = errors.New("invalid session field")
)

// Secret is credential material. Formatting and JSON always redact it.
type Secret []byte

func (s Secret) String() string { return s.redacted() }

func (s Secret) GoString() string { return s.redacted() }

func (s Secret) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, s.redacted())
}

func (s Secret) MarshalJSON() ([]byte, error) {
	return []byte(`"[REDACTED]"`), nil
}

func (s Secret) MarshalText() ([]byte, error) {
	return []byte("[REDACTED]"), nil
}

func (s Secret) redacted() string {
	return fmt.Sprintf("[REDACTED len=%d]", len(s))
}

// LoginID is an opaque account key. fmt redacts it. JSON of a Record redacts it;
// the on-disk encoding is separate and does store the raw id.
type LoginID string

func (id LoginID) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "[REDACTED len=%d]", utf8.RuneCountInString(string(id)))
}

func (id LoginID) String() string {
	return fmt.Sprintf("[REDACTED len=%d]", utf8.RuneCountInString(string(id)))
}

// Record is one saved login. Marshaling it does not reveal the secret or the id.
type Record struct {
	LoginID         LoginID
	Secret          Secret
	Cursor          string
	UpdatedUnixNano int64
}

func (r Record) MarshalJSON() ([]byte, error) {
	payload := struct {
		LoginID string `json:"login_id"`
		Secret  string `json:"secret"`
		Cursor  string `json:"cursor"`
	}{
		LoginID: "[REDACTED]",
		Secret:  "[REDACTED]",
		Cursor:  "[REDACTED]",
	}
	return json.Marshal(payload)
}

func (r Record) String() string {
	return fmt.Sprintf("login=%s secret=%s cursor_len=%d", r.LoginID, r.Secret, len(r.Cursor))
}

// Store is an open session file. Close releases the lock.
type Store struct {
	mu   sync.Mutex
	path string
	lock *os.File
	doc  diskV2
}

type diskV2 struct {
	SchemaVersion int                `json:"schema_version"`
	Records       map[string]recordV `json:"records"`
}

type recordV struct {
	SecretB64       string `json:"secret_b64"`
	Cursor          string `json:"cursor"`
	UpdatedUnixNano int64  `json:"updated_unix_nano"`
}

type diskV1 struct {
	SchemaVersion int                 `json:"schema_version"`
	Records       map[string]recordV1 `json:"records"`
}

type recordV1 struct {
	SecretB64       string `json:"secret_b64"`
	UpdatedUnixNano int64  `json:"updated_unix_nano"`
}

// Open opens or creates path. The parent directory is created with mode 0700.
func Open(path string) (*Store, error) {
	if err := checkStorePath(path); err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if err := assertPrivateDir(dir); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(lock.Name(), 0o600); err != nil {
		_ = lock.Close()
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, ErrLocked
	}
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		s := &Store{path: path, lock: lock, doc: newDisk()}
		if err := s.flush(); err != nil {
			_ = s.Close()
			return nil, err
		}
		return s, nil
	}
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		_ = lock.Close()
		return nil, ErrSymlink
	}
	if !st.Mode().IsRegular() {
		_ = lock.Close()
		return nil, ErrCorrupt
	}
	if st.Mode().Perm()&0o077 != 0 {
		_ = lock.Close()
		return nil, ErrInsecurePermissions
	}
	data, err := os.ReadFile(path)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	doc, migrated, err := decode(data)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	s := &Store{path: path, lock: lock, doc: doc}
	if migrated {
		if err := s.flush(); err != nil {
			_ = s.Close()
			return nil, err
		}
	}
	return s, nil
}

func newDisk() diskV2 {
	return diskV2{SchemaVersion: currentVersion, Records: map[string]recordV{}}
}

// Close releases the lock. It does not delete the file.
func (s *Store) Close() error {
	if s == nil || s.lock == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := syscall.Flock(int(s.lock.Fd()), syscall.LOCK_UN)
	err2 := s.lock.Close()
	s.lock = nil
	if err != nil {
		return err
	}
	return err2
}

// Put stores a secret and cursor for loginID. The cursor may be empty only
// when no previous cursor was saved.
func (s *Store) Put(loginID string, secret []byte, cursor string, updatedUnixNano int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateLoginID(loginID); err != nil {
		return err
	}
	if len(secret) == 0 || len(secret) > maxSecret {
		return fmt.Errorf("%w: secret length", ErrInvalid)
	}
	if len(cursor) > maxCursor {
		return fmt.Errorf("%w: cursor length", ErrInvalid)
	}
	if len(secret) >= 8 && strings.Contains(cursor, string(secret)) {
		return fmt.Errorf("%w: cursor contains the secret", ErrInvalid)
	}
	if prev, ok := s.doc.Records[loginID]; ok && prev.Cursor != "" && cursor == "" {
		return ErrCursorRewind
	}
	cp := make([]byte, len(secret))
	copy(cp, secret)
	s.doc.Records[loginID] = recordV{
		SecretB64:       base64.StdEncoding.EncodeToString(cp),
		Cursor:          cursor,
		UpdatedUnixNano: updatedUnixNano,
	}
	for i := range cp {
		cp[i] = 0
	}
	return s.flush()
}

// SetCursor advances the checkpoint. An empty cursor is rejected when one is
// already stored, because that would replay history after a restart. Setting
// the same cursor again is a no-op success.
func (s *Store) SetCursor(loginID, cursor string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateLoginID(loginID); err != nil {
		return err
	}
	rec, ok := s.doc.Records[loginID]
	if !ok {
		return ErrNotFound
	}
	if len(cursor) > maxCursor {
		return fmt.Errorf("%w: cursor length", ErrInvalid)
	}
	if rec.Cursor != "" && cursor == "" {
		return ErrCursorRewind
	}
	secret, err := base64.StdEncoding.DecodeString(rec.SecretB64)
	if err != nil {
		return ErrCorrupt
	}
	defer zero(secret)
	if len(secret) >= 8 && strings.Contains(cursor, string(secret)) {
		return fmt.Errorf("%w: cursor contains the secret", ErrInvalid)
	}
	if rec.Cursor == cursor {
		return nil
	}
	rec.Cursor = cursor
	s.doc.Records[loginID] = rec
	return s.flush()
}

// Get copies the stored record. The caller owns the returned secret bytes.
func (s *Store) Get(loginID string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateLoginID(loginID); err != nil {
		return Record{}, err
	}
	rec, ok := s.doc.Records[loginID]
	if !ok {
		return Record{}, ErrNotFound
	}
	raw, err := base64.StdEncoding.DecodeString(rec.SecretB64)
	if err != nil || len(raw) == 0 {
		return Record{}, ErrCorrupt
	}
	return Record{
		LoginID:         LoginID(loginID),
		Secret:          Secret(raw),
		Cursor:          rec.Cursor,
		UpdatedUnixNano: rec.UpdatedUnixNano,
	}, nil
}

// Wipe removes loginID and zeroes the stored secret bytes in memory.
func (s *Store) Wipe(loginID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateLoginID(loginID); err != nil {
		return err
	}
	rec, ok := s.doc.Records[loginID]
	if !ok {
		return ErrNotFound
	}
	raw, err := base64.StdEncoding.DecodeString(rec.SecretB64)
	if err == nil {
		zero(raw)
	}
	rec.SecretB64 = ""
	rec.Cursor = ""
	delete(s.doc.Records, loginID)
	return s.flush()
}

func (s *Store) flush() error {
	if s.doc.SchemaVersion != currentVersion {
		return ErrCorrupt
	}
	if s.doc.Records == nil {
		s.doc.Records = map[string]recordV{}
	}
	data, err := json.MarshalIndent(s.doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".session-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return err
	}
	done = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return os.Chmod(s.path, 0o600)
}

func decode(data []byte) (diskV2, bool, error) {
	trim := bytes.TrimSpace(data)
	if len(trim) == 0 {
		return diskV2{}, false, ErrCorrupt
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(trim, &probe); err != nil {
		return diskV2{}, false, ErrCorrupt
	}
	ver, err := schemaVersion(probe["schema_version"])
	if err != nil {
		return diskV2{}, false, err
	}
	if ver > currentVersion {
		return diskV2{}, false, ErrFutureVersion
	}
	switch ver {
	case 0:
		if len(probe) == 0 {
			return newDisk(), true, nil
		}
		if _, ok := probe["schema_version"]; ok && len(probe) == 1 {
			return newDisk(), true, nil
		}
		return diskV2{}, false, ErrCorrupt
	case 1:
		dec := json.NewDecoder(bytes.NewReader(trim))
		dec.DisallowUnknownFields()
		var old diskV1
		if err := dec.Decode(&old); err != nil {
			return diskV2{}, false, ErrCorrupt
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return diskV2{}, false, ErrCorrupt
		}
		doc := newDisk()
		for id, rec := range old.Records {
			if err := validateStored(id, rec.SecretB64, ""); err != nil {
				return diskV2{}, false, err
			}
			doc.Records[id] = recordV{
				SecretB64:       rec.SecretB64,
				Cursor:          "",
				UpdatedUnixNano: rec.UpdatedUnixNano,
			}
		}
		return doc, true, nil
	case 2:
		dec := json.NewDecoder(bytes.NewReader(trim))
		dec.DisallowUnknownFields()
		var doc diskV2
		if err := dec.Decode(&doc); err != nil {
			return diskV2{}, false, ErrCorrupt
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return diskV2{}, false, ErrCorrupt
		}
		if doc.Records == nil {
			doc.Records = map[string]recordV{}
		}
		for id, rec := range doc.Records {
			if err := validateStored(id, rec.SecretB64, rec.Cursor); err != nil {
				return diskV2{}, false, err
			}
		}
		return doc, false, nil
	default:
		return diskV2{}, false, ErrCorrupt
	}
}

func schemaVersion(raw json.RawMessage) (int, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0, nil
	}
	var n int
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&n); err != nil || n < 0 {
		return 0, ErrCorrupt
	}
	return n, nil
}

func validateStored(id, secretB64, cursor string) error {
	if err := validateLoginID(id); err != nil {
		return ErrCorrupt
	}
	raw, err := base64.StdEncoding.DecodeString(secretB64)
	if err != nil || len(raw) == 0 || len(raw) > maxSecret {
		return ErrCorrupt
	}
	zero(raw)
	if len(cursor) > maxCursor {
		return ErrCorrupt
	}
	return nil
}

func validateLoginID(id string) error {
	if id == "" || len(id) > maxLoginID {
		return fmt.Errorf("%w: login id", ErrInvalid)
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, "/\\\x00") {
		return fmt.Errorf("%w: login id", ErrInvalid)
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '_' || r == ':' || r == '@' || r == '+' || r == '-':
		default:
			return fmt.Errorf("%w: login id", ErrInvalid)
		}
	}
	return nil
}

func checkStorePath(path string) error {
	if path == "" || strings.Contains(path, "\x00") {
		return fmt.Errorf("%w: path", ErrInvalid)
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%w: path must be absolute", ErrInvalid)
	}
	return nil
}

func assertPrivateDir(dir string) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return ErrSymlink
	}
	if !st.IsDir() {
		return fmt.Errorf("%w: parent is not a directory", ErrInvalid)
	}
	if st.Mode().Perm()&0o022 != 0 {
		return ErrInsecurePermissions
	}
	return nil
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
