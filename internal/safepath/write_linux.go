//go:build linux

package safepath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// Root holds a pinned directory file descriptor for a canonical workspace root.
// All file writes and removals performed through Root traverse path components
// relative to the pinned root descriptor with O_DIRECTORY|O_NOFOLLOW so
// concurrent symlink swaps on intermediate directories or leaf files cannot
// escape the workspace root.
type Root struct {
	mu   sync.RWMutex
	path string
	fd   int
}

// OpenRoot opens rootDir as a pinned directory descriptor without following
// symlinks. rootDir must be an absolute path to an existing directory.
func OpenRoot(rootDir string) (*Root, error) {
	cleanRoot := filepath.Clean(rootDir)
	if !filepath.IsAbs(cleanRoot) {
		return nil, fmt.Errorf("safepath: root %q must be an absolute path", rootDir)
	}
	fd, err := openWithEINTR(cleanRoot, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: cleanRoot, Err: err}
	}
	return &Root{
		path: cleanRoot,
		fd:   fd,
	}, nil
}

// Close releases the pinned root directory file descriptor.
func (r *Root) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fd < 0 {
		return nil
	}
	fd := r.fd
	r.fd = -1
	return syscall.Close(fd)
}

// WriteRegularFile writes data to targetAbs relative to the pinned Root.
// Missing intermediate directories inside the root are created via mkdirat and
// re-opened with O_DIRECTORY|O_NOFOLLOW. The leaf file is opened with
// O_WRONLY|O_CREAT|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC (without O_TRUNC), verified
// to be a regular file via f.Stat(), and only then truncated and written.
// It returns createdParents=true if any intermediate directory was created.
func (r *Root) WriteRegularFile(targetAbs string, data []byte, perm os.FileMode) (bool, error) {
	if r == nil {
		return false, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	dirSegs, leaf, err := splitContainedPath(r.path, cleanTarget)
	if err != nil {
		return false, fmt.Errorf("write %s: %w", cleanTarget, err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.fd < 0 {
		return false, fmt.Errorf("write %s: root directory is closed", cleanTarget)
	}

	parentFD, closeParent, createdParents, err := openParentDirAt(r.fd, dirSegs, true)
	if err != nil {
		return createdParents, formatWriteOpenError(cleanTarget, err)
	}
	if closeParent {
		defer func() { _ = syscall.Close(parentFD) }()
	}

	flags := syscall.O_WRONLY | syscall.O_CREAT | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
	leafFD, err := openatWithEINTR(parentFD, leaf, flags, uint32(perm.Perm()))
	if err != nil {
		return createdParents, formatWriteOpenError(cleanTarget, err)
	}

	f := os.NewFile(uintptr(leafFD), cleanTarget)
	if err := writeOpenedRegularFile(f, cleanTarget, data); err != nil {
		return createdParents, err
	}
	return createdParents, nil
}

// RemoveFile removes targetAbs relative to the pinned Root using unlinkat after
// walking all intermediate directories with O_DIRECTORY|O_NOFOLLOW.
func (r *Root) RemoveFile(targetAbs string) error {
	if r == nil {
		return errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	dirSegs, leaf, err := splitContainedPath(r.path, cleanTarget)
	if err != nil {
		return fmt.Errorf("remove %s: %w", cleanTarget, err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.fd < 0 {
		return fmt.Errorf("remove %s: root directory is closed", cleanTarget)
	}

	parentFD, closeParent, _, err := openParentDirAt(r.fd, dirSegs, false)
	if err != nil {
		return &os.PathError{Op: "remove", Path: cleanTarget, Err: err}
	}
	if closeParent {
		defer func() { _ = syscall.Close(parentFD) }()
	}

	if err := unlinkatWithEINTR(parentFD, leaf); err != nil {
		return &os.PathError{Op: "remove", Path: cleanTarget, Err: err}
	}
	return nil
}

func openParentDirAt(rootFD int, dirSegs []string, createMissing bool) (fd int, closeFD bool, created bool, err error) {
	curFD := rootFD
	curOwned := false
	dirFlags := syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

	for _, seg := range dirSegs {
		nextFD, openErr := openatWithEINTR(curFD, seg, dirFlags, 0)
		if openErr != nil && createMissing && errors.Is(openErr, syscall.ENOENT) {
			mkErr := mkdiratWithEINTR(curFD, seg, 0o755)
			if mkErr != nil && !errors.Is(mkErr, syscall.EEXIST) {
				if curOwned {
					_ = syscall.Close(curFD)
				}
				return -1, false, created, mkErr
			}
			if mkErr == nil {
				created = true
			}
			nextFD, openErr = openatWithEINTR(curFD, seg, dirFlags, 0)
		}
		if openErr != nil {
			if curOwned {
				_ = syscall.Close(curFD)
			}
			return -1, false, created, openErr
		}
		if curOwned {
			_ = syscall.Close(curFD)
		}
		curFD = nextFD
		curOwned = true
	}
	return curFD, curOwned, created, nil
}

func formatWriteOpenError(path string, err error) error {
	if mapped, ok := mapUnixWriteOpenError(path, err); ok {
		return mapped
	}
	return &os.PathError{Op: "open", Path: path, Err: err}
}

func openWithEINTR(path string, mode int, perm uint32) (int, error) {
	for {
		fd, err := syscall.Open(path, mode, perm)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}

func openatWithEINTR(dirfd int, path string, flags int, mode uint32) (int, error) {
	for {
		fd, err := syscall.Openat(dirfd, path, flags, mode)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}

func mkdiratWithEINTR(dirfd int, path string, mode uint32) error {
	for {
		err := syscall.Mkdirat(dirfd, path, mode)
		if err != syscall.EINTR {
			return err
		}
	}
}

func unlinkatWithEINTR(dirfd int, path string) error {
	for {
		err := syscall.Unlinkat(dirfd, path)
		if err != syscall.EINTR {
			return err
		}
	}
}
