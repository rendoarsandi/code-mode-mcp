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
