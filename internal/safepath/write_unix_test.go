//go:build unix

package safepath

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWriteRegularFileContained_FIFO(t *testing.T) {
	wsDir := t.TempDir()
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()

	t.Run("rejects FIFO without blocking (no reader)", func(t *testing.T) {
		fifoPath := filepath.Join(realWS, "no_reader.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Skipf("mkfifo not supported: %v", err)
		}
		start := time.Now()
		_, err := root.WriteRegularFile(fifoPath, []byte("should not write"), 0o644)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected not a regular file error on FIFO, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("WriteRegularFile(FIFO) blocked for %v", elapsed)
		}
	})

	t.Run("rejects FIFO without writing when reader is attached", func(t *testing.T) {
		fifoPath := filepath.Join(realWS, "with_reader.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Skipf("mkfifo not supported: %v", err)
		}
		reader, err := os.OpenFile(fifoPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatalf("open fifo reader: %v", err)
		}
		defer reader.Close()

		start := time.Now()
		_, err = root.WriteRegularFile(fifoPath, []byte("should not write"), 0o644)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected not a regular file error on FIFO with reader, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("WriteRegularFile(FIFO with reader) blocked for %v", elapsed)
		}
	})
}

func TestMapUnixWriteOpenError(t *testing.T) {
	for _, tc := range []struct {
		errno   syscall.Errno
		wantSub string
	}{
		{syscall.ENXIO, "not a regular file"},
		{syscall.EISDIR, "is a directory"},
		{syscall.ELOOP, "refusing to follow symlink"},
	} {
		mapped, ok := mapUnixWriteOpenError("/tmp/x", tc.errno)
		if !ok || mapped == nil || !strings.Contains(mapped.Error(), tc.wantSub) || !errors.Is(mapped, tc.errno) {
			t.Fatalf("mapUnixWriteOpenError(%v) = (%v, %v), want substring %q", tc.errno, mapped, ok, tc.wantSub)
		}
	}
	if mapped, ok := mapUnixWriteOpenError("/tmp/x", syscall.EACCES); ok || mapped != nil {
		t.Fatalf("expected unmapped EACCES, got (%v, %v)", mapped, ok)
	}
}

func TestFormatReadAndDirOpenError(t *testing.T) {
	pathErrELOOP := &os.PathError{Op: "open", Path: "/tmp/link", Err: syscall.ELOOP}
	pathErrENOENT := &os.PathError{Op: "open", Path: "/tmp/missing", Err: syscall.ENOENT}

	for _, tc := range []struct {
		name     string
		fn       func(string, error) error
		wantOp   string
	}{
		{"read", formatReadOpenError, "read /tmp/link: refusing to follow symlink"},
		{"dir", formatDirOpenError, "open dir /tmp/link: refusing to follow symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, inErr := range []error{syscall.ELOOP, pathErrELOOP} {
				got := tc.fn("/tmp/link", inErr)
				if got == nil || !strings.Contains(got.Error(), tc.wantOp) || !errors.Is(got, syscall.ELOOP) {
					t.Fatalf("format(%v) = %v, want %q wrapping ELOOP", inErr, got, tc.wantOp)
				}
			}

			gotRaw := tc.fn("/tmp/missing", syscall.ENOENT)
			if !errors.Is(gotRaw, os.ErrNotExist) {
				t.Fatalf("format(ENOENT) = %v, want os.ErrNotExist", gotRaw)
			}

			gotPathErr := tc.fn("/tmp/missing", pathErrENOENT)
			if !errors.Is(gotPathErr, os.ErrNotExist) {
				t.Fatalf("format(PathError ENOENT) = %v, want os.ErrNotExist", gotPathErr)
			}
			if strings.Count(gotPathErr.Error(), "open /tmp/missing:") != 1 {
				t.Fatalf("format(PathError ENOENT) double-wrapped PathError: %q", gotPathErr.Error())
			}
		})
	}
}

