package safepath

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
		mustMkfifoOrSkip(t, fifoPath, 0o600)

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

func TestOpenRegularFileRaw(t *testing.T) {
	dir := t.TempDir()

	regularPath := filepath.Join(dir, "regular.txt")
	wantContent := "hello raw safepath\n"
	if err := os.WriteFile(regularPath, []byte(wantContent), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	emptyPath := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatalf("WriteFile empty: %v", err)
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
		f, err := OpenRegularFileRaw(regularPath)
		if err != nil {
			t.Fatalf("OpenRegularFileRaw(%q) unexpected error: %v", regularPath, err)
		}
		defer f.Close()

		if gotSize := f.Size(); gotSize != int64(len(wantContent)) {
			t.Fatalf("Size() = %d, want %d", gotSize, len(wantContent))
		}
		// Zero-length read must not return EOF.
		if n, err := f.Read(nil); n != 0 || err != nil {
			t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
		}
		got, err := io.ReadAll(f)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(got) != wantContent {
			t.Fatalf("content = %q, want %q", string(got), wantContent)
		}
	})

	t.Run("empty regular file returns EOF", func(t *testing.T) {
		f, err := OpenRegularFileRaw(emptyPath)
		if err != nil {
			t.Fatalf("OpenRegularFileRaw(%q) unexpected error: %v", emptyPath, err)
		}
		defer f.Close()

		if gotSize := f.Size(); gotSize != 0 {
			t.Fatalf("Size() = %d, want 0", gotSize)
		}
		got, err := io.ReadAll(f)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("content = %q, want empty", string(got))
		}
	})

	t.Run("directory returns exact is a directory error", func(t *testing.T) {
		f, err := OpenRegularFileRaw(subDir)
		if f != nil {
			_ = f.Close()
			t.Fatalf("expected nil file on error, got %v", f)
		}
		wantErr := fmt.Sprintf("read %s: is a directory", subDir)
		if err == nil || err.Error() != wantErr {
			t.Fatalf("error = %v, want %q", err, wantErr)
		}
	})

	t.Run("symlink to regular file rejected via O_NOFOLLOW", func(t *testing.T) {
		f, err := OpenRegularFileRaw(symlinkToFile)
		if f != nil {
			_ = f.Close()
			t.Fatalf("expected nil file on symlink, got %v", f)
		}
		if err == nil {
			t.Fatalf("expected error opening symlink %q, got nil", symlinkToFile)
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected O_NOFOLLOW error, got ErrNotExist: %v", err)
		}
	})

	t.Run("symlink to directory rejected via O_NOFOLLOW", func(t *testing.T) {
		f, err := OpenRegularFileRaw(symlinkToDir)
		if f != nil {
			_ = f.Close()
			t.Fatalf("expected nil file on dir symlink, got %v", f)
		}
		if err == nil {
			t.Fatalf("expected error opening dir symlink %q, got nil", symlinkToDir)
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected O_NOFOLLOW error, got ErrNotExist: %v", err)
		}
	})

	t.Run("FIFO returns without blocking and reports not a regular file", func(t *testing.T) {
		fifoPath := filepath.Join(dir, "test_raw.fifo")
		mustMkfifoOrSkip(t, fifoPath, 0o600)

		start := time.Now()
		f, err := OpenRegularFileRaw(fifoPath)
		elapsed := time.Since(start)

		if f != nil {
			_ = f.Close()
			t.Fatalf("expected nil file on FIFO, got %v", f)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("OpenRegularFileRaw(FIFO) blocked for %v", elapsed)
		}
		wantErr := fmt.Sprintf("read %s: not a regular file", fifoPath)
		if err == nil || err.Error() != wantErr {
			t.Fatalf("error = %v, want %q", err, wantErr)
		}
	})

	t.Run("non-existent path returns ErrNotExist", func(t *testing.T) {
		missing := filepath.Join(dir, "does_not_exist_raw.txt")
		f, err := OpenRegularFileRaw(missing)
		if f != nil {
			_ = f.Close()
			t.Fatalf("expected nil file on missing path, got %v", f)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("error = %v, want os.ErrNotExist", err)
		}
	})

	t.Run("Close is idempotent and does not close reused descriptors", func(t *testing.T) {
		f1, err := OpenRegularFileRaw(regularPath)
		if err != nil {
			t.Fatalf("OpenRegularFileRaw #1: %v", err)
		}
		if err := f1.Close(); err != nil {
			t.Fatalf("first Close: %v", err)
		}

		// Open another file that may reuse f1's descriptor number.
		f2, err := OpenRegularFileRaw(regularPath)
		if err != nil {
			t.Fatalf("OpenRegularFileRaw #2: %v", err)
		}
		defer f2.Close()

		// Second Close on f1 must be a no-op and must not disturb f2.
		if err := f1.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}

		var buf [16]byte
		if _, err := f1.Read(buf[:]); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after Close error = %v, want os.ErrClosed", err)
		}

		got, err := io.ReadAll(f2)
		if err != nil {
			t.Fatalf("ReadAll(f2) after f1 double-Close: %v", err)
		}
		if string(got) != wantContent {
			t.Fatalf("f2 content = %q, want %q", string(got), wantContent)
		}
	})

	t.Run("OpenRegularFileRawInto and OpenRegularFileRawContainedInto", func(t *testing.T) {
		var rf RegularFile
		if err := OpenRegularFileRawInto(regularPath, &rf); err != nil {
			t.Fatalf("OpenRegularFileRawInto: %v", err)
		}
		got, err := io.ReadAll(&rf)
		if err != nil || string(got) != wantContent {
			_ = rf.Close()
			t.Fatalf("ReadAll = (%q, %v), want (%q, nil)", string(got), err, wantContent)
		}
		if err := rf.Close(); err != nil {
			t.Fatalf("first Close: %v", err)
		}
		if err := rf.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}

		// Failed open leaves dst in closed sentinel state.
		var failedRF RegularFile
		if err := OpenRegularFileRawInto(filepath.Join(dir, "missing_into.txt"), &failedRF); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenRegularFileRawInto(missing) err = %v, want os.ErrNotExist", err)
		}
		if err := failedRF.Close(); err != nil {
			t.Fatalf("Close after failed open: %v", err)
		}
		var b [8]byte
		if _, err := failedRF.Read(b[:]); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after failed open = %v, want os.ErrClosed", err)
		}

		if err := OpenRegularFileRawInto(regularPath, nil); err == nil {
			t.Fatalf("expected error on nil dst")
		}

		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		var containedRF RegularFile
		if err := OpenRegularFileRawContainedInto(realDir, filepath.Join(realDir, filepath.Base(regularPath)), &containedRF); err != nil {
			t.Fatalf("OpenRegularFileRawContainedInto: %v", err)
		}
		defer containedRF.Close()
		got2, err := io.ReadAll(&containedRF)
		if err != nil || string(got2) != wantContent {
			t.Fatalf("ReadAll(contained) = (%q, %v), want (%q, nil)", string(got2), err, wantContent)
		}
	})
}

