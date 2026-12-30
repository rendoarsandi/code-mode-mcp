//go:build !linux

package safepath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Root represents a workspace root directory for contained file writes and
// removals on non-Linux platforms.
type Root struct {
	mu   sync.RWMutex
	path string
	info os.FileInfo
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
	return &Root{path: cleanRoot, info: fi}, nil
}

// VerifyIdentity checks whether r.path still resolves to a non-symlink
// directory with the same identity recorded at OpenRoot time.
func (r *Root) VerifyIdentity() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	info := r.info
	path := r.path
	r.mu.RUnlock()
	if info == nil || path == "" {
		return false
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false
	}
	return os.SameFile(info, fi)
}

// Close invalidates the fallback root handle.
func (r *Root) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.info = nil
	r.mu.Unlock()
	return nil
}

// SupportsAtomicSingleWalk reports whether this Root supports atomic single-walk
// openat2 containment. Non-Linux targets always return false.
func (r *Root) SupportsAtomicSingleWalk() bool {
	return false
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

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.info == nil {
		return false, fmt.Errorf("write %s: root directory is closed", cleanTarget)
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

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.info == nil {
		return fmt.Errorf("remove %s: root directory is closed", cleanTarget)
	}

	if _, err := walkParentDirs(r.path, cleanTarget, dirSegs, false, "remove"); err != nil {
		return err
	}
	return removeFileLeaf(cleanTarget)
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
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.info == nil {
		return nil, nil, fmt.Errorf("read %s: root directory is closed", cleanTarget)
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
	rf := new(RegularFile)
	if err := r.OpenRegularFileRawInto(targetAbs, rf); err != nil {
		return nil, err
	}
	return rf, nil
}

// OpenRegularFileRawInto verifies containment and non-symlink parent
// directories, then opens targetAbs into dst without following symlinks or
// blocking on special files. On entry or error, dst is initialized to a closed
// sentinel state so dst.Close remains safe and idempotent.
func (r *Root) OpenRegularFileRawInto(targetAbs string, dst *RegularFile) error {
	if dst == nil {
		return errors.New("safepath: nil regular file destination")
	}
	dst.resetClosed()
	if r == nil {
		return errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	dirSegs, _, err := splitContainedPath(r.path, cleanTarget)
	if err != nil {
		return fmt.Errorf("read %s: %w", cleanTarget, err)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.info == nil {
		return fmt.Errorf("read %s: root directory is closed", cleanTarget)
	}
	if _, err := walkParentDirs(r.path, cleanTarget, dirSegs, false, "read"); err != nil {
		return err
	}
	return OpenRegularFileRawInto(cleanTarget, dst)
}

func (r *Root) validateDirTargetLocked(targetAbs string) (string, error) {
	cleanTarget := filepath.Clean(targetAbs)
	relPath, err := containedDirRelPath(r.path, cleanTarget)
	if err != nil {
		return "", fmt.Errorf("open dir %s: %w", cleanTarget, err)
	}
	if r.info == nil {
		return "", fmt.Errorf("open dir %s: root directory is closed", cleanTarget)
	}
	if relPath != "." {
		parentRel, _ := splitRelParentLeaf(relPath)
		if parentRel != "" {
			cur := r.path
			for _, seg := range strings.Split(parentRel, string(filepath.Separator)) {
				cur = filepath.Join(cur, seg)
				fi, err := os.Lstat(cur)
				if err != nil {
					return "", err
				}
				if fi.Mode()&os.ModeSymlink != 0 {
					return "", &dirOpenError{
						path: cleanTarget,
						kind: ErrDirSymlink,
					}
				}
				if !fi.IsDir() {
					return "", &dirOpenError{
						path: cleanTarget,
						kind: ErrNotDirectory,
					}
				}
			}
		}
	}
	return cleanTarget, nil
}

// OpenDirReadOnly verifies containment and non-symlink directories, then opens
// targetAbs read-only as a directory.
func (r *Root) OpenDirReadOnly(targetAbs string) (*os.File, error) {
	if r == nil {
		return nil, errors.New("safepath: nil root")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	cleanTarget, err := r.validateDirTargetLocked(targetAbs)
	if err != nil {
		return nil, err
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
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.info == nil {
		return nil, fmt.Errorf("lstat %s: root directory is closed", cleanTarget)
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