func TestUnixLeafSymlinkErrorFormatting(t *testing.T) {
	realWS, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(realWS, "regular.txt")
	if err := os.WriteFile(regFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(realWS, "subdir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fileLink := filepath.Join(realWS, "file_link.txt")
	if err := os.Symlink(regFile, fileLink); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(realWS, "dir_link")
	if err := os.Symlink(subDir, dirLink); err != nil {
		t.Fatal(err)
	}

	checkSymlinkErr := func(label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s unexpectedly succeeded on leaf symlink", label)
		}
		if !strings.Contains(err.Error(), "refusing to follow symlink") {
			t.Fatalf("%s err = %v, want substring %q", label, err, "refusing to follow symlink")
		}
		if !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("%s err = %v, want syscall.ELOOP", label, err)
		}
	}

	if f, _, err := OpenRegularFileReadOnly(fileLink); f != nil {
		_ = f.Close()
		t.Fatalf("OpenRegularFileReadOnly(fileLink) returned non-nil file")
	} else {
		checkSymlinkErr("OpenRegularFileReadOnly", err)
	}

	if rf, err := OpenRegularFileRaw(fileLink); rf != nil {
		_ = rf.Close()
		t.Fatalf("OpenRegularFileRaw(fileLink) returned non-nil file")
	} else {
		checkSymlinkErr("OpenRegularFileRaw", err)
	}

	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()

	if f, _, err := root.OpenRegularFileReadOnly(fileLink); f != nil {
		_ = f.Close()
		t.Fatalf("root.OpenRegularFileReadOnly(fileLink) returned non-nil file")
	} else {
		checkSymlinkErr("root.OpenRegularFileReadOnly", err)
	}

	if rf, err := root.OpenRegularFileRaw(fileLink); rf != nil {
		_ = rf.Close()
		t.Fatalf("root.OpenRegularFileRaw(fileLink) returned non-nil file")
	} else {
		checkSymlinkErr("root.OpenRegularFileRaw", err)
	}

	if df, err := root.OpenDirReadOnly(dirLink); df != nil {
		_ = df.Close()
		t.Fatalf("root.OpenDirReadOnly(dirLink) returned non-nil dir")
	} else if err == nil {
		t.Fatalf("root.OpenDirReadOnly(dirLink) unexpectedly succeeded")
	} else if errors.Is(err, syscall.ELOOP) {
		checkSymlinkErr("root.OpenDirReadOnly", err)
	} else if !errors.Is(err, syscall.ENOTDIR) {
		// On Linux without openat2 (e.g. seccomp fallback to openat with
		// O_DIRECTORY|O_NOFOLLOW), the kernel returns ENOTDIR for a leaf symlink.
		t.Fatalf("root.OpenDirReadOnly(dirLink) err = %v, want ELOOP or ENOTDIR", err)
	}

	if fd, err := root.OpenDirRaw(dirLink); fd >= 0 {
		_ = syscall.Close(fd)
		t.Fatalf("root.OpenDirRaw(dirLink) returned valid fd %d", fd)
	} else if err == nil {
		t.Fatalf("root.OpenDirRaw(dirLink) unexpectedly succeeded")
	} else if errors.Is(err, syscall.ELOOP) {
		checkSymlinkErr("root.OpenDirRaw", err)
	} else if !errors.Is(err, syscall.ENOTDIR) {
		// On Linux without openat2 (e.g. seccomp fallback to openat with
		// O_DIRECTORY|O_NOFOLLOW), the kernel returns ENOTDIR for a leaf symlink.
		t.Fatalf("root.OpenDirRaw(dirLink) err = %v, want ELOOP or ENOTDIR", err)
	}
}

func TestOpenDirRawClosedRootAndFIFO(t *testing.T) {
	realWS, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(realWS, "pipe.fifo")
	mustMkfifoOrSkip(t, fifoPath, 0o600)
	if fd, err := root.OpenDirRaw(fifoPath); err == nil {
		_ = syscall.Close(fd)
		t.Fatalf("OpenDirRaw(fifo) unexpectedly succeeded")
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if fd, err := root.OpenDirRaw(realWS); err == nil {
		_ = syscall.Close(fd)
		t.Fatalf("OpenDirRaw on closed root unexpectedly succeeded")
	} else if !strings.Contains(err.Error(), "closed") {
		t.Fatalf("OpenDirRaw on closed root err = %v, want closed-root error", err)
	}
}
