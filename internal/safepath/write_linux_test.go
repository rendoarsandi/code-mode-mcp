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

			// 2. OpenDirReadOnly on root itself and nested directory.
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
			if df, err := root.OpenDirReadOnly(dirLink); err == nil {
				_ = df.Close()
				t.Fatalf("OpenDirReadOnly(dirLink) unexpectedly succeeded")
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

			// 7. Escape path rejected; missing file returns os.ErrNotExist.
			if f, _, err := root.OpenRegularFileReadOnly(outsideFile); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
				if f != nil {
					_ = f.Close()
				}
				t.Fatalf("OpenRegularFileReadOnly(outside) err=%v, want escape error", err)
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

func TestRootOpenRegularFileScanRelAndDirRawRel(t *testing.T) {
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
			if err := os.WriteFile(outsideFile, []byte("OUTSIDE"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(realWS, "root.txt"), []byte("root-data"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(realWS, "d1", "d2", "nested.txt"), []byte("nested-data"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outsideFile, filepath.Join(realWS, "d1", "d2", "leaf_link.txt")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outsideDir, filepath.Join(realWS, "d1", "escape_dir")); err != nil {
				t.Fatal(err)
			}
			fifoPath := filepath.Join(realWS, "d1", "pipe.fifo")
			if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}

			// Long path >= 512 bytes to exercise BytePtrFromString fallback in openat2WithEINTR.
			longSegs := make([]string, 0, 12)
			for i := 0; i < 11; i++ {
				longSegs = append(longSegs, strings.Repeat(fmt.Sprintf("%c", 'a'+i), 50))
			}
			longDirRel := strings.Join(longSegs, "/")
			longFileRel := longDirRel + "/long.txt"
			if len(longFileRel) < 512 {
				t.Fatalf("expected longFileRel len >= 512, got %d", len(longFileRel))
			}
			if err := os.MkdirAll(filepath.Join(realWS, filepath.FromSlash(longDirRel)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(realWS, filepath.FromSlash(longFileRel)), []byte("long-ok"), 0o644); err != nil {
				t.Fatal(err)
			}

			root, err := OpenRoot(realWS)
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			defer root.Close()

			// Zero-value ScanFile must be safely closed.
			var zero ScanFile
			if err := zero.Close(); err != nil {
				t.Fatalf("zero.Close() = %v", err)
			}
			if _, err := zero.Read(make([]byte, 4)); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("zero.Read() err = %v, want os.ErrClosed", err)
			}

			// 1. Valid relative files (root, nested, and >=512B path).
			scratch := make([]byte, 64)
			for _, tc := range []struct {
				rel  string
				want string
			}{
				{"root.txt", "root-data"},
				{"d1/d2/nested.txt", "nested-data"},
				{longFileRel, "long-ok"},
			} {
				sf, err := root.OpenRegularFileScanRel(tc.rel)
				if err != nil {
					t.Fatalf("OpenRegularFileScanRel(%q): %v", tc.rel, err)
				}
				if sf.Size() != int64(len(tc.want)) {
					_ = sf.Close()
					t.Fatalf("Size(%q) = %d, want %d", tc.rel, sf.Size(), len(tc.want))
				}
				n, rerr := sf.Read(scratch)
				if rerr != nil || string(scratch[:n]) != tc.want {
					_ = sf.Close()
					t.Fatalf("Read(%q) = (%q, %v), want (%q, nil)", tc.rel, string(scratch[:n]), rerr, tc.want)
				}
				if _, eofErr := sf.Read(scratch); !errors.Is(eofErr, io.EOF) {
					_ = sf.Close()
					t.Fatalf("second Read(%q) err = %v, want io.EOF", tc.rel, eofErr)
				}
				if err := sf.Close(); err != nil {
					t.Fatalf("Close(%q): %v", tc.rel, err)
				}
				// Idempotent close & read-after-close.
				if err := sf.Close(); err != nil {
					t.Fatalf("second Close(%q): %v", tc.rel, err)
				}
				if _, err := sf.Read(scratch); !errors.Is(err, os.ErrClosed) {
					t.Fatalf("Read after close(%q) err = %v, want os.ErrClosed", tc.rel, err)
				}
			}

			// 2. Reject invalid relative paths, symlinks, FIFOs, and directories.
			for _, badRel := range []string{
				"",
				".",
				"..",
				"../outside/secret.txt",
				"d1/../root.txt",
				"/etc/passwd",
				"d1//d2/nested.txt",
				"d1/./d2/nested.txt",
				"root.txt\x00",
				"d1/d2/leaf_link.txt",
				"d1/escape_dir/secret.txt",
				"d1/d2",
			} {
				if sf, err := root.OpenRegularFileScanRel(badRel); err == nil {
					_ = sf.Close()
					t.Fatalf("OpenRegularFileScanRel(%q) unexpectedly succeeded", badRel)
				}
			}

			start := time.Now()
			if sf, err := root.OpenRegularFileScanRel("d1/pipe.fifo"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
				_ = sf.Close()
				t.Fatalf("OpenRegularFileScanRel(fifo) err = %v, want not a regular file", err)
			}
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("OpenRegularFileScanRel(fifo) blocked")
			}

			// 3. OpenDirRawRel on root ("" and "."), nested dir, and long dir.
			dirBuf := make([]byte, 4096)
			for _, relDir := range []string{"", ".", "d1/d2", longDirRel} {
				fd, err := root.OpenDirRawRel(relDir)
				if err != nil {
					t.Fatalf("OpenDirRawRel(%q): %v", relDir, err)
				}
				n, rerr := syscall.ReadDirent(fd, dirBuf)
				_ = syscall.Close(fd)
				if rerr != nil || n <= 0 {
					t.Fatalf("ReadDirent(%q) = (%d, %v), want >0", relDir, n, rerr)
				}
			}

			// 4. OpenDirRawRel rejects symlink dir, regular file, and invalid paths.
			for _, badDir := range []string{
				"..",
				"d1/..",
				"/tmp",
				"d1//d2",
				"d1/escape_dir",
				"d1/d2/nested.txt",
				"d1\x00",
			} {
				if fd, err := root.OpenDirRawRel(badDir); err == nil {
					_ = syscall.Close(fd)
					t.Fatalf("OpenDirRawRel(%q) unexpectedly succeeded", badDir)
				}
			}
		})
	}
}

