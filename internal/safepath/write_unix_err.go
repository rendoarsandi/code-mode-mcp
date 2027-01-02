//go:build unix

package safepath

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func isUnixSymlinkErrno(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK)
}

type typedFallbackError struct {
	msg     string
	kind    error
	pathErr *os.PathError
}

func (e *typedFallbackError) Error() string {
	return e.msg
}

func (e *typedFallbackError) Is(target error) bool {
	return target == e.kind
}

func (e *typedFallbackError) Unwrap() error {
	return e.pathErr
}

func parentSymlinkError(op, cleanTarget string) error {
	return &typedFallbackError{
		msg:     fmt.Sprintf("%s %s: refusing to follow symlink", op, cleanTarget),
		kind:    ErrDirSymlink,
		pathErr: &os.PathError{Op: op, Path: cleanTarget, Err: syscall.ELOOP},
	}
}

func parentNotDirError(op, cleanTarget, parent string) error {
	return &typedFallbackError{
		msg:     fmt.Sprintf("%s %s: parent %q is not a directory", op, cleanTarget, parent),
		kind:    ErrNotDirectory,
		pathErr: &os.PathError{Op: op, Path: cleanTarget, Err: syscall.ENOTDIR},
	}
}

// mapUnixWriteOpenError maps Unix open/openat errno values for special files,
// directories, and symlinks to consistent write error messages. It returns
// (mappedErr, true) when err matches ENXIO, EISDIR, ELOOP, or EMLINK, or
// (nil, false) otherwise so callers can apply their platform-appropriate
// fallback wrapping.
func mapUnixWriteOpenError(path string, err error) (error, bool) {
	if errors.Is(err, syscall.ENXIO) {
		return fmt.Errorf("write %s: not a regular file: %w", path, err), true
	}
	if errors.Is(err, syscall.EISDIR) {
		return fmt.Errorf("write %s: is a directory: %w", path, err), true
	}
	if isUnixSymlinkErrno(err) {
		return fmt.Errorf("write %s: refusing to follow symlink: %w", path, err), true
	}
	return nil, false
}

func formatReadOpenError(path string, err error) error {
	if isUnixSymlinkErrno(err) {
		return fmt.Errorf("read %s: refusing to follow symlink: %w", path, err)
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return err
	}
	return &os.PathError{Op: "open", Path: path, Err: err}
}

func formatDirOpenError(path string, err error) error {
	if isUnixSymlinkErrno(err) {
		return &dirOpenError{
			path: path,
			kind: ErrDirSymlink,
			err:  err,
		}
	}
	if errors.Is(err, syscall.ENOTDIR) {
		// On Darwin/BSD (and Linux openat without openat2), O_DIRECTORY|O_NOFOLLOW
		// on a leaf symlink can return ENOTDIR.
		if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return &dirOpenError{
				path: path,
				kind: ErrDirSymlink,
				err:  err,
			}
		}
		return &dirOpenError{
			path: path,
			kind: ErrNotDirectory,
			err:  err,
		}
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
