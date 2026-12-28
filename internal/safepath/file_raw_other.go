//go:build !unix

package safepath

import (
	"errors"
	"fmt"
	"os"
)

// RegularFile wraps an opened regular file for sequential read-only access on
// non-Unix platforms.
type RegularFile struct {
	f    *os.File
	size int64
}

func (r *RegularFile) resetClosed() {
	r.f = nil
	r.size = 0
}

// OpenRegularFileRaw opens path read-only as a regular file by delegating to
// OpenRegularFileRawInto on non-Unix platforms.
func OpenRegularFileRaw(path string) (*RegularFile, error) {
	rf := new(RegularFile)
	if err := OpenRegularFileRawInto(path, rf); err != nil {
		return nil, err
	}
	return rf, nil
}

// OpenRegularFileRawInto opens path read-only as a regular file and populates
// dst in place on non-Unix platforms. On entry or error, dst is initialized to
// a closed sentinel state so dst.Close remains safe and idempotent.
func OpenRegularFileRawInto(path string, dst *RegularFile) error {
	if dst == nil {
		return errors.New("safepath: nil regular file destination")
	}
	dst.resetClosed()
	f, info, err := OpenRegularFileReadOnly(path)
	if err != nil {
		return err
	}
	dst.f = f
	dst.size = info.Size()
	return nil
}

// Read reads up to len(p) bytes from the underlying file.
func (r *RegularFile) Read(p []byte) (int, error) {
	if r == nil || r.f == nil {
		return 0, os.ErrClosed
	}
	return r.f.Read(p)
}

// Seek sets the offset for the next Read on the underlying file.
func (r *RegularFile) Seek(offset int64, whence int) (int64, error) {
	if r == nil || r.f == nil {
		return 0, os.ErrClosed
	}
	return r.f.Seek(offset, whence)
}

// Size returns the file size observed when the file was opened.
func (r *RegularFile) Size() int64 {
	if r == nil {
		return 0
	}
	return r.size
}

// Close closes the underlying file. Close is idempotent.
func (r *RegularFile) Close() error {
	if r == nil || r.f == nil {
		return nil
	}
	f := r.f
	r.f = nil
	return f.Close()
}

func openReadOnlyFile(path string) (*os.File, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("read %s: refusing to follow symlink", path)
		}
	}
	return os.OpenFile(path, os.O_RDONLY, 0)
}
