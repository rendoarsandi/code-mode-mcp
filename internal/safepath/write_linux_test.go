//go:build linux

package safepath

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func TestOpenHowLayout(t *testing.T) {
	if got := unsafe.Sizeof(openHow{}); got != 24 {
		t.Fatalf("unsafe.Sizeof(openHow{}) = %d, want 24", got)
	}
}

func TestOpenat2FastPathAndForcedFallback(t *testing.T) {
	for _, disableOpenat2 := range []bool{false, true} {
		modeName := "openat2_enabled"
		if disableOpenat2 {
			modeName = "openat2_disabled_fallback"
		}
		t.Run(modeName, func(t *testing.T) {
			prevDisabled := openat2Disabled.Swap(disableOpenat2)
			t.Cleanup(func() { openat2Disabled.Store(prevDisabled) })

			base := t.TempDir()
			wsDir := filepath.Join(base, "ws")
			outsideDir := filepath.Join(base, "outside")
			for _, d := range []string{wsDir, outsideDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			realWS, err := filepath.EvalSymlinks(wsDir)
			if err != nil {
				t.Fatal(err)
			}

			canaryPath := filepath.Join(outsideDir, "canary.txt")
			const origCanary = "ORIGINAL_CANARY_CONTENT"
			if err := os.WriteFile(canaryPath, []byte(origCanary), 0o644); err != nil {
				t.Fatal(err)
			}

			root, err := OpenRoot(realWS)
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			defer root.Close()

			// 1. Missing nested parents -> createdParents=true; subsequent overwrite -> createdParents=false.
			nestedFile := filepath.Join(realWS, "d1", "d2", "d3", "d4", "file.txt")
			created, err := root.WriteRegularFile(nestedFile, []byte("initial longer content"), 0o644)
			if err != nil {
				t.Fatalf("WriteRegularFile(create nested): %v", err)
			}
			if !created {
				t.Fatalf("expected createdParents=true for missing parents")
			}
			created, err = root.WriteRegularFile(nestedFile, []byte("short"), 0o644)
			if err != nil {
				t.Fatalf("WriteRegularFile(overwrite nested): %v", err)
			}
			if created {
				t.Fatalf("expected createdParents=false for existing parents")
			}
			got, err := os.ReadFile(nestedFile)
			if err != nil || string(got) != "short" {
				t.Fatalf("nested content = %q err=%v, want %q", string(got), err, "short")
			}

			// 2. Root-level write and RemoveFile.
			rootFile := filepath.Join(realWS, "root.txt")
			created, err = root.WriteRegularFile(rootFile, []byte("root"), 0o644)
			if err != nil || created {
				t.Fatalf("WriteRegularFile(root) = (%v, %v), want (false, nil)", created, err)
			}
			if err := root.RemoveFile(rootFile); err != nil {
				t.Fatalf("RemoveFile(root): %v", err)
			}
			if _, err := os.Stat(rootFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("root file still exists: err=%v", err)
			}

			// 3. Nested RemoveFile and missing nested RemoveFile.
			if err := root.RemoveFile(nestedFile); err != nil {
				t.Fatalf("RemoveFile(nested): %v", err)
			}
			if err := root.RemoveFile(nestedFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected os.ErrNotExist on second nested remove, got %v", err)
			}
			missingParentFile := filepath.Join(realWS, "no_such_dir", "sub", "file.txt")
			if err := root.RemoveFile(missingParentFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected os.ErrNotExist for missing parent remove, got %v", err)
			}

			// 4. Leaf symlink rejection.
			leafLink := filepath.Join(realWS, "d1", "d2", "leaf_link.txt")
			if err := os.Symlink(canaryPath, leafLink); err != nil {
				t.Fatal(err)
			}
			if _, err := root.WriteRegularFile(leafLink, []byte("BAD"), 0o644); err == nil || !strings.Contains(err.Error(), "refusing to follow symlink") {
				t.Fatalf("expected symlink refusal on leaf symlink, got %v", err)
			}

			// 5. Parent directory symlink rejection (write and remove).
			parentLink := filepath.Join(realWS, "d1", "escape_dir")
			if err := os.Symlink(outsideDir, parentLink); err != nil {
				t.Fatal(err)
			}
			if _, err := root.WriteRegularFile(filepath.Join(parentLink, "canary.txt"), []byte("BAD"), 0o644); err == nil {
				t.Fatalf("expected error writing through parent dir symlink, got nil")
			} else if !disableOpenat2 && (!errors.Is(err, syscall.ELOOP) || !strings.Contains(err.Error(), "refusing to follow symlink")) {
				t.Fatalf("expected ELOOP symlink refusal with openat2, got %v", err)
			} else if disableOpenat2 && !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("expected ELOOP or ENOTDIR with fallback, got %v", err)
			}
			if err := root.RemoveFile(filepath.Join(parentLink, "canary.txt")); err == nil {
				t.Fatalf("expected error removing through parent symlink")
			}

			// Verify external canary untouched.
			gotCanary, err := os.ReadFile(canaryPath)
			if err != nil || string(gotCanary) != origCanary {
				t.Fatalf("canary modified: got %q err=%v", string(gotCanary), err)
			}

			// 6. Directory target rejection.
			dirTarget := filepath.Join(realWS, "d1", "d2")
			if _, err := root.WriteRegularFile(dirTarget, []byte("x"), 0o644); err == nil || !strings.Contains(err.Error(), "is a directory") {
				t.Fatalf("expected is a directory error, got %v", err)
			}

			// 7. FIFO without reader and with reader.
			fifoNoReader := filepath.Join(realWS, "d1", "no_reader.fifo")
			if err := syscall.Mkfifo(fifoNoReader, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
			start := time.Now()
			if _, err := root.WriteRegularFile(fifoNoReader, []byte("x"), 0o644); err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("expected not a regular file error on FIFO (no reader), got %v", err)
			}
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("FIFO (no reader) blocked")
			}

			fifoWithReader := filepath.Join(realWS, "d1", "with_reader.fifo")
			if err := syscall.Mkfifo(fifoWithReader, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
			reader, err := os.OpenFile(fifoWithReader, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("open fifo reader: %v", err)
			}
			defer reader.Close()
			start = time.Now()
			if _, err := root.WriteRegularFile(fifoWithReader, []byte("x"), 0o644); err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("expected not a regular file error on FIFO (with reader), got %v", err)
			}
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("FIFO (with reader) blocked")
			}
		})
	}
}

