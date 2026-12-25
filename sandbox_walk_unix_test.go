//go:build linux || darwin

package main

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"code-mode-mcp/internal/safepath"
)

func appendSyntheticDirent(buf []byte, ino uint64, dtype uint8, name string) []byte {
	reclen := walkDirentNameOffset + len(name) + 1
	// Align to 8 bytes like kernel dirent records.
	if rem := reclen % 8; rem != 0 {
		reclen += 8 - rem
	}
	rec := make([]byte, reclen)
	binary.NativeEndian.PutUint64(rec[walkDirentInoOffset:], ino)
	binary.NativeEndian.PutUint16(rec[walkDirentReclenOffset:], uint16(reclen))
	rec[walkDirentTypeOffset] = dtype
	copy(rec[walkDirentNameOffset:], name)
	return append(buf, rec...)
}

func TestParseWalkDirents_DTUnknownFallbackAndSpecialEntries(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "reg.go")
	subPath := filepath.Join(dir, "sub")
	linkPath := filepath.Join(dir, "link.go")
	fifoPath := filepath.Join(dir, "pipe.txt")

	mustWriteFile(t, regPath, "package main\n")
	mustMkdirAll(t, subPath)
	mustSymlink(t, regPath, linkPath)
	hasFIFO := syscall.Mkfifo(fifoPath, 0o600) == nil

	var raw []byte
	raw = appendSyntheticDirent(raw, 1, syscall.DT_DIR, ".")
	raw = appendSyntheticDirent(raw, 2, syscall.DT_DIR, "..")
	raw = appendSyntheticDirent(raw, 0, syscall.DT_REG, "deleted.go")
	raw = appendSyntheticDirent(raw, 3, syscall.DT_FIFO, "explicit_fifo.txt")
	raw = appendSyntheticDirent(raw, 4, syscall.DT_UNKNOWN, "reg.go")
	raw = appendSyntheticDirent(raw, 5, syscall.DT_UNKNOWN, "sub")
	raw = appendSyntheticDirent(raw, 6, syscall.DT_UNKNOWN, "link.go")
	if hasFIFO {
		raw = appendSyntheticDirent(raw, 7, syscall.DT_UNKNOWN, "pipe.txt")
	}
	raw = appendSyntheticDirent(raw, 8, syscall.DT_UNKNOWN, "vanished.go")

	dirFD, err := openWalkDirWithEINTR(dir)
	if err != nil {
		t.Fatalf("openWalkDirWithEINTR: %v", err)
	}
	defer func() { _ = syscall.Close(dirFD) }()

	got := make(map[string]walkEntryKind)
	completed := parseWalkDirents(dirFD, dir, raw, func(nameBytes []byte, kind walkEntryKind) bool {
		got[string(nameBytes)] = kind
		return true
	})
	if !completed {
		t.Fatalf("parseWalkDirents returned false, want true")
	}

	want := map[string]walkEntryKind{
		"reg.go":  walkEntryRegular,
		"sub":     walkEntryDir,
		"link.go": walkEntrySymlink,
	}
	if len(got) != len(want) {
		t.Fatalf("parseWalkDirents got %v, want %v", got, want)
	}
	for name, wantKind := range want {
		if got[name] != wantKind {
			t.Fatalf("entry %q kind = %v, want %v", name, got[name], wantKind)
		}
	}

	// Verify early stop halts iteration immediately.
	visited := 0
	completed = parseWalkDirents(dirFD, dir, raw, func(_ []byte, _ walkEntryKind) bool {
		visited++
		return false
	})
	if completed || visited != 1 {
		t.Fatalf("early stop: completed=%v visited=%d, want false, 1", completed, visited)
	}

	// Verify truncated/invalid reclen buffers do not panic.
	_ = parseWalkDirents(dirFD, dir, raw[:walkDirentNameOffset-1], func(_ []byte, _ walkEntryKind) bool {
		t.Fatalf("unexpected yield on truncated header")
		return true
	})
	badReclen := make([]byte, walkDirentNameOffset+8)
	binary.NativeEndian.PutUint16(badReclen[walkDirentReclenOffset:], 1)
	_ = parseWalkDirents(dirFD, dir, badReclen, func(_ []byte, _ walkEntryKind) bool {
		t.Fatalf("unexpected yield on invalid reclen")
		return true
	})

	// Verify streamWalkDirEntries handles nil dirBuf gracefully.
	var streamed []string
	streamWalkDirEntries(nil, dir, nil, func(nameBytes []byte, _ walkEntryKind) bool {
		streamed = append(streamed, string(nameBytes))
		return true
	})
	if len(streamed) < 3 {
		t.Fatalf("streamWalkDirEntries(nil buf) got %v, want at least 3 entries", streamed)
	}
	_ = os.Remove(fifoPath)
}

