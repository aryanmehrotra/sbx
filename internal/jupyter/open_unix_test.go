//go:build !windows

package jupyter

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO put where the server file was must not hang the caller.
func TestReadTokenDoesNotBlockOnAFIFO(t *testing.T) {
	p := filepath.Join(t.TempDir(), "jpserver-1.json")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan string, 1)
	go func() { done <- readToken(p, "44771") }()

	select {
	case got := <-done:
		if got != "" {
			t.Fatalf("got %q from a FIFO", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readToken blocked on a FIFO")
	}
}
