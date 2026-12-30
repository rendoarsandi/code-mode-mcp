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
		{syscall.EMLINK, "refusing to follow symlink"},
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
	pathErrEMLINK := &os.PathError{Op: "open", Path: "/tmp/link", Err: syscall.EMLINK}
	pathErrENOENT := &os.PathError{Op: "open", Path: "/tmp/missing", Err: syscall.ENOENT}

	for _, tc := range []struct {
		name   string
		fn     func(string, error) error
		wantOp string
	}{
		{"read", formatReadOpenError, "read /tmp/link: refusing to follow symlink"},
		{"dir", formatDirOpenError, "open dir /tmp/link: refusing to follow symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, symlinkTC := range []struct {
				inErr     error
				wantErrno syscall.Errno
			}{
				{syscall.ELOOP, syscall.ELOOP},
				{pathErrELOOP, syscall.ELOOP},
				{syscall.EMLINK, syscall.EMLINK},
				{pathErrEMLINK, syscall.EMLINK},
			} {
				got := tc.fn("/tmp/link", symlinkTC.inErr)
				if got == nil || !strings.Contains(got.Error(), tc.wantOp) || !errors.Is(got, symlinkTC.wantErrno) {
					t.Fatalf("format(%v) = %v, want %q wrapping %v", symlinkTC.inErr, got, tc.wantOp, symlinkTC.wantErrno)
				}
				if tc.name == "dir" && !IsDirSymlinkError(got) {
					t.Fatalf("formatDirOpenError(%v) = %v, want IsDirSymlinkError=true", symlinkTC.inErr, got)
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

	t.Run("dir_ENOTDIR_disambiguates_leaf_symlink_vs_regular_file", func(t *testing.T) {
		realWS, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		targetDir := filepath.Join(realWS, "target")
		if err := os.Mkdir(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(realWS, "dir_link")
		if err := os.Symlink(targetDir, linkPath); err != nil {
			t.Fatal(err)
		}
		regFile := filepath.Join(realWS, "reg.txt")
		if err := os.WriteFile(regFile, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}

		for _, inErr := range []error{syscall.ENOTDIR, &os.PathError{Op: "open", Path: linkPath, Err: syscall.ENOTDIR}} {
			got := formatDirOpenError(linkPath, inErr)
			if !IsDirSymlinkError(got) || IsNotDirectoryError(got) {
				t.Fatalf("formatDirOpenError(leaf symlink, %v) = %v, want IsDirSymlinkError=true, IsNotDirectoryError=false", inErr, got)
			}
			if !errors.Is(got, syscall.ENOTDIR) {
				t.Fatalf("formatDirOpenError(leaf symlink, %v) = %v, want wrapped ENOTDIR", inErr, got)
			}
			wantPrefix := "open dir " + linkPath + ": refusing to follow symlink"
			if !strings.Contains(got.Error(), wantPrefix) {
				t.Fatalf("formatDirOpenError(leaf symlink, %v) = %q, want prefix %q", inErr, got.Error(), wantPrefix)
			}
		}

		for _, inErr := range []error{syscall.ENOTDIR, &os.PathError{Op: "open", Path: regFile, Err: syscall.ENOTDIR}} {
			got := formatDirOpenError(regFile, inErr)
			if !IsNotDirectoryError(got) || IsDirSymlinkError(got) {
				t.Fatalf("formatDirOpenError(regular file, %v) = %v, want IsNotDirectoryError=true, IsDirSymlinkError=false", inErr, got)
			}
			if !errors.Is(got, syscall.ENOTDIR) {
				t.Fatalf("formatDirOpenError(regular file, %v) = %v, want wrapped ENOTDIR", inErr, got)
			}
			wantPrefix := "open dir " + regFile + ": not a directory"
			if !strings.Contains(got.Error(), wantPrefix) {
				t.Fatalf("formatDirOpenError(regular file, %v) = %q, want prefix %q", inErr, got.Error(), wantPrefix)
			}
		}
	})
}

func TestOpenDirNoFollowUnix_SymlinkRegularAndFIFO(t *testing.T) {
	realWS, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(realWS, "sub")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(realWS, "link_dir")
	if err := os.Symlink(subDir, linkDir); err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(realWS, "file.txt")
	if err := os.WriteFile(regFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(realWS, "pipe.fifo")
	mustMkfifoOrSkip(t, fifoPath, 0o600)
	missingPath := filepath.Join(realWS, "missing")

	t.Run("real_dir", func(t *testing.T) {
		fd, err := OpenDirNoFollowRaw(subDir)
		if err != nil {
			t.Fatalf("OpenDirNoFollowRaw(subDir): %v", err)
		}
		_ = syscall.Close(fd)

		f, err := OpenDirNoFollow(subDir)
		if err != nil {
			t.Fatalf("OpenDirNoFollow(subDir): %v", err)
		}
		info, serr := f.Stat()
		_ = f.Close()
		if serr != nil || !info.IsDir() {
			t.Fatalf("OpenDirNoFollow(subDir) stat = (%v, %v), want dir", info, serr)
		}
	})

	t.Run("leaf_symlink", func(t *testing.T) {
		if fd, err := OpenDirNoFollowRaw(linkDir); fd >= 0 {
			_ = syscall.Close(fd)
			t.Fatalf("OpenDirNoFollowRaw(linkDir) unexpectedly succeeded")
		} else if !IsDirSymlinkError(err) || (!errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.EMLINK) && !errors.Is(err, syscall.ENOTDIR)) {
			t.Fatalf("OpenDirNoFollowRaw(linkDir) = %v, want symlink refusal wrapping ELOOP/EMLINK/ENOTDIR", err)
		}

		if f, err := OpenDirNoFollow(linkDir); f != nil {
			_ = f.Close()
			t.Fatalf("OpenDirNoFollow(linkDir) unexpectedly succeeded")
		} else if !IsDirSymlinkError(err) || !strings.Contains(err.Error(), "open dir "+linkDir+": refusing to follow symlink") {
			t.Fatalf("OpenDirNoFollow(linkDir) = %v, want symlink refusal", err)
		}
	})

	t.Run("regular_file", func(t *testing.T) {
		if fd, err := OpenDirNoFollowRaw(regFile); fd >= 0 {
			_ = syscall.Close(fd)
			t.Fatalf("OpenDirNoFollowRaw(regFile) unexpectedly succeeded")
		} else if !IsNotDirectoryError(err) || !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("OpenDirNoFollowRaw(regFile) = %v, want not-dir wrapping ENOTDIR", err)
		}
	})

	t.Run("fifo_non_blocking", func(t *testing.T) {
		start := time.Now()
		fd, err := OpenDirNoFollowRaw(fifoPath)
		elapsed := time.Since(start)
		if fd >= 0 {
			_ = syscall.Close(fd)
			t.Fatalf("OpenDirNoFollowRaw(fifo) unexpectedly succeeded")
		}
		if !IsNotDirectoryError(err) || !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("OpenDirNoFollowRaw(fifo) = %v, want not-dir wrapping ENOTDIR", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("OpenDirNoFollowRaw(fifo) blocked for %v", elapsed)
		}

		start = time.Now()
		f, err := OpenDirNoFollow(fifoPath)
		elapsed = time.Since(start)
		if f != nil {
			_ = f.Close()
			t.Fatalf("OpenDirNoFollow(fifo) unexpectedly succeeded")
		}
		if !IsNotDirectoryError(err) || !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("OpenDirNoFollow(fifo) = %v, want not-dir wrapping ENOTDIR", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("OpenDirNoFollow(fifo) blocked for %v", elapsed)
		}
	})

	t.Run("missing", func(t *testing.T) {
		if fd, err := OpenDirNoFollowRaw(missingPath); fd >= 0 || !errors.Is(err, os.ErrNotExist) {
			if fd >= 0 {
				_ = syscall.Close(fd)
			}
			t.Fatalf("OpenDirNoFollowRaw(missing) = (%d, %v), want os.ErrNotExist", fd, err)
		}
	})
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

func TestRootOpenDirRawParentTypedErrors(t *testing.T) {
	base := t.TempDir()
	wsDir := filepath.Join(base, "ws")
	outsideChild := filepath.Join(base, "outside", "child")
	for _, d := range []string{wsDir, outsideChild} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(realWS, "regular.txt")
	if err := os.WriteFile(regFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(realWS, "dir_link")
	if err := os.Symlink(filepath.Dir(outsideChild), dirLink); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()

	t.Run("parent_symlink", func(t *testing.T) {
		target := filepath.Join(dirLink, "child")
		fd, err := root.OpenDirRaw(target)
		if fd >= 0 {
			_ = syscall.Close(fd)
			t.Fatalf("OpenDirRaw(%q) returned valid fd %d", target, fd)
		}
		if !IsDirSymlinkError(err) || IsNotDirectoryError(err) {
			t.Fatalf("OpenDirRaw(%q) err = %v, want IsDirSymlinkError=true and IsNotDirectoryError=false", target, err)
		}
		wantPrefix := "open dir " + target + ": refusing to follow symlink"
		if !strings.HasPrefix(err.Error(), wantPrefix) {
			t.Fatalf("OpenDirRaw(%q) err = %q, want prefix %q", target, err.Error(), wantPrefix)
		}
	})

	t.Run("regular_file_parent", func(t *testing.T) {
		target := filepath.Join(regFile, "child")
		fd, err := root.OpenDirRaw(target)
		if fd >= 0 {
			_ = syscall.Close(fd)
			t.Fatalf("OpenDirRaw(%q) returned valid fd %d", target, fd)
		}
		if !IsNotDirectoryError(err) || IsDirSymlinkError(err) {
			t.Fatalf("OpenDirRaw(%q) err = %v, want IsNotDirectoryError=true and IsDirSymlinkError=false", target, err)
		}
		wantPrefix := "open dir " + target + ": not a directory"
		if !strings.HasPrefix(err.Error(), wantPrefix) {
			t.Fatalf("OpenDirRaw(%q) err = %q, want prefix %q", target, err.Error(), wantPrefix)
		}
	})
}
