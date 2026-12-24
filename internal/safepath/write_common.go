package safepath

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Path returns the cleaned root directory path associated with this Root.
func (r *Root) Path() string {
	if r == nil {
		return ""
	}
	return r.path
}

// WriteRegularFileContained opens rootDir via OpenRoot, writes data to
// targetAbs safely without following symlinks or blocking on special files, and
// closes the root.
func WriteRegularFileContained(rootDir, targetAbs string, data []byte, perm os.FileMode) (bool, error) {
	root, err := OpenRoot(rootDir)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	return root.WriteRegularFile(targetAbs, data, perm)
}

// RemoveFileContained opens rootDir via OpenRoot, removes targetAbs safely
// relative to the root without following parent symlinks, and closes the root.
func RemoveFileContained(rootDir, targetAbs string) error {
	root, err := OpenRoot(rootDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.RemoveFile(targetAbs)
}

// OpenRegularFileReadOnlyContained opens rootDir via OpenRoot, opens targetAbs
// read-only relative to the root without following symlinks or blocking on
// special files, verifies it is a regular file, and closes the root.
func OpenRegularFileReadOnlyContained(rootDir, targetAbs string) (*os.File, os.FileInfo, error) {
	root, err := OpenRoot(rootDir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	return root.OpenRegularFileReadOnly(targetAbs)
}

// OpenRegularFileRawContained opens rootDir via OpenRoot, opens targetAbs as a
// raw-FD RegularFile relative to the root without following symlinks or
// blocking on special files, and closes the root.
func OpenRegularFileRawContained(rootDir, targetAbs string) (*RegularFile, error) {
	root, err := OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.OpenRegularFileRaw(targetAbs)
}

// OpenRegularFileScanContained opens rootDir via OpenRoot, opens targetAbs as a
// stack-allocatable ScanFile relative to the root without following symlinks or
// blocking on special files, and closes the root.
func OpenRegularFileScanContained(rootDir, targetAbs string) (ScanFile, error) {
	root, err := OpenRoot(rootDir)
	if err != nil {
		return ScanFile{}, err
	}
	defer func() { _ = root.Close() }()
	return root.OpenRegularFileScan(targetAbs)
}

// OpenDirReadOnlyContained opens rootDir via OpenRoot, opens targetAbs as a
// directory relative to the root without following symlinks, and closes the
// root.
func OpenDirReadOnlyContained(rootDir, targetAbs string) (*os.File, error) {
	root, err := OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.OpenDirReadOnly(targetAbs)
}

// LstatContained opens rootDir via OpenRoot, stats targetAbs relative to the
// root without following symlinks, and closes the root.
func LstatContained(rootDir, targetAbs string) (os.FileInfo, error) {
	root, err := OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.Lstat(targetAbs)
}

func containedRelPath(rootDir, cleanTarget string) (string, error) {
	rel, ok := RelWithinRoot(rootDir, cleanTarget)
	if !ok {
		return "", fmt.Errorf("path %q escapes workspace root %q", cleanTarget, rootDir)
	}
	if rel == "" || rel == "." {
		return "", errors.New("is a directory")
	}
	const sep = byte(filepath.Separator)
	segStart := 0
	for i := 0; i <= len(rel); i++ {
		if i == len(rel) || rel[i] == sep {
			seg := rel[segStart:i]
			if seg == "" || seg == "." || seg == ".." {
				return "", fmt.Errorf("invalid path segment %q in %q", seg, cleanTarget)
			}
			segStart = i + 1
		}
	}
	return rel, nil
}

func containedDirRelPath(rootDir, cleanTarget string) (string, error) {
	rel, ok := RelWithinRoot(rootDir, cleanTarget)
	if !ok {
		return "", fmt.Errorf("path %q escapes workspace root %q", cleanTarget, rootDir)
	}
	if rel == "" || rel == "." {
		return ".", nil
	}
	const sep = byte(filepath.Separator)
	segStart := 0
	for i := 0; i <= len(rel); i++ {
		if i == len(rel) || rel[i] == sep {
			seg := rel[segStart:i]
			if seg == "" || seg == "." || seg == ".." {
				return "", fmt.Errorf("invalid path segment %q in %q", seg, cleanTarget)
			}
			segStart = i + 1
		}
	}
	return rel, nil
}

func validateCleanRelPath(rel string, allowDot bool) (string, error) {
	if rel == "" || rel == "." {
		if allowDot {
			return ".", nil
		}
		return "", errors.New("is a directory")
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q must be relative", rel)
	}
	const sep = byte(filepath.Separator)
	segStart := 0
	for i := 0; i <= len(rel); i++ {
		if i == len(rel) || rel[i] == sep || (sep != '/' && rel[i] == '/') {
			seg := rel[segStart:i]
			if seg == "" || seg == "." || seg == ".." {
				return "", fmt.Errorf("invalid path segment %q in %q", seg, rel)
			}
			segStart = i + 1
		} else if rel[i] == 0 {
			return "", fmt.Errorf("invalid NUL byte in %q", rel)
		}
	}
	return rel, nil
}

func splitRelParentLeaf(rel string) (parentRel, leaf string) {
	idx := strings.LastIndexByte(rel, byte(filepath.Separator))
	if idx < 0 {
		return "", rel
	}
	return rel[:idx], rel[idx+1:]
}

func splitContainedPath(rootDir, cleanTarget string) ([]string, string, error) {
	rel, err := containedRelPath(rootDir, cleanTarget)
	if err != nil {
		return nil, "", err
	}
	segs := strings.Split(rel, string(filepath.Separator))
	return segs[:len(segs)-1], segs[len(segs)-1], nil
}

type postTruncateWriteError struct {
	err error
}

func (e *postTruncateWriteError) Error() string {
	return e.err.Error()
}

func (e *postTruncateWriteError) Unwrap() error {
	return e.err
}

// WrapPostTruncateWriteError marks err as having occurred after the target
// regular file was truncated in place.
func WrapPostTruncateWriteError(err error) error {
	if err == nil {
		return nil
	}
	return &postTruncateWriteError{err: err}
}

// IsWriteAfterTruncate reports whether err occurred after the target regular
// file was truncated in place (for example, during Write or Close).
func IsWriteAfterTruncate(err error) bool {
	var target *postTruncateWriteError
	return errors.As(err, &target)
}

// writeOpenedRegularFile verifies that f refers to a regular file (not a
// directory or special file), truncates it, writes data checking for short
// writes, and closes f. It always closes f before returning.
func writeOpenedRegularFile(f *os.File, cleanTarget string, data []byte) error {
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	if info.IsDir() {
		_ = f.Close()
		return fmt.Errorf("write %s: is a directory", cleanTarget)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return fmt.Errorf("write %s: not a regular file", cleanTarget)
	}

	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return err
	}
	if len(data) > 0 {
		n, err := f.Write(data)
		if err != nil {
			_ = f.Close()
			return WrapPostTruncateWriteError(err)
		}
		if n != len(data) {
			_ = f.Close()
			return WrapPostTruncateWriteError(io.ErrShortWrite)
		}
	}
	if err := f.Close(); err != nil {
		return WrapPostTruncateWriteError(err)
	}
	return nil
}
