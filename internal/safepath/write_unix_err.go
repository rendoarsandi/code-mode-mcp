//go:build unix

package safepath

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// mapUnixWriteOpenError maps Unix open/openat errno values for special files,
// directories, and symlinks to consistent write error messages. It returns
// (mappedErr, true) when err matches ENXIO, EISDIR, or ELOOP, or (nil, false)
// otherwise so callers can apply their platform-appropriate fallback wrapping.
func mapUnixWriteOpenError(path string, err error) (error, bool) {
	if errors.Is(err, syscall.ENXIO) {
		return fmt.Errorf("write %s: not a regular file: %w", path, err), true
	}
	if errors.Is(err, syscall.EISDIR) {
		return fmt.Errorf("write %s: is a directory: %w", path, err), true
	}
	if errors.Is(err, syscall.ELOOP) {
		return fmt.Errorf("write %s: refusing to follow symlink: %w", path, err), true
	}
	return nil, false
}

func formatReadOpenError(path string, err error) error {
	if errors.Is(err, syscall.ELOOP) {
		return fmt.Errorf("read %s: refusing to follow symlink: %w", path, err)
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return err
	}
	return &os.PathError{Op: "open", Path: path, Err: err}
}

func formatDirOpenError(path string, err error) error {
	if errors.Is(err, syscall.ELOOP) {
		return fmt.Errorf("open dir %s: refusing to follow symlink: %w", path, err)
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return err
	}
	return &os.PathError{Op: "open", Path: path, Err: err}
}

// IsOpenFirstFallbackErr reports whether err from an atomic single-walk open
// indicates a symlink (ELOOP), root-escape/cross-device constraint (EXDEV), or
// non-directory intermediate component (ENOTDIR) that should fall back to
// canonical path resolution.
func IsOpenFirstFallbackErr(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.ENOTDIR)
}
