//go:build linux

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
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

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("/proc/self/fd unavailable: %v", err)
	}
	return len(entries)
}

func TestValidateGitObjectsDirEntries_ParallelSymlinkEscapeDetection(t *testing.T) {
	t.Run("escaping_symlink_inside_fanout_dir", func(t *testing.T) {
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "secret.txt")
		mustWriteFile(t, outsideFile, "secret\n")

		ws := t.TempDir()
		objectsDir := filepath.Join(ws, ".git", "objects")
		for i := range 64 {
			dir := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
			mustMkdirAll(t, dir)
			for j := range 4 {
				mustWriteFile(t, filepath.Join(dir, fmt.Sprintf("obj%02d", j)), "x\n")
			}
		}
		mustSymlink(t, outsideFile, filepath.Join(objectsDir, "2a", "escape-obj"))

		visitedEntries := 0
		visitedDirs := map[string]bool{}
		fp := newGitValidationFingerprint(512)
		err := validateGitObjectsDirEntries(context.Background(), objectsDir, ws, &visitedEntries, visitedDirs, fp)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping symlink error, got: %v", err)
		}
	})

	t.Run("escaping_symlinked_fanout_dir", func(t *testing.T) {
		outside := t.TempDir()
		mustWriteFile(t, filepath.Join(outside, "leaked"), "secret\n")

		ws := t.TempDir()
		objectsDir := filepath.Join(ws, ".git", "objects")
		for i := range 32 {
			if i == 0x15 {
				continue
			}
			dir := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
			mustMkdirAll(t, dir)
			mustWriteFile(t, filepath.Join(dir, "obj0"), "x\n")
		}
		mustSymlink(t, outside, filepath.Join(objectsDir, "15"))

		visitedEntries := 0
		visitedDirs := map[string]bool{}
		fp := newGitValidationFingerprint(512)
		err := validateGitObjectsDirEntries(context.Background(), objectsDir, ws, &visitedEntries, visitedDirs, fp)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping symlinked fanout dir error, got: %v", err)
		}
	})

	t.Run("contained_symlink_accepted_and_fingerprinted", func(t *testing.T) {
		ws := t.TempDir()
		objectsDir := filepath.Join(ws, ".git", "objects")
		for i := range 16 {
			dir := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
			mustMkdirAll(t, dir)
			mustWriteFile(t, filepath.Join(dir, "obj0"), "x\n")
		}
		target := filepath.Join(objectsDir, "00", "obj0")
		link := filepath.Join(objectsDir, "0f", "link_obj0")
		mustSymlink(t, target, link)

		visitedEntries := 0
		visitedDirs := map[string]bool{}
		fp := newGitValidationFingerprint(512)
		if err := validateGitObjectsDirEntries(context.Background(), objectsDir, ws, &visitedEntries, visitedDirs, fp); err != nil {
			t.Fatalf("unexpected error for contained symlink: %v", err)
		}
		// 16 dirs + 16 regular files + 1 symlink = 33 entries.
		if visitedEntries != 33 {
			t.Fatalf("expected visitedEntries=33, got %d", visitedEntries)
		}
		if _, ok := fp.seen[filepath.Clean(link)]; !ok {
			t.Fatalf("expected contained symlink %q to be recorded in fingerprint", link)
		}
	})
}

func TestValidateGitObjectsDirEntries_ParallelMaxEntriesEnforcement(t *testing.T) {
	ws := t.TempDir()
	objectsDir := filepath.Join(ws, ".git", "objects")
	const (
		numFanout = 32
		filesEach = 4
	)
	for i := range numFanout {
		dir := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
		mustMkdirAll(t, dir)
		for j := range filesEach {
			mustWriteFile(t, filepath.Join(dir, fmt.Sprintf("obj%02d", j)), "x\n")
		}
	}
	// Non-fanout entry should be ignored and not counted toward visitedEntries.
	mustWriteFile(t, filepath.Join(objectsDir, "ignored-file"), "ignore\n")

	// Exact total: 32 fanout dirs + 32*4 regular files = 160 entries.
	const exactTotal = numFanout + numFanout*filesEach

	visitedEntries := 0
	visitedDirs := map[string]bool{}
	fp := newGitValidationFingerprint(512)
	if err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsDir, ws, &visitedEntries, exactTotal, visitedDirs, fp); err != nil {
		t.Fatalf("expected success at exact maxEntries=%d, got: %v", exactTotal, err)
	}
	if visitedEntries != exactTotal {
		t.Fatalf("expected exact visitedEntries=%d (no double-counting), got %d", exactTotal, visitedEntries)
	}
	if len(visitedDirs) != numFanout {
		t.Fatalf("expected %d visitedDirs merged, got %d", numFanout, len(visitedDirs))
	}

	// One below exact total must fail with entry count limit error.
	visitedEntries = 0
	err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsDir, ws, &visitedEntries, exactTotal-1, map[string]bool{}, nil)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("entry count exceeds limit (%d)", exactTotal-1)) {
		t.Fatalf("expected entry count exceeds limit (%d) error, got: %v", exactTotal-1, err)
	}
}

