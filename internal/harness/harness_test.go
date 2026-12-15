// SPDX-License-Identifier: AGPL-3.0-or-later

package harness

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/mautrix-zalo/pkg/configval"
	"go.mau.fi/mautrix-zalo/pkg/netpolicy"
	"go.mau.fi/mautrix-zalo/pkg/redact"
	"go.mau.fi/mautrix-zalo/pkg/schemacheck"
	"go.mau.fi/mautrix-zalo/pkg/sessionstore"
)

func TestMain(m *testing.M) {
	netpolicy.GuardStdlib()
	os.Exit(m.Run())
}

func TestSafeguardsCompose(t *testing.T) {
	net, err := configval.ValidateNetwork([]byte(configval.ExampleNetwork), configval.Options{})
	if err != nil {
		t.Fatal(err)
	}
	name, err := net.FormatDisplayname("Ada", "u")
	if err != nil || name != "Ada (Zalo)" {
		t.Fatalf("name %q %v", name, err)
	}
	if len(configval.UnsafeToCommit([]byte(configval.ExampleNetwork))) != 0 {
		t.Fatal("example config is not safe to commit")
	}

	secret := "sek-SENTINEL-9f3a"
	logged := redact.Text("zpw_sek=" + secret + " as_token:" + secret)
	if strings.Contains(logged, secret) {
		t.Fatalf("log line leaked: %s", logged)
	}

	path := filepath.Join(t.TempDir(), "session.json")
	store, err := sessionstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Put("login-1", []byte(secret), "c0", 1); err != nil {
		t.Fatal(err)
	}
	rec, err := store.Get("login-1")
	if err != nil || rec.Cursor != "c0" {
		t.Fatal(err)
	}
	if strings.Contains(rec.String(), secret) {
		t.Fatal("record string leaked")
	}

	err = schemacheck.CheckFiles([]schemacheck.File{{
		Name: "00-latest-schema.sql",
		Body: "CREATE TABLE zalo_checkpoint (login_id TEXT, cursor TEXT);\n",
	}})
	if err != nil {
		t.Fatal(err)
	}

	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
	}))
	defer srv.Close()
	resp, err := netpolicy.Policy{}.Client().Get(srv.URL)
	netpolicy.DrainAndClose(resp)
	if !errors.Is(err, netpolicy.ErrDisabled) || hit {
		t.Fatalf("network policy err=%v hit=%v", err, hit)
	}
}
