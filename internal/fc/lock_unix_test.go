//go:build linux || darwin

package fc

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// The file lock excludes a second taker until it is released, and a waiter gives up with its
// context rather than hanging a create behind a stuck holder.
func TestFileLockExcludesUntilReleased(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guard.lock")

	first, err := lockPath(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	if _, err := lockPath(ctx, path); err == nil {
		t.Fatal("a second taker got the lock while it was held")
	}

	first()

	second, err := lockPath(context.Background(), path)
	if err != nil {
		t.Fatalf("the lock was not free after release: %v", err)
	}

	second()
}
