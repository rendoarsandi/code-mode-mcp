//go:build unix && !linux

package safepath

import (
	"os"
	"syscall"
)

// openWriteLeaf opens cleanTarget for writing without following symlinks and
// without blocking on FIFOs/special files (and without O_TRUNC).
func openWriteLeaf(cleanTarget string, perm os.FileMode) (*os.File, error) {
	f, err := os.OpenFile(cleanTarget, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, perm.Perm())
	if err != nil {
		if mapped, ok := mapUnixWriteOpenError(cleanTarget, err); ok {
			return nil, mapped
		}
		return nil, err
	}
	return f, nil
}

func openDirReadOnlyFallback(cleanTarget string) (*os.File, error) {
	return os.OpenFile(cleanTarget, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
}
