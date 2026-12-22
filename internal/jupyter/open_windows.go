package jupyter

import "os"

// openServerFile has no FIFO to guard against on Windows.
func openServerFile(path string) (*os.File, error) { return os.Open(path) }