func TestOpenat2FallbackLatchAndErrorHandling(t *testing.T) {
	for _, latchErrno := range []syscall.Errno{syscall.ENOSYS, syscall.EPERM} {
		t.Run("latches_on_"+latchErrno.Error(), func(t *testing.T) {
			prevDisabled := openat2Disabled.Swap(false)
			prevCall := openat2Call
			t.Cleanup(func() {
				openat2Disabled.Store(prevDisabled)
				openat2Call = prevCall
			})

			var calls atomic.Int32
			openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
				calls.Add(1)
				return -1, latchErrno
			}

			realWS, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root, err := OpenRoot(realWS)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()

			nested := filepath.Join(realWS, "sub", "a.txt")
			created, err := root.WriteRegularFile(nested, []byte("one"), 0o644)
			if err != nil || !created {
				t.Fatalf("first WriteRegularFile = (%v, %v), want (true, nil)", created, err)
			}
			if !openat2Disabled.Load() {
				t.Fatalf("expected openat2Disabled to latch true after %v", latchErrno)
			}
			wantCalls := int32(1)
			if latchErrno == syscall.EPERM {
				wantCalls = 2 // target call + "." probe
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("openat2Call invoked %d times, want %d", got, wantCalls)
			}

			// Second write and nested remove must bypass openat2Call completely.
			created, err = root.WriteRegularFile(nested, []byte("two"), 0o644)
			if err != nil || created {
				t.Fatalf("second WriteRegularFile = (%v, %v), want (false, nil)", created, err)
			}
			if err := root.RemoveFile(nested); err != nil {
				t.Fatalf("RemoveFile after latch: %v", err)
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("openat2Call invoked %d times after latch, want %d", got, wantCalls)
			}
		})
	}

	t.Run("target_EPERM_does_not_latch", func(t *testing.T) {
		prevDisabled := openat2Disabled.Swap(false)
		prevCall := openat2Call
		t.Cleanup(func() {
			openat2Disabled.Store(prevDisabled)
			openat2Call = prevCall
		})

		realWS, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		root, err := OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		var calls atomic.Int32
		openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
			calls.Add(1)
			if path == "." {
				return openat2WithEINTR(dirfd, path, how)
			}
			return -1, syscall.EPERM
		}

		nested := filepath.Join(realWS, "sub", "immutable.txt")
		if _, err := root.WriteRegularFile(nested, []byte("x"), 0o644); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("WriteRegularFile(target EPERM) err = %v, want EPERM", err)
		}
		if openat2Disabled.Load() {
			t.Fatalf("expected target-specific EPERM not to latch openat2Disabled")
		}
		if calls.Load() != 2 {
			t.Fatalf("expected 2 openat2Call invocations (target + probe), got %d", calls.Load())
		}
		if err := root.RemoveFile(nested); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("RemoveFile(target EPERM) err = %v, want EPERM", err)
		}
		if openat2Disabled.Load() {
			t.Fatalf("expected RemoveFile target-specific EPERM not to latch openat2Disabled")
		}
	})

	t.Run("RemoveFile_latches_on_ENOSYS", func(t *testing.T) {
		prevDisabled := openat2Disabled.Swap(false)
		prevCall := openat2Call
		t.Cleanup(func() {
			openat2Disabled.Store(prevDisabled)
			openat2Call = prevCall
		})

		realWS, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(realWS, "sub", "b.txt")
		if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(nested, []byte("bye"), 0o644); err != nil {
			t.Fatal(err)
		}

		root, err := OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		var calls atomic.Int32
		openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
			calls.Add(1)
			return -1, syscall.ENOSYS
		}

		if err := root.RemoveFile(nested); err != nil {
			t.Fatalf("RemoveFile(ENOSYS fallback): %v", err)
		}
		if !openat2Disabled.Load() {
			t.Fatalf("expected openat2Disabled latched true on RemoveFile ENOSYS")
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 openat2Call, got %d", calls.Load())
		}
	})

	t.Run("EAGAIN_falls_back_without_latching", func(t *testing.T) {
		prevDisabled := openat2Disabled.Swap(false)
		prevCall := openat2Call
		t.Cleanup(func() {
			openat2Disabled.Store(prevDisabled)
			openat2Call = prevCall
		})

		openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
			return -1, syscall.EAGAIN
		}

		realWS, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		root, err := OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		nested := filepath.Join(realWS, "sub", "race.txt")
		if _, err := root.WriteRegularFile(nested, []byte("ok"), 0o644); err != nil {
			t.Fatalf("WriteRegularFile(EAGAIN fallback): %v", err)
		}
		if openat2Disabled.Load() {
			t.Fatalf("EAGAIN must not latch openat2Disabled")
		}
		if err := root.RemoveFile(nested); err != nil {
			t.Fatalf("RemoveFile(EAGAIN fallback): %v", err)
		}
		if openat2Disabled.Load() {
			t.Fatalf("EAGAIN on RemoveFile must not latch openat2Disabled")
		}
	})

	t.Run("EXDEV_fails_closed_without_fallback_or_latch", func(t *testing.T) {
		prevDisabled := openat2Disabled.Swap(false)
		prevCall := openat2Call
		t.Cleanup(func() {
			openat2Disabled.Store(prevDisabled)
			openat2Call = prevCall
		})

		openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
			return -1, syscall.EXDEV
		}

		realWS, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(realWS, "sub", "exdev.txt")
		if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
			t.Fatal(err)
		}

		root, err := OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		if _, err := root.WriteRegularFile(nested, []byte("no"), 0o644); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("WriteRegularFile(EXDEV) err = %v, want syscall.EXDEV", err)
		}
		if err := root.RemoveFile(nested); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("RemoveFile(EXDEV) err = %v, want syscall.EXDEV", err)
		}
		if openat2Disabled.Load() {
			t.Fatalf("EXDEV must not latch openat2Disabled")
		}
	})
}

