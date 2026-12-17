//go:build unix && !linux

package safepath

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Root represents a workspace root directory for contained file writes and
// removals on Unix platforms without stdlib syscall.Openat (e.g., macOS/BSD).
type Root struct {
	path string
}

// OpenRoot validates that rootDir is an absolute path to an existing directory.
func OpenRoot(rootDir string) (*Root, error) {
	cleanRoot := filepath.Clean(rootDir)
	if !filepath.IsAbs(cleanRoot) {
		return nil, fmt.Errorf("safepath: root %q must be an absolute path", rootDir)
	}
	fi, err := os.Lstat(cleanRoot)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return nil, fmt.Errorf("safepath: root %q is not a directory", cleanRoot)
	}
	return &Root{path: cleanRoot}, nil
}

// Path returns the cleaned root directory path associated with this Root.
func (r *Root) Path() string {
	if r == nil {
		return ""
	}
	return r.path
}

// Close is a no-op on fallback Unix platforms.
func (r *Root) Close() error {
	return nil
}

// WriteRegularFile verifies containment and non-symlink parent directories,
// opens the leaf with O_WRONLY|O_CREATE|O_NOFOLLOW|O_NONBLOCK (without
// O_TRUNC), verifies f.Stat().Mode().IsRegular(), and then truncates and writes.
func (r *Root) WriteRegularFile(targetAbs string, data []byte, perm os.FileMode) (bool, error) {
	if r == nil {
		return false, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	rel, ok := RelWithinRoot(r.path, cleanTarget)
	if !ok {
		return false, fmt.Errorf("write %s: path %q escapes workspace root %q", cleanTarget, cleanTarget, r.path)
	}
	if rel == "" || rel == "." {
		return false, fmt.Errorf("write %s: is a directory", cleanTarget)
	}

	segs := strings.Split(rel, string(filepath.Separator))
	cur := r.path
	createdParents := false
	for _, seg := range segs[:len(segs)-1] {
		if seg == "" || seg == "." || seg == ".." {
			return createdParents, fmt.Errorf("write %s: invalid path segment %q", cleanTarget, seg)
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := os.Mkdir(cur, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return createdParents, mkErr
			}
			createdParents = true
			fi, err = os.Lstat(cur)
		}
		if err != nil {
			return createdParents, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return createdParents, fmt.Errorf("write %s: refusing to follow symlink", cleanTarget)
		}
		if !fi.IsDir() {
			return createdParents, fmt.Errorf("write %s: parent %q is not a directory", cleanTarget, cur)
		}
	}

	f, err := os.OpenFile(cleanTarget, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, perm.Perm())
	if err != nil {
		if errors.Is(err, syscall.ENXIO) {
			return createdParents, fmt.Errorf("write %s: not a regular file: %w", cleanTarget, err)
		}
		if errors.Is(err, syscall.EISDIR) {
			return createdParents, fmt.Errorf("write %s: is a directory: %w", cleanTarget, err)
		}
		if errors.Is(err, syscall.ELOOP) {
			return createdParents, fmt.Errorf("write %s: refusing to follow symlink: %w", cleanTarget, err)
		}
		return createdParents, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return createdParents, err
	}
	if info.IsDir() {
		_ = f.Close()
		return createdParents, fmt.Errorf("write %s: is a directory", cleanTarget)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return createdParents, fmt.Errorf("write %s: not a regular file", cleanTarget)
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return createdParents, err
	}
	if len(data) > 0 {
		n, err := f.Write(data)
		if err != nil {
			_ = f.Close()
			return createdParents, err
		}
		if n != len(data) {
			_ = f.Close()
			return createdParents, io.ErrShortWrite
		}
	}
	if err := f.Close(); err != nil {
		return createdParents, err
	}
	return createdParents, nil
}

// RemoveFile removes targetAbs inside the root after verifying no parent
// directory is a symlink.
func (r *Root) RemoveFile(targetAbs string) error {
	if r == nil {
		return errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	rel, ok := RelWithinRoot(r.path, cleanTarget)
	if !ok {
		return fmt.Errorf("remove %s: path %q escapes workspace root %q", cleanTarget, cleanTarget, r.path)
	}
	if rel == "" || rel == "." {
		return fmt.Errorf("remove %s: is a directory", cleanTarget)
	}
	segs := strings.Split(rel, string(filepath.Separator))
	cur := r.path
	for _, seg := range segs[:len(segs)-1] {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("remove %s: refusing to follow symlink", cleanTarget)
		}
		if !fi.IsDir() {
			return fmt.Errorf("remove %s: parent %q is not a directory", cleanTarget, cur)
		}
	}
	return os.Remove(cleanTarget)
}

// WriteRegularFileContained opens rootDir via OpenRoot and writes data safely.
func WriteRegularFileContained(rootDir, targetAbs string, data []byte, perm os.FileMode) (bool, error) {
	root, err := OpenRoot(rootDir)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	return root.WriteRegularFile(targetAbs, data, perm)
}

// RemoveFileContained opens rootDir via OpenRoot and removes targetAbs safely.
func RemoveFileContained(rootDir, targetAbs string) error {
	root, err := OpenRoot(rootDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.RemoveFile(targetAbs)
}
