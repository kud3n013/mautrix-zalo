// SPDX-License-Identifier: AGPL-3.0-or-later

// Package schemacheck lints bridge SQL migrations before they are embedded.
//
// mautrix bridgev2 already owns portal, puppet, ghost, message, user, and
// user_login. A Zalo child schema must not create those tables. The checker
// also rejects extension loading and paired-dialect mistakes. It does not
// invent a Zalo message schema.
package schemacheck

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrSchema is a migration that must not ship.
var ErrSchema = fmt.Errorf("schema check failed")

// ForbiddenTables are created by the framework, not by a network child schema.
var ForbiddenTables = map[string]struct{}{
	"portal": {}, "puppet": {}, "ghost": {}, "message": {},
	"user": {}, "user_login": {},
}

var (
	fileNameRE = regexp.MustCompile(`^(\d{2,})-[a-z0-9-]+(?:\.(postgres|sqlite))?\.sql$`)
	createRE   = regexp.MustCompile(`(?is)\bcreate\s+(?:temp(?:orary)?\s+|virtual\s+)?table\s+(?:if\s+not\s+exists\s+)?([^\s(]+)`)
	dangerRE   = regexp.MustCompile(`(?is)\b(load_extension|attach\s+database|writable_schema|copy\s+.+\bprogram\b)\b`)
)

// File is one migration body.
type File struct {
	Name string
	Body string
}

// CheckFiles reports the first problem in files. An empty list fails.
func CheckFiles(files []File) error {
	if len(files) == 0 {
		return fmt.Errorf("%w: no migration files", ErrSchema)
	}
	type key struct {
		ver    int
		shared bool
		pg     bool
		sqlite bool
	}
	seen := map[int]*key{}
	for _, f := range files {
		ver, dialect, err := parseName(f.Name)
		if err != nil {
			return err
		}
		if !utf8.ValidString(f.Body) || strings.TrimSpace(f.Body) == "" {
			return fmt.Errorf("%w: %s is empty or not utf-8", ErrSchema, f.Name)
		}
		if err := CheckSQL(f.Name, f.Body); err != nil {
			return err
		}
		slot := seen[ver]
		if slot == nil {
			slot = &key{ver: ver}
			seen[ver] = slot
		}
		switch dialect {
		case "":
			if slot.shared || slot.pg || slot.sqlite {
				return fmt.Errorf("%w: version %d mixes a shared file with another migration", ErrSchema, ver)
			}
			slot.shared = true
		case "postgres":
			if slot.shared || slot.pg {
				return fmt.Errorf("%w: duplicate postgres migration for version %d", ErrSchema, ver)
			}
			slot.pg = true
		case "sqlite":
			if slot.shared || slot.sqlite {
				return fmt.Errorf("%w: duplicate sqlite migration for version %d", ErrSchema, ver)
			}
			slot.sqlite = true
		}
	}
	var versions []int
	for ver, slot := range seen {
		versions = append(versions, ver)
		if slot.pg != slot.sqlite {
			return fmt.Errorf("%w: version %d needs both postgres and sqlite files, or one shared file", ErrSchema, ver)
		}
	}
	sort.Ints(versions)
	if versions[0] < 0 {
		return fmt.Errorf("%w: negative version", ErrSchema)
	}
	return nil
}

// CheckSQL rejects framework tables and dangerous statements. Comments are
// stripped first so a note can mention those table names.
func CheckSQL(name, body string) error {
	sql := stripComments(body)
	if dangerRE.MatchString(sql) {
		return fmt.Errorf("%w: %s contains a dangerous statement", ErrSchema, name)
	}
	if strings.Contains(strings.ToLower(sql), "zpw_sek=") || strings.Contains(strings.ToLower(sql), "zpw_sek:") {
		return fmt.Errorf("%w: %s contains session material", ErrSchema, name)
	}
	for _, m := range createRE.FindAllStringSubmatch(sql, -1) {
		table := cleanIdent(m[1])
		if _, bad := ForbiddenTables[table]; bad {
			return fmt.Errorf("%w: %s creates framework table %s", ErrSchema, name, table)
		}
	}
	return nil
}

// CheckDir reads *.sql in dir and checks them.
func CheckDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var files []File
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".sql") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			return err
		}
		files = append(files, File{Name: ent.Name(), Body: string(body)})
	}
	return CheckFiles(files)
}

func parseName(name string) (int, string, error) {
	m := fileNameRE.FindStringSubmatch(name)
	if m == nil {
		return 0, "", fmt.Errorf("%w: bad migration filename %q", ErrSchema, name)
	}
	ver, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, "", fmt.Errorf("%w: bad version in %q", ErrSchema, name)
	}
	return ver, m[2], nil
}

func cleanIdent(raw string) string {
	s := strings.TrimSpace(raw)
	if i := strings.LastIndex(s, "."); i >= 0 {
		s = s[i+1:]
	}
	s = strings.Trim(s, `"'`+"`[]")
	return strings.ToLower(s)
}

func stripComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		if strings.HasPrefix(s[i:], "/*") {
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				break
			}
			i += 2 + end + 2
			b.WriteByte(' ')
			continue
		}
		if strings.HasPrefix(s[i:], "--") {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		if s[i] == '\'' {
			b.WriteByte(s[i])
			i++
			for i < len(s) {
				b.WriteByte(s[i])
				if s[i] == '\'' {
					if i+1 < len(s) && s[i+1] == '\'' {
						b.WriteByte(s[i+1])
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}
