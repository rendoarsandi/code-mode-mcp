//go:build !linux

package safepath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Root represents a workspace root directory for contained file writes and
// removals on non-Linux platforms.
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

// Close is a no-op on non-Linux fallback platforms.
func (r *Root) Close() error {
	return nil
}

// WriteRegularFile verifies containment and non-symlink parent directories,
// opens the leaf safely via the platform leaf-open helper, verifies
// f.Stat().Mode().IsRegular(), and then truncates and writes data.
func (r *Root) WriteRegularFile(targetAbs string, data []byte, perm os.FileMode) (bool, error) {
	if r == nil {
		return false, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	dirSegs, _, err := splitContainedPath(r.path, cleanTarget)
	if err != nil {
		return false, fmt.Errorf("write %s: %w", cleanTarget, err)
	}

	createdParents, err := walkParentDirs(r.path, cleanTarget, dirSegs, true, "write")
	if err != nil {
		return createdParents, err
	}

	f, err := openWriteLeaf(cleanTarget, perm)
	if err != nil {
		return createdParents, err
	}
	if err := writeOpenedRegularFile(f, cleanTarget, data); err != nil {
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
	dirSegs, _, err := splitContainedPath(r.path, cleanTarget)
	if err != nil {
		return fmt.Errorf("remove %s: %w", cleanTarget, err)
	}

	if _, err := walkParentDirs(r.path, cleanTarget, dirSegs, false, "remove"); err != nil {
		return err
	}
	return os.Remove(cleanTarget)
}

// OpenRegularFileReadOnly verifies containment and non-symlink parent
// directories, then opens targetAbs read-only without following symlinks or
// blocking on special files.
func (r *Root) OpenRegularFileReadOnly(targetAbs string) (*os.File, os.FileInfo, error) {
	if r == nil {
		return nil, nil, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	dirSegs, _, err := splitContainedPath(r.path, cleanTarget)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", cleanTarget, err)
	}
	if _, err := walkParentDirs(r.path, cleanTarget, dirSegs, false, "read"); err != nil {
		return nil, nil, err
	}
	return OpenRegularFileReadOnly(cleanTarget)
}

// OpenRegularFileRaw verifies containment and non-symlink parent directories,
// then opens targetAbs as a RegularFile without following symlinks or blocking
// on special files.
func (r *Root) OpenRegularFileRaw(targetAbs string) (*RegularFile, error) {
	if r == nil {
		return nil, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	dirSegs, _, err := splitContainedPath(r.path, cleanTarget)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", cleanTarget, err)
	}
	if _, err := walkParentDirs(r.path, cleanTarget, dirSegs, false, "read"); err != nil {
		return nil, err
	}
	return OpenRegularFileRaw(cleanTarget)
}

// OpenDirReadOnly verifies containment and non-symlink directories, then opens
// targetAbs read-only as a directory.
func (r *Root) OpenDirReadOnly(targetAbs string) (*os.File, error) {
	if r == nil {
		return nil, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	relPath, err := containedDirRelPath(r.path, cleanTarget)
	if err != nil {
		return nil, fmt.Errorf("open dir %s: %w", cleanTarget, err)
	}
	if relPath != "." {
		dirSegs := strings.Split(relPath, string(filepath.Separator))
		if _, err := walkParentDirs(r.path, cleanTarget, dirSegs, false, "open dir"); err != nil {
			return nil, err
		}
	}
	return openDirReadOnlyFallback(cleanTarget)
}

// Lstat verifies containment and non-symlink parent directories, then stats
// targetAbs without following symlinks.
func (r *Root) Lstat(targetAbs string) (os.FileInfo, error) {
	if r == nil {
		return nil, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	relPath, err := containedDirRelPath(r.path, cleanTarget)
	if err != nil {
		return nil, fmt.Errorf("lstat %s: %w", cleanTarget, err)
	}
	if relPath != "." {
		parentRel, _ := splitRelParentLeaf(relPath)
		if parentRel != "" {
			dirSegs := strings.Split(parentRel, string(filepath.Separator))
			if _, err := walkParentDirs(r.path, cleanTarget, dirSegs, false, "lstat"); err != nil {
				return nil, err
			}
		}
	}
	return os.Lstat(cleanTarget)
}

// StatRegularFileSize verifies containment and non-symlink parent directories,
// stats targetAbs without following symlinks, verifies it is a regular file,
// and returns its byte size.
func (r *Root) StatRegularFileSize(targetAbs string) (int64, error) {
	if r == nil {
		return 0, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	dirSegs, _, err := splitContainedPath(r.path, cleanTarget)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", cleanTarget, err)
	}
	if _, err := walkParentDirs(r.path, cleanTarget, dirSegs, false, "read"); err != nil {
		return 0, err
	}
	info, err := os.Lstat(cleanTarget)
	if err != nil {
		return 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return 0, fmt.Errorf("read %s: refusing to follow symlink", cleanTarget)
	}
	if info.IsDir() {
		return 0, fmt.Errorf("read %s: is a directory", cleanTarget)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("read %s: not a regular file", cleanTarget)
	}
	return info.Size(), nil
}

// RegularFileStatCache is a lightweight wrapper around Root on non-Linux
// platforms.
type RegularFileStatCache struct {
	root *Root
}

// NewRegularFileStatCache creates a stat cache scoped to r.
func (r *Root) NewRegularFileStatCache() *RegularFileStatCache {
	return &RegularFileStatCache{root: r}
}

// StatRegularFileSize delegates to the underlying Root.
func (c *RegularFileStatCache) StatRegularFileSize(targetAbs string) (int64, error) {
	if c == nil || c.root == nil {
		return 0, errors.New("safepath: nil root")
	}
	return c.root.StatRegularFileSize(targetAbs)
}

// Close is a no-op on non-Linux fallback platforms.
func (c *RegularFileStatCache) Close() error {
	return nil
}

func walkParentDirs(rootPath, cleanTarget string, dirSegs []string, createMissing bool, op string) (bool, error) {
	cur := rootPath
	createdParents := false
	for _, seg := range dirSegs {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if createMissing && errors.Is(err, os.ErrNotExist) {
			mkErr := os.Mkdir(cur, 0o755)
			if mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return createdParents, mkErr
			}
			if mkErr == nil {
				createdParents = true
			}
			fi, err = os.Lstat(cur)
		}
		if err != nil {
			return createdParents, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return createdParents, fmt.Errorf("%s %s: refusing to follow symlink", op, cleanTarget)
		}
		if !fi.IsDir() {
			return createdParents, fmt.Errorf("%s %s: parent %q is not a directory", op, cleanTarget, cur)
		}
	}
	return createdParents, nil
}