func TestParseWalkDirents_DTUnknownUsesPinnedDirFD(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fstatat on pinned dirFD is Linux-specific")
	}
	base := t.TempDir()
	origDir := filepath.Join(base, "target")
	movedDir := filepath.Join(base, "moved")
	outsideDir := filepath.Join(base, "outside")
	mustMkdirAll(t, filepath.Join(origDir, "sub"))
	mustWriteFile(t, filepath.Join(origDir, "orig.go"), "package main\n")
	mustMkdirAll(t, outsideDir)
	mustWriteFile(t, filepath.Join(outsideDir, "outside.go"), "package outside\n")
	// In outsideDir, "sub" is a regular file instead of a directory.
	mustWriteFile(t, filepath.Join(outsideDir, "sub"), "not a dir\n")

	dirFD, err := openWalkDirWithEINTR(origDir)
	if err != nil {
		t.Fatalf("openWalkDirWithEINTR: %v", err)
	}
	defer func() { _ = syscall.Close(dirFD) }()

	// Swap origDir on disk with a symlink to outsideDir while dirFD remains open.
	if err := os.Rename(origDir, movedDir); err != nil {
		t.Fatalf("rename: %v", err)
	}
	mustSymlink(t, outsideDir, origDir)

	var raw []byte
	raw = appendSyntheticDirent(raw, 10, syscall.DT_UNKNOWN, "orig.go")
	raw = appendSyntheticDirent(raw, 11, syscall.DT_UNKNOWN, "sub")
	raw = appendSyntheticDirent(raw, 12, syscall.DT_UNKNOWN, "outside.go")

	got := make(map[string]walkEntryKind)
	parseWalkDirents(dirFD, origDir, raw, func(nameBytes []byte, kind walkEntryKind) bool {
		got[string(nameBytes)] = kind
		return true
	})

	if got["orig.go"] != walkEntryRegular {
		t.Fatalf("orig.go kind = %v, want regular (from pinned dirFD)", got["orig.go"])
	}
	if got["sub"] != walkEntryDir {
		t.Fatalf("sub kind = %v, want dir (from pinned dirFD, not swapped outside file)", got["sub"])
	}
	if _, leaked := got["outside.go"]; leaked {
		t.Fatalf("outside.go unexpectedly resolved through swapped path: %v", got)
	}
}

func TestStreamWalkDirEntries_PinnedRootAndEarlyStop(t *testing.T) {
	base := t.TempDir()
	wsDir := filepath.Join(base, "ws")
	outsideDir := filepath.Join(base, "outside")
	subDir := filepath.Join(wsDir, "sub")
	mustMkdirAll(t, subDir)
	mustMkdirAll(t, outsideDir)
	mustWriteFile(t, filepath.Join(subDir, "a.go"), "package sub\n")
	mustWriteFile(t, filepath.Join(subDir, "b.go"), "package sub\n")
	mustWriteFile(t, filepath.Join(outsideDir, "secret.go"), "package outside\n")

	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	realSub := filepath.Join(realWS, "sub")
	linkDir := filepath.Join(realWS, "escape_dir")
	mustSymlink(t, outsideDir, linkDir)

	pinned, err := safepath.OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer pinned.Close()

	sb := &sandbox{
		ctx:        context.Background(),
		root:       wsDir,
		realRoot:   realWS,
		pinnedRoot: pinned,
	}

	bufPtr := acquireWalkDirBuf()
	defer releaseWalkDirBuf(bufPtr)

	got := make(map[string]walkEntryKind)
	streamWalkDirEntries(sb, realSub, *bufPtr, func(nameBytes []byte, kind walkEntryKind) bool {
		got[string(nameBytes)] = kind
		return true
	})
	if len(got) != 2 || got["a.go"] != walkEntryRegular || got["b.go"] != walkEntryRegular {
		t.Fatalf("streamWalkDirEntries(pinned) got=%v, want a.go and b.go", got)
	}

	// Early stop when yield returns false must halt immediately without leaking FDs.
	seen := 0
	streamWalkDirEntries(sb, realSub, *bufPtr, func(_ []byte, _ walkEntryKind) bool {
		seen++
		return false
	})
	if seen != 1 {
		t.Fatalf("early stop yielded %d entries, want 1", seen)
	}

	// Symlink directory must be rejected silently by streamWalkDirEntries.
	leaked := 0
	streamWalkDirEntries(sb, linkDir, *bufPtr, func(_ []byte, _ walkEntryKind) bool {
		leaked++
		return true
	})
	if leaked != 0 {
		t.Fatalf("streamWalkDirEntries(symlink dir) yielded %d entries, want 0", leaked)
	}
}
