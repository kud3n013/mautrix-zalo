package zalolib

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// SessionStore persists the login record for one bridge account.
// Implementations must not log decryptKey and must not derive their
// encryption key from zpw_sek.
type SessionStore interface {
	LoadSession(ctx context.Context, accountID string) (SessionRecord, error)
	SaveSession(ctx context.Context, accountID string, rec SessionRecord) error
	DeleteSession(ctx context.Context, accountID string) error
}

// CookieStore persists session cookies for one bridge account.
type CookieStore interface {
	LoadCookies(ctx context.Context, accountID string) ([]Cookie, error)
	SaveCookies(ctx context.Context, accountID string, cookies []Cookie) error
	DeleteCookies(ctx context.Context, accountID string) error
}

// MemoryStore is an in-process store for tests and for a process that has
// not been given a durable key. It is safe for concurrent use.
type MemoryStore struct {
	mu       sync.Mutex
	sessions map[string]SessionRecord
	cookies  map[string][]Cookie
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		sessions: make(map[string]SessionRecord),
		cookies:  make(map[string][]Cookie),
	}
}

func (s *MemoryStore) LoadSession(ctx context.Context, accountID string) (SessionRecord, error) {
	if err := ctx.Err(); err != nil {
		return SessionRecord{}, err
	}
	if accountID == "" {
		return SessionRecord{}, invalidf("account id is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.sessions[accountID]
	if !ok {
		return SessionRecord{}, ErrNotFound
	}
	return rec.Clone(), nil
}

func (s *MemoryStore) SaveSession(ctx context.Context, accountID string, rec SessionRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if accountID == "" {
		return invalidf("account id is empty")
	}
	if err := rec.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[accountID] = rec.Clone()
	return nil
}

func (s *MemoryStore) DeleteSession(ctx context.Context, accountID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if accountID == "" {
		return invalidf("account id is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, accountID)
	return nil
}

func (s *MemoryStore) LoadCookies(ctx context.Context, accountID string) ([]Cookie, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if accountID == "" {
		return nil, invalidf("account id is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cookies, ok := s.cookies[accountID]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneCookies(cookies), nil
}

func (s *MemoryStore) SaveCookies(ctx context.Context, accountID string, cookies []Cookie) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if accountID == "" {
		return invalidf("account id is empty")
	}
	if err := ValidateSessionCookies(cookies); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cookies[accountID] = cloneCookies(cookies)
	return nil
}

func (s *MemoryStore) DeleteCookies(ctx context.Context, accountID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if accountID == "" {
		return invalidf("account id is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cookies, accountID)
	return nil
}

func cloneCookies(in []Cookie) []Cookie {
	if in == nil {
		return nil
	}
	out := make([]Cookie, len(in))
	copy(out, in)
	return out
}

// FileStore encrypts each account with a caller-supplied 32-byte key.
// The key must not be SessionKey output. Files are mode 0600 and the
// directory is mode 0700. Filenames are SHA-256 of the account id so the
// uid is not written into the directory listing.
type FileStore struct {
	dir string
	key []byte
}

// NewFileStore creates dir if needed. key must be 32 bytes and is copied.
func NewFileStore(dir string, key []byte) (*FileStore, error) {
	if len(key) != 32 {
		return nil, invalidf("store key must be 32 bytes")
	}
	if dir == "" {
		return nil, invalidf("store directory is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	copied := make([]byte, 32)
	copy(copied, key)
	return &FileStore{dir: dir, key: copied}, nil
}

// Close zeroes the in-memory key.
func (s *FileStore) Close() {
	for i := range s.key {
		s.key[i] = 0
	}
}

// EnsureIndependentKey rejects a store key equal to SessionKey(cookies).
func (s *FileStore) EnsureIndependentKey(cookies []Cookie) error {
	key, err := SessionKey(cookies)
	if err != nil {
		return nil
	}
	defer zero(key)
	if SameKey(key, s.key) {
		return ErrCookieDerivedKey
	}
	return nil
}

func (s *FileStore) LoadSession(ctx context.Context, accountID string) (SessionRecord, error) {
	if err := ctx.Err(); err != nil {
		return SessionRecord{}, err
	}
	var rec SessionRecord
	if err := s.load(accountID, "session", &rec); err != nil {
		return SessionRecord{}, err
	}
	if err := rec.Validate(); err != nil {
		return SessionRecord{}, err
	}
	return rec, nil
}

func (s *FileStore) SaveSession(ctx context.Context, accountID string, rec SessionRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := rec.Validate(); err != nil {
		return err
	}
	return s.save(accountID, "session", rec)
}

func (s *FileStore) DeleteSession(ctx context.Context, accountID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.remove(accountID, "session")
}

func (s *FileStore) LoadCookies(ctx context.Context, accountID string) ([]Cookie, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var cookies []Cookie
	if err := s.load(accountID, "cookies", &cookies); err != nil {
		return nil, err
	}
	if err := ValidateSessionCookies(cookies); err != nil {
		return nil, err
	}
	return cookies, nil
}

func (s *FileStore) SaveCookies(ctx context.Context, accountID string, cookies []Cookie) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateSessionCookies(cookies); err != nil {
		return err
	}
	if err := s.EnsureIndependentKey(cookies); err != nil {
		return err
	}
	return s.save(accountID, "cookies", cookies)
}

func (s *FileStore) DeleteCookies(ctx context.Context, accountID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.remove(accountID, "cookies")
}

func (s *FileStore) path(accountID, suffix string) (string, error) {
	if accountID == "" || stringsHasNUL(accountID) {
		return "", invalidf("account id is empty")
	}
	sum := sha256.Sum256([]byte(accountID))
	name := hex.EncodeToString(sum[:]) + "." + suffix
	return filepath.Join(s.dir, name), nil
}

func (s *FileStore) save(accountID, suffix string, v any) error {
	plain, err := json.Marshal(v)
	if err != nil {
		return err
	}
	blob, err := sealBridge(s.key, plain)
	if err != nil {
		return err
	}
	path, err := s.path(accountID, suffix)
	if err != nil {
		return err
	}
	return writePrivateAtomic(path, blob)
}

func (s *FileStore) load(accountID, suffix string, dest any) error {
	path, err := s.path(accountID, suffix)
	if err != nil {
		return err
	}
	blob, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	if len(blob) > offlineCacheMaxPlain+4096 {
		return invalidf("store file is too large")
	}
	plain, err := openBridge(s.key, blob)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(plain, dest); err != nil {
		return invalidf("store json: %v", err)
	}
	return nil
}

func (s *FileStore) remove(accountID, suffix string) error {
	path, err := s.path(accountID, suffix)
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func stringsHasNUL(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return true
		}
	}
	return false
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
