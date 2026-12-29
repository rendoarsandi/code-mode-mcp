//go:build unix

package safepath

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"syscall"
)

// RegularFile is a lightweight read-only regular file handle backed directly by
// an OS file descriptor on Unix. Unlike *os.File, it avoids runtime poller
// registration (epoll_ctl), finalizer setup, and os.FileInfo heap allocations
// on hot parallel scan paths.
type RegularFile struct {
	fdPlusOne atomic.Int64
	size      int64
	path      string
}

func (r *RegularFile) resetClosed() {
	r.fdPlusOne.Store(0)
	r.size = 0
	r.path = ""
}

// OpenRegularFileRaw opens path read-only without following symlinks and
// without blocking on FIFOs/special files, verifies via fstat that the opened
// descriptor refers to a regular file, and returns a raw-FD RegularFile handle.
func OpenRegularFileRaw(path string) (*RegularFile, error) {
	rf := new(RegularFile)
	if err := OpenRegularFileRawInto(path, rf); err != nil {
		return nil, err
	}
	return rf, nil
}

// OpenRegularFileRawInto opens path read-only without following symlinks and
// without blocking on FIFOs/special files, verifies via fstat that the opened
// descriptor refers to a regular file, and populates dst in place.
// On entry or error, dst is initialized to a closed sentinel state so dst.Close
// remains safe and idempotent.
func OpenRegularFileRawInto(path string, dst *RegularFile) error {
	if dst == nil {
		return errors.New("safepath: nil regular file destination")
	}
	dst.resetClosed()
	fd, err := openWithEINTR(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return formatReadOpenError(path, err)
	}
	return fstatRegularFileRawInto(fd, path, dst)
}

func fstatRegularFileRawInto(fd int, path string, dst *RegularFile) error {
	var (
		st  syscall.Stat_t
		err error
	)
	for {
		err = syscall.Fstat(fd, &st)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		_ = syscall.Close(fd)
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}

	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		_ = syscall.Close(fd)
		return fmt.Errorf("read %s: is a directory", path)
	case syscall.S_IFREG:
		// Regular file: keep descriptor open.
	default:
		_ = syscall.Close(fd)
		return fmt.Errorf("read %s: not a regular file", path)
	}

	dst.size = int64(st.Size)
	dst.path = path
	dst.fdPlusOne.Store(int64(fd) + 1)
	return nil
}

// Read reads up to len(p) bytes from the underlying file descriptor, retrying
// on EINTR and mapping a zero-byte read to io.EOF.
func (r *RegularFile) Read(p []byte) (int, error) {
	if r == nil {
		return 0, os.ErrClosed
	}
	fdPlusOne := r.fdPlusOne.Load()
	if fdPlusOne <= 0 {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	fd := int(fdPlusOne - 1)
	for {
		n, err := syscall.Read(fd, p)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			if n < 0 {
				n = 0
			}
			return n, &os.PathError{Op: "read", Path: r.path, Err: err}
		}
		if n == 0 {
			return 0, io.EOF
		}
		return n, nil
	}
}

// Seek sets the offset for the next Read on the underlying file descriptor,
// retrying on EINTR.
func (r *RegularFile) Seek(offset int64, whence int) (int64, error) {
	if r == nil {
		return 0, os.ErrClosed
	}
	fdPlusOne := r.fdPlusOne.Load()
	if fdPlusOne <= 0 {
		return 0, os.ErrClosed
	}
	fd := int(fdPlusOne - 1)
	for {
		n, err := syscall.Seek(fd, offset, whence)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return 0, &os.PathError{Op: "seek", Path: r.path, Err: err}
		}
		return n, nil
	}
}

// Size returns the file size observed by fstat when the file was opened.
func (r *RegularFile) Size() int64 {
	if r == nil {
		return 0
	}
	return r.size
}

// Close closes the underlying file descriptor. Close is idempotent so repeated
// calls never close a descriptor number reused by another open.
func (r *RegularFile) Close() error {
	if r == nil {
		return nil
	}
	fdPlusOne := r.fdPlusOne.Swap(0)
	if fdPlusOne <= 0 {
		return nil
	}
	return syscall.Close(int(fdPlusOne - 1))
}

func openReadOnlyFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, formatReadOpenError(path, err)
	}
	return f, nil
}

// OpenDirRawContained opens rootDir via OpenRoot, opens targetAbs as a raw
// directory file descriptor relative to the root without following symlinks,
// and closes the root.
func OpenDirRawContained(rootDir, targetAbs string) (int, error) {
	root, err := OpenRoot(rootDir)
	if err != nil {
		return -1, err
	}
	defer func() { _ = root.Close() }()
	return root.OpenDirRaw(targetAbs)
}

func openWithEINTR(path string, mode int, perm uint32) (int, error) {
	for {
		fd, err := syscall.Open(path, mode, perm)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}
