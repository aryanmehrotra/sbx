//go:build !windows

package jupyter

import (
	"os"
	"syscall"
)

// openServerFile does not block or follow a link: sandbox code can swap the file for a FIFO
// or a symlink after it was listed.
func openServerFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}
