package safepath

import (
	"errors"
	"fmt"
	"os"
)

var (
	// ErrDirSymlink reports that a no-follow directory open refused a symlink.
	ErrDirSymlink = errors.New("refusing to follow symlink")
	// ErrNotDirectory reports that a directory open target is not a directory.
	ErrNotDirectory = errors.New("not a directory")
	// ErrIsDirectory reports that a file operation targeted a directory.
	ErrIsDirectory = errors.New("is a directory")
)

type dirOpenError struct {
	path string
	kind error
	err  error
}

func (e *dirOpenError) Error() string {
	if e.err != nil {
		return fmt.Sprintf("open dir %s: %s: %v", e.path, e.kind.Error(), e.err)
	}
	return fmt.Sprintf("open dir %s: %s", e.path, e.kind.Error())
}

func (e *dirOpenError) Is(target error) bool {
	return target == e.kind
}

func (e *dirOpenError) Unwrap() error {
	return e.err
}

// IsDirSymlinkError reports whether err is a symlink refusal from a no-follow
// directory open.
func IsDirSymlinkError(err error) bool {
	return errors.Is(err, ErrDirSymlink)
}

// IsNotDirectoryError reports whether err indicates that a directory open
// target is not a directory.
func IsNotDirectoryError(err error) bool {
	return errors.Is(err, ErrNotDirectory)
}

// OpenDirNoFollowLstat opens path as a directory using an os.Lstat pre-check,
// os.Open, and a post-open f.Stat().IsDir() verification. It closes the opened
// handle if the post-open check fails.
func OpenDirNoFollowLstat(path string) (*os.File, error) {
	return openDirNoFollowLstat(path, os.Open)
}

func openDirNoFollowLstat(path string, openFn func(string) (*os.File, error)) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, &dirOpenError{
			path: path,
			kind: ErrDirSymlink,
		}
	}
	if !info.IsDir() {
		return nil, &dirOpenError{
			path: path,
			kind: ErrNotDirectory,
		}
	}
	f, err := openFn(path)
	if err != nil {
		return nil, err
	}
	statInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !statInfo.IsDir() {
		_ = f.Close()
		return nil, &dirOpenError{
			path: path,
			kind: ErrNotDirectory,
		}
	}
	return f, nil
}
