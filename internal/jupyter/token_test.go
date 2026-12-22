package jupyter

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeServerFile(t *testing.T, dir, name, port, token string, age time.Duration) {
	t.Helper()

	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(fmt.Sprintf(`{"port": %s, "token": %q}`, port, token)), 0o600); err != nil {
		t.Fatal(err)
	}

	when := time.Now().Add(-age)
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
}

// An image that makes its own token is usable with no JUPYTER_TOKEN.
func TestAvailableUsesTheTokenTheServerWrote(t *testing.T) {
	f := newFake(t)

	u, err := url.Parse(f.srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	cfg := Config{BaseURL: f.srv.URL, RuntimeFiles: filepath.Join(dir, "jpserver-*.json")}
	e := New(cfg)

	if err := e.Available(context.Background()); err == nil {
		t.Fatal("available with no token and no server file")
	}

	writeServerFile(t, dir, "jpserver-1.json", u.Port(), f.token, 0)

	if err := e.Available(context.Background()); err != nil {
		t.Fatalf("the server file's token was not used: %v", err)
	}
}

func TestDiscoverToken(t *testing.T) {
	dir := t.TempDir()
	writeServerFile(t, dir, "jpserver-old.json", "44771", "old", time.Hour)
	writeServerFile(t, dir, "jpserver-new.json", "44771", "new", time.Minute)
	writeServerFile(t, dir, "jpserver-other.json", "9999", "other", 0)

	if err := os.Symlink(filepath.Join(dir, "jpserver-old.json"), filepath.Join(dir, "jpserver-link.json")); err != nil {
		t.Fatal(err)
	}

	if got := discoverToken(filepath.Join(dir, "jpserver-*.json"), "44771"); got != "new" {
		t.Fatalf("got %q, want the newest file for the port", got)
	}
}

func TestTokenIsNotReadForARemoteServer(t *testing.T) {
	dir := t.TempDir()
	writeServerFile(t, dir, "jpserver-1.json", "44771", "local", 0)

	for host, want := range map[string]string{"127.0.0.1": "local", "localhost": "local", "10.0.0.5": "", "example.com": ""} {
		r := &rest{
			base:         &url.URL{Scheme: "http", Host: host + ":44771"},
			runtimeFiles: filepath.Join(dir, "jpserver-*.json"),
		}

		if got := r.token(); got != want {
			t.Errorf("%s: got %q, want %q", host, got, want)
		}
	}
}