func TestValidateGitObjectsDirEntries_ParallelContextCancellation(t *testing.T) {
	ws := t.TempDir()
	objectsDir := filepath.Join(ws, ".git", "objects")
	for i := range 64 {
		dir := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
		mustMkdirAll(t, dir)
		mustWriteFile(t, filepath.Join(dir, "obj0"), "x\n")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	visitedEntries := 0
	err := validateGitObjectsDirEntries(ctx, objectsDir, ws, &visitedEntries, map[string]bool{}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestValidateGitObjectsDirEntries_ParallelFIFONonBlocking(t *testing.T) {
	ws := t.TempDir()
	objectsDir := filepath.Join(ws, ".git", "objects")
	for i := range 16 {
		if i == 0x0a {
			continue
		}
		dir := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
		mustMkdirAll(t, dir)
		mustWriteFile(t, filepath.Join(dir, "obj0"), "x\n")
	}
	// FIFO directly in .git/objects with a fanout-shaped name, and FIFO inside a fanout dir.
	if err := syscall.Mkfifo(filepath.Join(objectsDir, "0a"), 0o600); err != nil {
		t.Skipf("mkfifo not supported: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(objectsDir, "0b", "pipe1"), 0o600); err != nil {
		t.Skipf("mkfifo not supported: %v", err)
	}

	visitedEntries := 0
	done := make(chan error, 1)
	go func() {
		done <- validateGitObjectsDirEntries(context.Background(), objectsDir, ws, &visitedEntries, map[string]bool{}, nil)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("validateGitObjectsDirEntries on FIFOs failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("validateGitObjectsDirEntries blocked on FIFO")
	}
	// 15 dirs + 15 regular files + 2 FIFOs = 32 entries.
	if visitedEntries != 32 {
		t.Fatalf("expected visitedEntries=32, got %d", visitedEntries)
	}
}

func TestValidateGitObjectsDirEntries_BoundedWorkerFDsAndFingerprintVerify(t *testing.T) {
	ws := t.TempDir()
	objectsDir := filepath.Join(ws, ".git", "objects")
	now := time.Now()
	oldTime := now.Add(-30 * time.Second)
	for i := range 256 {
		dir := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
		mustMkdirAll(t, dir)
		for j := range 8 {
			f := filepath.Join(dir, fmt.Sprintf("obj%02d", j))
			mustWriteFile(t, f, "x\n")
		}
		if err := os.Chtimes(dir, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %q: %v", dir, err)
		}
	}
	if err := os.Chtimes(objectsDir, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes %q: %v", objectsDir, err)
	}

	baseFDs := countOpenFDs(t)
	var peakDelta atomic.Int64
	stop := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		for {
			select {
			case <-stop:
				return
			default:
				if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
					// Subtract 1 for the ReadDir("/proc/self/fd") fd itself.
					delta := int64(len(entries) - baseFDs - 1)
					for {
						cur := peakDelta.Load()
						if delta <= cur || peakDelta.CompareAndSwap(cur, delta) {
							break
						}
					}
				}
			}
		}
	}()

	var fp *gitValidationFingerprint
	for range 5 {
		visitedEntries := 0
		visitedDirs := map[string]bool{}
		fp = newGitValidationFingerprint(512)
		if err := validateGitObjectsDirEntries(context.Background(), objectsDir, ws, &visitedEntries, visitedDirs, fp); err != nil {
			close(stop)
			<-samplerDone
			t.Fatalf("validateGitObjectsDirEntries failed: %v", err)
		}
		if visitedEntries != 256+256*8 {
			close(stop)
			<-samplerDone
			t.Fatalf("expected visitedEntries=%d, got %d", 256+256*8, visitedEntries)
		}
		if len(visitedDirs) != 256 {
			close(stop)
			<-samplerDone
			t.Fatalf("expected 256 visitedDirs, got %d", len(visitedDirs))
		}
	}
	close(stop)
	<-samplerDone

	afterFDs := countOpenFDs(t)
	if afterFDs != baseFDs {
		t.Fatalf("FD leak detected: baseFDs=%d, afterFDs=%d", baseFDs, afterFDs)
	}

	// Peak added FDs must stay bounded to 1 parent FD + at most min(GOMAXPROCS, 8) child FDs
	// (allow tiny slack of 2 for runtime/test harness).
	maxExpectedDelta := int64(1 + min(runtime.GOMAXPROCS(0), gitObjectsMaxWorkers) + 2)
	if got := peakDelta.Load(); got > maxExpectedDelta {
		t.Fatalf("peak open FD delta %d exceeded bounded worker cap %d", got, maxExpectedDelta)
	}

	// Verify the fingerprint populated via openat+fstat finalizes and verifies with 0 allocs/op.
	fp.finalize()
	if !fp.verify(now, gitValidationTimestampGuardWindow) {
		t.Fatalf("expected verifyFast to succeed on fingerprint populated by parallel openat+fstat")
	}
	allocs := testing.AllocsPerRun(10, func() {
		if !fp.verify(now, gitValidationTimestampGuardWindow) {
			t.Fatalf("unexpected verification failure")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op in verifyFast after parallel openat+fstat, got %.2f", allocs)
	}
}
