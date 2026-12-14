package safepath

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestOpenRegularFileReadOnly(t *testing.T) {
	dir := t.TempDir()

	regularPath := filepath.Join(dir, "regular.txt")
	wantContent := "hello safepath\n"
	if err := os.WriteFile(regularPath, []byte(wantContent), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	symlinkToFile := filepath.Join(dir, "link_to_file.txt")
	if err := os.Symlink(regularPath, symlinkToFile); err != nil {
		t.Fatalf("Symlink to file: %v", err)
	}

	symlinkToDir := filepath.Join(dir, "link_to_dir")
	if err := os.Symlink(subDir, symlinkToDir); err != nil {
		t.Fatalf("Symlink to dir: %v", err)
	}

	t.Run("regular file succeeds", func(t *testing.T) {
		f, info, err := OpenRegularFileReadOnly(regularPath)
		if err != nil {
			t.Fatalf("OpenRegularFileReadOnly(%q) unexpected error: %v", regularPath, err)
		}
		defer f.Close()

		if info == nil || !info.Mode().IsRegular() {
			t.Fatalf("expected regular FileInfo, got %v", info)
		}
		got, err := io.ReadAll(f)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(got) != wantContent {
			t.Fatalf("content = %q, want %q", string(got), wantContent)
		}
	})

	t.Run("directory returns exact is a directory error", func(t *testing.T) {
		f, info, err := OpenRegularFileReadOnly(subDir)
		if f != nil || info != nil {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("expected nil file and info on error, got f=%v info=%v", f, info)
		}
		wantErr := fmt.Sprintf("read %s: is a directory", subDir)
		if err == nil || err.Error() != wantErr {
			t.Fatalf("error = %v, want %q", err, wantErr)
		}
	})

	t.Run("symlink to regular file rejected via O_NOFOLLOW", func(t *testing.T) {
		f, info, err := OpenRegularFileReadOnly(symlinkToFile)
		if f != nil || info != nil {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("expected nil file and info on symlink, got f=%v info=%v", f, info)
		}
		if err == nil {
			t.Fatalf("expected error opening symlink %q, got nil", symlinkToFile)
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected O_NOFOLLOW error, got ErrNotExist: %v", err)
		}
	})

	t.Run("symlink to directory rejected via O_NOFOLLOW", func(t *testing.T) {
		f, info, err := OpenRegularFileReadOnly(symlinkToDir)
		if f != nil || info != nil {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("expected nil file and info on dir symlink, got f=%v info=%v", f, info)
		}
		if err == nil {
			t.Fatalf("expected error opening dir symlink %q, got nil", symlinkToDir)
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected O_NOFOLLOW error, got ErrNotExist: %v", err)
		}
	})

	t.Run("FIFO returns without blocking and reports not a regular file", func(t *testing.T) {
		fifoPath := filepath.Join(dir, "test.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Skipf("mkfifo not supported: %v", err)
		}

		start := time.Now()
		f, info, err := OpenRegularFileReadOnly(fifoPath)
		elapsed := time.Since(start)

		if f != nil || info != nil {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("expected nil file and info on FIFO, got f=%v info=%v", f, info)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("OpenRegularFileReadOnly(FIFO) blocked for %v", elapsed)
		}
		wantErr := fmt.Sprintf("read %s: not a regular file", fifoPath)
		if err == nil || err.Error() != wantErr {
			t.Fatalf("error = %v, want %q", err, wantErr)
		}
	})

	t.Run("non-existent path returns ErrNotExist", func(t *testing.T) {
		missing := filepath.Join(dir, "does_not_exist.txt")
		f, info, err := OpenRegularFileReadOnly(missing)
		if f != nil || info != nil {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("expected nil file and info on missing path, got f=%v info=%v", f, info)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("error = %v, want os.ErrNotExist", err)
		}
	})
}
