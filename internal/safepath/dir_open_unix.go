//go:build unix

package safepath

import (
	"os"
	"syscall"
)

const dirOpenNoFollowFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC

// OpenDirNoFollowRaw opens path as a raw directory file descriptor without
// following symlinks and without blocking on FIFOs/special files, retrying on
// EINTR.
func OpenDirNoFollowRaw(path string) (int, error) {
	fd, err := openWithEINTR(path, dirOpenNoFollowFlags, 0)
	if err != nil {
		return -1, formatDirOpenError(path, err)
	}
	return fd, nil
}

// OpenDirNoFollow opens path as a read-only directory *os.File without
// following symlinks and without blocking on FIFOs/special files.
func OpenDirNoFollow(path string) (*os.File, error) {
	fd, err := OpenDirNoFollowRaw(path)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}
