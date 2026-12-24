//go:build unix

package safepath

import (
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
	fd   atomic.Int64
	size int64
	path string
}

// OpenRegularFileRaw opens path read-only without following symlinks and
// without blocking on FIFOs/special files, verifies via fstat that the opened
// descriptor refers to a regular file, and returns a raw-FD RegularFile handle.
func OpenRegularFileRaw(path string) (*RegularFile, error) {
	fd, err := openWithEINTR(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return fstatRegularFileRaw(fd, path)
}

func fstatRegularFileRaw(fd int, path string) (*RegularFile, error) {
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
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}

	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("read %s: is a directory", path)
	case syscall.S_IFREG:
		// Regular file: keep descriptor open.
	default:
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("read %s: not a regular file", path)
	}

	rf := &RegularFile{
		size: int64(st.Size),
		path: path,
	}
	rf.fd.Store(int64(fd))
	return rf, nil
}

// Read reads up to len(p) bytes from the underlying file descriptor, retrying
// on EINTR and mapping a zero-byte read to io.EOF.
func (r *RegularFile) Read(p []byte) (int, error) {
	if r == nil {
		return 0, os.ErrClosed
	}
	fd := r.fd.Load()
	if fd < 0 {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	for {
		n, err := syscall.Read(int(fd), p)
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
	fd := r.fd.Swap(-1)
	if fd < 0 {
		return nil
	}
	return syscall.Close(int(fd))
}

// ScanFile is a stack-allocatable, single-goroutine read-only regular file
// handle backed directly by an OS file descriptor on Unix. Unlike *RegularFile,
// it is returned by value so synchronous scan paths incur zero heap
// allocations. The zero value represents a closed handle.
type ScanFile struct {
	fdPlusOne int
	size      int64
	path      string
}

// OpenScanFile opens path read-only without following symlinks and without
// blocking on FIFOs/special files, verifies via fstat that the opened
// descriptor refers to a regular file, and returns a stack-allocated ScanFile.
func OpenScanFile(path string) (ScanFile, error) {
	fd, err := openWithEINTR(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return ScanFile{}, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return fstatScanFile(fd, path)
}

func fstatScanFile(fd int, path string) (ScanFile, error) {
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
		return ScanFile{}, &os.PathError{Op: "stat", Path: path, Err: err}
	}

	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		_ = syscall.Close(fd)
		return ScanFile{}, fmt.Errorf("read %s: is a directory", path)
	case syscall.S_IFREG:
		// Regular file: keep descriptor open.
	default:
		_ = syscall.Close(fd)
		return ScanFile{}, fmt.Errorf("read %s: not a regular file", path)
	}

	return ScanFile{
		fdPlusOne: fd + 1,
		size:      int64(st.Size),
		path:      path,
	}, nil
}

// Read reads up to len(p) bytes from the underlying file descriptor, retrying
// on EINTR and mapping a zero-byte read to io.EOF.
func (r *ScanFile) Read(p []byte) (int, error) {
	if r == nil || r.fdPlusOne <= 0 {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	fd := r.fdPlusOne - 1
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

// Size returns the file size observed by fstat when the file was opened.
func (r *ScanFile) Size() int64 {
	if r == nil {
		return 0
	}
	return r.size
}

// Close closes the underlying file descriptor. Close is idempotent.
func (r *ScanFile) Close() error {
	if r == nil || r.fdPlusOne <= 0 {
		return nil
	}
	fd := r.fdPlusOne - 1
	r.fdPlusOne = 0
	return syscall.Close(fd)
}

func openReadOnlyFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func openWithEINTR(path string, mode int, perm uint32) (int, error) {
	for {
		fd, err := syscall.Open(path, mode, perm)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}
