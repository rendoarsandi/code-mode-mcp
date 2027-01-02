//go:build !unix

package safepath

import (
	"errors"
	"fmt"
	"os"
)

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
		pathErr: &os.PathError{Op: op, Path: cleanTarget, Err: ErrDirSymlink},
	}
}

func parentNotDirError(op, cleanTarget, parent string) error {
	return &typedFallbackError{
		msg:     fmt.Sprintf("%s %s: parent %q is not a directory", op, cleanTarget, parent),
		kind:    ErrNotDirectory,
		pathErr: &os.PathError{Op: op, Path: cleanTarget, Err: ErrNotDirectory},
	}
}

// openWriteLeaf checks via os.Lstat that an existing leaf is neither a symlink,
// directory, nor non-regular file, then opens cleanTarget for writing (without
// O_TRUNC).
func openWriteLeaf(cleanTarget string, perm os.FileMode) (*os.File, error) {
	if fi, err := os.Lstat(cleanTarget); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, &typedFallbackError{
				msg:     fmt.Sprintf("write %s: refusing to follow symlink", cleanTarget),
				kind:    ErrDirSymlink,
				pathErr: &os.PathError{Op: "write", Path: cleanTarget, Err: ErrDirSymlink},
			}
		}
		if fi.IsDir() {
			return nil, &typedFallbackError{
				msg:     fmt.Sprintf("write %s: is a directory", cleanTarget),
				kind:    ErrIsDirectory,
				pathErr: &os.PathError{Op: "write", Path: cleanTarget, Err: ErrIsDirectory},
			}
		}
		if !fi.Mode().IsRegular() {
			return nil, &os.PathError{Op: "write", Path: cleanTarget, Err: errors.New("not a regular file")}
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
		return &typedFallbackError{
			msg:     fmt.Sprintf("remove %s: is a directory", cleanTarget),
			kind:    ErrIsDirectory,
			pathErr: &os.PathError{Op: "remove", Path: cleanTarget, Err: ErrIsDirectory},
		}
	}
	return os.Remove(cleanTarget)
}

func openDirReadOnlyFallback(cleanTarget string) (*os.File, error) {
	return OpenDirNoFollow(cleanTarget)
}

// IsOpenFirstFallbackErr reports whether err from an atomic single-walk open
// should fall back to canonical path resolution. Non-Unix targets do not use
// the openat2 single-walk fast path and always return false.
func IsOpenFirstFallbackErr(err error) bool {
	return false
}