func TestRootOpenReadOnlyAndDirFastPathAndFallback(t *testing.T) {
	for _, disableOpenat2 := range []bool{false, true} {
		modeName := "openat2_enabled"
		if disableOpenat2 {
			modeName = "openat2_disabled_fallback"
		}
		t.Run(modeName, func(t *testing.T) {
			prevDisabled := openat2Disabled.Swap(disableOpenat2)
			t.Cleanup(func() { openat2Disabled.Store(prevDisabled) })

			base := t.TempDir()
			wsDir := filepath.Join(base, "ws")
			outsideDir := filepath.Join(base, "outside")
			nestedDir := filepath.Join(wsDir, "d1", "d2")
			for _, d := range []string{nestedDir, outsideDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			realWS, err := filepath.EvalSymlinks(wsDir)
			if err != nil {
				t.Fatal(err)
			}

			outsideFile := filepath.Join(outsideDir, "secret.txt")
			if err := os.WriteFile(outsideFile, []byte("OUTSIDE_SECRET"), 0o644); err != nil {
				t.Fatal(err)
			}
			rootFile := filepath.Join(realWS, "root.txt")
			if err := os.WriteFile(rootFile, []byte("root-content"), 0o644); err != nil {
				t.Fatal(err)
			}
			nestedFile := filepath.Join(realWS, "d1", "d2", "nested.txt")
			if err := os.WriteFile(nestedFile, []byte("nested-content"), 0o644); err != nil {
				t.Fatal(err)
			}
			leafLink := filepath.Join(realWS, "d1", "d2", "leaf_link.txt")
			if err := os.Symlink(outsideFile, leafLink); err != nil {
				t.Fatal(err)
			}
			dirLink := filepath.Join(realWS, "d1", "escape_dir")
			if err := os.Symlink(outsideDir, dirLink); err != nil {
				t.Fatal(err)
			}
			fifoPath := filepath.Join(realWS, "d1", "pipe.fifo")
			if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}

			root, err := OpenRoot(realWS)
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			defer root.Close()

			// 1. Regular files (root and nested) via OpenRegularFileReadOnly and OpenRegularFileRaw.
			for _, tc := range []struct {
				path string
				want string
			}{
				{rootFile, "root-content"},
				{nestedFile, "nested-content"},
			} {
				f, info, err := root.OpenRegularFileReadOnly(tc.path)
				if err != nil {
					t.Fatalf("OpenRegularFileReadOnly(%q): %v", tc.path, err)
				}
				got, err := io.ReadAll(f)
				_ = f.Close()
				if err != nil || string(got) != tc.want || info.Size() != int64(len(tc.want)) {
					t.Fatalf("OpenRegularFileReadOnly(%q) got=%q size=%d err=%v", tc.path, string(got), info.Size(), err)
				}

				rf, err := root.OpenRegularFileRaw(tc.path)
				if err != nil {
					t.Fatalf("OpenRegularFileRaw(%q): %v", tc.path, err)
				}
				gotRaw, err := io.ReadAll(rf)
				_ = rf.Close()
				if err != nil || string(gotRaw) != tc.want || rf.Size() != int64(len(tc.want)) {
					t.Fatalf("OpenRegularFileRaw(%q) got=%q size=%d err=%v", tc.path, string(gotRaw), rf.Size(), err)
				}
			}

			// 2. OpenDirReadOnly, OpenDirRaw, and OpenDirRawContained on root itself and nested directory.
			for _, dirPath := range []string{realWS, filepath.Join(realWS, "d1", "d2")} {
				df, err := root.OpenDirReadOnly(dirPath)
				if err != nil {
					t.Fatalf("OpenDirReadOnly(%q): %v", dirPath, err)
				}
				entries, err := df.ReadDir(-1)
				_ = df.Close()
				if err != nil || len(entries) == 0 {
					t.Fatalf("OpenDirReadOnly(%q) ReadDir len=%d err=%v", dirPath, len(entries), err)
				}

				for _, tc := range []struct {
					name string
					open func() (int, error)
				}{
					{"OpenDirRaw", func() (int, error) { return root.OpenDirRaw(dirPath) }},
					{"OpenDirRawContained", func() (int, error) { return OpenDirRawContained(realWS, dirPath) }},
				} {
					fd, err := tc.open()
					if err != nil {
						t.Fatalf("%s(%q): %v", tc.name, dirPath, err)
					}
					var st syscall.Stat_t
					fstatErr := syscall.Fstat(fd, &st)
					buf := make([]byte, 4096)
					n, readErr := syscall.ReadDirent(fd, buf)
					closeErr := syscall.Close(fd)
					if fstatErr != nil || st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
						t.Fatalf("%s(%q) fstat mode=%#x err=%v, want S_IFDIR", tc.name, dirPath, st.Mode, fstatErr)
					}
					if readErr != nil || n <= 0 {
						t.Fatalf("%s(%q) ReadDirent n=%d err=%v, want >0", tc.name, dirPath, n, readErr)
					}
					if closeErr != nil {
						t.Fatalf("%s(%q) Close: %v", tc.name, dirPath, closeErr)
					}
				}
			}

			// 3. Leaf symlink rejection.
			if f, _, err := root.OpenRegularFileReadOnly(leafLink); err == nil {
				_ = f.Close()
				t.Fatalf("OpenRegularFileReadOnly(leafLink) unexpectedly succeeded")
			} else if !errors.Is(err, syscall.ELOOP) {
				t.Fatalf("OpenRegularFileReadOnly(leafLink) err=%v, want ELOOP", err)
			}
			if rf, err := root.OpenRegularFileRaw(leafLink); err == nil {
				_ = rf.Close()
				t.Fatalf("OpenRegularFileRaw(leafLink) unexpectedly succeeded")
			} else if !errors.Is(err, syscall.ELOOP) {
				t.Fatalf("OpenRegularFileRaw(leafLink) err=%v, want ELOOP", err)
			}

			// 4. Intermediate directory symlink rejection (file read, raw read, dir open).
			viaDirLink := filepath.Join(dirLink, "secret.txt")
			if f, _, err := root.OpenRegularFileReadOnly(viaDirLink); err == nil {
				_ = f.Close()
				t.Fatalf("OpenRegularFileReadOnly(viaDirLink) unexpectedly succeeded")
			}
			if rf, err := root.OpenRegularFileRaw(viaDirLink); err == nil {
				_ = rf.Close()
				t.Fatalf("OpenRegularFileRaw(viaDirLink) unexpectedly succeeded")
			}
			var dirReadOnlyLinkErr error
			if df, err := root.OpenDirReadOnly(dirLink); err == nil {
				_ = df.Close()
				t.Fatalf("OpenDirReadOnly(dirLink) unexpectedly succeeded")
			} else {
				dirReadOnlyLinkErr = err
			}
			if fd, err := root.OpenDirRaw(dirLink); err == nil {
				_ = syscall.Close(fd)
				t.Fatalf("OpenDirRaw(dirLink) unexpectedly succeeded")
			} else if (!errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR)) || err.Error() != dirReadOnlyLinkErr.Error() {
				t.Fatalf("OpenDirRaw(dirLink) err=%q, want ELOOP/ENOTDIR matching OpenDirReadOnly %q", err, dirReadOnlyLinkErr)
			}

			// Intermediate symlink directory: openat2(RESOLVE_NO_SYMLINKS) returns ELOOP with "refusing to follow symlink".
			outsideSub := filepath.Join(outsideDir, "sub")
			if err := os.MkdirAll(outsideSub, 0o755); err != nil {
				t.Fatal(err)
			}
			viaDirLinkSub := filepath.Join(dirLink, "sub")
			var dirReadOnlyViaLinkErr error
			if df, err := root.OpenDirReadOnly(viaDirLinkSub); err == nil {
				_ = df.Close()
				t.Fatalf("OpenDirReadOnly(viaDirLinkSub) unexpectedly succeeded")
			} else {
				dirReadOnlyViaLinkErr = err
			}
			if fd, err := root.OpenDirRaw(viaDirLinkSub); err == nil {
				_ = syscall.Close(fd)
				t.Fatalf("OpenDirRaw(viaDirLinkSub) unexpectedly succeeded")
			} else if err.Error() != dirReadOnlyViaLinkErr.Error() {
				t.Fatalf("OpenDirRaw(viaDirLinkSub) err=%q, want exact match with OpenDirReadOnly %q", err, dirReadOnlyViaLinkErr)
			} else if !disableOpenat2 && (!errors.Is(err, syscall.ELOOP) || !strings.Contains(err.Error(), "refusing to follow symlink")) {
				t.Fatalf("OpenDirRaw(viaDirLinkSub) with openat2 err=%q, want ELOOP refusing to follow symlink", err)
			} else if disableOpenat2 && !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("OpenDirRaw(viaDirLinkSub) with fallback err=%q, want ELOOP or ENOTDIR", err)
			}

			// 5. FIFO rejection without blocking.
			start := time.Now()
			if f, _, err := root.OpenRegularFileReadOnly(fifoPath); err == nil || !strings.Contains(err.Error(), "not a regular file") {
				if f != nil {
					_ = f.Close()
				}
				t.Fatalf("OpenRegularFileReadOnly(fifo) err=%v, want not a regular file", err)
			}
			if rf, err := root.OpenRegularFileRaw(fifoPath); err == nil || !strings.Contains(err.Error(), "not a regular file") {
				if rf != nil {
					_ = rf.Close()
				}
				t.Fatalf("OpenRegularFileRaw(fifo) err=%v, want not a regular file", err)
			}
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("FIFO read open blocked")
			}

			// 6. Directory target rejected by file opens; regular file rejected by dir open.
			if f, _, err := root.OpenRegularFileReadOnly(realWS); err == nil || !strings.Contains(err.Error(), "is a directory") {
				if f != nil {
					_ = f.Close()
				}
				t.Fatalf("OpenRegularFileReadOnly(root) err=%v, want is a directory", err)
			}
			if rf, err := root.OpenRegularFileRaw(filepath.Join(realWS, "d1")); err == nil || !strings.Contains(err.Error(), "is a directory") {
				if rf != nil {
					_ = rf.Close()
				}
				t.Fatalf("OpenRegularFileRaw(dir) err=%v, want is a directory", err)
			}
			if df, err := root.OpenDirReadOnly(nestedFile); err == nil {
				_ = df.Close()
				t.Fatalf("OpenDirReadOnly(regular file) unexpectedly succeeded")
			}
			if fd, err := root.OpenDirRaw(nestedFile); err == nil {
				_ = syscall.Close(fd)
				t.Fatalf("OpenDirRaw(regular file) unexpectedly succeeded")
			} else if !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("OpenDirRaw(regular file) err=%v, want ENOTDIR", err)
			}

			// 7. Escape path rejected; missing file returns os.ErrNotExist.
			if f, _, err := root.OpenRegularFileReadOnly(outsideFile); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
				if f != nil {
					_ = f.Close()
				}
				t.Fatalf("OpenRegularFileReadOnly(outside) err=%v, want escape error", err)
			}
			if fd, err := root.OpenDirRaw(outsideDir); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
				if err == nil {
					_ = syscall.Close(fd)
				}
				t.Fatalf("OpenDirRaw(outsideDir) err=%v, want escape error", err)
			}
			var nilRoot *Root
			if fd, err := nilRoot.OpenDirRaw(realWS); err == nil || fd != -1 {
				if err == nil {
					_ = syscall.Close(fd)
				}
				t.Fatalf("nilRoot.OpenDirRaw = (%d, %v), want (-1, error)", fd, err)
			}
			if f, _, err := root.OpenRegularFileReadOnly(filepath.Join(realWS, "d1", "missing.txt")); !errors.Is(err, os.ErrNotExist) {
				if f != nil {
					_ = f.Close()
				}
				t.Fatalf("OpenRegularFileReadOnly(missing) err=%v, want os.ErrNotExist", err)
			}
		})
	}
}

