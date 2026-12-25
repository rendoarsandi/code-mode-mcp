//go:build unix && !linux

package safepath

import (
	"errors"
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

func removeFileLeaf(cleanTarget string) error {
	for {
		err := syscall.Unlink(cleanTarget)
		if err == syscall.EINTR {
			continue
		}
		if err == nil {
			return nil
		}
		if err == syscall.EPERM {
			if fi, statErr := os.Lstat(cleanTarget); statErr == nil && fi.IsDir() {
				return &os.PathError{Op: "remove", Path: cleanTarget, Err: syscall.EISDIR}
			}
		}
		return &os.PathError{Op: "remove", Path: cleanTarget, Err: err}
	}
}

func openDirReadOnlyFallback(cleanTarget string) (*os.File, error) {
	f, err := os.OpenFile(cleanTarget, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, formatDirOpenError(cleanTarget, err)
	}
	return f, nil
}

// OpenDirRaw verifies containment and non-symlink directories, then opens
// targetAbs as a raw directory file descriptor without following symlinks.
func (r *Root) OpenDirRaw(targetAbs string) (int, error) {
	if r == nil {
		return -1, errors.New("safepath: nil root")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	cleanTarget, err := r.validateDirTargetLocked(targetAbs)
	if err != nil {
		return -1, err
	}
	const dirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	fd, openErr := openWithEINTR(cleanTarget, dirFlags, 0)
	if openErr != nil {
		return -1, formatDirOpenError(cleanTarget, openErr)
	}
	return fd, nil
}
