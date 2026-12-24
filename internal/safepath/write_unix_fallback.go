//go:build unix && !linux

package safepath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// OpenDirRawRel validates relPath, verifies non-symlink directories, and opens
// the directory returning a raw OS file descriptor on non-Linux Unix platforms.
func (r *Root) OpenDirRawRel(relPath string) (int, error) {
	if r == nil {
		return -1, errors.New("safepath: nil root")
	}
	rel, err := validateCleanRelPath(relPath, true)
	if err != nil {
		return -1, fmt.Errorf("open dir %s: %w", relPath, err)
	}
	cleanTarget := r.path
	if rel != "." {
		nativeRel := filepath.FromSlash(rel)
		cleanTarget = filepath.Join(r.path, nativeRel)
		dirSegs := strings.Split(nativeRel, string(filepath.Separator))
		if _, err := walkParentDirs(r.path, cleanTarget, dirSegs, false, "open dir"); err != nil {
			return -1, err
		}
	}
	fd, err := openWithEINTR(cleanTarget, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: cleanTarget, Err: err}
	}
	return fd, nil
}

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
