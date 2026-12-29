package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"code-mode-mcp/internal/safepath"
)

func TestOpenRegularFileRawIntoErrorPaths(t *testing.T) {
	t.Run("nil destination returns error", func(t *testing.T) {
		sb := &sandbox{root: t.TempDir()}
		if err := sb.openRegularFileRawInto(filepath.Join(sb.root, "any.txt"), nil); err == nil {
			t.Fatalf("expected error on nil dst")
		}
	})

	t.Run("canonicalRoot failure leaves zero-value dst closed", func(t *testing.T) {
		missingRoot := filepath.Join(t.TempDir(), "does-not-exist")
		sb := &sandbox{root: missingRoot}

		var rf safepath.RegularFile
		err := sb.openRegularFileRawInto(filepath.Join(missingRoot, "file.txt"), &rf)
		if err == nil {
			_ = rf.Close()
			t.Fatalf("expected error when canonicalRoot fails")
		}

		var buf [16]byte
		if n, rerr := rf.Read(buf[:]); n != 0 || !errors.Is(rerr, os.ErrClosed) {
			t.Fatalf("Read after canonicalRoot error = (%d, %v), want (0, os.ErrClosed)", n, rerr)
		}
		if pos, serr := rf.Seek(0, io.SeekStart); pos != 0 || !errors.Is(serr, os.ErrClosed) {
			t.Fatalf("Seek after canonicalRoot error = (%d, %v), want (0, os.ErrClosed)", pos, serr)
		}
		if cerr := rf.Close(); cerr != nil {
			t.Fatalf("Close after canonicalRoot error = %v, want nil", cerr)
		}
	})

	t.Run("canonicalRoot failure closes previously opened dst", func(t *testing.T) {
		dir := t.TempDir()
		existing := filepath.Join(dir, "existing.txt")
		if err := os.WriteFile(existing, []byte("hello"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		var rf safepath.RegularFile
		if err := safepath.OpenRegularFileRawInto(existing, &rf); err != nil {
			t.Fatalf("OpenRegularFileRawInto: %v", err)
		}

		missingRoot := filepath.Join(dir, "missing-root")
		sb := &sandbox{root: missingRoot}
		if err := sb.openRegularFileRawInto(filepath.Join(missingRoot, "other.txt"), &rf); err == nil {
			_ = rf.Close()
			t.Fatalf("expected error when canonicalRoot fails")
		}

		var buf [16]byte
		if n, rerr := rf.Read(buf[:]); n != 0 || !errors.Is(rerr, os.ErrClosed) {
			t.Fatalf("Read after canonicalRoot error = (%d, %v), want (0, os.ErrClosed)", n, rerr)
		}
		if pos, serr := rf.Seek(0, io.SeekStart); pos != 0 || !errors.Is(serr, os.ErrClosed) {
			t.Fatalf("Seek after canonicalRoot error = (%d, %v), want (0, os.ErrClosed)", pos, serr)
		}
		if cerr := rf.Close(); cerr != nil {
			t.Fatalf("Close after canonicalRoot error = %v, want nil", cerr)
		}
	})
}
