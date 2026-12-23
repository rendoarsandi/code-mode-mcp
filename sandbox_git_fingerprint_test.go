package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestGitValidationFingerprintVerifyParity(t *testing.T) {
	agePath := func(t *testing.T, p string, ts time.Time) {
		t.Helper()
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatalf("chtimes %q: %v", p, err)
		}
	}

	assertParity := func(t *testing.T, fp *gitValidationFingerprint, now time.Time, guardWindow time.Duration, want bool) {
		t.Helper()
		gotFast := fp.verify(now, guardWindow)
		gotPortable := fp.verifyPortable(now, guardWindow)
		if gotFast != gotPortable {
			t.Fatalf("verify parity mismatch: fast=%v portable=%v (want=%v)", gotFast, gotPortable, want)
		}
		if gotFast != want {
			t.Fatalf("verify=%v, want=%v", gotFast, want)
		}
	}

	buildPopulatedRepoFP := func(t *testing.T, oldTime time.Time) (string, *gitValidationFingerprint) {
		t.Helper()
		ws := t.TempDir()
		gitDir := filepath.Join(ws, ".git")
		objectsDir := filepath.Join(gitDir, "objects")
		infoDir := filepath.Join(gitDir, "info")
		refsDir := filepath.Join(gitDir, "refs")
		mustMkdirAll(t, objectsDir)
		mustMkdirAll(t, infoDir)
		mustMkdirAll(t, refsDir)

		cfgPath := filepath.Join(gitDir, "config")
		headPath := filepath.Join(gitDir, "HEAD")
		excludePath := filepath.Join(infoDir, "exclude")
		linkTarget := filepath.Join(refsDir, "target")
		linkPath := filepath.Join(refsDir, "link")

		mustWriteFile(t, cfgPath, "[core]\n\trepositoryformatversion = 0\n")
		mustWriteFile(t, headPath, "ref: refs/heads/main\n")
		mustWriteFile(t, excludePath, "*.tmp\n")
		mustWriteFile(t, linkTarget, "ref\n")
		mustSymlink(t, linkTarget, linkPath)

		fanoutDirs := make([]string, 0, 6)
		for i := range 6 {
			d := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
			mustMkdirAll(t, d)
			fanoutDirs = append(fanoutDirs, d)
		}

		// Age all created files and directories well outside the guard window.
		for _, p := range append([]string{cfgPath, headPath, excludePath, linkTarget}, fanoutDirs...) {
			agePath(t, p, oldTime)
		}
		for _, d := range []string{objectsDir, infoDir, refsDir, gitDir, ws} {
			agePath(t, d, oldTime)
		}

		fp := newGitValidationFingerprint(64)
		fp.recordLstat(ws)
		fp.recordLstat(gitDir)
		fp.recordLstat(cfgPath)
		fp.recordLstat(headPath)
		fp.recordLstat(objectsDir)
		for _, d := range fanoutDirs {
			fp.recordLstat(d)
		}
		fp.recordLstat(infoDir)
		fp.recordLstat(excludePath)
		fp.recordLstat(refsDir)
		fp.recordLstat(linkTarget)
		fp.recordLstat(linkPath)
		fp.recordAbsent(filepath.Join(objectsDir, "info", "alternates"))
		fp.recordAbsent(filepath.Join(gitDir, "missing-dir", "a"))
		fp.recordAbsent(filepath.Join(gitDir, "missing-dir", "b"))
		fp.finalize()
		return ws, fp
	}

	now := time.Now().Add(5 * time.Second)
	oldTime := now.Add(-30 * time.Second)
	guardWindow := gitValidationTimestampGuardWindow

	t.Run("valid_populated_tree", func(t *testing.T) {
		_, fp := buildPopulatedRepoFP(t, oldTime)
		if len(fp.dirGroups) == 0 {
			t.Fatalf("expected multi-child directory groups after finalize")
		}
		if len(fp.directEntries) == 0 {
			t.Fatalf("expected single-child direct entries after finalize")
		}
		assertParity(t, fp, now, guardWindow, true)
	})

	t.Run("absent_paths_created", func(t *testing.T) {
		for _, kind := range []string{"file", "dir", "symlink"} {
			t.Run(kind, func(t *testing.T) {
				ws, fp := buildPopulatedRepoFP(t, oldTime)
				absentPath := filepath.Join(ws, ".git", "missing-dir", "a")
				mustMkdirAll(t, filepath.Dir(absentPath))
				switch kind {
				case "file":
					mustWriteFile(t, absentPath, "created\n")
				case "dir":
					mustMkdirAll(t, absentPath)
				case "symlink":
					mustSymlink(t, filepath.Join(ws, ".git", "HEAD"), absentPath)
				}
				assertParity(t, fp, now, guardWindow, false)
			})
		}
	})

	t.Run("absent_group_under_absent_parent_and_enotdir", func(t *testing.T) {
		ws := t.TempDir()
		missingParent := filepath.Join(ws, "no-such-dir")
		fp := newGitValidationFingerprint(16)
		fp.recordAbsent(filepath.Join(missingParent, "a"))
		fp.recordAbsent(filepath.Join(missingParent, "b"))
		fp.finalize()

		// Parent absent (ENOENT) and all entries absent -> valid.
		assertParity(t, fp, now, guardWindow, true)

		// Parent created as empty dir -> children still absent -> valid.
		mustMkdirAll(t, missingParent)
		assertParity(t, fp, now, guardWindow, true)

		// Replace parent with regular file -> ENOTDIR -> invalid.
		if err := os.Remove(missingParent); err != nil {
			t.Fatalf("remove parent: %v", err)
		}
		mustWriteFile(t, missingParent, "not a dir\n")
		assertParity(t, fp, now, guardWindow, false)
	})

	t.Run("file_replaced_by_symlink", func(t *testing.T) {
		ws, fp := buildPopulatedRepoFP(t, oldTime)
		cfgPath := filepath.Join(ws, ".git", "config")
		altPath := filepath.Join(ws, "alt-config")
		mustWriteFile(t, altPath, "[core]\n\trepositoryformatversion = 0\n")
		agePath(t, altPath, oldTime)
		if err := os.Remove(cfgPath); err != nil {
			t.Fatalf("remove config: %v", err)
		}
		mustSymlink(t, altPath, cfgPath)
		assertParity(t, fp, now, guardWindow, false)
	})

	t.Run("fanout_dir_replaced_by_symlink", func(t *testing.T) {
		ws, fp := buildPopulatedRepoFP(t, oldTime)
		target := filepath.Join(ws, "other-dir")
		mustMkdirAll(t, target)
		agePath(t, target, oldTime)
		fanout := filepath.Join(ws, ".git", "objects", "00")
		if err := os.Remove(fanout); err != nil {
			t.Fatalf("remove fanout: %v", err)
		}
		mustSymlink(t, target, fanout)
		assertParity(t, fp, now, guardWindow, false)
	})

	t.Run("parent_dir_replaced_by_symlink", func(t *testing.T) {
		ws, fp := buildPopulatedRepoFP(t, oldTime)
		objectsDir := filepath.Join(ws, ".git", "objects")
		movedObjects := filepath.Join(ws, "moved-objects")
		if err := os.Rename(objectsDir, movedObjects); err != nil {
			t.Fatalf("rename objects: %v", err)
		}
		mustSymlink(t, movedObjects, objectsDir)
		assertParity(t, fp, now, guardWindow, false)
	})

	t.Run("parent_dir_replaced_by_new_directory", func(t *testing.T) {
		ws, fp := buildPopulatedRepoFP(t, oldTime)
		objectsDir := filepath.Join(ws, ".git", "objects")
		movedObjects := filepath.Join(ws, "moved-objects")
		if err := os.Rename(objectsDir, movedObjects); err != nil {
			t.Fatalf("rename objects: %v", err)
		}
		mustMkdirAll(t, objectsDir)
		for i := range 6 {
			d := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
			mustMkdirAll(t, d)
			agePath(t, d, oldTime)
		}
		agePath(t, objectsDir, oldTime)
		agePath(t, filepath.Join(ws, ".git"), oldTime)
		assertParity(t, fp, now, guardWindow, false)
	})

	t.Run("modified_mtime", func(t *testing.T) {
		ws, fp := buildPopulatedRepoFP(t, oldTime)
		agePath(t, filepath.Join(ws, ".git", "config"), oldTime.Add(5*time.Second))
		assertParity(t, fp, now, guardWindow, false)
	})

	t.Run("size_change_with_restored_mtime", func(t *testing.T) {
		ws, fp := buildPopulatedRepoFP(t, oldTime)
		cfgPath := filepath.Join(ws, ".git", "config")
		// Overwrite in place so inode stays the same, then restore original mtime.
		if err := os.WriteFile(cfgPath, []byte("[core]\n\trepositoryformatversion = 0\n\tbare = false\n"), 0644); err != nil {
			t.Fatalf("write config: %v", err)
		}
		agePath(t, cfgPath, oldTime)
		agePath(t, filepath.Join(ws, ".git"), oldTime)
		assertParity(t, fp, now, guardWindow, false)
	})

	t.Run("mode_change_with_restored_mtime", func(t *testing.T) {
		ws, fp := buildPopulatedRepoFP(t, oldTime)
		cfgPath := filepath.Join(ws, ".git", "config")
		info, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat config: %v", err)
		}
		// Choose a different mode regardless of process umask (e.g. 0077 on Termux).
		newMode := os.FileMode(0600)
		if info.Mode().Perm() == 0600 {
			newMode = 0644
		}
		if err := os.Chmod(cfgPath, newMode); err != nil {
			t.Fatalf("chmod config: %v", err)
		}
		agePath(t, cfgPath, oldTime)
		assertParity(t, fp, now, guardWindow, false)
	})

	t.Run("guard_window_violation", func(t *testing.T) {
		recentTime := now.Add(-500 * time.Millisecond)
		_, fp := buildPopulatedRepoFP(t, recentTime)
		assertParity(t, fp, now, guardWindow, false)
		assertParity(t, fp, now.Add(5*time.Second), guardWindow, true)
	})

	t.Run("root_level_and_single_child_routed_direct", func(t *testing.T) {
		ws := t.TempDir()
		singleDir := filepath.Join(ws, "single")
		mustMkdirAll(t, singleDir)
		singleFile := filepath.Join(singleDir, "only.txt")
		mustWriteFile(t, singleFile, "only\n")
		agePath(t, singleFile, oldTime)

		fp := newGitValidationFingerprint(16)
		fp.recordLstat(string(filepath.Separator))
		fp.recordLstat(singleFile)
		fp.finalize()

		if len(fp.dirGroups) != 0 {
			t.Fatalf("expected 0 dirGroups for root + single-child entries, got %d", len(fp.dirGroups))
		}
		if len(fp.directEntries) != 2 {
			t.Fatalf("expected 2 directEntries, got %d", len(fp.directEntries))
		}
		assertParity(t, fp, now, guardWindow, true)
	})

	t.Run("unfinalized_and_add_after_finalize_fallback", func(t *testing.T) {
		ws := t.TempDir()
		f1 := filepath.Join(ws, "f1")
		mustWriteFile(t, f1, "1\n")
		agePath(t, f1, oldTime)

		fp := newGitValidationFingerprint(16)
		fp.recordLstat(f1)
		// Not finalized yet: must still verify via portable fallback.
		assertParity(t, fp, now, guardWindow, true)

		fp.finalize()
		assertParity(t, fp, now, guardWindow, true)

		// Adding another entry after finalize invalidates the finalized plan so
		// the newly added entry is still enforced.
		f2 := filepath.Join(ws, "f2")
		fp.recordAbsent(f2)
		if fp.finalized {
			t.Fatalf("expected addEntry after finalize to clear finalized flag")
		}
		mustWriteFile(t, f2, "created\n")
		assertParity(t, fp, now, guardWindow, false)
	})
}