func TestRootOpenReadAndDirFallbackLatchAndErrors(t *testing.T) {
	for _, latchErrno := range []syscall.Errno{syscall.ENOSYS, syscall.EPERM} {
		t.Run("read_latches_on_"+latchErrno.Error(), func(t *testing.T) {
			prevDisabled := openat2Disabled.Swap(false)
			prevCall := openat2Call
			t.Cleanup(func() {
				openat2Disabled.Store(prevDisabled)
				openat2Call = prevCall
			})

			var calls atomic.Int32
			openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
				calls.Add(1)
				return -1, latchErrno
			}

			realWS, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			nested := filepath.Join(realWS, "sub", "a.txt")
			if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(nested, []byte("hello"), 0o644); err != nil {
				t.Fatal(err)
			}
			root, err := OpenRoot(realWS)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()

			f, _, err := root.OpenRegularFileReadOnly(nested)
			if err != nil {
				t.Fatalf("OpenRegularFileReadOnly(%v fallback): %v", latchErrno, err)
			}
			_ = f.Close()
			if !openat2Disabled.Load() {
				t.Fatalf("expected openat2Disabled latched true on %v", latchErrno)
			}
			wantCalls := int32(1)
			if latchErrno == syscall.EPERM {
				wantCalls = 2 // target call + "." probe
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("openat2Call count = %d, want %d", got, wantCalls)
			}

			// Subsequent raw read and dir open must bypass openat2Call completely.
			rf, err := root.OpenRegularFileRaw(nested)
			if err != nil {
				t.Fatalf("OpenRegularFileRaw after latch: %v", err)
			}
			_ = rf.Close()
			df, err := root.OpenDirReadOnly(filepath.Dir(nested))
			if err != nil {
				t.Fatalf("OpenDirReadOnly after latch: %v", err)
			}
			_ = df.Close()
			dirFD, err := root.OpenDirRaw(filepath.Dir(nested))
			if err != nil {
				t.Fatalf("OpenDirRaw after latch: %v", err)
			}
			_ = syscall.Close(dirFD)
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("openat2Call count after latch = %d, want %d", got, wantCalls)
			}
		})

		t.Run("open_dir_raw_latches_on_"+latchErrno.Error(), func(t *testing.T) {
			prevDisabled := openat2Disabled.Swap(false)
			prevCall := openat2Call
			t.Cleanup(func() {
				openat2Disabled.Store(prevDisabled)
				openat2Call = prevCall
			})

			var calls atomic.Int32
			openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
				calls.Add(1)
				return -1, latchErrno
			}

			realWS, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			subDir := filepath.Join(realWS, "sub")
			if err := os.MkdirAll(subDir, 0o755); err != nil {
				t.Fatal(err)
			}
			root, err := OpenRoot(realWS)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()

			fd, err := root.OpenDirRaw(subDir)
			if err != nil {
				t.Fatalf("OpenDirRaw(%v fallback): %v", latchErrno, err)
			}
			_ = syscall.Close(fd)
			if !openat2Disabled.Load() {
				t.Fatalf("expected openat2Disabled latched true on %v", latchErrno)
			}
			wantCalls := int32(1)
			if latchErrno == syscall.EPERM {
				wantCalls = 2 // target call + "." probe
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("openat2Call count = %d, want %d", got, wantCalls)
			}
			fd2, err := root.OpenDirRaw(realWS)
			if err != nil {
				t.Fatalf("OpenDirRaw(root) after latch: %v", err)
			}
			_ = syscall.Close(fd2)
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("openat2Call count after latch = %d, want %d", got, wantCalls)
			}
		})
	}

	t.Run("EAGAIN_falls_back_and_EXDEV_fails_closed", func(t *testing.T) {
		prevDisabled := openat2Disabled.Swap(false)
		prevCall := openat2Call
		t.Cleanup(func() {
			openat2Disabled.Store(prevDisabled)
			openat2Call = prevCall
		})

		realWS, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(realWS, "sub", "f.txt")
		if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(nested, []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
			return -1, syscall.EAGAIN
		}
		if rf, err := root.OpenRegularFileRaw(nested); err != nil {
			t.Fatalf("OpenRegularFileRaw(EAGAIN fallback): %v", err)
		} else {
			_ = rf.Close()
		}
		if df, err := root.OpenDirReadOnly(filepath.Dir(nested)); err != nil {
			t.Fatalf("OpenDirReadOnly(EAGAIN fallback): %v", err)
		} else {
			_ = df.Close()
		}
		if fd, err := root.OpenDirRaw(filepath.Dir(nested)); err != nil {
			t.Fatalf("OpenDirRaw(EAGAIN fallback): %v", err)
		} else {
			_ = syscall.Close(fd)
		}
		if openat2Disabled.Load() {
			t.Fatalf("EAGAIN must not latch openat2Disabled")
		}

		openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
			return -1, syscall.EXDEV
		}
		if _, _, err := root.OpenRegularFileReadOnly(nested); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("OpenRegularFileReadOnly(EXDEV) err=%v, want EXDEV", err)
		}
		if _, err := root.OpenRegularFileRaw(nested); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("OpenRegularFileRaw(EXDEV) err=%v, want EXDEV", err)
		}
		if _, err := root.OpenDirReadOnly(filepath.Dir(nested)); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("OpenDirReadOnly(EXDEV) err=%v, want EXDEV", err)
		}
		if fd, err := root.OpenDirRaw(filepath.Dir(nested)); !errors.Is(err, syscall.EXDEV) || fd != -1 {
			if err == nil {
				_ = syscall.Close(fd)
			}
			t.Fatalf("OpenDirRaw(EXDEV) = (%d, %v), want (-1, EXDEV)", fd, err)
		}
		if openat2Disabled.Load() {
			t.Fatalf("EXDEV must not latch openat2Disabled")
		}
	})
}

