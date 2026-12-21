//go:build linux

package fc

import (
	"context"
	"os"
	"path/filepath"
)

// HostLock serialises guard changes across processes: `sbx create` installs the docker egress
// guard in its own process while `sbx serve` installs, repairs and sweeps the same chains in
// another, and the iptables -w lock only makes each single command atomic, not a release followed
// by a flush. It is /run/sbx/egress-guard.lock (a directory only root can use), or a file under
// the temp directory where /run is not writable.
func HostLock(ctx context.Context) (func(), error) {
	paths := make([]string, 0, 2)

	if os.MkdirAll("/run/sbx", 0o700) == nil {
		paths = append(paths, "/run/sbx/egress-guard.lock")
	}

	paths = append(paths, filepath.Join(os.TempDir(), "sbx-egress-guard.lock"))

	var err error

	for _, p := range paths {
		var unlock func()

		if unlock, err = lockPath(ctx, p); err == nil {
			return unlock, nil
		}

		if ctx.Err() != nil {
			break // a wait that timed out is not a path to try again
		}
	}

	return nil, err
}
