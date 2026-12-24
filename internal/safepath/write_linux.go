//go:build linux

package safepath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

const (
	// Linux openat2(2) syscall number (unified across Linux architectures since 5.6)
	// and resolve flags from <linux/openat2.h>.
	sysOpenat2        = 437
	resolveNoSymlinks = 0x04
	resolveBeneath    = 0x08
	// Linux O_PATH (010000000) opens a path descriptor without opening the
	// underlying object (so FIFOs never block and symlinks can be fstat'd with O_NOFOLLOW).
	linuxOPath = 0x200000
)

// openHow matches Linux struct open_how (24 bytes) for openat2(2).
type openHow struct {
	flags   uint64
	mode    uint64
	resolve uint64
}

var (
	// openat2Disabled latches to true if the kernel or seccomp policy rejects
	// openat2 with ENOSYS or EPERM, routing subsequent operations through
	// openParentDirAt.
	openat2Disabled atomic.Bool

	// openat2Call is overridden in unit tests to simulate ENOSYS/EPERM/EAGAIN/EXDEV.
	openat2Call = openat2WithEINTR
)

// Root holds a pinned directory file descriptor for a canonical workspace root.
// All file writes and removals performed through Root traverse path components
// relative to the pinned root descriptor with RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS
// (via openat2 on Linux 5.6+) or O_DIRECTORY|O_NOFOLLOW fallback so concurrent
// symlink swaps on intermediate directories or leaf files cannot escape the
// workspace root.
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
// On Linux 5.6+, it first attempts a single openat2 call with
// RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS and
// O_WRONLY|O_CREAT|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC (without O_TRUNC).
// If parent directories are missing (ENOENT), a concurrent rename race occurs
// (EAGAIN), or openat2 is unavailable (ENOSYS/EPERM), it falls back to creating
// missing intermediate directories via mkdirat and re-opening them with
// O_DIRECTORY|O_NOFOLLOW. The opened leaf is always verified to be a regular
// file via f.Stat() before truncating and writing.
// It returns createdParents=true if any intermediate directory was created.
func (r *Root) WriteRegularFile(targetAbs string, data []byte, perm os.FileMode) (bool, error) {
	if r == nil {
		return false, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	relPath, err := containedRelPath(r.path, cleanTarget)
	if err != nil {
		return false, fmt.Errorf("write %s: %w", cleanTarget, err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.fd < 0 {
		return false, fmt.Errorf("write %s: root directory is closed", cleanTarget)
	}

	flags := syscall.O_WRONLY | syscall.O_CREAT | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
	mode := uint32(perm.Perm())

	if !openat2Disabled.Load() {
		how := openHow{
			flags:   uint64(flags),
			mode:    uint64(mode),
			resolve: resolveBeneath | resolveNoSymlinks,
		}
		leafFD, openErr := openat2Call(r.fd, relPath, &how)
		if openErr == nil {
			f := os.NewFile(uintptr(leafFD), cleanTarget)
			if err := writeOpenedRegularFile(f, cleanTarget, data); err != nil {
				return false, err
			}
			return false, nil
		}
		if shouldDisableOpenat2(r.fd, openErr) {
			openat2Disabled.Store(true)
		} else if !errors.Is(openErr, syscall.ENOENT) && !errors.Is(openErr, syscall.EAGAIN) {
			return false, formatWriteOpenError(cleanTarget, openErr)
		}
	}

	dirSegs, leaf, err := splitContainedPath(r.path, cleanTarget)
	if err != nil {
		return false, fmt.Errorf("write %s: %w", cleanTarget, err)
	}

	parentFD, closeParent, createdParents, err := openParentDirAt(r.fd, dirSegs, true)
	if err != nil {
		return createdParents, formatWriteOpenError(cleanTarget, err)
	}
	if closeParent {
		defer func() { _ = syscall.Close(parentFD) }()
	}

	leafFD, err := openatWithEINTR(parentFD, leaf, flags, mode)
	if err != nil {
		return createdParents, formatWriteOpenError(cleanTarget, err)
	}

	f := os.NewFile(uintptr(leafFD), cleanTarget)
	if err := writeOpenedRegularFile(f, cleanTarget, data); err != nil {
		return createdParents, err
	}
	return createdParents, nil
}

// RemoveFile removes targetAbs relative to the pinned Root using unlinkat.
// For root-level files it unlinks directly against r.fd; for nested files it
// opens the parent directory with a single openat2 call
// (RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) or falls back to openParentDirAt with
// O_DIRECTORY|O_NOFOLLOW.
func (r *Root) RemoveFile(targetAbs string) error {
	if r == nil {
		return errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	relPath, err := containedRelPath(r.path, cleanTarget)
	if err != nil {
		return fmt.Errorf("remove %s: %w", cleanTarget, err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.fd < 0 {
		return fmt.Errorf("remove %s: root directory is closed", cleanTarget)
	}

	parentRel, leaf := splitRelParentLeaf(relPath)
	parentFD := r.fd
	closeParent := false
	if parentRel != "" {
		usedFastPath := false
		if !openat2Disabled.Load() {
			how := openHow{
				flags:   uint64(syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC),
				resolve: resolveBeneath | resolveNoSymlinks,
			}
			fd, openErr := openat2Call(r.fd, parentRel, &how)
			if openErr == nil {
				parentFD = fd
				closeParent = true
				usedFastPath = true
			} else if shouldDisableOpenat2(r.fd, openErr) {
				openat2Disabled.Store(true)
			} else if !errors.Is(openErr, syscall.EAGAIN) {
				return &os.PathError{Op: "remove", Path: cleanTarget, Err: openErr}
			}
		}
		if !usedFastPath {
			dirSegs := strings.Split(parentRel, string(filepath.Separator))
			var openErr error
			parentFD, closeParent, _, openErr = openParentDirAt(r.fd, dirSegs, false)
			if openErr != nil {
				return &os.PathError{Op: "remove", Path: cleanTarget, Err: openErr}
			}
		}
	}
	if closeParent {
		defer func() { _ = syscall.Close(parentFD) }()
	}

	if err := unlinkatWithEINTR(parentFD, leaf); err != nil {
		return &os.PathError{Op: "remove", Path: cleanTarget, Err: err}
	}
	return nil
}

// OpenRegularFileReadOnly opens targetAbs read-only relative to the pinned Root
// without following symlinks and without blocking on FIFOs/special files, then
// verifies via f.Stat() that the opened descriptor refers to a regular file.
func (r *Root) OpenRegularFileReadOnly(targetAbs string) (*os.File, os.FileInfo, error) {
	if r == nil {
		return nil, nil, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	relPath, err := containedRelPath(r.path, cleanTarget)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", cleanTarget, err)
	}
	leafFD, err := r.openReadOnlyLeafFD(cleanTarget, relPath)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(leafFD), cleanTarget)
	return verifyOpenedRegularFileReadOnly(f, cleanTarget)
}

// OpenRegularFileRaw opens targetAbs read-only relative to the pinned Root
// without following symlinks and without blocking on FIFOs/special files,
// verifies via fstat that the opened descriptor refers to a regular file, and
// returns a raw-FD RegularFile handle.
func (r *Root) OpenRegularFileRaw(targetAbs string) (*RegularFile, error) {
	if r == nil {
		return nil, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	relPath, err := containedRelPath(r.path, cleanTarget)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", cleanTarget, err)
	}
	leafFD, err := r.openReadOnlyLeafFD(cleanTarget, relPath)
	if err != nil {
		return nil, err
	}
	return fstatRegularFileRaw(leafFD, cleanTarget)
}

// OpenDirReadOnly opens targetAbs as a directory relative to the pinned Root
// using openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) with
// O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC, or falls back to step-by-step
// openParentDirAt with O_DIRECTORY|O_NOFOLLOW.
func (r *Root) OpenDirReadOnly(targetAbs string) (*os.File, error) {
	if r == nil {
		return nil, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	relPath, err := containedDirRelPath(r.path, cleanTarget)
	if err != nil {
		return nil, fmt.Errorf("open dir %s: %w", cleanTarget, err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.fd < 0 {
		return nil, fmt.Errorf("open dir %s: root directory is closed", cleanTarget)
	}

	const dirFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

	if !openat2Disabled.Load() {
		how := openHow{
			flags:   uint64(dirFlags),
			resolve: resolveBeneath | resolveNoSymlinks,
		}
		dirFD, openErr := openat2Call(r.fd, relPath, &how)
		if openErr == nil {
			return os.NewFile(uintptr(dirFD), cleanTarget), nil
		}
		if shouldDisableOpenat2(r.fd, openErr) {
			openat2Disabled.Store(true)
		} else if !errors.Is(openErr, syscall.EAGAIN) {
			return nil, formatDirOpenError(cleanTarget, openErr)
		}
	}

	if relPath == "." {
		dirFD, openErr := openatWithEINTR(r.fd, ".", dirFlags, 0)
		if openErr != nil {
			return nil, formatDirOpenError(cleanTarget, openErr)
		}
		return os.NewFile(uintptr(dirFD), cleanTarget), nil
	}

	dirSegs := strings.Split(relPath, string(filepath.Separator))
	dirFD, _, _, openErr := openParentDirAt(r.fd, dirSegs, false)
	if openErr != nil {
		return nil, formatDirOpenError(cleanTarget, openErr)
	}
	return os.NewFile(uintptr(dirFD), cleanTarget), nil
}

// Lstat stats targetAbs relative to the pinned Root without following symlinks
// and without blocking on FIFOs/special files. On Linux 5.6+, it uses a single
// openat2 call with O_PATH|O_NOFOLLOW|O_CLOEXEC and
// RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS, then calls f.Stat() on the descriptor.
// If openat2 is disabled or returns EAGAIN, it falls back to openParentDirAt
// and openat with O_PATH|O_NOFOLLOW|O_CLOEXEC.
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
	if r.fd < 0 {
		return nil, fmt.Errorf("lstat %s: root directory is closed", cleanTarget)
	}

	const lstatFlags = linuxOPath | syscall.O_NOFOLLOW | syscall.O_CLOEXEC

	if !openat2Disabled.Load() {
		how := openHow{
			flags:   uint64(lstatFlags),
			resolve: resolveBeneath | resolveNoSymlinks,
		}
		fd, openErr := openat2Call(r.fd, relPath, &how)
		if openErr == nil {
			return statOpenedPathFD(fd, cleanTarget)
		}
		if shouldDisableOpenat2(r.fd, openErr) {
			openat2Disabled.Store(true)
		} else if !errors.Is(openErr, syscall.EAGAIN) {
			return nil, formatLstatError(cleanTarget, openErr)
		}
	}

	if relPath == "." {
		fd, openErr := openatWithEINTR(r.fd, ".", lstatFlags, 0)
		if openErr != nil {
			return nil, formatLstatError(cleanTarget, openErr)
		}
		return statOpenedPathFD(fd, cleanTarget)
	}

	parentRel, leaf := splitRelParentLeaf(relPath)
	parentFD := r.fd
	closeParent := false
	if parentRel != "" {
		dirSegs := strings.Split(parentRel, string(filepath.Separator))
		var openErr error
		parentFD, closeParent, _, openErr = openParentDirAt(r.fd, dirSegs, false)
		if openErr != nil {
			return nil, formatLstatError(cleanTarget, openErr)
		}
		if closeParent {
			defer func() { _ = syscall.Close(parentFD) }()
		}
	}

	fd, openErr := openatWithEINTR(parentFD, leaf, lstatFlags, 0)
	if openErr != nil {
		return nil, formatLstatError(cleanTarget, openErr)
	}
	return statOpenedPathFD(fd, cleanTarget)
}

func statOpenedPathFD(fd int, cleanTarget string) (os.FileInfo, error) {
	f := os.NewFile(uintptr(fd), cleanTarget)
	info, err := f.Stat()
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	return info, nil
}

const maxCachedStatParentFDs = 64

// StatRegularFileSize stats targetAbs relative to the pinned Root without
// opening the leaf file, verifies it is a regular file (rejecting directories,
// symlinks, and special files without blocking), and returns its byte size.
func (r *Root) StatRegularFileSize(targetAbs string) (int64, error) {
	if r == nil {
		return 0, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	relPath, err := containedRelPath(r.path, cleanTarget)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", cleanTarget, err)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.fd < 0 {
		return 0, fmt.Errorf("read %s: root directory is closed", cleanTarget)
	}

	parentRel, leaf := splitRelParentLeaf(relPath)
	if parentRel == "" {
		return statRegularFileSizeAt(r.fd, leaf, cleanTarget)
	}

	parentFD, err := r.openParentPathFDLocked(parentRel, cleanTarget)
	if err != nil {
		return 0, err
	}
	defer func() { _ = syscall.Close(parentFD) }()
	return statRegularFileSizeAt(parentFD, leaf, cleanTarget)
}

// RegularFileStatCache caches pinned O_PATH parent directory descriptors
// relative to a Root so repeated StatRegularFileSize calls on sibling files
// perform only fstatat with zero leaf opens. It is safe for concurrent use;
// callers must call Close when finished.
type RegularFileStatCache struct {
	root   *Root
	mu     sync.RWMutex
	closed bool
	dirs   map[string]int
}

// NewRegularFileStatCache creates a cache of pinned parent directory
// descriptors scoped to r. Callers must Close the returned cache before
// closing r.
func (r *Root) NewRegularFileStatCache() *RegularFileStatCache {
	return &RegularFileStatCache{
		root: r,
	}
}

// StatRegularFileSize stats targetAbs relative to the cache's Root, reusing
// pinned parent directory descriptors when available.
func (c *RegularFileStatCache) StatRegularFileSize(targetAbs string) (int64, error) {
	if c == nil || c.root == nil {
		return 0, errors.New("safepath: nil root")
	}
	cleanTarget := filepath.Clean(targetAbs)
	relPath, err := containedRelPath(c.root.path, cleanTarget)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", cleanTarget, err)
	}

	parentRel, leaf := splitRelParentLeaf(relPath)
	if parentRel == "" {
		c.mu.RLock()
		closed := c.closed
		c.mu.RUnlock()
		if closed {
			return 0, fmt.Errorf("read %s: stat cache is closed", cleanTarget)
		}
		c.root.mu.RLock()
		defer c.root.mu.RUnlock()
		if c.root.fd < 0 {
			return 0, fmt.Errorf("read %s: root directory is closed", cleanTarget)
		}
		return statRegularFileSizeAt(c.root.fd, leaf, cleanTarget)
	}

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return 0, fmt.Errorf("read %s: stat cache is closed", cleanTarget)
	}
	if parentFD, ok := c.dirs[parentRel]; ok {
		size, statErr := statRegularFileSizeAt(parentFD, leaf, cleanTarget)
		c.mu.RUnlock()
		return size, statErr
	}
	c.mu.RUnlock()

	c.root.mu.RLock()
	if c.root.fd < 0 {
		c.root.mu.RUnlock()
		return 0, fmt.Errorf("read %s: root directory is closed", cleanTarget)
	}
	parentFD, err := c.root.openParentPathFDLocked(parentRel, cleanTarget)
	c.root.mu.RUnlock()
	if err != nil {
		return 0, err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = syscall.Close(parentFD)
		return 0, fmt.Errorf("read %s: stat cache is closed", cleanTarget)
	}
	if existingFD, ok := c.dirs[parentRel]; ok {
		size, statErr := statRegularFileSizeAt(existingFD, leaf, cleanTarget)
		c.mu.Unlock()
		_ = syscall.Close(parentFD)
		return size, statErr
	}
	if len(c.dirs) < maxCachedStatParentFDs {
		if c.dirs == nil {
			c.dirs = make(map[string]int, 8)
		}
		c.dirs[parentRel] = parentFD
		size, statErr := statRegularFileSizeAt(parentFD, leaf, cleanTarget)
		c.mu.Unlock()
		return size, statErr
	}
	c.mu.Unlock()

	defer func() { _ = syscall.Close(parentFD) }()
	return statRegularFileSizeAt(parentFD, leaf, cleanTarget)
}

// Close releases all cached parent directory descriptors.
func (c *RegularFileStatCache) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	var firstErr error
	for k, fd := range c.dirs {
		if err := syscall.Close(fd); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(c.dirs, k)
	}
	c.dirs = nil
	return firstErr
}

func (r *Root) openParentPathFDLocked(parentRel, cleanTarget string) (int, error) {
	if !openat2Disabled.Load() {
		how := openHow{
			flags:   uint64(linuxOPath | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC),
			resolve: resolveBeneath | resolveNoSymlinks,
		}
		fd, openErr := openat2Call(r.fd, parentRel, &how)
		if openErr == nil {
			return fd, nil
		}
		if shouldDisableOpenat2(r.fd, openErr) {
			openat2Disabled.Store(true)
		} else if !errors.Is(openErr, syscall.EAGAIN) {
			return -1, formatReadOpenError(cleanTarget, openErr)
		}
	}

	dirSegs := strings.Split(parentRel, string(filepath.Separator))
	parentFD, _, _, openErr := openParentDirAt(r.fd, dirSegs, false)
	if openErr != nil {
		return -1, formatReadOpenError(cleanTarget, openErr)
	}
	return parentFD, nil
}

func statRegularFileSizeAt(dirFD int, leaf, cleanTarget string) (int64, error) {
	var st syscall.Stat_t
	if err := fstatatNoFollowWithEINTR(dirFD, leaf, &st); err != nil {
		return 0, &os.PathError{Op: "stat", Path: cleanTarget, Err: err}
	}
	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFREG:
		return int64(st.Size), nil
	case syscall.S_IFDIR:
		return 0, fmt.Errorf("read %s: is a directory", cleanTarget)
	case syscall.S_IFLNK:
		return 0, fmt.Errorf("read %s: refusing to follow symlink: %w", cleanTarget, syscall.ELOOP)
	default:
		return 0, fmt.Errorf("read %s: not a regular file", cleanTarget)
	}
}

func (r *Root) openReadOnlyLeafFD(cleanTarget, relPath string) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.fd < 0 {
		return -1, fmt.Errorf("read %s: root directory is closed", cleanTarget)
	}

	const flags = syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC

	if !openat2Disabled.Load() {
		how := openHow{
			flags:   uint64(flags),
			resolve: resolveBeneath | resolveNoSymlinks,
		}
		leafFD, openErr := openat2Call(r.fd, relPath, &how)
		if openErr == nil {
			return leafFD, nil
		}
		if shouldDisableOpenat2(r.fd, openErr) {
			openat2Disabled.Store(true)
		} else if !errors.Is(openErr, syscall.EAGAIN) {
			return -1, formatReadOpenError(cleanTarget, openErr)
		}
	}

	parentRel, leaf := splitRelParentLeaf(relPath)
	parentFD := r.fd
	closeParent := false
	if parentRel != "" {
		dirSegs := strings.Split(parentRel, string(filepath.Separator))
		var openErr error
		parentFD, closeParent, _, openErr = openParentDirAt(r.fd, dirSegs, false)
		if openErr != nil {
			return -1, formatReadOpenError(cleanTarget, openErr)
		}
		if closeParent {
			defer func() { _ = syscall.Close(parentFD) }()
		}
	}

	leafFD, err := openatWithEINTR(parentFD, leaf, flags, 0)
	if err != nil {
		return -1, formatReadOpenError(cleanTarget, err)
	}
	return leafFD, nil
}

func formatReadOpenError(path string, err error) error {
	if errors.Is(err, syscall.ELOOP) {
		return fmt.Errorf("read %s: refusing to follow symlink: %w", path, err)
	}
	return &os.PathError{Op: "open", Path: path, Err: err}
}

func formatDirOpenError(path string, err error) error {
	if errors.Is(err, syscall.ELOOP) {
		return fmt.Errorf("open dir %s: refusing to follow symlink: %w", path, err)
	}
	return &os.PathError{Op: "open", Path: path, Err: err}
}

func formatLstatError(path string, err error) error {
	if errors.Is(err, syscall.ELOOP) {
		return fmt.Errorf("lstat %s: refusing to follow symlink: %w", path, err)
	}
	return &os.PathError{Op: "lstat", Path: path, Err: err}
}

func shouldDisableOpenat2(rootFD int, openErr error) bool {
	if errors.Is(openErr, syscall.ENOSYS) {
		return true
	}
	if !errors.Is(openErr, syscall.EPERM) {
		return false
	}
	// Distinguish syscall-level seccomp EPERM from target-specific EPERM
	// (e.g. immutable file or fs.protected_regular) by probing "." under rootFD.
	probeHow := openHow{
		flags:   uint64(syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_CLOEXEC),
		resolve: resolveBeneath | resolveNoSymlinks,
	}
	probeFD, probeErr := openat2Call(rootFD, ".", &probeHow)
	if probeErr == nil {
		_ = syscall.Close(probeFD)
		return false
	}
	return errors.Is(probeErr, syscall.ENOSYS) || errors.Is(probeErr, syscall.EPERM)
}

func openat2WithEINTR(dirfd int, path string, how *openHow) (int, error) {
	pathPtr, err := syscall.BytePtrFromString(path)
	if err != nil {
		return -1, err
	}
	for {
		fd, _, errno := syscall.Syscall6(
			sysOpenat2,
			uintptr(dirfd),
			uintptr(unsafe.Pointer(pathPtr)),
			uintptr(unsafe.Pointer(how)),
			unsafe.Sizeof(*how),
			0,
			0,
		)
		runtime.KeepAlive(pathPtr)
		runtime.KeepAlive(how)
		if errno == 0 {
			return int(fd), nil
		}
		if errno != syscall.EINTR {
			return -1, errno
		}
	}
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
