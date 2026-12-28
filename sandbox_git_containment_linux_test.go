//go:build linux

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

func TestValidateGitObjectsChildLinux_ELOOPAndENOTDIRFallback(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	mustWriteFile(t, outsideFile, "secret\n")

	ws := t.TempDir()
	objectsDir := filepath.Join(ws, ".git", "objects")
	mustMkdirAll(t, objectsDir)

	// Escaping symlink fanout dir (triggers ELOOP when openat is called with O_NOFOLLOW).
	mustSymlink(t, outside, filepath.Join(objectsDir, "aa"))

	// In-workspace symlinked dir containing an escaping file symlink.
	realSub := filepath.Join(ws, "real_bb")
	mustMkdirAll(t, realSub)
	mustSymlink(t, outsideFile, filepath.Join(realSub, "escape_obj"))
	mustSymlink(t, realSub, filepath.Join(objectsDir, "bb"))

	// Regular file with fanout name (triggers ENOTDIR when openat is called with O_DIRECTORY).
	mustWriteFile(t, filepath.Join(objectsDir, "cc"), "not-a-dir\n")

	objectsFD, err := openDirNoFollowWithEINTR(objectsDir)
	if err != nil {
		t.Fatalf("openDirNoFollowWithEINTR failed: %v", err)
	}
	defer func() { _ = syscall.Close(objectsFD) }()

	t.Run("eloop_escaping_symlink_fanout", func(t *testing.T) {
		visited := 0
		state := gitContainmentWalkState{
			visitedEntries: &visited,
			maxEntries:     maxGitMetadataEntries,
			visitedDirs:    map[string]bool{},
		}
		// Pass knownType=fs.ModeDir to force the openat(..., O_NOFOLLOW) path and trigger ELOOP.
		err := validateGitObjectsChildLinux(context.Background(), objectsFD, objectsDir, gitObjectsChildTask{
			name:      "aa",
			knownType: fs.ModeDir,
		}, ws, &state, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping symlink error via ELOOP fallback, got: %v", err)
		}
	})

	t.Run("eloop_in_workspace_symlink_with_nested_escape", func(t *testing.T) {
		visited := 0
		state := gitContainmentWalkState{
			visitedEntries: &visited,
			maxEntries:     maxGitMetadataEntries,
			visitedDirs:    map[string]bool{},
		}
		err := validateGitObjectsChildLinux(context.Background(), objectsFD, objectsDir, gitObjectsChildTask{
			name:      "bb",
			knownType: fs.ModeDir,
		}, ws, &state, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected nested escaping symlink error via ELOOP fallback, got: %v", err)
		}
	})

	t.Run("enotdir_regular_file_fallback", func(t *testing.T) {
		visited := 0
		state := gitContainmentWalkState{
			visitedEntries: &visited,
			maxEntries:     maxGitMetadataEntries,
			visitedDirs:    map[string]bool{},
		}
		err := validateGitObjectsChildLinux(context.Background(), objectsFD, objectsDir, gitObjectsChildTask{
			name:      "cc",
			knownType: fs.ModeDir,
		}, ws, &state, nil)
		if err != nil {
			t.Fatalf("expected ENOTDIR fallback on regular file to succeed, got: %v", err)
		}
		if visited != 1 {
			t.Fatalf("expected visited=1 for regular file fallback, got %d", visited)
		}
	})
}

func TestScanGitContainmentDirEntriesState_ELOOPFailsClosed(t *testing.T) {
	outside := t.TempDir()
	mustWriteFile(t, filepath.Join(outside, "secret.txt"), "secret\n")
	ws := t.TempDir()
	link := filepath.Join(ws, "sub")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	visited := 0
	state := gitContainmentWalkState{visitedEntries: &visited, maxEntries: 10}
	fp := newGitValidationFingerprint(64)
	err := scanGitContainmentDirEntriesState(context.Background(), link, "git objects path", &state, fp, func(string, fs.FileMode) error {
		t.Fatalf("callback must not run for uncontained symlink dir")
		return nil
	})
	if err == nil || (!errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR)) {
		t.Fatalf("expected ELOOP or ENOTDIR error, got %v", err)
	}
	if !fp.overflow {
		t.Fatalf("expected fingerprint to be marked uncacheable on ELOOP")
	}
}

