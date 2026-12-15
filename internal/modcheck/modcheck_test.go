// SPDX-License-Identifier: AGPL-3.0-or-later

// Package modcheck fails if the safeguard packages grow a third-party or
// network import. The rest of the bridge may import mautrix later; these
// packages stay stdlib so their tests do not dial out to fetch modules.
package modcheck

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSafeguardPackagesStayStdlib(t *testing.T) {
	root := moduleRoot(t)
	pkgs := []string{
		"pkg/redact",
		"pkg/configval",
		"pkg/netpolicy",
		"pkg/sessionstore",
		"pkg/schemacheck",
		"internal/harness",
	}
	for _, pkg := range pkgs {
		dir := filepath.Join(root, pkg)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") {
				continue
			}
			path := filepath.Join(dir, ent.Name())
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range f.Imports {
				p := strings.Trim(imp.Path.Value, `"`)
				if strings.Contains(p, ".") && !strings.HasPrefix(p, "go.mau.fi/mautrix-zalo/") {
					t.Errorf("%s imports %s", path, p)
				}
			}
		}
	}
}

func TestOnlyNetpolicyImportsNetHTTP(t *testing.T) {
	root := moduleRoot(t)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			base := d.Name()
			if base == ".git" || base == ".github" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if strings.Contains(path, string(filepath.Separator)+"netpolicy"+string(filepath.Separator)) {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(body)
		if strings.Contains(text, `"net/http"`) || strings.Contains(text, `"net/http/httptest"`) {
			t.Errorf("%s imports net/http; only pkg/netpolicy may", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}
