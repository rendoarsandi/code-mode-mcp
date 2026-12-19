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

func splitContainedPath(rootDir, cleanTarget string) ([]string, string, error) {
	rel, ok := RelWithinRoot(rootDir, cleanTarget)
	if !ok {
		return nil, "", fmt.Errorf("path %q escapes workspace root %q", cleanTarget, rootDir)
	}
	if rel == "" || rel == "." {
		return nil, "", errors.New("is a directory")
	}
	segs := strings.Split(rel, string(filepath.Separator))
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return nil, "", fmt.Errorf("invalid path segment %q in %q", seg, cleanTarget)
		}
	}
	return segs[:len(segs)-1], segs[len(segs)-1], nil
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
			return err
		}
		if n != len(data) {
			_ = f.Close()
			return io.ErrShortWrite
		}
	}
	return f.Close()
}
