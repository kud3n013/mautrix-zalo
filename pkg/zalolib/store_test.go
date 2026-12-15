package zalolib

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestClientFailClosed(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	client, err := Open("12345678", mem, mem)
	if err != nil {
		t.Fatal(err)
	}
	rec := sampleRecord("dummy-decrypt-key")
	cookies := []Cookie{{Name: CookieName, Value: "secret-val-1", Domain: "zalo.me", HTTPOnly: true, Secure: true}}
	if err := client.SaveLogin(ctx, rec, cookies); err != nil {
		t.Fatal(err)
	}
	ok, err := client.HasLocalSession(ctx)
	if err != nil || !ok {
		t.Fatalf("local %v %v", ok, err)
	}
	logged, err := client.IsLoggedIn(ctx)
	if logged || !errors.Is(err, ErrProtocolUnavailable) {
		t.Fatalf("logged %v %v", logged, err)
	}
	for _, call := range []error{
		client.Connect(ctx),
		client.Login(ctx),
		mustSend(client, ctx),
		mustFetch(client, ctx),
		mustDownload(client, ctx),
	} {
		if !errors.Is(call, ErrProtocolUnavailable) {
			t.Fatalf("got %v", call)
		}
	}
	if err := client.PlaceCall(ctx); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if _, err := client.Send(ctx, SendRequest{Kind: SendMedia, ConversationID: "c"}); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if _, err := client.DownloadMedia(ctx, "http://cdn.example/a"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err := client.Disconnect(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.Logout(ctx); err != nil {
		t.Fatal(err)
	}
	ok, err = client.HasLocalSession(ctx)
	if err != nil || ok {
		t.Fatalf("after logout %v %v", ok, err)
	}
	if _, _, err := client.LoadLogin(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestSaveLoginRejectsMismatch(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	client, err := Open("12345678", mem, mem)
	if err != nil {
		t.Fatal(err)
	}
	rec := sampleRecord("dummy-decrypt-key")
	rec.Info.Config.UID = NewJSONString("999")
	cookies := []Cookie{{Name: CookieName, Value: "secret-val-1", Domain: "zalo.me", HTTPOnly: true, Secure: true}}
	if err := client.SaveLogin(ctx, rec, cookies); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := mem.LoadSession(ctx, "12345678"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestFileStoreRoundTripAndMode(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	key := bytes.Repeat([]byte{0x3c}, 32)
	fs, err := NewFileStore(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %o", info.Mode().Perm())
	}
	rec := sampleRecord("dummy-decrypt-key")
	cookies := []Cookie{{Name: CookieName, Value: "secret-val-1", Domain: "zalo.me", HTTPOnly: true, Secure: true}}
	client, err := Open("12345678", fs, fs)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SaveLogin(ctx, rec, cookies); err != nil {
		t.Fatal(err)
	}
	loaded, loadedCookies, err := client.LoadLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Info.DecryptKey != rec.Info.DecryptKey || loadedCookies[0].Value != cookies[0].Value {
		t.Fatal("round trip lost a secret")
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 2 {
		t.Fatalf("files %v", matches)
	}
	for _, name := range matches {
		st, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s mode %o", name, st.Mode().Perm())
		}
		blob, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(blob, []byte("dummy-decrypt-key")) || bytes.Contains(blob, []byte("secret-val-1")) {
			t.Fatal("plaintext secret on disk")
		}
	}
	derived, err := SessionKey(cookies)
	if err != nil {
		t.Fatal(err)
	}
	bad, err := NewFileStore(t.TempDir(), derived)
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.SaveCookies(ctx, "12345678", cookies); !errors.Is(err, ErrCookieDerivedKey) {
		t.Fatalf("got %v", err)
	}
}

func TestDesktopCacheCodec(t *testing.T) {
	key := bytes.Repeat([]byte{0x07}, 32)
	iv := bytes.Repeat([]byte{0x11}, 12)
	plain := []byte(`{"version":1,"clientId":"client-test-id-123"}`)
	got, err := sealOfflineCache(key, plain, iv)
	if err != nil {
		t.Fatal(err)
	}
	const want = "11111111111111111111111102199b0c99652873e5e0a7ad68a1aecfd9a672db679a375a42c2a0118453e469dcdb04ec73075e2622eb36d5bb9715bd15267b28b179d96797b5a5e3aa"
	if hex.EncodeToString(got) != want {
		t.Fatalf("layout\n%s", hex.EncodeToString(got))
	}
	opened, err := OpenOfflineCache(key, got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(opened, plain) {
		t.Fatalf("opened %s", opened)
	}
	wrong := bytes.Repeat([]byte{0x99}, 32)
	if _, err := OpenOfflineCache(wrong, got); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := OpenOfflineCache(key, got[:10]); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	tooBig := bytes.Repeat([]byte{1}, offlineCacheMaxPlain+1)
	if _, err := SealOfflineCache(key, tooBig); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}

	dir := t.TempDir()
	rec := sampleRecord("dummy-decrypt-key")
	cookies := []Cookie{{Name: CookieName, Value: "secret-val-1", Domain: "zalo.me", HTTPOnly: true, Secure: true}}
	cacheKey, err := SessionKey(cookies)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteDesktopCache(dir, cacheKey, rec); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, OfflineCacheFileName))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("mode %o", st.Mode().Perm())
	}
	loaded, err := ReadDesktopCache(dir, cookies)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Info.DecryptKey != rec.Info.DecryptKey || loaded.ClientID != rec.ClientID {
		t.Fatal("desktop cache round trip")
	}
	var encoded map[string]any
	body, err := os.ReadFile(filepath.Join(dir, OfflineCacheFileName))
	if err != nil {
		t.Fatal(err)
	}
	opened, err = OpenOfflineCache(cacheKey, body)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(opened, &encoded); err != nil {
		t.Fatal(err)
	}
	if encoded["clientId"] != rec.ClientID {
		t.Fatal(encoded)
	}
}

func TestNilContext(t *testing.T) {
	mem := NewMemoryStore()
	client, err := Open("1", mem, mem)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(nil); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func mustSend(c *Client, ctx context.Context) error {
	_, err := c.Send(ctx, SendRequest{Kind: SendText, ConversationID: "c1", Text: "hello"})
	return err
}

func mustFetch(c *Client, ctx context.Context) error {
	_, err := c.FetchEvents(ctx)
	return err
}

func mustDownload(c *Client, ctx context.Context) error {
	_, err := c.DownloadMedia(ctx, "https://cdn.example/a.jpg")
	return err
}