func TestValidateGitObjectsDirEntriesWithLimit_Branches(t *testing.T) {
	t.Run("empty_boundary_or_objects_dir", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		objectsDir := filepath.Join(ws, ".git", "objects")
		if err := validateGitObjectsDirEntriesWithLimit(context.Background(), "", ws, nil, 10, map[string]bool{}, nil); err != nil {
			t.Fatalf("expected nil for empty objectsDir, got %v", err)
		}
		if err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsDir, "", nil, 10, map[string]bool{}, nil); err != nil {
			t.Fatalf("expected nil for empty boundary, got %v", err)
		}
	})

	t.Run("canceled_context", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		objectsDir := filepath.Join(ws, ".git", "objects")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := validateGitObjectsDirEntriesWithLimit(ctx, objectsDir, ws, nil, 10, map[string]bool{}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("enoent_records_absent_and_invalidates_when_created", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		objectsDir := filepath.Join(ws, ".git", "objects")
		fp := newGitValidationFingerprint(64)
		if err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsDir, ws, nil, 10, map[string]bool{}, fp); err != nil {
			t.Fatalf("expected nil for missing objectsDir, got %v", err)
		}
		fp.finalize()
		now := time.Now().Add(10 * time.Second)
		if !fp.hasSeen(objectsDir) {
			t.Fatalf("expected fingerprint to record absent objectsDir %q", objectsDir)
		}
		if !fp.cacheable(now, gitValidationTimestampGuardWindow) {
			t.Fatalf("expected absent fingerprint to be cacheable")
		}
		if !fp.verify(now, gitValidationTimestampGuardWindow) {
			t.Fatalf("expected absent fingerprint to verify while directory is still missing")
		}
		mustMkdirAll(t, objectsDir)
		if fp.verify(time.Now().Add(10*time.Second), gitValidationTimestampGuardWindow) {
			t.Fatalf("expected absent fingerprint to invalidate after objectsDir appears")
		}
	})

	t.Run("enotdir_regular_file_rejected", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		objectsFile := filepath.Join(ws, ".git", "objects")
		mustMkdirAll(t, filepath.Dir(objectsFile))
		mustWriteFile(t, objectsFile, "not a dir\n")
		err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsFile, ws, nil, 10, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("expected 'is not a directory' error, got %v", err)
		}
	})

	t.Run("symlink_dangling_in_workspace_records_absent", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		missingTarget := filepath.Join(ws, "does-not-exist")
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlink(t, missingTarget, objectsLink)
		fp := newGitValidationFingerprint(64)
		if err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsLink, ws, nil, 10, map[string]bool{}, fp); err != nil {
			t.Fatalf("expected nil for dangling in-workspace symlink, got %v", err)
		}
		fp.finalize()
		now := time.Now().Add(10 * time.Second)
		if !fp.hasSeen(objectsLink) || !fp.hasSeen(missingTarget) {
			t.Fatalf("expected fingerprint to record both symlink and absent target")
		}
		if !fp.cacheable(now, gitValidationTimestampGuardWindow) {
			t.Fatalf("expected dangling symlink fingerprint to be cacheable (overflow=%v)", fp.overflow)
		}
		if !fp.verify(now, gitValidationTimestampGuardWindow) {
			t.Fatalf("expected dangling symlink fingerprint to verify while target is absent")
		}
		mustMkdirAll(t, missingTarget)
		if fp.verify(time.Now().Add(10*time.Second), gitValidationTimestampGuardWindow) {
			t.Fatalf("expected dangling symlink fingerprint to invalidate after target appears")
		}
	})

	t.Run("symlink_loop_rejected", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		loopLink := filepath.Join(gitDir, "objects-loop")
		mustSymlink(t, loopLink, objectsLink)
		mustSymlink(t, objectsLink, loopLink)
		err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsLink, ws, nil, 10, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "failed to resolve git objects directory") {
			t.Fatalf("expected resolve failure for symlink loop, got %v", err)
		}
	})

	t.Run("symlink_escaping_workspace_rejected", func(t *testing.T) {
		outside := mustCanonicalTempDir(t)
		ws := mustCanonicalTempDir(t)
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlink(t, outside, objectsLink)
		err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsLink, ws, nil, 10, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected 'escapes workspace root' error, got %v", err)
		}
	})

	t.Run("symlink_to_outside_regular_file_rejected_as_escape", func(t *testing.T) {
		outside := mustCanonicalTempDir(t)
		outsideFile := filepath.Join(outside, "secret")
		mustWriteFile(t, outsideFile, "secret\n")
		ws := mustCanonicalTempDir(t)
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlink(t, outsideFile, objectsLink)
		err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsLink, ws, nil, 10, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected 'escapes workspace root' error for outside file symlink, got %v", err)
		}
	})

	t.Run("symlink_to_regular_file_rejected", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		targetFile := filepath.Join(ws, "not_a_dir")
		mustWriteFile(t, targetFile, "file\n")
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlink(t, targetFile, objectsLink)
		err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsLink, ws, nil, 10, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("expected 'is not a directory' error for symlink to file, got %v", err)
		}
	})

	t.Run("symlink_in_workspace_single_hop_cacheable_and_nested_escape", func(t *testing.T) {
		outside := mustCanonicalTempDir(t)
		outsideFile := filepath.Join(outside, "secret.obj")
		mustWriteFile(t, outsideFile, "secret\n")

		ws := mustCanonicalTempDir(t)
		realObjects := filepath.Join(ws, "shared_objects")
		mustMkdirAll(t, filepath.Join(realObjects, "aa"))
		mustWriteFile(t, filepath.Join(realObjects, "aa", "obj1"), "blob\n")
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlink(t, realObjects, objectsLink)

		visited := 0
		fp := newGitValidationFingerprint(64)
		if err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsLink, ws, &visited, 100, map[string]bool{}, fp); err != nil {
			t.Fatalf("expected valid single-hop symlink to succeed, got %v", err)
		}
		if visited < 2 {
			t.Fatalf("expected visited>=2, got %d", visited)
		}
		if !fp.hasSeen(objectsLink) || !fp.hasSeen(realObjects) {
			t.Fatalf("expected fingerprint to record both symlink and canonical objects dir")
		}
		if fp.overflow || !fp.cacheable(time.Now().Add(10*time.Second), gitValidationTimestampGuardWindow) {
			t.Fatalf("expected single-hop symlink fingerprint to stay cacheable (overflow=%v)", fp.overflow)
		}

		mustSymlink(t, outsideFile, filepath.Join(realObjects, "aa", "escape"))
		visited = 0
		err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsLink, ws, &visited, 100, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected nested escaping symlink error, got %v", err)
		}
	})

	t.Run("symlink_in_workspace_multi_hop_marks_uncacheable", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		realObjects := filepath.Join(ws, "real_objects")
		mustMkdirAll(t, realObjects)
		hop1 := filepath.Join(ws, "hop1")
		mustSymlink(t, realObjects, hop1)
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlink(t, hop1, objectsLink)

		fp := newGitValidationFingerprint(64)
		if err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsLink, ws, nil, 100, map[string]bool{}, fp); err != nil {
			t.Fatalf("expected valid multi-hop symlink chain to succeed, got %v", err)
		}
		if !fp.overflow || fp.cacheable(time.Now().Add(10*time.Second), gitValidationTimestampGuardWindow) {
			t.Fatalf("expected multi-hop symlink chain to mark fingerprint uncacheable (overflow=%v)", fp.overflow)
		}
	})

	t.Run("open_error_enametoolong", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		overlong := filepath.Join(ws, strings.Repeat("a", 300))
		err := validateGitObjectsDirEntriesWithLimit(context.Background(), overlong, ws, nil, 10, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "failed to stat git objects directory") || !errors.Is(err, syscall.ENAMETOOLONG) {
			t.Fatalf("expected ENAMETOOLONG open failure, got %v", err)
		}
	})

	t.Run("enumeration_entry_limit_exceeded", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		objectsDir := filepath.Join(ws, ".git", "objects")
		mustMkdirAll(t, filepath.Join(objectsDir, "00"))
		mustMkdirAll(t, filepath.Join(objectsDir, "01"))
		visited := 0
		err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsDir, ws, &visited, 1, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "entry count exceeds limit (1)") {
			t.Fatalf("expected entry limit error, got %v", err)
		}
	})
}
