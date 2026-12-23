//go:build linux || darwin

package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"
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

	got := make(map[string]walkEntryKind)
	completed := parseWalkDirents(dir, raw, func(nameBytes []byte, kind walkEntryKind) bool {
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
	completed = parseWalkDirents(dir, raw, func(_ []byte, _ walkEntryKind) bool {
		visited++
		return false
	})
	if completed || visited != 1 {
		t.Fatalf("early stop: completed=%v visited=%d, want false, 1", completed, visited)
	}

	// Verify truncated/invalid reclen buffers do not panic.
	_ = parseWalkDirents(dir, raw[:walkDirentNameOffset-1], func(_ []byte, _ walkEntryKind) bool {
		t.Fatalf("unexpected yield on truncated header")
		return true
	})
	badReclen := make([]byte, walkDirentNameOffset+8)
	binary.NativeEndian.PutUint16(badReclen[walkDirentReclenOffset:], 1)
	_ = parseWalkDirents(dir, badReclen, func(_ []byte, _ walkEntryKind) bool {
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
