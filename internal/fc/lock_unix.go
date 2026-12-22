//go:build linux || darwin

package fc

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

// lockPath takes an exclusive flock on path (created 0600) and returns the function that lets it
// go. It polls LOCK_NB rather than blocking in flock(2): a blocked flock cannot be cancelled, and a
// create must not hang for good behind a holder that is stuck. The context ends the wait.
//
// O_NOFOLLOW: the fallback path is under a shared temp directory, where another user could have
// planted a symlink for a root process to open.
func lockPath(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}

	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}

		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()

			return nil, err
		}

		select {
		case <-ctx.Done():
			_ = f.Close()

			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
