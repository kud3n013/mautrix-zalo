package zalolib

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoFabricatedTransport(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(".", name))
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		if strings.Contains(text, `"net/http"`) || strings.Contains(text, `"net/url"`) || strings.Contains(text, "socket.io") || strings.Contains(text, "maunium.net") {
			t.Fatalf("%s imports a transport or mautrix", name)
		}
		for _, line := range strings.Split(text, "\n") {
			if !strings.Contains(line, "://") {
				continue
			}
			if strings.Contains(line, `const httpsPrefix = "https://"`) {
				continue
			}
			t.Fatalf("%s fabricates a URL: %s", name, strings.TrimSpace(line))
		}
	}
}
