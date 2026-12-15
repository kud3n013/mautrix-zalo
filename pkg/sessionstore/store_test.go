// SPDX-License-Identifier: AGPL-3.0-or-later

package sessionstore

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sentinel = "sek-SENTINEL-9f3a"

func TestRoundTripRedactsAndSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte(sentinel)
	if err := s.Put("login-1", secret, "cursor-a", 10); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Get("login-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(rec.Secret) != sentinel || rec.Cursor != "cursor-a" {
		t.Fatalf("record %+v", rec.Cursor)
	}
	printed := fmt.Sprintf("%v %+v %#v %s %q %s", rec, rec, rec, rec.Secret, rec.Secret, rec.LoginID)
	if strings.Contains(printed, sentinel) || strings.Contains(printed, "login-1") {
		t.Fatalf("fmt leaked: %s", printed)
	}
	js, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(js), sentinel) || strings.Contains(string(js), "login-1") {
		t.Fatalf("json leaked: %s", js)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", info.Mode().Perm())
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(onDisk), base64.StdEncoding.EncodeToString([]byte(sentinel))) {
		t.Fatal("encoded secret missing from the private file")
	}
	if strings.Contains(string(onDisk), sentinel) {
		t.Fatal("secret stored in cleartext")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	rec, err = s2.Get("login-1")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Cursor != "cursor-a" || string(rec.Secret) != sentinel {
		t.Fatalf("reopen lost data")
	}
	if err := s2.SetCursor("login-1", "cursor-a"); err != nil {
		t.Fatal(err)
	}
	if err := s2.SetCursor("login-1", ""); !errors.Is(err, ErrCursorRewind) {
		t.Fatalf("rewind: %v", err)
	}
	if err := s2.SetCursor("login-1", "cursor-b"); err != nil {
		t.Fatal(err)
	}
	rec, err = s2.Get("login-1")
	if err != nil || rec.Cursor != "cursor-b" {
		t.Fatalf("cursor %q %v", rec.Cursor, err)
	}
}

func TestMigrationFromV1(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.json")
	raw := []byte(`{"schema_version":1,"records":{"login-1":{"secret_b64":"c2VrLVNFTlRJTkVMLTlmM2E=","updated_unix_nano":7}}}`)
	// c2VrLVNFTlRJTkVMLTlmM2E= is base64("sek-SENTINEL-9f3a")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	before := append([]byte(nil), raw...)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec, err := s.Get("login-1")
	if err != nil {
		t.Fatal(err)
	}
	if string(rec.Secret) != sentinel || rec.Cursor != "" {
		t.Fatalf("migrated record secret len %d cursor %q", len(rec.Secret), rec.Cursor)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before, after) {
		t.Fatal("v1 file was not migrated")
	}
	if !strings.Contains(string(after), `"schema_version": 2`) || !strings.Contains(string(after), `"cursor": ""`) {
		t.Fatalf("migrated file: %s", after)
	}
	s2, err := Open(path)
	if err == nil {
		s2.Close()
		t.Fatal("second open should be locked")
	}
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("lock: %v", err)
	}
}

func TestFutureAndCorruptDoNotRewrite(t *testing.T) {
	dir := t.TempDir()
	future := filepath.Join(dir, "future.json")
	body := []byte("{\"schema_version\":99,\"records\":{}}\n")
	if err := os.WriteFile(future, body, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Open(future)
	if !errors.Is(err, ErrFutureVersion) {
		t.Fatalf("future: %v", err)
	}
	got, err := os.ReadFile(future)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("future file changed: %s", got)
	}

	bad := filepath.Join(dir, "bad.json")
	junk := []byte("{")
	if err := os.WriteFile(bad, junk, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Open(bad)
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corrupt: %v", err)
	}
	got, err = os.ReadFile(bad)
	if err != nil || !bytes.Equal(got, junk) {
		t.Fatalf("corrupt file changed: %q %v", got, err)
	}
}

func TestPermissionsAndSymlink(t *testing.T) {
	dir := t.TempDir()
	loose := filepath.Join(dir, "loose.json")
	if err := os.WriteFile(loose, []byte("{\"schema_version\":2,\"records\":{}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Open(loose)
	if !errors.Is(err, ErrInsecurePermissions) {
		t.Fatalf("mode: %v", err)
	}
	info, err := os.Stat(loose)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("mode changed: %v", info)
	}

	world := filepath.Join(dir, "world")
	if err := os.Mkdir(world, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(world, 0o777); err != nil {
		t.Fatal(err)
	}
	_, err = Open(filepath.Join(world, "session.json"))
	if !errors.Is(err, ErrInsecurePermissions) {
		t.Fatalf("dir: %v", err)
	}

	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, err = Open(link)
	if !errors.Is(err, ErrSymlink) {
		t.Fatalf("symlink: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "secret" {
		t.Fatalf("symlink target changed: %q %v", got, err)
	}
}

func TestRejectsBadFieldsAndWipes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	secret := []byte(sentinel)
	for _, id := range []string{"", "../x", "a/b", "has space", string(make([]byte, 200))} {
		if err := s.Put(id, secret, "", 1); !errors.Is(err, ErrInvalid) {
			t.Fatalf("id %q: %v", id, err)
		}
	}
	if err := s.Put("ok", nil, "", 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty secret: %v", err)
	}
	if err := s.Put("ok", secret, sentinel, 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cursor echoed secret: %v", err)
	}
	if err := s.Put("@user:beeper.local", secret, "c1", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.Wipe("@user:beeper.local"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("@user:beeper.local"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wipe: %v", err)
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(onDisk), base64.StdEncoding.EncodeToString([]byte(sentinel))) || strings.Contains(string(onDisk), sentinel) {
		t.Fatalf("wiped secret still on disk: %s", onDisk)
	}
}

func TestStaleTempIsNotPromoted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put("login-1", []byte(sentinel), "keep", 1); err != nil {
		t.Fatal(err)
	}
	s.Close()
	tmp := filepath.Join(dir, ".session-stale.tmp")
	if err := os.WriteFile(tmp, []byte("sek-OTHER-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec, err := s.Get("login-1")
	if err != nil || string(rec.Secret) != sentinel || rec.Cursor != "keep" {
		t.Fatalf("temp file was promoted or data lost: %q %v", rec.Cursor, err)
	}
}

func TestRelativePathRejected(t *testing.T) {
	_, err := Open("session.json")
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("%v", err)
	}
}
