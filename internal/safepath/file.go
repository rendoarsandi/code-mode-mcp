package safepath

import (
	"fmt"
	"os"
)

// OpenRegularFileReadOnly opens path read-only without following symlinks and
// without blocking on FIFOs/special files, then verifies via f.Stat() that the
// opened descriptor refers to a regular file.
func OpenRegularFileReadOnly(path string) (*os.File, os.FileInfo, error) {
	f, err := openReadOnlyFile(path)
	if err != nil {
		return nil, nil, err
	}
	return verifyOpenedRegularFileReadOnly(f, path)
}

func verifyOpenedRegularFileReadOnly(f *os.File, path string) (*os.File, os.FileInfo, error) {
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
