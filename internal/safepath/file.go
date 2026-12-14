package safepath

import (
	"fmt"
	"os"
	"syscall"
)

// OpenRegularFileReadOnly opens path read-only without following symlinks and
// without blocking on FIFOs/special files, then verifies via f.Stat() that the
// opened descriptor refers to a regular file.
func OpenRegularFileReadOnly(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("read %s: is a directory", path)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("read %s: not a regular file", path)
	}
	return f, info, nil
}
