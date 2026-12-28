//go:build unix

package main

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOpenGitContainmentDirNoFollowUnix_SymlinkAndFIFO(t *testing.T) {
	ws := mustCanonicalTempDir(t)
	realDir := filepath.Join(ws, "real_dir")
	mustMkdirAll(t, realDir)
	linkDir := filepath.Join(ws, "link_dir")
	mustSymlink(t, realDir, linkDir)
	regFile := filepath.Join(ws, "reg.txt")
	mustWriteFile(t, regFile, "hello\n")
	fifoPath := filepath.Join(ws, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Skipf("mkfifo not supported: %v", err)
	}

	t.Run("real_dir_opens", func(t *testing.T) {
		f, err := openGitContainmentDirNoFollowUnix(realDir)
		if err != nil {
			t.Fatalf("openGitContainmentDirNoFollowUnix(realDir) failed: %v", err)
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.IsDir() {
			t.Fatalf("expected directory handle, got info=%v err=%v", info, err)
		}
	})

	t.Run("symlink_rejected", func(t *testing.T) {
		f, err := openGitContainmentDirNoFollowUnix(linkDir)
		if f != nil {
			_ = f.Close()
		}
		if err == nil || !isGitContainmentDirSymlinkError(err) {
			t.Fatalf("expected symlink error, got %v", err)
		}
		if !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) && !errors.Is(err, syscall.EMLINK) {
			t.Fatalf("expected wrapped ELOOP/ENOTDIR/EMLINK, got %v", err)
		}
	})

	t.Run("regular_file_rejected", func(t *testing.T) {
		f, err := openGitContainmentDirNoFollowUnix(regFile)
		if f != nil {
			_ = f.Close()
		}
		if err == nil || !isGitContainmentDirNotDirError(err) || !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("expected ENOTDIR not-dir error, got %v", err)
		}
	})

	t.Run("fifo_rejected_without_blocking", func(t *testing.T) {
		start := time.Now()
		f, err := openGitContainmentDirNoFollowUnix(fifoPath)
		elapsed := time.Since(start)
		if f != nil {
			_ = f.Close()
		}
		if err == nil || !isGitContainmentDirNotDirError(err) || !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("expected ENOTDIR not-dir error for FIFO, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("openGitContainmentDirNoFollowUnix(fifo) blocked for %v", elapsed)
		}
	})
}

func TestNonLinuxGitContainmentUnix_RejectsFIFOAndSymlinkWithoutBlocking(t *testing.T) {
	ws := mustCanonicalTempDir(t)
	outside := mustCanonicalTempDir(t)
	mustWriteFile(t, filepath.Join(outside, "secret.txt"), "secret\n")

	fifoPath := filepath.Join(ws, "fifo_entry")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Skipf("mkfifo not supported: %v", err)
	}
	outsideLink := filepath.Join(ws, "outside_link")
	mustSymlink(t, outside, outsideLink)

	t.Run("scan_fifo_fails_closed_without_blocking", func(t *testing.T) {
		visited := 0
		state := gitContainmentWalkState{visitedEntries: &visited, maxEntries: 10}
		fp := newGitValidationFingerprint(64)
		start := time.Now()
		err := scanGitContainmentDirEntriesStateWithOpen(context.Background(), fifoPath, "git objects path", &state, fp, openGitContainmentDirNoFollowUnix, func(string, fs.FileMode) error {
			t.Fatalf("callback must not run on FIFO")
			return nil
		})
		elapsed := time.Since(start)
		if err == nil || !isGitContainmentDirNotDirError(err) {
			t.Fatalf("expected not-dir error on FIFO, got %v", err)
		}
		if !fp.overflow {
			t.Fatalf("expected fingerprint to be marked uncacheable on FIFO")
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("scan on FIFO blocked for %v", elapsed)
		}
	})

	t.Run("scan_symlink_fails_closed_and_marks_uncacheable", func(t *testing.T) {
		visited := 0
		state := gitContainmentWalkState{visitedEntries: &visited, maxEntries: 10}
		fp := newGitValidationFingerprint(64)
		err := scanGitContainmentDirEntriesStateWithOpen(context.Background(), outsideLink, "git objects path", &state, fp, openGitContainmentDirNoFollowUnix, func(string, fs.FileMode) error {
			t.Fatalf("callback must not run on symlink")
			return nil
		})
		if err == nil || !isGitContainmentDirSymlinkError(err) {
			t.Fatalf("expected symlink error, got %v", err)
		}
		if !fp.overflow {
			t.Fatalf("expected fingerprint to be marked uncacheable on symlink")
		}
	})

	t.Run("validate_objects_dir_entries_fifo_non_blocking", func(t *testing.T) {
		visited := 0
		start := time.Now()
		err := validateGitObjectsDirEntriesWithLimitAndOpen(context.Background(), fifoPath, ws, &visited, 100, map[string]bool{}, nil, openGitContainmentDirNoFollowUnix)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("expected 'is not a directory' error on FIFO, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("validateGitObjectsDirEntriesWithLimitAndOpen(fifo) blocked for %v", elapsed)
		}
	})

	t.Run("validate_objects_dir_entries_symlink_to_fifo_non_blocking", func(t *testing.T) {
		fifoLink := filepath.Join(ws, "objects_fifo_link")
		mustSymlink(t, fifoPath, fifoLink)
		visited := 0
		start := time.Now()
		err := validateGitObjectsDirEntriesWithLimitAndOpen(context.Background(), fifoLink, ws, &visited, 100, map[string]bool{}, nil, openGitContainmentDirNoFollowUnix)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("expected 'is not a directory' error on symlink-to-FIFO, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("validateGitObjectsDirEntriesWithLimitAndOpen(symlink->fifo) blocked for %v", elapsed)
		}
	})

	t.Run("validate_git_objects_containment_fifo_non_blocking", func(t *testing.T) {
		gitDir := filepath.Join(ws, "repo_fifo", ".git")
		mustMkdirAll(t, gitDir)
		objectsFIFO := filepath.Join(gitDir, "objects")
		if err := syscall.Mkfifo(objectsFIFO, 0600); err != nil {
			t.Fatalf("mkfifo %s: %v", objectsFIFO, err)
		}

		remaining := int64(maxGitConfigTotalBytes)
		visited := 0
		start := time.Now()
		err := validateGitObjectsContainment(context.Background(), gitDir, ws, &remaining, map[string]bool{}, &visited, map[string]bool{}, nil)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("expected 'is not a directory' error for FIFO .git/objects, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("validateGitObjectsContainment(fifo) blocked for %v", elapsed)
		}
	})

	t.Run("validate_git_objects_containment_symlink_to_fifo_non_blocking", func(t *testing.T) {
		gitDir := filepath.Join(ws, "repo_sym_fifo", ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlink(t, fifoPath, objectsLink)

		remaining := int64(maxGitConfigTotalBytes)
		visited := 0
		start := time.Now()
		err := validateGitObjectsContainment(context.Background(), gitDir, ws, &remaining, map[string]bool{}, &visited, map[string]bool{}, nil)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("expected 'is not a directory' error for symlink-to-FIFO .git/objects, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("validateGitObjectsContainment(symlink->fifo) blocked for %v", elapsed)
		}
	})
}
