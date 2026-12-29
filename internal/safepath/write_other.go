//go:build !unix

package safepath

import (
	"errors"
	"fmt"
	"os"
)

// openWriteLeaf checks via os.Lstat that an existing leaf is neither a symlink,
// directory, nor non-regular file, then opens cleanTarget for writing (without
// O_TRUNC).
func openWriteLeaf(cleanTarget string, perm os.FileMode) (*os.File, error) {
	if fi, err := os.Lstat(cleanTarget); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("write %s: refusing to follow symlink", cleanTarget)
		}
		if fi.IsDir() {
			return nil, fmt.Errorf("write %s: is a directory", cleanTarget)
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("write %s: not a regular file", cleanTarget)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return os.OpenFile(cleanTarget, os.O_WRONLY|os.O_CREATE, perm.Perm())
}

func removeFileLeaf(cleanTarget string) error {
	fi, err := os.Lstat(cleanTarget)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("remove %s: is a directory", cleanTarget)
	}
	return os.Remove(cleanTarget)
}

func openDirReadOnlyFallback(cleanTarget string) (*os.File, error) {
	fi, err := os.Lstat(cleanTarget)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("open dir %s: refusing to follow symlink", cleanTarget)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("open dir %s: not a directory", cleanTarget)
	}
	return os.Open(cleanTarget)
}

// IsOpenFirstFallbackErr reports whether err from an atomic single-walk open
// should fall back to canonical path resolution. Non-Unix targets do not use
// the openat2 single-walk fast path and always return false.
func IsOpenFirstFallbackErr(err error) bool {
	return false
}
