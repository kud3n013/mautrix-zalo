// SPDX-License-Identifier: AGPL-3.0-or-later

package schemacheck

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestGoodChildSchema(t *testing.T) {
	dir := t.TempDir()
	body := `-- Framework owns portal, puppet, and message. This file must not create them.
CREATE TABLE zalo_checkpoint (
    login_id TEXT NOT NULL,
    cursor TEXT NOT NULL,
    PRIMARY KEY (login_id)
);
`
	if err := os.WriteFile(filepath.Join(dir, "00-latest-schema.sql"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	pair := "CREATE INDEX zalo_checkpoint_cursor_idx ON zalo_checkpoint (cursor);\n"
	if err := os.WriteFile(filepath.Join(dir, "02-cursor-idx.postgres.sql"), []byte(pair), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "02-cursor-idx.sqlite.sql"), []byte(pair), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckDir(dir); err != nil {
		t.Fatal(err)
	}
}

func TestRejectsFrameworkTablesAndHoles(t *testing.T) {
	cases := []struct {
		name string
		file string
		body string
	}{
		{"portal", "00-bad.sql", "CREATE TABLE portal (id TEXT);\n"},
		{"quoted message", "00-bad.sql", "CREATE TABLE IF NOT EXISTS \"message\" (id TEXT);\n"},
		{"schema user", "00-bad.sql", "CREATE TABLE main.user (id TEXT);\n"},
		{"temp ghost", "00-bad.sql", "CREATE TEMP TABLE ghost (id TEXT);\n"},
		{"user_login", "00-bad.sql", "CREATE TABLE user_login (id TEXT);\n"},
		{"extension", "00-bad.sql", "SELECT load_extension('x');\n"},
		{"attach", "00-bad.sql", "ATTACH DATABASE 'other.db' AS other;\n"},
		{"secret", "00-bad.sql", "SELECT 'zpw_sek=sek-SENTINEL';\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckFiles([]File{{Name: tc.file, Body: tc.body}})
			if !errors.Is(err, ErrSchema) {
				t.Fatalf("got %v", err)
			}
		})
	}
	err := CheckFiles([]File{{Name: "03-only.postgres.sql", Body: "SELECT 1;\n"}})
	if !errors.Is(err, ErrSchema) {
		t.Fatalf("unpaired dialect: %v", err)
	}
	err = CheckFiles([]File{
		{Name: "01-a.sql", Body: "SELECT 1;\n"},
		{Name: "01-b.sql", Body: "SELECT 2;\n"},
	})
	if !errors.Is(err, ErrSchema) {
		t.Fatalf("duplicate: %v", err)
	}
	err = CheckFiles([]File{{Name: "Notes.sql", Body: "SELECT 1;\n"}})
	if !errors.Is(err, ErrSchema) {
		t.Fatalf("filename: %v", err)
	}
	// A gap is allowed: 00 can already contain the skipped versions.
	err = CheckFiles([]File{
		{Name: "00-latest-schema.sql", Body: "CREATE TABLE zalo_checkpoint (login_id TEXT);\n"},
		{Name: "03-later.sql", Body: "ALTER TABLE zalo_checkpoint ADD COLUMN cursor TEXT;\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCommentMayMentionFrameworkTables(t *testing.T) {
	err := CheckFiles([]File{{
		Name: "00-latest-schema.sql",
		Body: "/* do not create portal or message here */\nCREATE TABLE zalo_checkpoint (login_id TEXT);\n",
	}})
	if err != nil {
		t.Fatal(err)
	}
}
