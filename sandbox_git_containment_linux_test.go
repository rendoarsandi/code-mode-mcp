//go:build linux

package main

import (
	"context"
	"encoding/binary"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func buildLinuxDirent64Record(ino uint64, dtype uint8, name string) []byte {
	nameLen := len(name) + 1 // include NUL terminator
	rawLen := linuxDirentNameOffset + nameLen
	// Align to 8 bytes as the Linux kernel does for linux_dirent64.
	reclen := (rawLen + 7) &^ 7
	rec := make([]byte, reclen)
	binary.NativeEndian.PutUint64(rec[linuxDirentInoOffset:], ino)
	binary.NativeEndian.PutUint16(rec[linuxDirentReclenOffset:], uint16(reclen))
	rec[linuxDirentTypeOffset] = dtype
	copy(rec[linuxDirentNameOffset:], name)
	return rec
}

func TestParseLinuxGitContainmentDirents_DTUnknownAndSpecialTypes(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	mustWriteFile(t, outsideFile, "secret\n")

	scanDir := filepath.Join(ws, "objects", "aa")
	mustMkdirAll(t, scanDir)
	mustWriteFile(t, filepath.Join(scanDir, "regular.obj"), "obj\n")
	mustSymlink(t, outsideFile, filepath.Join(scanDir, "escape-link"))

	var buf []byte
	buf = append(buf, buildLinuxDirent64Record(1, syscall.DT_DIR, ".")...)
	buf = append(buf, buildLinuxDirent64Record(2, syscall.DT_DIR, "..")...)
	buf = append(buf, buildLinuxDirent64Record(0, syscall.DT_REG, "deleted-entry")...)
	buf = append(buf, buildLinuxDirent64Record(10, syscall.DT_REG, "regular.obj")...)
	buf = append(buf, buildLinuxDirent64Record(11, syscall.DT_DIR, "subdir")...)
	buf = append(buf, buildLinuxDirent64Record(12, syscall.DT_LNK, "symlink")...)
	buf = append(buf, buildLinuxDirent64Record(13, syscall.DT_FIFO, "pipe")...)
	buf = append(buf, buildLinuxDirent64Record(14, syscall.DT_UNKNOWN, "escape-link")...)

	type seenEntry struct {
		name      string
		knownType fs.FileMode
	}
	var got []seenEntry
	seenInDir := 0
	visitedEntries := 0

	err := parseLinuxGitContainmentDirents(buf, scanDir, "git objects path", &seenInDir, &visitedEntries, 100, func(name string, knownType fs.FileMode) error {
		got = append(got, seenEntry{name: name, knownType: knownType})
		return nil
	})
	if err != nil {
		t.Fatalf("parseLinuxGitContainmentDirents unexpected error: %v", err)
	}
	// 5 valid entries: regular.obj, subdir, symlink, pipe, escape-link (., .., ino=0 skipped).
	if seenInDir != 5 {
		t.Fatalf("expected seenInDir=5, got %d", seenInDir)
	}
	// Only DT_REG increments visitedEntries inside the parser; non-regular entries are counted by validateGitPathContainmentWithType.
	if visitedEntries != 1 {
		t.Fatalf("expected visitedEntries=1 (DT_REG only), got %d", visitedEntries)
	}
	want := []seenEntry{
		{name: "subdir", knownType: fs.ModeDir},
		{name: "symlink", knownType: fs.ModeSymlink},
		{name: "pipe", knownType: 0},
		{name: "escape-link", knownType: 0},
	}
	if len(got) != len(want) {
		t.Fatalf("callback entries mismatch: got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("callback entry[%d] mismatch: got %+v, want %+v", i, got[i], want[i])
		}
	}

	// Verify DT_UNKNOWN (knownType=0) triggers os.Lstat in validateGitPathContainmentWithType
	// and catches the escaping symlink.
	var unknownBuf []byte
	unknownBuf = append(unknownBuf, buildLinuxDirent64Record(20, syscall.DT_UNKNOWN, "regular.obj")...)
	unknownBuf = append(unknownBuf, buildLinuxDirent64Record(21, syscall.DT_UNKNOWN, "escape-link")...)
	seenInDir = 0
	visitedEntries = 0
	visitedDirs := map[string]bool{filepath.Clean(scanDir): true}
	err = parseLinuxGitContainmentDirents(unknownBuf, scanDir, "git objects path", &seenInDir, &visitedEntries, 100, func(name string, knownType fs.FileMode) error {
		if knownType != 0 {
			t.Fatalf("expected knownType=0 for DT_UNKNOWN %q, got %v", name, knownType)
		}
		child := filepath.Join(scanDir, name)
		return validateGitPathContainmentWithType(context.Background(), child, knownType, ws, "git objects path", 1, maxGitMetadataWalkDepth, &visitedEntries, 100, visitedDirs, nil)
	})
	if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
		t.Fatalf("expected escaping symlink error via DT_UNKNOWN Lstat fallback, got: %v", err)
	}
	if visitedEntries != 2 {
		t.Fatalf("expected visitedEntries=2 (no double-counting), got %d", visitedEntries)
	}
}

func TestParseLinuxGitContainmentDirents_InvalidRecords(t *testing.T) {
	t.Run("truncated_header", func(t *testing.T) {
		buf := make([]byte, linuxDirentNameOffset-1)
		seen := 0
		err := parseLinuxGitContainmentDirents(buf, "/tmp/dir", "git metadata path", &seen, nil, 10, func(string, fs.FileMode) error {
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "truncated dirent header") {
			t.Fatalf("expected truncated header error, got: %v", err)
		}
	})

	t.Run("zero_reclen", func(t *testing.T) {
		buf := make([]byte, 32)
		binary.NativeEndian.PutUint64(buf[linuxDirentInoOffset:], 1)
		binary.NativeEndian.PutUint16(buf[linuxDirentReclenOffset:], 0)
		seen := 0
		err := parseLinuxGitContainmentDirents(buf, "/tmp/dir", "git metadata path", &seen, nil, 10, func(string, fs.FileMode) error {
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "invalid dirent reclen") {
			t.Fatalf("expected invalid reclen error for reclen=0, got: %v", err)
		}
	})

	t.Run("reclen_exceeds_buffer", func(t *testing.T) {
		buf := buildLinuxDirent64Record(1, syscall.DT_REG, "abc")
		binary.NativeEndian.PutUint16(buf[linuxDirentReclenOffset:], uint16(len(buf)+8))
		seen := 0
		err := parseLinuxGitContainmentDirents(buf, "/tmp/dir", "git metadata path", &seen, nil, 10, func(string, fs.FileMode) error {
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "invalid dirent reclen") {
			t.Fatalf("expected invalid reclen error for oversized reclen, got: %v", err)
		}
	})
}
