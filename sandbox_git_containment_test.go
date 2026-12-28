package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func mustSymlinkOrSkipWindows(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on Windows: %v", err)
		}
		t.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
}

func mustCanonicalTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", dir, err)
	}
	return realDir
}

func TestScanGitContainmentDirEntriesState_SymlinkAndNotDirFailClosed(t *testing.T) {
	t.Run("symlink_fails_closed", func(t *testing.T) {
		outside := mustCanonicalTempDir(t)
		mustWriteFile(t, filepath.Join(outside, "secret.txt"), "secret\n")
		ws := mustCanonicalTempDir(t)
		link := filepath.Join(ws, "sub")
		mustSymlinkOrSkipWindows(t, outside, link)

		visited := 0
		state := gitContainmentWalkState{visitedEntries: &visited, maxEntries: 10}
		fp := newGitValidationFingerprint(64)
		err := scanGitContainmentDirEntriesState(context.Background(), link, "git objects path", &state, fp, func(string, fs.FileMode) error {
			t.Fatalf("callback must not run for uncontained symlink dir")
			return nil
		})
		if err == nil {
			t.Fatalf("expected error for symlink dir, got nil")
		}
		if !fp.overflow {
			t.Fatalf("expected fingerprint to be marked uncacheable on symlink dir open")
		}
	})

	t.Run("regular_file_fails_closed", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		filePath := filepath.Join(ws, "not-a-dir")
		mustWriteFile(t, filePath, "content\n")

		visited := 0
		state := gitContainmentWalkState{visitedEntries: &visited, maxEntries: 10}
		fp := newGitValidationFingerprint(64)
		err := scanGitContainmentDirEntriesState(context.Background(), filePath, "git objects path", &state, fp, func(string, fs.FileMode) error {
			t.Fatalf("callback must not run for non-directory path")
			return nil
		})
		if err == nil {
			t.Fatalf("expected error for non-directory path, got nil")
		}
		if !fp.overflow {
			t.Fatalf("expected fingerprint to be marked uncacheable on non-directory open")
		}
	})
}