func TestRootScanRelAndDirRawRelZeroAllocs(t *testing.T) {
	prevDisabled := openat2Disabled.Swap(false)
	t.Cleanup(func() { openat2Disabled.Store(prevDisabled) })

	realWS, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	nestedDir := filepath.Join(realWS, "d1", "d2")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("package main\nfunc main() {}\n")
	if err := os.WriteFile(filepath.Join(nestedDir, "nested.go"), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Warm up once to verify openat2 is supported on this kernel.
	sf, err := root.OpenRegularFileScanRel("d1/d2/nested.go")
	if err != nil {
		t.Fatalf("warmup OpenRegularFileScanRel: %v", err)
	}
	_ = sf.Close()
	if openat2Disabled.Load() {
		t.Skip("openat2 is unavailable in this environment")
	}

	scratch := make([]byte, 128)
	fileAllocs := testing.AllocsPerRun(50, func() {
		f, err := root.OpenRegularFileScanRel("d1/d2/nested.go")
		if err != nil {
			t.Fatalf("OpenRegularFileScanRel: %v", err)
		}
		n, rerr := f.Read(scratch)
		if rerr != nil || n != len(payload) {
			_ = f.Close()
			t.Fatalf("Read = (%d, %v), want (%d, nil)", n, rerr, len(payload))
		}
		if cerr := f.Close(); cerr != nil {
			t.Fatalf("Close: %v", cerr)
		}
	})
	if fileAllocs != 0 {
		t.Fatalf("OpenRegularFileScanRel + Read + Close allocated %.2f allocs/run, want 0", fileAllocs)
	}

	dirAllocs := testing.AllocsPerRun(50, func() {
		fd, err := root.OpenDirRawRel("d1/d2")
		if err != nil {
			t.Fatalf("OpenDirRawRel: %v", err)
		}
		if cerr := syscall.Close(fd); cerr != nil {
			t.Fatalf("Close dir fd: %v", cerr)
		}
	})
	if dirAllocs != 0 {
		t.Fatalf("OpenDirRawRel + Close allocated %.2f allocs/run, want 0", dirAllocs)
	}
}