func BenchmarkRootWriteRegularFile_Depth8(b *testing.B) {
	realWS, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	dir := filepath.Join(realWS, "d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		b.Fatal(err)
	}
	target := filepath.Join(dir, "file.txt")
	payload := []byte("benchmark payload\n")
	if err := os.WriteFile(target, payload, 0o644); err != nil {
		b.Fatal(err)
	}
	root, err := OpenRoot(realWS)
	if err != nil {
		b.Fatal(err)
	}
	defer root.Close()

	for _, disable := range []bool{false, true} {
		name := "openat2"
		if disable {
			name = "fallback_openParentDirAt"
		}
		b.Run(name, func(b *testing.B) {
			prev := openat2Disabled.Swap(disable)
			defer openat2Disabled.Store(prev)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := root.WriteRegularFile(target, payload, 0o644); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkRootRemoveFile_Depth8(b *testing.B) {
	realWS, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	dir := filepath.Join(realWS, "d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		b.Fatal(err)
	}
	root, err := OpenRoot(realWS)
	if err != nil {
		b.Fatal(err)
	}
	defer root.Close()

	for _, disable := range []bool{false, true} {
		name := "openat2"
		if disable {
			name = "fallback_openParentDirAt"
		}
		b.Run(name, func(b *testing.B) {
			prev := openat2Disabled.Swap(disable)
			defer openat2Disabled.Store(prev)
			const batch = 64
			paths := make([]string, batch)
			for i := range paths {
				paths[i] = filepath.Join(dir, fmt.Sprintf("f_%d.txt", i))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				idx := i % batch
				if idx == 0 {
					b.StopTimer()
					for _, p := range paths {
						if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
							b.Fatal(err)
						}
					}
					b.StartTimer()
				}
				if err := root.RemoveFile(paths[idx]); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestRootLstatFastPathAndForcedFallback(t *testing.T) {
	for _, disableOpenat2 := range []bool{false, true} {
		modeName := "openat2_enabled"
		if disableOpenat2 {
			modeName = "openat2_disabled_fallback"
		}
		t.Run(modeName, func(t *testing.T) {
			prevDisabled := openat2Disabled.Swap(disableOpenat2)
			t.Cleanup(func() { openat2Disabled.Store(prevDisabled) })

			base := t.TempDir()
			wsDir := filepath.Join(base, "ws")
			outsideDir := filepath.Join(base, "outside")
			for _, d := range []string{filepath.Join(wsDir, "sub"), outsideDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			realWS, err := filepath.EvalSymlinks(wsDir)
			if err != nil {
				t.Fatal(err)
			}

			regFile := filepath.Join(realWS, "sub", "hello.txt")
			if err := os.WriteFile(regFile, []byte("hello world"), 0o644); err != nil {
				t.Fatal(err)
			}
			outsideFile := filepath.Join(outsideDir, "secret.txt")
			if err := os.WriteFile(outsideFile, []byte("SECRET"), 0o644); err != nil {
				t.Fatal(err)
			}
			leafLink := filepath.Join(realWS, "sub", "leaf_link.txt")
			if err := os.Symlink(outsideFile, leafLink); err != nil {
				t.Fatal(err)
			}
			parentLink := filepath.Join(realWS, "escape_dir")
			if err := os.Symlink(outsideDir, parentLink); err != nil {
				t.Fatal(err)
			}
			fifoPath := filepath.Join(realWS, "sub", "pipe.fifo")
			if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}

			root, err := OpenRoot(realWS)
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			defer root.Close()

			// 1. Workspace root itself (".").
			rootInfo, err := root.Lstat(realWS)
			if err != nil || !rootInfo.IsDir() {
				t.Fatalf("Lstat(root) = (%v, %v), want dir", rootInfo, err)
			}

			// 2. Subdirectory.
			subInfo, err := root.Lstat(filepath.Join(realWS, "sub"))
			if err != nil || !subInfo.IsDir() {
				t.Fatalf("Lstat(sub) = (%v, %v), want dir", subInfo, err)
			}

			// 3. Regular file + os.SameFile parity with OpenRegularFileReadOnly.
			regInfo, err := root.Lstat(regFile)
			if err != nil || !regInfo.Mode().IsRegular() || regInfo.Size() != int64(len("hello world")) {
				t.Fatalf("Lstat(regFile) = (%v, %v), want regular len=11", regInfo, err)
			}
			f, openInfo, err := root.OpenRegularFileReadOnly(regFile)
			if err != nil {
				t.Fatalf("OpenRegularFileReadOnly: %v", err)
			}
			_ = f.Close()
			if !os.SameFile(regInfo, openInfo) {
				t.Fatalf("os.SameFile(Lstat, OpenRegularFileReadOnly) = false, want true")
			}

			// 4. LstatContained helper.
			containedInfo, err := LstatContained(realWS, regFile)
			if err != nil || !os.SameFile(regInfo, containedInfo) {
				t.Fatalf("LstatContained = (%v, %v), want same file", containedInfo, err)
			}

			// 5. Leaf symlink returns ModeSymlink without following target.
			linkInfo, err := root.Lstat(leafLink)
			if err != nil {
				t.Fatalf("Lstat(leafLink) err = %v, want symlink FileInfo", err)
			}
			if linkInfo.Mode()&os.ModeSymlink == 0 || linkInfo.Mode().IsRegular() {
				t.Fatalf("Lstat(leafLink) mode = %v, want ModeSymlink", linkInfo.Mode())
			}

			// 6. Parent directory symlink is rejected.
			if _, err := root.Lstat(filepath.Join(parentLink, "secret.txt")); err == nil {
				t.Fatalf("expected error statting through parent dir symlink")
			} else if !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("expected ELOOP or ENOTDIR for parent dir symlink, got %v", err)
			}

			// 7. FIFO does not block and reports non-regular mode.
			start := time.Now()
			fifoInfo, err := root.Lstat(fifoPath)
			if err != nil {
				t.Fatalf("Lstat(fifo): %v", err)
			}
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("Lstat(fifo) blocked for %v", time.Since(start))
			}
			if fifoInfo.Mode().IsRegular() || fifoInfo.Mode()&os.ModeNamedPipe == 0 {
				t.Fatalf("Lstat(fifo) mode = %v, want ModeNamedPipe", fifoInfo.Mode())
			}

			// 8. Missing file returns os.ErrNotExist; outside path is rejected.
			if _, err := root.Lstat(filepath.Join(realWS, "sub", "missing.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Lstat(missing) err = %v, want os.ErrNotExist", err)
			}
			if _, err := root.Lstat(outsideFile); err == nil {
				t.Fatalf("Lstat(outsideFile) unexpectedly succeeded")
			}
		})
	}
}

func TestRootLstatOpenat2FallbackErrors(t *testing.T) {
	for _, latchErrno := range []syscall.Errno{syscall.ENOSYS, syscall.EPERM} {
		t.Run("latches_on_"+latchErrno.Error(), func(t *testing.T) {
			prevDisabled := openat2Disabled.Swap(false)
			prevCall := openat2Call
			t.Cleanup(func() {
				openat2Disabled.Store(prevDisabled)
				openat2Call = prevCall
			})

			var calls atomic.Int32
			openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
				calls.Add(1)
				return -1, latchErrno
			}

			realWS, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(realWS, "a.txt")
			if err := os.WriteFile(target, []byte("ok"), 0o644); err != nil {
				t.Fatal(err)
			}
			root, err := OpenRoot(realWS)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()

			info, err := root.Lstat(target)
			if err != nil || !info.Mode().IsRegular() || info.Size() != 2 {
				t.Fatalf("Lstat fallback after %v = (%v, %v), want regular size 2", latchErrno, info, err)
			}
			if !openat2Disabled.Load() {
				t.Fatalf("expected openat2Disabled to latch true after %v", latchErrno)
			}
			wantCalls := int32(1)
			if latchErrno == syscall.EPERM {
				wantCalls = 2 // target call + "." probe
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("openat2Call count = %d, want %d", got, wantCalls)
			}

			// Subsequent Lstat must bypass openat2Call completely.
			if _, err := root.Lstat(realWS); err != nil {
				t.Fatalf("second Lstat(root) failed: %v", err)
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("openat2Call count after latch = %d, want %d", got, wantCalls)
			}
		})
	}

	t.Run("target_EPERM_does_not_latch", func(t *testing.T) {
		prevDisabled := openat2Disabled.Swap(false)
		prevCall := openat2Call
		t.Cleanup(func() {
			openat2Disabled.Store(prevDisabled)
			openat2Call = prevCall
		})

		realWS, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(realWS, "a.txt")
		if err := os.WriteFile(target, []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
			if path == "." {
				return openat2WithEINTR(dirfd, path, how)
			}
			return -1, syscall.EPERM
		}

		if _, err := root.Lstat(target); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("expected target EPERM, got %v", err)
		}
		if openat2Disabled.Load() {
			t.Fatalf("target-specific EPERM must not latch openat2Disabled")
		}
	})

	t.Run("EAGAIN_falls_back_without_latching", func(t *testing.T) {
		prevDisabled := openat2Disabled.Swap(false)
		prevCall := openat2Call
		t.Cleanup(func() {
			openat2Disabled.Store(prevDisabled)
			openat2Call = prevCall
		})

		openat2Call = func(dirfd int, path string, how *openHow) (int, error) {
			return -1, syscall.EAGAIN
		}

		realWS, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(realWS, "sub", "a.txt")
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		info, err := root.Lstat(target)
		if err != nil || !info.Mode().IsRegular() || info.Size() != 2 {
			t.Fatalf("Lstat after EAGAIN = (%v, %v), want regular size 2", info, err)
		}
		if openat2Disabled.Load() {
			t.Fatalf("EAGAIN must not latch openat2Disabled")
		}
	})
}

func TestRootVerifyIdentityLinuxOpenat2AndFallback(t *testing.T) {
	for _, disableOpenat2 := range []bool{false, true} {
		name := "openat2_enabled"
		if disableOpenat2 {
			name = "openat2_disabled_fallback"
		}
		t.Run(name, func(t *testing.T) {
			prevDisabled := openat2Disabled.Swap(disableOpenat2)
			t.Cleanup(func() { openat2Disabled.Store(prevDisabled) })

			realBase, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			ancestor := filepath.Join(realBase, "a")
			target := filepath.Join(ancestor, "b")
			outside := filepath.Join(realBase, "outside")
			for _, d := range []string{target, outside} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			root, err := OpenRoot(target)
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			defer root.Close()

			if !root.VerifyIdentity() {
				t.Fatalf("expected VerifyIdentity() == true before mutation")
			}

			// Replace ancestor with a symlink to outside while moving b into outside/b (preserving inode).
			movedB := filepath.Join(outside, "b")
			if err := os.Rename(target, movedB); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(ancestor); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, ancestor); err != nil {
				t.Fatal(err)
			}

			if !disableOpenat2 {
				// openat2 with RESOLVE_NO_SYMLINKS catches ancestor symlink swaps even when inode is preserved.
				if root.VerifyIdentity() {
					t.Fatalf("expected VerifyIdentity() == false when ancestor becomes a symlink under openat2")
				}
			}

			// Replacing outside/b with a fresh directory must fail under both openat2 and fallback.
			if err := os.Remove(movedB); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(movedB, 0o755); err != nil {
				t.Fatal(err)
			}
			if root.VerifyIdentity() {
				t.Fatalf("expected VerifyIdentity() == false when target inode changes")
			}
		})
	}
}

func TestWriteOpenedRegularFileFD(t *testing.T) {
	t.Run("rejects_directory_and_closes_fd", func(t *testing.T) {
		dir := t.TempDir()
		fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		err = writeOpenedRegularFileFD(fd, dir, []byte("nope"))
		if err == nil || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("expected is a directory error, got %v", err)
		}
		if IsWriteAfterTruncate(err) {
			t.Fatalf("directory rejection must not set IsWriteAfterTruncate: %v", err)
		}
		if closeErr := syscall.Close(fd); !errors.Is(closeErr, syscall.EBADF) {
			t.Fatalf("expected fd to be closed, got close err=%v", closeErr)
		}
	})

	t.Run("rejects_fifo_and_closes_fd", func(t *testing.T) {
		dir := t.TempDir()
		fifoPath := filepath.Join(dir, "pipe.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
		}
		reader, err := os.OpenFile(fifoPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()

		fd, err := syscall.Open(fifoPath, syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		err = writeOpenedRegularFileFD(fd, fifoPath, []byte("nope"))
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected not a regular file error, got %v", err)
		}
		if IsWriteAfterTruncate(err) {
			t.Fatalf("FIFO rejection must not set IsWriteAfterTruncate: %v", err)
		}
		if closeErr := syscall.Close(fd); !errors.Is(closeErr, syscall.EBADF) {
			t.Fatalf("expected fd to be closed, got close err=%v", closeErr)
		}
	})

	t.Run("zero_byte_write_truncates_existing_file", func(t *testing.T) {
		for _, disableOpenat2 := range []bool{false, true} {
			prevDisabled := openat2Disabled.Swap(disableOpenat2)
			t.Cleanup(func() { openat2Disabled.Store(prevDisabled) })

			realWS, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root, err := OpenRoot(realWS)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()

			target := filepath.Join(realWS, "zero.txt")
			if _, err := root.WriteRegularFile(target, []byte("non-empty content"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := root.WriteRegularFile(target, nil, 0o644); err != nil {
				t.Fatalf("zero-byte write (disableOpenat2=%v): %v", disableOpenat2, err)
			}
			got, err := os.ReadFile(target)
			if err != nil || len(got) != 0 {
				t.Fatalf("expected empty file, got %q err=%v", string(got), err)
			}
		}
	})

	t.Run("partial_writes_and_EINTR_retry", func(t *testing.T) {
		prevWrite := writeFDCall
		t.Cleanup(func() { writeFDCall = prevWrite })

		var calls int
		writeFDCall = func(fd int, p []byte) (int, error) {
			calls++
			if calls == 1 {
				return -1, syscall.EINTR
			}
			chunk := p
			if len(chunk) > 3 {
				chunk = chunk[:3]
			}
			return syscall.Write(fd, chunk)
		}

		realWS, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		root, err := OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		target := filepath.Join(realWS, "partial.txt")
		want := "hello-partial-write-loop!"
		if _, err := root.WriteRegularFile(target, []byte(want), 0o644); err != nil {
			t.Fatalf("WriteRegularFile: %v", err)
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != want {
			t.Fatalf("got %q err=%v, want %q", string(got), err, want)
		}
		if calls < 5 {
			t.Fatalf("expected multiple partial write calls + EINTR retry, got %d", calls)
		}
	})

	t.Run("post_truncate_error_wrapping", func(t *testing.T) {
		realWS, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		root, err := OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		target := filepath.Join(realWS, "err.txt")

		// 1. ftruncate failure is NOT post-truncate.
		prevTrunc := ftruncateFDCall
		ftruncateFDCall = func(fd int, length int64) error { return syscall.EIO }
		_, err = root.WriteRegularFile(target, []byte("abc"), 0o644)
		ftruncateFDCall = prevTrunc
		if !errors.Is(err, syscall.EIO) || IsWriteAfterTruncate(err) {
			t.Fatalf("ftruncate error: got %v (afterTruncate=%v), want EIO with afterTruncate=false", err, IsWriteAfterTruncate(err))
		}

		// 2. Write error IS post-truncate.
		prevWrite := writeFDCall
		writeFDCall = func(fd int, p []byte) (int, error) { return -1, syscall.ENOSPC }
		_, err = root.WriteRegularFile(target, []byte("abc"), 0o644)
		writeFDCall = prevWrite
		if !errors.Is(err, syscall.ENOSPC) || !IsWriteAfterTruncate(err) {
			t.Fatalf("write error: got %v (afterTruncate=%v), want ENOSPC with afterTruncate=true", err, IsWriteAfterTruncate(err))
		}

		// 3. Zero-byte return from write wraps io.ErrShortWrite as post-truncate.
		writeFDCall = func(fd int, p []byte) (int, error) { return 0, nil }
		_, err = root.WriteRegularFile(target, []byte("abc"), 0o644)
		writeFDCall = prevWrite
		if !errors.Is(err, io.ErrShortWrite) || !IsWriteAfterTruncate(err) {
			t.Fatalf("short write error: got %v (afterTruncate=%v), want ErrShortWrite with afterTruncate=true", err, IsWriteAfterTruncate(err))
		}

		// 4. Close error IS post-truncate.
		prevClose := closeFDCall
		closeFDCall = func(fd int) error {
			_ = syscall.Close(fd)
			return syscall.EIO
		}
		_, err = root.WriteRegularFile(target, []byte("abc"), 0o644)
		closeFDCall = prevClose
		if !errors.Is(err, syscall.EIO) || !IsWriteAfterTruncate(err) {
			t.Fatalf("close error: got %v (afterTruncate=%v), want EIO with afterTruncate=true", err, IsWriteAfterTruncate(err))
		}
	})

	t.Run("zero_allocations_in_writeOpenedRegularFileFD", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "alloc.txt")
		if err := os.WriteFile(target, []byte("seed"), 0o644); err != nil {
			t.Fatal(err)
		}
		payload := []byte("0123456789abcdef")
		flags := syscall.O_WRONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
		allocs := testing.AllocsPerRun(50, func() {
			fd, err := syscall.Open(target, flags, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeOpenedRegularFileFD(fd, target, payload); err != nil {
				t.Fatal(err)
			}
		})
		if allocs > 1 {
			t.Fatalf("writeOpenedRegularFileFD + syscall.Open allocated %.1f objects/run, want <= 1 (path conversion only, zero *os.File/Stat allocs)", allocs)
		}
	})
}

func TestOpenat2ZeroAllocAndEdgeCases(t *testing.T) {
	realWS, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(realWS, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	shortFile := filepath.Join(subDir, "hello.txt")
	const wantContent = "hello zero alloc\n"
	if err := os.WriteFile(shortFile, []byte(wantContent), 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Warm up once to detect whether the kernel supports openat2.
	var warmRF RegularFile
	if err := root.OpenRegularFileRawInto(shortFile, &warmRF); err != nil {
		t.Fatalf("warm OpenRegularFileRawInto: %v", err)
	}
	if err := warmRF.Close(); err != nil {
		t.Fatalf("warm Close: %v", err)
	}

	t.Run("zero_alloc_OpenDirRaw_short_path", func(t *testing.T) {
		if openat2Disabled.Load() {
			t.Skip("openat2 unavailable on this kernel")
		}
		allocs := testing.AllocsPerRun(50, func() {
			fd, err := root.OpenDirRaw(subDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Close(fd); err != nil {
				t.Fatal(err)
			}
		})
		if allocs != 0 {
			t.Fatalf("Root.OpenDirRaw allocated %.1f objects/run, want 0", allocs)
		}
	})

	t.Run("zero_alloc_OpenRegularFileRawInto_short_path", func(t *testing.T) {
		if openat2Disabled.Load() {
			t.Skip("openat2 unavailable on this kernel")
		}
		var buf [64]byte
		allocs := testing.AllocsPerRun(50, func() {
			var rf RegularFile
			if err := root.OpenRegularFileRawInto(shortFile, &rf); err != nil {
				t.Fatal(err)
			}
			if rf.Size() != int64(len(wantContent)) {
				t.Fatalf("size = %d, want %d", rf.Size(), len(wantContent))
			}
			n, err := rf.Read(buf[:])
			if err != nil || n != len(wantContent) {
				t.Fatalf("Read = (%d, %v), want (%d, nil)", n, err, len(wantContent))
			}
			if err := rf.Close(); err != nil {
				t.Fatal(err)
			}
		})
		if allocs != 0 {
			t.Fatalf("Root.OpenRegularFileRawInto allocated %.1f objects/run, want 0", allocs)
		}
	})

	t.Run("heap_fallback_for_long_relative_path_256_or_more", func(t *testing.T) {
		// Build a nested relative path whose length is >= 256 bytes so openat2WithEINTR
		// exercises the syscall.BytePtrFromString heap fallback.
		seg := strings.Repeat("d", 64)
		longDir := filepath.Join(realWS, seg, seg, seg, seg)
		if err := os.MkdirAll(longDir, 0o755); err != nil {
			t.Fatal(err)
		}
		longFile := filepath.Join(longDir, "long_target.txt")
		relLong, ok := RelWithinRoot(realWS, longFile)
		if !ok || len(relLong) < 256 {
			t.Fatalf("expected relative path len >= 256, got ok=%v len=%d", ok, len(relLong))
		}
		if err := os.WriteFile(longFile, []byte("long-path-ok"), 0o644); err != nil {
			t.Fatal(err)
		}

		dirFD, err := root.OpenDirRaw(longDir)
		if err != nil {
			t.Fatalf("OpenDirRaw(longDir): %v", err)
		}
		_ = syscall.Close(dirFD)

		var rf RegularFile
		if err := root.OpenRegularFileRawInto(longFile, &rf); err != nil {
			t.Fatalf("OpenRegularFileRawInto(longFile): %v", err)
		}
		defer rf.Close()
		got, err := io.ReadAll(&rf)
		if err != nil || string(got) != "long-path-ok" {
			t.Fatalf("ReadAll(longFile) = (%q, %v), want (%q, nil)", string(got), err, "long-path-ok")
		}
	})

	t.Run("embedded_NUL_returns_EINVAL", func(t *testing.T) {
		shortNul := "pkg/sub/a\x00b.txt"
		if fd, err := openat2WithEINTR(root.fd, shortNul, &openHowReadOnlyLeaf); !errors.Is(err, syscall.EINVAL) || fd != -1 {
			if fd >= 0 {
				_ = syscall.Close(fd)
			}
			t.Fatalf("openat2WithEINTR(short NUL) = (%d, %v), want (-1, EINVAL)", fd, err)
		}

		longNul := strings.Repeat("a", 260) + "\x00b.txt"
		if fd, err := openat2WithEINTR(root.fd, longNul, &openHowReadOnlyLeaf); !errors.Is(err, syscall.EINVAL) || fd != -1 {
			if fd >= 0 {
				_ = syscall.Close(fd)
			}
			t.Fatalf("openat2WithEINTR(long NUL) = (%d, %v), want (-1, EINVAL)", fd, err)
		}

		var rf RegularFile
		err := root.OpenRegularFileRawInto(filepath.Join(subDir, "bad\x00name.txt"), &rf)
		if !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("OpenRegularFileRawInto(NUL) err = %v, want EINVAL", err)
		}
		if err := rf.Close(); err != nil {
			t.Fatalf("Close after NUL error: %v", err)
		}
		var b [8]byte
		if _, err := rf.Read(b[:]); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after NUL error = %v, want os.ErrClosed", err)
		}
	})

	t.Run("symlink_ELOOP_FIFO_nonblocking_and_idempotent_Close", func(t *testing.T) {
		symlinkPath := filepath.Join(subDir, "link.txt")
		if err := os.Symlink(shortFile, symlinkPath); err != nil {
			t.Fatal(err)
		}
		var rf RegularFile
		if err := root.OpenRegularFileRawInto(symlinkPath, &rf); !errors.Is(err, syscall.ELOOP) {
			_ = rf.Close()
			t.Fatalf("OpenRegularFileRawInto(symlink) err = %v, want ELOOP", err)
		}
		// Close must be a safe, idempotent no-op after a failed open (must not close fd 0).
		if err := rf.Close(); err != nil {
			t.Fatalf("Close after symlink error: %v", err)
		}
		if err := rf.Close(); err != nil {
			t.Fatalf("second Close after symlink error: %v", err)
		}
		var b [8]byte
		if _, err := rf.Read(b[:]); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after symlink error = %v, want os.ErrClosed", err)
		}

		fifoPath := filepath.Join(subDir, "pipe.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Skipf("mkfifo unsupported: %v", err)
		}
		start := time.Now()
		var fifoRF RegularFile
		err := root.OpenRegularFileRawInto(fifoPath, &fifoRF)
		elapsed := time.Since(start)
		if elapsed > 500*time.Millisecond {
			t.Fatalf("OpenRegularFileRawInto(FIFO) blocked for %v", elapsed)
		}
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			_ = fifoRF.Close()
			t.Fatalf("OpenRegularFileRawInto(FIFO) err = %v, want not a regular file", err)
		}
		if err := fifoRF.Close(); err != nil {
			t.Fatalf("Close after FIFO error: %v", err)
		}
		if _, err := fifoRF.Read(b[:]); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after FIFO error = %v, want os.ErrClosed", err)
		}

		// Successful open: Close is idempotent and post-close Read returns os.ErrClosed.
		var okRF RegularFile
		if err := root.OpenRegularFileRawInto(shortFile, &okRF); err != nil {
			t.Fatalf("OpenRegularFileRawInto(shortFile): %v", err)
		}
		if err := okRF.Close(); err != nil {
			t.Fatalf("first Close: %v", err)
		}
		if err := okRF.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if _, err := okRF.Read(b[:]); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after Close = %v, want os.ErrClosed", err)
		}

		// Nil root and nil dst fail closed safely.
		var nilRoot *Root
		var nilRootRF RegularFile
		if err := nilRoot.OpenRegularFileRawInto(shortFile, &nilRootRF); err == nil {
			t.Fatalf("expected error on nil root")
		}
		if err := nilRootRF.Close(); err != nil {
			t.Fatalf("Close after nil root error: %v", err)
		}
		if err := root.OpenRegularFileRawInto(shortFile, nil); err == nil {
			t.Fatalf("expected error on nil dst")
		}
	})
}

func TestRootSupportsAtomicSingleWalk(t *testing.T) {
	var nilRoot *Root
	if nilRoot.SupportsAtomicSingleWalk() {
		t.Fatalf("nil Root must not report SupportsAtomicSingleWalk")
	}

	dir := t.TempDir()
	root, err := OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	prevDisabled := openat2Disabled.Load()
	defer openat2Disabled.Store(prevDisabled)

	openat2Disabled.Store(false)
	if !root.SupportsAtomicSingleWalk() {
		t.Fatalf("open Root with openat2 enabled must report SupportsAtomicSingleWalk=true")
	}

	openat2Disabled.Store(true)
	if root.SupportsAtomicSingleWalk() {
		t.Fatalf("open Root with openat2Disabled=true must report SupportsAtomicSingleWalk=false")
	}

	openat2Disabled.Store(false)
	if err := root.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if root.SupportsAtomicSingleWalk() {
		t.Fatalf("closed Root must report SupportsAtomicSingleWalk=false")
	}
}