func TestScanGitContainmentDirEntriesStateWithOpen_Policy(t *testing.T) {
	t.Run("lstat_opener_rejects_symlink_and_marks_uncacheable", func(t *testing.T) {
		outside := mustCanonicalTempDir(t)
		mustWriteFile(t, filepath.Join(outside, "secret.txt"), "secret\n")
		ws := mustCanonicalTempDir(t)
		link := filepath.Join(ws, "sub")
		mustSymlinkOrSkipWindows(t, outside, link)

		visited := 0
		state := gitContainmentWalkState{visitedEntries: &visited, maxEntries: 10}
		fp := newGitValidationFingerprint(64)
		err := scanGitContainmentDirEntriesStateWithOpen(context.Background(), link, "git objects path", &state, fp, openGitContainmentDirNoFollowLstat, func(string, fs.FileMode) error {
			t.Fatalf("callback must not run for symlink dir")
			return nil
		})
		if err == nil || !isGitContainmentDirSymlinkError(err) {
			t.Fatalf("expected symlink open error, got %v", err)
		}
		if !fp.overflow {
			t.Fatalf("expected fingerprint to be marked uncacheable on symlink error")
		}
	})

	t.Run("lstat_opener_rejects_regular_file_and_marks_uncacheable", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		filePath := filepath.Join(ws, "file.txt")
		mustWriteFile(t, filePath, "hello\n")

		visited := 0
		state := gitContainmentWalkState{visitedEntries: &visited, maxEntries: 10}
		fp := newGitValidationFingerprint(64)
		err := scanGitContainmentDirEntriesStateWithOpen(context.Background(), filePath, "git metadata path", &state, fp, openGitContainmentDirNoFollowLstat, func(string, fs.FileMode) error {
			t.Fatalf("callback must not run for non-directory")
			return nil
		})
		if err == nil || !isGitContainmentDirNotDirError(err) {
			t.Fatalf("expected not-dir open error, got %v", err)
		}
		if !fp.overflow {
			t.Fatalf("expected fingerprint to be marked uncacheable on not-dir error")
		}
	})

	t.Run("lstat_opener_absent_records_absent", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		missing := filepath.Join(ws, "missing")

		visited := 0
		state := gitContainmentWalkState{visitedEntries: &visited, maxEntries: 10}
		fp := newGitValidationFingerprint(64)
		err := scanGitContainmentDirEntriesStateWithOpen(context.Background(), missing, "git metadata path", &state, fp, openGitContainmentDirNoFollowLstat, func(string, fs.FileMode) error {
			t.Fatalf("callback must not run for absent dir")
			return nil
		})
		if err != nil {
			t.Fatalf("expected nil error for absent dir, got %v", err)
		}
		if fp.overflow {
			t.Fatalf("expected absent dir not to mark fingerprint uncacheable")
		}
		if !fp.hasSeen(missing) {
			t.Fatalf("expected absent dir to be recorded in fingerprint")
		}
	})

	t.Run("lstat_opener_scans_real_directory", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		dir := filepath.Join(ws, "refs")
		mustMkdirAll(t, filepath.Join(dir, "heads"))
		mustWriteFile(t, filepath.Join(dir, "packed"), "ok\n")

		visited := 0
		state := gitContainmentWalkState{visitedEntries: &visited, maxEntries: 10}
		fp := newGitValidationFingerprint(64)
		var seen []string
		err := scanGitContainmentDirEntriesStateWithOpen(context.Background(), dir, "git metadata path", &state, fp, openGitContainmentDirNoFollowLstat, func(name string, knownType fs.FileMode) error {
			seen = append(seen, name)
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error scanning real dir: %v", err)
		}
		if visited != 1 {
			t.Fatalf("expected visited=1 (regular file), got %d", visited)
		}
		if len(seen) != 1 || seen[0] != "heads" {
			t.Fatalf("expected callback to see [heads], got %v", seen)
		}
		if fp.overflow || !fp.hasSeen(dir) {
			t.Fatalf("expected real dir to be recorded cleanly in fingerprint (overflow=%v seen=%v)", fp.overflow, fp.hasSeen(dir))
		}
	})

	t.Run("injected_open_errors_mark_uncacheable", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			kind gitContainmentDirOpenKind
		}{
			{name: "symlink", kind: gitContainmentDirOpenSymlink},
			{name: "not_dir", kind: gitContainmentDirOpenNotDir},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fp := newGitValidationFingerprint(64)
				openErr := &gitContainmentDirOpenError{kind: tc.kind, path: "/fake/dir"}
				err := scanGitContainmentDirEntriesStateWithOpen(context.Background(), "/fake/dir", "git metadata path", nil, fp, func(string) (*os.File, error) {
					return nil, openErr
				}, func(string, fs.FileMode) error {
					t.Fatalf("callback must not run on open error")
					return nil
				})
				if !errors.Is(err, openErr) {
					t.Fatalf("expected wrapped openErr, got %v", err)
				}
				if !fp.overflow {
					t.Fatalf("expected fingerprint to be marked uncacheable for %s error", tc.name)
				}
			})
		}
	})
}

