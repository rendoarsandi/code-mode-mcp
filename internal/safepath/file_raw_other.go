//go:build !unix

package safepath

import (
	"fmt"
	"os"
)

// RegularFile wraps an opened regular file for sequential read-only access on
// non-Unix platforms.
type RegularFile struct {
	f    *os.File
	size int64
}

// OpenRegularFileRaw opens path read-only as a regular file by delegating to
// OpenRegularFileReadOnly on non-Unix platforms.
func OpenRegularFileRaw(path string) (*RegularFile, error) {
	f, info, err := OpenRegularFileReadOnly(path)
	if err != nil {
		return nil, err
	}
	return &RegularFile{
		f:    f,
		size: info.Size(),
	}, nil
}

// Read reads up to len(p) bytes from the underlying file.
func (r *RegularFile) Read(p []byte) (int, error) {
	if r == nil || r.f == nil {
		return 0, os.ErrClosed
	}
	return r.f.Read(p)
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

// ScanFile wraps an opened regular file for synchronous read-only access on
// non-Unix platforms.
type ScanFile struct {
	f    *os.File
	size int64
}

// OpenScanFile opens path read-only as a regular file by delegating to
// OpenRegularFileReadOnly on non-Unix platforms.
func OpenScanFile(path string) (ScanFile, error) {
	f, info, err := OpenRegularFileReadOnly(path)
	if err != nil {
		return ScanFile{}, err
	}
	return ScanFile{
		f:    f,
		size: info.Size(),
	}, nil
}

// Read reads up to len(p) bytes from the underlying file.
func (r *ScanFile) Read(p []byte) (int, error) {
	if r == nil || r.f == nil {
		return 0, os.ErrClosed
	}
	return r.f.Read(p)
}

// Size returns the file size observed when the file was opened.
func (r *ScanFile) Size() int64 {
	if r == nil {
		return 0
	}
	return r.size
}

// Close closes the underlying file. Close is idempotent.
func (r *ScanFile) Close() error {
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