func TestRegularFileSeek(t *testing.T) {
	var _ io.ReadSeekCloser = (*RegularFile)(nil)

	dir := t.TempDir()
	path := filepath.Join(dir, "seek.txt")
	content := "0123456789abcdefghij"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	f, err := OpenRegularFileRaw(path)
	if err != nil {
		t.Fatalf("OpenRegularFileRaw: %v", err)
	}
	defer f.Close()

	// io.SeekStart
	pos, err := f.Seek(10, io.SeekStart)
	if err != nil || pos != 10 {
		t.Fatalf("Seek(10, SeekStart) = (%d, %v), want (10, nil)", pos, err)
	}
	buf := make([]byte, 4)
	n, err := f.Read(buf)
	if err != nil || n != 4 || string(buf) != "abcd" {
		t.Fatalf("Read after SeekStart = (%d, %q, %v), want (4, %q, nil)", n, string(buf), err, "abcd")
	}

	// io.SeekCurrent (currently at 14, seek -2 -> 12)
	pos, err = f.Seek(-2, io.SeekCurrent)
	if err != nil || pos != 12 {
		t.Fatalf("Seek(-2, SeekCurrent) = (%d, %v), want (12, nil)", pos, err)
	}
	n, err = f.Read(buf)
	if err != nil || n != 4 || string(buf) != "cdef" {
		t.Fatalf("Read after SeekCurrent = (%d, %q, %v), want (4, %q, nil)", n, string(buf), err, "cdef")
	}

	// io.SeekEnd (len 20, seek -5 -> 15)
	pos, err = f.Seek(-5, io.SeekEnd)
	if err != nil || pos != 15 {
		t.Fatalf("Seek(-5, SeekEnd) = (%d, %v), want (15, nil)", pos, err)
	}
	rest, err := io.ReadAll(f)
	if err != nil || string(rest) != "fghij" {
		t.Fatalf("ReadAll after SeekEnd = (%q, %v), want (%q, nil)", string(rest), err, "fghij")
	}

	// Negative resulting offset must return an error.
	if _, err := f.Seek(-1, io.SeekStart); err == nil {
		t.Fatalf("Seek(-1, SeekStart) unexpectedly succeeded")
	}

	// Closed handle returns os.ErrClosed.
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := f.Seek(0, io.SeekStart); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Seek after Close error = %v, want os.ErrClosed", err)
	}

	// Nil handle returns os.ErrClosed.
	var nilFile *RegularFile
	if _, err := nilFile.Seek(0, io.SeekStart); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Seek on nil RegularFile error = %v, want os.ErrClosed", err)
	}
}

func TestRegularFileZeroValue(t *testing.T) {
	var rf RegularFile

	if got := rf.Size(); got != 0 {
		t.Fatalf("zero-value Size() = %d, want 0", got)
	}

	var buf [16]byte
	if n, err := rf.Read(buf[:]); n != 0 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("zero-value Read(buf) = (%d, %v), want (0, os.ErrClosed)", n, err)
	}
	if n, err := rf.Read(nil); n != 0 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("zero-value Read(nil) = (%d, %v), want (0, os.ErrClosed)", n, err)
	}

	if pos, err := rf.Seek(0, io.SeekStart); pos != 0 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("zero-value Seek(0, SeekStart) = (%d, %v), want (0, os.ErrClosed)", pos, err)
	}

	if err := rf.Close(); err != nil {
		t.Fatalf("zero-value first Close() = %v, want nil", err)
	}
	if err := rf.Close(); err != nil {
		t.Fatalf("zero-value second Close() = %v, want nil", err)
	}

	if n, err := rf.Read(buf[:]); n != 0 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Read after zero-value Close = (%d, %v), want (0, os.ErrClosed)", n, err)
	}
	if pos, err := rf.Seek(0, io.SeekStart); pos != 0 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Seek after zero-value Close = (%d, %v), want (0, os.ErrClosed)", pos, err)
	}
}