func TestValidateGitObjectsDirEntriesWithLimitAndOpen_SymlinkAndNotDirPolicy(t *testing.T) {
	t.Run("non_directory_rejected", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		objectsFile := filepath.Join(ws, ".git", "objects")
		mustMkdirAll(t, filepath.Dir(objectsFile))
		mustWriteFile(t, objectsFile, "not a dir\n")

		visited := 0
		err := validateGitObjectsDirEntriesWithLimitAndOpen(context.Background(), objectsFile, ws, &visited, 100, map[string]bool{}, nil, openGitContainmentDirNoFollowLstat)
		if err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("expected 'is not a directory' error, got %v", err)
		}
	})

	t.Run("escaping_symlink_rejected", func(t *testing.T) {
		outside := mustCanonicalTempDir(t)
		ws := mustCanonicalTempDir(t)
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlinkOrSkipWindows(t, outside, objectsLink)

		visited := 0
		err := validateGitObjectsDirEntriesWithLimitAndOpen(context.Background(), objectsLink, ws, &visited, 100, map[string]bool{}, nil, openGitContainmentDirNoFollowLstat)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected 'escapes workspace root' error, got %v", err)
		}
	})

	t.Run("in_workspace_symlink_resolved_and_recorded", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		realObjects := filepath.Join(ws, "shared_objects")
		mustMkdirAll(t, filepath.Join(realObjects, "aa"))
		mustWriteFile(t, filepath.Join(realObjects, "aa", "obj1"), "blob\n")
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlinkOrSkipWindows(t, realObjects, objectsLink)

		visited := 0
		fp := newGitValidationFingerprint(64)
		err := validateGitObjectsDirEntriesWithLimitAndOpen(context.Background(), objectsLink, ws, &visited, 100, map[string]bool{}, fp, openGitContainmentDirNoFollowLstat)
		if err != nil {
			t.Fatalf("expected in-workspace symlinked objects dir to succeed, got %v", err)
		}
		if visited < 2 {
			t.Fatalf("expected fanout dir and object to be counted (visited>=2), got %d", visited)
		}
		if !fp.hasSeen(objectsLink) || !fp.hasSeen(realObjects) {
			t.Fatalf("expected fingerprint to record both symlink and resolved objects dir")
		}
	})

	t.Run("symlink_to_regular_file_rejected", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		targetFile := filepath.Join(ws, "not_a_dir")
		mustWriteFile(t, targetFile, "file\n")
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlinkOrSkipWindows(t, targetFile, objectsLink)

		visited := 0
		err := validateGitObjectsDirEntriesWithLimitAndOpen(context.Background(), objectsLink, ws, &visited, 100, map[string]bool{}, nil, openGitContainmentDirNoFollowLstat)
		if err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("expected 'is not a directory' error for symlink to file, got %v", err)
		}
	})

	t.Run("symlink_race_on_reopen_fails_closed", func(t *testing.T) {
		ws := mustCanonicalTempDir(t)
		realObjects := filepath.Join(ws, "real_objects")
		mustMkdirAll(t, realObjects)
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		objectsLink := filepath.Join(gitDir, "objects")
		mustSymlinkOrSkipWindows(t, realObjects, objectsLink)

		calls := 0
		err := validateGitObjectsDirEntriesWithLimitAndOpen(context.Background(), objectsLink, ws, nil, 100, map[string]bool{}, nil, func(p string) (*os.File, error) {
			calls++
			return nil, &gitContainmentDirOpenError{
				kind: gitContainmentDirOpenSymlink,
				path: p,
			}
		})
		if err == nil || !isGitContainmentDirSymlinkError(err) {
			t.Fatalf("expected symlink error on second no-follow open, got %v", err)
		}
		if calls != 2 {
			t.Fatalf("expected 2 open attempts (initial + post-resolve), got %d", calls)
		}
	})
}

func TestValidateGitObjectsContainment_RejectsNonDirectoryBeforeAlternates(t *testing.T) {
	ws := mustCanonicalTempDir(t)
	gitDir := filepath.Join(ws, ".git")
	mustMkdirAll(t, gitDir)
	objectsFile := filepath.Join(gitDir, "objects")
	mustWriteFile(t, objectsFile, "not a dir\n")

	remaining := int64(maxGitConfigTotalBytes)
	visited := 0
	err := validateGitObjectsContainment(context.Background(), gitDir, ws, &remaining, map[string]bool{}, &visited, map[string]bool{}, nil)
	if err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("expected 'is not a directory' error, got %v", err)
	}
}
