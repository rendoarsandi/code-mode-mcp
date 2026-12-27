package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGlobalGitValidationCacheBareGitMarkerInvalidation(t *testing.T) {
	ageFile := func(t *testing.T, p string) {
		t.Helper()
		old := time.Now().Add(-15 * time.Second)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatalf("chtimes %q: %v", p, err)
		}
	}

	t.Run("aged_head_then_create_objects_and_escaping_worktree", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		outside := t.TempDir()
		ws := t.TempDir()

		headPath := filepath.Join(ws, "HEAD")
		mustWriteFile(t, headPath, "ref: refs/heads/main\n")
		ageFile(t, headPath)
		ageFile(t, ws)

		s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		if _, err := s1.getValidatedGitConfigOverrides(ws); err != nil {
			t.Fatalf("initial validation failed: %v", err)
		}
		_, _, puts, size := globalGitValidation.stats()
		if puts != 1 || size != 1 {
			t.Fatalf("expected cache populated (puts=1, size=1), got puts=%d size=%d", puts, size)
		}

		mustMkdirAll(t, filepath.Join(ws, "objects"))
		mustMkdirAll(t, filepath.Join(ws, "refs", "heads"))
		cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n", outside)
		mustWriteFile(t, filepath.Join(ws, "config"), cfg)

		s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		_, err := s2.getValidatedGitConfigOverrides(ws)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping worktree error after creating objects/ and config, got: %v", err)
		}
		hits, misses, _, size := globalGitValidation.stats()
		if hits != 0 || misses != 2 || size != 0 {
			t.Fatalf("expected stale cache evicted (hits=0 misses=2 size=0), got hits=%d misses=%d size=%d", hits, misses, size)
		}
	})

	t.Run("aged_head_then_create_commondir_and_escaping_config", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		outside := t.TempDir()
		ws := t.TempDir()

		headPath := filepath.Join(ws, "HEAD")
		mustWriteFile(t, headPath, "ref: refs/heads/main\n")
		ageFile(t, headPath)
		ageFile(t, ws)

		s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		if _, err := s1.getValidatedGitConfigOverrides(ws); err != nil {
			t.Fatalf("initial validation failed: %v", err)
		}
		_, _, puts, size := globalGitValidation.stats()
		if puts != 1 || size != 1 {
			t.Fatalf("expected cache populated (puts=1, size=1), got puts=%d size=%d", puts, size)
		}

		commonDir := filepath.Join(ws, "common-git")
		mustMkdirAll(t, filepath.Join(commonDir, "objects"))
		mustMkdirAll(t, filepath.Join(commonDir, "refs", "heads"))
		cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n", outside)
		mustWriteFile(t, filepath.Join(commonDir, "config"), cfg)
		mustWriteFile(t, filepath.Join(ws, "commondir"), "common-git\n")

		s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		_, err := s2.getValidatedGitConfigOverrides(ws)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping worktree error after creating commondir, got: %v", err)
		}
		hits, misses, _, size := globalGitValidation.stats()
		if hits != 0 || misses != 2 || size != 0 {
			t.Fatalf("expected stale cache evicted (hits=0 misses=2 size=0), got hits=%d misses=%d size=%d", hits, misses, size)
		}
	})

	t.Run("dangling_symlink_markers_not_cacheable", func(t *testing.T) {
		globalGitValidation.mu.Lock()
		prevNow := globalGitValidation.now
		globalGitValidation.now = func() time.Time { return time.Now().Add(15 * time.Second) }
		globalGitValidation.mu.Unlock()
		t.Cleanup(func() {
			globalGitValidation.mu.Lock()
			globalGitValidation.now = prevNow
			globalGitValidation.mu.Unlock()
		})

		for _, tc := range []struct {
			name   string
			setup  func(t *testing.T, ws, outside string)
			mutate func(t *testing.T, ws, outside string)
		}{
			{
				name: "dangling_HEAD_symlink",
				setup: func(t *testing.T, ws, outside string) {
					mustSymlink(t, filepath.Join(ws, "head-target"), filepath.Join(ws, "HEAD"))
					mustMkdirAll(t, filepath.Join(ws, "objects"))
					mustMkdirAll(t, filepath.Join(ws, "refs", "heads"))
					cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n", outside)
					mustWriteFile(t, filepath.Join(ws, "config"), cfg)
				},
				mutate: func(t *testing.T, ws, _ string) {
					mustWriteFile(t, filepath.Join(ws, "head-target"), "ref: refs/heads/main\n")
				},
			},
			{
				name: "dangling_objects_symlink",
				setup: func(t *testing.T, ws, outside string) {
					headPath := filepath.Join(ws, "HEAD")
					mustWriteFile(t, headPath, "ref: refs/heads/main\n")
					ageFile(t, headPath)
					mustSymlink(t, filepath.Join(ws, "objects-target"), filepath.Join(ws, "objects"))
					mustMkdirAll(t, filepath.Join(ws, "refs", "heads"))
					cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n", outside)
					mustWriteFile(t, filepath.Join(ws, "config"), cfg)
				},
				mutate: func(t *testing.T, ws, _ string) {
					mustMkdirAll(t, filepath.Join(ws, "objects-target"))
				},
			},
			{
				name: "dangling_commondir_symlink",
				setup: func(t *testing.T, ws, outside string) {
					headPath := filepath.Join(ws, "HEAD")
					mustWriteFile(t, headPath, "ref: refs/heads/main\n")
					ageFile(t, headPath)
					mustSymlink(t, filepath.Join(ws, "commondir-target"), filepath.Join(ws, "commondir"))
					commonDir := filepath.Join(ws, "common-git")
					mustMkdirAll(t, filepath.Join(commonDir, "objects"))
					cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n", outside)
					mustWriteFile(t, filepath.Join(commonDir, "config"), cfg)
				},
				mutate: func(t *testing.T, ws, _ string) {
					mustWriteFile(t, filepath.Join(ws, "commondir-target"), "common-git\n")
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				globalGitValidation.reset()
				t.Cleanup(globalGitValidation.reset)

				outside := t.TempDir()
				ws := t.TempDir()
				tc.setup(t, ws, outside)

				s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
				if _, err := s1.getValidatedGitConfigOverrides(ws); err != nil {
					t.Fatalf("initial validation failed: %v", err)
				}
				_, _, puts, size := globalGitValidation.stats()
				if puts != 0 || size != 0 {
					t.Fatalf("expected dangling symlink marker not cached (puts=0 size=0), got puts=%d size=%d", puts, size)
				}

				tc.mutate(t, ws, outside)

				s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
				_, err := s2.getValidatedGitConfigOverrides(ws)
				if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
					t.Fatalf("expected escaping worktree error after materializing symlink target, got: %v", err)
				}
			})
		}
	})

	t.Run("maxPaths_overflow_fails_closed", func(t *testing.T) {
		ws := t.TempDir()
		headPath := filepath.Join(ws, "HEAD")
		mustWriteFile(t, headPath, "ref: refs/heads/main\n")
		ageFile(t, headPath)

		// .git (absent) + HEAD + objects + commondir = 4 entries; cap at 2 to force overflow.
		fp := newGitValidationFingerprint(2)
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, fp); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !fp.overflow || fp.cacheable(time.Now(), gitValidationTimestampGuardWindow) {
			t.Fatalf("expected fingerprint overflow to fail closed to non-cacheable")
		}
	})

	t.Run("normal_non_git_dir_skips_extra_markers", func(t *testing.T) {
		ws := t.TempDir()
		fp := newGitValidationFingerprint(16)
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, fp); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if fp.overflow {
			t.Fatalf("unexpected fingerprint overflow")
		}
		if _, ok := fp.seen[filepath.Join(ws, "objects")]; ok {
			t.Fatalf("expected normal non-git dir not to record objects marker")
		}
		if _, ok := fp.seen[filepath.Join(ws, "commondir")]; ok {
			t.Fatalf("expected normal non-git dir not to record commondir marker")
		}
	})

	t.Run("directory_head_skips_extra_markers", func(t *testing.T) {
		ws := t.TempDir()
		mustMkdirAll(t, filepath.Join(ws, "HEAD"))
		mustMkdirAll(t, filepath.Join(ws, "objects"))
		mustSymlink(t, filepath.Join(ws, "missing-commondir"), filepath.Join(ws, "commondir"))

		fp := newGitValidationFingerprint(16)
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, fp); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if fp.overflow {
			t.Fatalf("expected directory HEAD not to fail closed on unrelated objects/commondir")
		}
		if _, ok := fp.seen[filepath.Join(ws, "HEAD")]; !ok {
			t.Fatalf("expected HEAD directory entry to be recorded")
		}
		if _, ok := fp.seen[filepath.Join(ws, "objects")]; ok {
			t.Fatalf("expected directory HEAD not to record objects marker")
		}
		if _, ok := fp.seen[filepath.Join(ws, "commondir")]; ok {
			t.Fatalf("expected directory HEAD not to record commondir marker")
		}
	})

	t.Run("toctou_contradicting_markers_fail_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, ws string)
		}{
			{
				name: "objects_dir_present",
				setup: func(t *testing.T, ws string) {
					mustMkdirAll(t, filepath.Join(ws, "objects"))
					ageFile(t, filepath.Join(ws, "objects"))
				},
			},
			{
				name: "commondir_file_present",
				setup: func(t *testing.T, ws string) {
					cdPath := filepath.Join(ws, "commondir")
					mustWriteFile(t, cdPath, "common-git\n")
					ageFile(t, cdPath)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ws := t.TempDir()
				headPath := filepath.Join(ws, "HEAD")
				mustWriteFile(t, headPath, "ref: refs/heads/main\n")
				ageFile(t, headPath)
				tc.setup(t, ws)

				fp := newGitValidationFingerprint(16)
				recordNonBareGitDirMarkers(fp, ws)
				if !fp.overflow || fp.cacheable(time.Now(), gitValidationTimestampGuardWindow) {
					t.Fatalf("expected contradicting bare git marker to fail closed to non-cacheable")
				}
			})
		}
	})
}

func TestWalkGitDirContainment(t *testing.T) {
	t.Run("escaping_file_symlink", func(t *testing.T) {
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "secret.txt")
		mustWriteFile(t, outsideFile, "secret\n")

		ws := t.TempDir()
		dir := filepath.Join(ws, ".git", "objects", "aa")
		mustMkdirAll(t, dir)
		mustWriteFile(t, filepath.Join(dir, "111111"), "obj\n")
		mustSymlink(t, outsideFile, filepath.Join(dir, "222222"))

		visitedEntries := 0
		err := walkGitDirContainment(context.Background(), dir, ws, "git objects path", 1, maxGitMetadataWalkDepth, &visitedEntries, maxGitMetadataEntries, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping symlink error, got: %v", err)
		}
	})

	t.Run("escaping_dir_symlink_in_nested_dirs", func(t *testing.T) {
		outside := t.TempDir()
		mustWriteFile(t, filepath.Join(outside, "data"), "outside\n")

		ws := t.TempDir()
		nested := filepath.Join(ws, ".git", "refs", "heads", "feature")
		mustMkdirAll(t, nested)
		mustWriteFile(t, filepath.Join(nested, "main"), "abc\n")
		mustSymlink(t, outside, filepath.Join(nested, "escape-dir"))

		visitedEntries := 0
		err := walkGitDirContainment(context.Background(), filepath.Join(ws, ".git", "refs"), ws, "git metadata path", 1, maxGitMetadataWalkDepth, &visitedEntries, maxGitMetadataEntries, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected nested escaping symlink error, got: %v", err)
		}
	})

	t.Run("nested_dirs_and_exact_visited_count", func(t *testing.T) {
		ws := t.TempDir()
		root := filepath.Join(ws, ".git", "refs")
		sub := filepath.Join(root, "heads", "nested")
		mustMkdirAll(t, sub)
		mustWriteFile(t, filepath.Join(root, "f1"), "1\n")
		mustWriteFile(t, filepath.Join(root, "heads", "f2"), "2\n")
		mustWriteFile(t, filepath.Join(sub, "f3"), "3\n")
		mustSymlink(t, filepath.Join(sub, "f3"), filepath.Join(sub, "link_f3"))

		// Entries under root:
		//   root: f1 (reg), heads (dir) -> 2
		//   heads: f2 (reg), nested (dir) -> 2
		//   nested: f3 (reg), link_f3 (symlink) -> 2
		// Total = 6 entries (verifies no double-counting on dir or symlink).
		visitedEntries := 0
		fp := newGitValidationFingerprint(64)
		err := walkGitDirContainment(context.Background(), root, ws, "git metadata path", 1, maxGitMetadataWalkDepth, &visitedEntries, 6, map[string]bool{}, fp)
		if err != nil {
			t.Fatalf("unexpected error at exact maxEntries=6: %v", err)
		}
		if visitedEntries != 6 {
			t.Fatalf("expected visitedEntries=6, got %d", visitedEntries)
		}
		if _, ok := fp.seen[filepath.Clean(filepath.Join(sub, "link_f3"))]; !ok {
			t.Fatalf("expected symlink to be recorded in validation fingerprint")
		}
	})

	t.Run("maxEntries_enforced_for_regular_files", func(t *testing.T) {
		ws := t.TempDir()
		dir := filepath.Join(ws, ".git", "objects", "ff")
		mustMkdirAll(t, dir)
		for i := range 6 {
			mustWriteFile(t, filepath.Join(dir, fmt.Sprintf("obj%02d", i)), "x\n")
		}

		visitedEntries := 0
		err := walkGitDirContainment(context.Background(), dir, ws, "git objects path", 1, maxGitMetadataWalkDepth, &visitedEntries, 5, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "entry count exceeds limit (5)") {
			t.Fatalf("expected maxEntries limit error, got: %v", err)
		}
	})

	t.Run("fifo_special_file_handled_without_blocking", func(t *testing.T) {
		ws := t.TempDir()
		dir := filepath.Join(ws, ".git", "objects", "ab")
		mustMkdirAll(t, dir)
		mustWriteFile(t, filepath.Join(dir, "reg1"), "x\n")
		fifoPath := filepath.Join(dir, "pipe1")
		mustMkfifoOrSkip(t, fifoPath, 0600)

		var callbackTypes []fs.FileMode
		visitedEntries := 0
		if err := scanGitContainmentDirEntries(context.Background(), dir, "git objects path", &visitedEntries, 10, func(name string, knownType fs.FileMode) error {
			if name == "pipe1" {
				callbackTypes = append(callbackTypes, knownType)
			}
			return nil
		}); err != nil {
			t.Fatalf("scanGitContainmentDirEntries on dir with FIFO failed: %v", err)
		}
		if len(callbackTypes) != 1 || callbackTypes[0] != 0 {
			t.Fatalf("expected FIFO to invoke callback once with knownType=0, got %+v", callbackTypes)
		}

		visitedEntries = 0
		done := make(chan error, 1)
		go func() {
			done <- walkGitDirContainment(context.Background(), dir, ws, "git objects path", 1, maxGitMetadataWalkDepth, &visitedEntries, 10, map[string]bool{}, nil)
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("walkGitDirContainment on dir with FIFO failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("walkGitDirContainment blocked on FIFO")
		}
		if visitedEntries != 2 {
			t.Fatalf("expected visitedEntries=2 (1 regular + 1 FIFO), got %d", visitedEntries)
		}
	})

	t.Run("context_cancellation", func(t *testing.T) {
		ws := t.TempDir()
		dir := filepath.Join(ws, ".git", "objects", "cd")
		mustMkdirAll(t, dir)
		mustWriteFile(t, filepath.Join(dir, "reg1"), "x\n")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		visitedEntries := 0
		err := walkGitDirContainment(ctx, dir, ws, "git objects path", 1, maxGitMetadataWalkDepth, &visitedEntries, maxGitMetadataEntries, map[string]bool{}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	})

	t.Run("missing_dir_ignored", func(t *testing.T) {
		ws := t.TempDir()
		missing := filepath.Join(ws, "does-not-exist")
		visitedEntries := 0
		err := walkGitDirContainment(context.Background(), missing, ws, "git objects path", 1, maxGitMetadataWalkDepth, &visitedEntries, maxGitMetadataEntries, map[string]bool{}, nil)
		if err != nil {
			t.Fatalf("expected nil for missing dir, got: %v", err)
		}
	})
}

func TestValidateGitObjectsDirEntries_ConcurrentFanout(t *testing.T) {
	t.Run("escaping_file_symlink_inside_fanout", func(t *testing.T) {
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "secret.txt")
		mustWriteFile(t, outsideFile, "secret\n")

		ws := t.TempDir()
		objectsDir := filepath.Join(ws, ".git", "objects")
		for i := range 32 {
			fanout := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
			mustMkdirAll(t, fanout)
			mustWriteFile(t, filepath.Join(fanout, "111111"), "obj\n")
		}
		mustSymlink(t, outsideFile, filepath.Join(objectsDir, "1a", "222222"))

		visitedEntries := 0
		err := validateGitObjectsDirEntries(context.Background(), objectsDir, ws, &visitedEntries, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping symlink error, got: %v", err)
		}
	})

	t.Run("escaping_symlinked_fanout_dir", func(t *testing.T) {
		outside := t.TempDir()
		mustWriteFile(t, filepath.Join(outside, "obj"), "outside\n")

		ws := t.TempDir()
		objectsDir := filepath.Join(ws, ".git", "objects")
		for i := range 32 {
			if i == 0x1b {
				continue
			}
			fanout := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
			mustMkdirAll(t, fanout)
			mustWriteFile(t, filepath.Join(fanout, "111111"), "obj\n")
		}
		mustSymlink(t, outside, filepath.Join(objectsDir, "1b"))

		visitedEntries := 0
		err := validateGitObjectsDirEntries(context.Background(), objectsDir, ws, &visitedEntries, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping symlinked fanout dir error, got: %v", err)
		}
	})

	t.Run("max_entries_enforced_across_workers", func(t *testing.T) {
		ws := t.TempDir()
		objectsDir := filepath.Join(ws, ".git", "objects")
		const numFanout = 32
		const filesPerFanout = 10
		for i := range numFanout {
			fanout := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
			mustMkdirAll(t, fanout)
			for j := range filesPerFanout {
				mustWriteFile(t, filepath.Join(fanout, fmt.Sprintf("obj%02d", j)), "x\n")
			}
		}

		// 32 fanout dirs + 320 regular files = 352 total entries.
		const expectedTotal = numFanout + numFanout*filesPerFanout

		visitedEntries := 0
		err := validateGitObjectsDirEntriesWithLimit(context.Background(), objectsDir, ws, &visitedEntries, 100, map[string]bool{}, nil)
		if err == nil || !strings.Contains(err.Error(), "entry count exceeds limit (100)") {
			t.Fatalf("expected entry count limit error, got: %v", err)
		}

		visitedEntries = 0
		err = validateGitObjectsDirEntriesWithLimit(context.Background(), objectsDir, ws, &visitedEntries, expectedTotal, map[string]bool{}, nil)
		if err != nil {
			t.Fatalf("expected exact limit (%d) to succeed, got: %v", expectedTotal, err)
		}
		if visitedEntries != expectedTotal {
			t.Fatalf("expected visitedEntries=%d, got %d", expectedTotal, visitedEntries)
		}
	})

	t.Run("cacheable_fingerprint_matches_serial_validity", func(t *testing.T) {
		ws := t.TempDir()
		objectsDir := filepath.Join(ws, ".git", "objects")
		oldTime := time.Now().Add(-10 * time.Second)

		dirs := []string{
			filepath.Join(objectsDir, "pack"),
			filepath.Join(objectsDir, "info"),
		}
		for i := range 32 {
			dirs = append(dirs, filepath.Join(objectsDir, fmt.Sprintf("%02x", i)))
		}
		for _, d := range dirs {
			mustMkdirAll(t, d)
			f := filepath.Join(d, "obj0")
			mustWriteFile(t, f, "data\n")
			if err := os.Chtimes(f, oldTime, oldTime); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(d, oldTime, oldTime); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(objectsDir, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		visitedEntries := 0
		fp := newGitValidationFingerprint(maxGlobalGitValidationFingerprintPaths)
		if err := validateGitObjectsDirEntries(context.Background(), objectsDir, ws, &visitedEntries, map[string]bool{}, fp); err != nil {
			t.Fatalf("validateGitObjectsDirEntries failed: %v", err)
		}
		if fp.overflow {
			t.Fatalf("expected non-overflow fingerprint")
		}
		fp.finalize()
		now := time.Now()
		if !fp.cacheable(now, gitValidationTimestampGuardWindow) {
			t.Fatalf("expected fingerprint to be cacheable")
		}
		if !fp.verify(now, gitValidationTimestampGuardWindow) {
			t.Fatalf("expected finalized fingerprint to verify cleanly")
		}
		if !fp.hasSeen(objectsDir) {
			t.Fatalf("expected objectsDir to be recorded in fingerprint")
		}
		for _, d := range dirs {
			if !fp.hasSeen(d) {
				t.Fatalf("expected %q to be recorded in fingerprint", d)
			}
		}

		// Mutating a fanout directory must invalidate the cached fingerprint.
		mutatedDir := filepath.Join(objectsDir, "0f")
		mustWriteFile(t, filepath.Join(mutatedDir, "new_obj"), "new\n")
		if fp.verify(time.Now().Add(5*time.Second), gitValidationTimestampGuardWindow) {
			t.Fatalf("expected fingerprint verification to fail after fanout dir mutation")
		}
	})

	t.Run("fingerprint_overflow_marks_uncacheable", func(t *testing.T) {
		ws := t.TempDir()
		objectsDir := filepath.Join(ws, ".git", "objects")
		for i := range 32 {
			fanout := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
			mustMkdirAll(t, fanout)
		}

		visitedEntries := 0
		fp := newGitValidationFingerprint(10)
		if err := validateGitObjectsDirEntries(context.Background(), objectsDir, ws, &visitedEntries, map[string]bool{}, fp); err != nil {
			t.Fatalf("validateGitObjectsDirEntries failed: %v", err)
		}
		if !fp.overflow {
			t.Fatalf("expected fingerprint overflow when maxPaths=10 and 33 dirs scanned")
		}
		if fp.cacheable(time.Now().Add(10*time.Second), gitValidationTimestampGuardWindow) {
			t.Fatalf("expected overflowed fingerprint to be uncacheable")
		}
	})
}

func TestOpenContainedRegularGitConfigFileContainment(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	gitDir := filepath.Join(ws, ".git")
	for _, d := range []string{gitDir, outside} {
		mustMkdirAll(t, d)
	}
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	realGitDir := filepath.Join(realWS, ".git")

	cfgPath := filepath.Join(realGitDir, "config")
	mustWriteFile(t, cfgPath, "[core]\n\tbare = false\n")

	outsideCfg := filepath.Join(outside, "outside.cfg")
	mustWriteFile(t, outsideCfg, "[core]\n\tfsmonitor = evil\n")

	leafLink := filepath.Join(realGitDir, "leaf_link.cfg")
	mustSymlink(t, outsideCfg, leafLink)

	escapeDir := filepath.Join(realGitDir, "escape_dir")
	mustSymlink(t, outside, escapeDir)
	viaIntermediateLink := filepath.Join(escapeDir, "outside.cfg")

	// 1. Legitimate config file opens cleanly with and without boundary.
	for _, boundary := range []string{realWS, ""} {
		f, info, err := openContainedRegularGitConfigFile(cfgPath, cfgPath, boundary, maxGitConfigFileBytes, nil)
		if err != nil {
			t.Fatalf("openContainedRegularGitConfigFile(valid, boundary=%q): %v", boundary, err)
		}
		_ = f.Close()
		if info == nil || !info.Mode().IsRegular() {
			t.Fatalf("expected regular FileInfo, got %v", info)
		}
	}

	// 2. Leaf symlink rejected with and without boundary.
	for _, boundary := range []string{realWS, ""} {
		if f, _, err := openContainedRegularGitConfigFile(leafLink, leafLink, boundary, maxGitConfigFileBytes, nil); err == nil {
			_ = f.Close()
			t.Fatalf("openContainedRegularGitConfigFile(leafLink, boundary=%q) unexpectedly succeeded", boundary)
		}
	}

	// 3. Intermediate directory symlink rejected when canonicalBoundary is configured.
	if f, _, err := openContainedRegularGitConfigFile(viaIntermediateLink, viaIntermediateLink, realWS, maxGitConfigFileBytes, nil); err == nil {
		_ = f.Close()
		t.Fatalf("openContainedRegularGitConfigFile(viaIntermediateLink) unexpectedly succeeded")
	}

	// 4. FIFO rejected immediately without blocking.
	t.Run("fifo_rejected_without_blocking", func(t *testing.T) {
		fifoPath := filepath.Join(realGitDir, "pipe.cfg")
		mustMkfifoOrSkip(t, fifoPath, 0o600)
		for _, boundary := range []string{realWS, ""} {
			start := time.Now()
			if f, _, err := openContainedRegularGitConfigFile(fifoPath, fifoPath, boundary, maxGitConfigFileBytes, nil); err == nil {
				_ = f.Close()
				t.Fatalf("openContainedRegularGitConfigFile(fifo, boundary=%q) unexpectedly succeeded", boundary)
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("openContainedRegularGitConfigFile(fifo, boundary=%q) blocked for %v", boundary, elapsed)
			}
		}
	})

	// 5. Missing file returns os.ErrNotExist.
	missing := filepath.Join(realGitDir, "missing.cfg")
	if f, _, err := openContainedRegularGitConfigFile(missing, missing, realWS, maxGitConfigFileBytes, nil); !errors.Is(err, os.ErrNotExist) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("openContainedRegularGitConfigFile(missing) err=%v, want os.ErrNotExist", err)
	}
}

func TestGlobalGitValidationCacheCommonDirAndAlternatesSymlinkInvalidation(t *testing.T) {
	advanceCacheClock := func(t *testing.T) {
		t.Helper()
		globalGitValidation.mu.Lock()
		prevNow := globalGitValidation.now
		globalGitValidation.now = func() time.Time { return time.Now().Add(15 * time.Second) }
		globalGitValidation.mu.Unlock()
		t.Cleanup(func() {
			globalGitValidation.mu.Lock()
			globalGitValidation.now = prevNow
			globalGitValidation.mu.Unlock()
		})
	}

	setupWorktreeWithCommonDir := func(t *testing.T, ws, commonTargetRel string) {
		t.Helper()
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, gitDir)
		mustWriteFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(gitDir, "commondir"), commonTargetRel+"\n")
	}

	setupSafeCommonDir := func(t *testing.T, dir string) {
		t.Helper()
		mustMkdirAll(t, filepath.Join(dir, "objects"))
		mustMkdirAll(t, filepath.Join(dir, "refs", "heads"))
		mustWriteFile(t, filepath.Join(dir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
	}

	setupRepoWithAlternates := func(t *testing.T, ws string, altLines string) {
		t.Helper()
		gitDir := filepath.Join(ws, ".git")
		mustMkdirAll(t, filepath.Join(gitDir, "objects", "info"))
		mustMkdirAll(t, filepath.Join(gitDir, "refs", "heads"))
		mustWriteFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
		mustWriteFile(t, filepath.Join(gitDir, "objects", "info", "alternates"), altLines)
	}

	t.Run("commondir_single_hop_symlink_repointed_outside", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)
		advanceCacheClock(t)

		outside := t.TempDir()
		ws := t.TempDir()

		safeCommon := filepath.Join(ws, "common-real")
		setupSafeCommonDir(t, safeCommon)
		commonLink := filepath.Join(ws, "common-link")
		mustSymlink(t, "common-real", commonLink)
		setupWorktreeWithCommonDir(t, ws, "../common-link")

		s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		if _, err := s1.getValidatedGitConfigOverrides(ws); err != nil {
			t.Fatalf("initial validation failed: %v", err)
		}
		_, _, puts, size := globalGitValidation.stats()
		if puts != 1 || size != 1 {
			t.Fatalf("expected cache populated (puts=1 size=1), got puts=%d size=%d", puts, size)
		}

		if err := os.Remove(commonLink); err != nil {
			t.Fatalf("remove commonLink: %v", err)
		}
		mustSymlink(t, outside, commonLink)

		s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		_, err := s2.getValidatedGitConfigOverrides(ws)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping commondir error after repointing symlink, got: %v", err)
		}
		hits, misses, _, size := globalGitValidation.stats()
		if hits != 0 || misses != 2 || size != 0 {
			t.Fatalf("expected stale cache evicted (hits=0 misses=2 size=0), got hits=%d misses=%d size=%d", hits, misses, size)
		}
	})

	t.Run("alternates_single_hop_symlink_repointed_outside", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)
		advanceCacheClock(t)

		outside := t.TempDir()
		ws := t.TempDir()

		safeAlt := filepath.Join(ws, "alt-objects-real")
		mustMkdirAll(t, safeAlt)
		altLink := filepath.Join(ws, "alt-objects-link")
		mustSymlink(t, "alt-objects-real", altLink)
		setupRepoWithAlternates(t, ws, "../../alt-objects-link\n")

		s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		if _, err := s1.getValidatedGitConfigOverrides(ws); err != nil {
			t.Fatalf("initial validation failed: %v", err)
		}
		_, _, puts, size := globalGitValidation.stats()
		if puts != 1 || size != 1 {
			t.Fatalf("expected cache populated (puts=1 size=1), got puts=%d size=%d", puts, size)
		}

		if err := os.Remove(altLink); err != nil {
			t.Fatalf("remove altLink: %v", err)
		}
		mustSymlink(t, outside, altLink)

		s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		_, err := s2.getValidatedGitConfigOverrides(ws)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping alternates error after repointing symlink, got: %v", err)
		}
		hits, misses, _, size := globalGitValidation.stats()
		if hits != 0 || misses != 2 || size != 0 {
			t.Fatalf("expected stale cache evicted (hits=0 misses=2 size=0), got hits=%d misses=%d size=%d", hits, misses, size)
		}
	})

	t.Run("alternates_duplicate_canonical_target_second_symlink_repointed_outside", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)
		advanceCacheClock(t)

		outside := t.TempDir()
		ws := t.TempDir()

		safeAlt := filepath.Join(ws, "alt-objects-real")
		mustMkdirAll(t, safeAlt)
		altLinkA := filepath.Join(ws, "alt-link-a")
		altLinkB := filepath.Join(ws, "alt-link-b")
		mustSymlink(t, "alt-objects-real", altLinkA)
		mustSymlink(t, "alt-objects-real", altLinkB)
		setupRepoWithAlternates(t, ws, "../../alt-link-a\n../../alt-link-b\n")

		s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		if _, err := s1.getValidatedGitConfigOverrides(ws); err != nil {
			t.Fatalf("initial validation failed: %v", err)
		}
		_, _, puts, size := globalGitValidation.stats()
		if puts != 1 || size != 1 {
			t.Fatalf("expected cache populated (puts=1 size=1), got puts=%d size=%d", puts, size)
		}

		if err := os.Remove(altLinkB); err != nil {
			t.Fatalf("remove altLinkB: %v", err)
		}
		mustSymlink(t, outside, altLinkB)

		s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		_, err := s2.getValidatedGitConfigOverrides(ws)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping alternates error after repointing second symlink, got: %v", err)
		}
		hits, misses, _, size := globalGitValidation.stats()
		if hits != 0 || misses != 2 || size != 0 {
			t.Fatalf("expected stale cache evicted (hits=0 misses=2 size=0), got hits=%d misses=%d size=%d", hits, misses, size)
		}
	})

	t.Run("multi_hop_and_intermediate_symlink_chains_fail_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			setup  func(t *testing.T, ws string)
			mutate func(t *testing.T, ws, outside string)
		}{
			{
				name: "commondir_two_hop_symlink_chain",
				setup: func(t *testing.T, ws string) {
					setupSafeCommonDir(t, filepath.Join(ws, "common-real"))
					mustSymlink(t, "common-real", filepath.Join(ws, "common-hop2"))
					mustSymlink(t, "common-hop2", filepath.Join(ws, "common-hop1"))
					setupWorktreeWithCommonDir(t, ws, "../common-hop1")
				},
				mutate: func(t *testing.T, ws, outside string) {
					hop2 := filepath.Join(ws, "common-hop2")
					if err := os.Remove(hop2); err != nil {
						t.Fatalf("remove common-hop2: %v", err)
					}
					mustSymlink(t, outside, hop2)
				},
			},
			{
				name: "commondir_intermediate_symlink_dir",
				setup: func(t *testing.T, ws string) {
					setupSafeCommonDir(t, filepath.Join(ws, "real-parent", "common"))
					mustSymlink(t, "real-parent", filepath.Join(ws, "dir-link"))
					setupWorktreeWithCommonDir(t, ws, "../dir-link/common")
				},
				mutate: func(t *testing.T, ws, outside string) {
					mustMkdirAll(t, filepath.Join(outside, "common"))
					dirLink := filepath.Join(ws, "dir-link")
					if err := os.Remove(dirLink); err != nil {
						t.Fatalf("remove dir-link: %v", err)
					}
					mustSymlink(t, outside, dirLink)
				},
			},
			{
				name: "alternates_two_hop_symlink_chain",
				setup: func(t *testing.T, ws string) {
					mustMkdirAll(t, filepath.Join(ws, "alt-real"))
					mustSymlink(t, "alt-real", filepath.Join(ws, "alt-hop2"))
					mustSymlink(t, "alt-hop2", filepath.Join(ws, "alt-hop1"))
					setupRepoWithAlternates(t, ws, "../../alt-hop1\n")
				},
				mutate: func(t *testing.T, ws, outside string) {
					hop2 := filepath.Join(ws, "alt-hop2")
					if err := os.Remove(hop2); err != nil {
						t.Fatalf("remove alt-hop2: %v", err)
					}
					mustSymlink(t, outside, hop2)
				},
			},
			{
				name: "alternates_intermediate_symlink_dir",
				setup: func(t *testing.T, ws string) {
					mustMkdirAll(t, filepath.Join(ws, "real-parent", "alt"))
					mustSymlink(t, "real-parent", filepath.Join(ws, "dir-link"))
					setupRepoWithAlternates(t, ws, "../../dir-link/alt\n")
				},
				mutate: func(t *testing.T, ws, outside string) {
					mustMkdirAll(t, filepath.Join(outside, "alt"))
					dirLink := filepath.Join(ws, "dir-link")
					if err := os.Remove(dirLink); err != nil {
						t.Fatalf("remove dir-link: %v", err)
					}
					mustSymlink(t, outside, dirLink)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				globalGitValidation.reset()
				t.Cleanup(globalGitValidation.reset)
				advanceCacheClock(t)

				outside := t.TempDir()
				ws := t.TempDir()
				tc.setup(t, ws)

				s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
				if _, err := s1.getValidatedGitConfigOverrides(ws); err != nil {
					t.Fatalf("initial validation failed: %v", err)
				}
				_, _, puts, size := globalGitValidation.stats()
				if puts != 0 || size != 0 {
					t.Fatalf("expected multi-hop/intermediate symlink chain not cached (puts=0 size=0), got puts=%d size=%d", puts, size)
				}

				tc.mutate(t, ws, outside)

				s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
				_, err := s2.getValidatedGitConfigOverrides(ws)
				if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
					t.Fatalf("expected escaping target error after mutating intermediate symlink, got: %v", err)
				}
			})
		}
	})
}

func TestGlobalGitValidationCacheWhitespacePathInvalidation(t *testing.T) {
	ageFile := func(t *testing.T, p string) {
		t.Helper()
		old := time.Now().Add(-15 * time.Second)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatalf("chtimes %q: %v", p, err)
		}
	}

	globalGitValidation.reset()
	t.Cleanup(globalGitValidation.reset)

	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	mustMkdirAll(t, ws)
	mustMkdirAll(t, outside)

	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}

	// Set up a valid repo whose .git pointer and commondir both have trailing spaces.
	gitDir := filepath.Join(realWS, "realgit ")
	commonDir := filepath.Join(realWS, "common ")
	mustMkdirAll(t, gitDir)
	mustMkdirAll(t, filepath.Join(commonDir, "objects"))
	mustMkdirAll(t, filepath.Join(commonDir, "refs", "heads"))

	dotGit := filepath.Join(realWS, ".git")
	headPath := filepath.Join(gitDir, "HEAD")
	commonFile := filepath.Join(gitDir, "commondir")
	commonCfg := filepath.Join(commonDir, "config")

	mustWriteFile(t, dotGit, "gitdir: ./realgit \n")
	mustWriteFile(t, headPath, "ref: refs/heads/main\n")
	mustWriteFile(t, commonFile, "../common \n")
	mustWriteFile(t, commonCfg, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")

	for _, p := range []string{dotGit, headPath, commonFile, commonCfg, gitDir, commonDir, filepath.Join(commonDir, "objects"), filepath.Join(commonDir, "refs"), filepath.Join(commonDir, "refs", "heads"), realWS} {
		ageFile(t, p)
	}

	s1 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, ctx: context.Background()}
	if _, err := s1.getValidatedGitConfigOverrides(realWS); err != nil {
		t.Fatalf("initial validation failed: %v", err)
	}
	_, _, puts, size := globalGitValidation.stats()
	if puts != 1 || size != 1 {
		t.Fatalf("expected cache populated (puts=1, size=1), got puts=%d size=%d", puts, size)
	}

	// Mutate config inside the trailing-space commondir to point core.worktree outside the workspace.
	mustWriteFile(t, commonCfg, fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %q\n", outside))

	s2 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, ctx: context.Background()}
	_, err = s2.getValidatedGitConfigOverrides(realWS)
	if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
		t.Fatalf("expected escaping worktree error after mutating whitespace commondir config, got: %v", err)
	}
	hits, misses, _, size := globalGitValidation.stats()
	if hits != 0 || misses != 2 || size != 0 {
		t.Fatalf("expected stale cache evicted (hits=0 misses=2 size=0), got hits=%d misses=%d size=%d", hits, misses, size)
	}
}

func TestGlobalGitValidationCacheSymlinkedGitFileInvalidation(t *testing.T) {
	advanceCacheClock := func(t *testing.T) {
		t.Helper()
		globalGitValidation.mu.Lock()
		prevNow := globalGitValidation.now
		globalGitValidation.now = func() time.Time { return time.Now().Add(15 * time.Second) }
		globalGitValidation.mu.Unlock()
		t.Cleanup(func() {
			globalGitValidation.mu.Lock()
			globalGitValidation.now = prevNow
			globalGitValidation.mu.Unlock()
		})
	}

	setupContainedGitDir := func(t *testing.T, ws string) {
		t.Helper()
		realGit := filepath.Join(ws, "realgit")
		mustMkdirAll(t, filepath.Join(realGit, "objects"))
		mustMkdirAll(t, filepath.Join(realGit, "refs", "heads"))
		mustWriteFile(t, filepath.Join(realGit, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(realGit, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
	}

	t.Run("single_hop_symlinked_gitfile_retarget_invalidates_cache", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)
		advanceCacheClock(t)

		base := t.TempDir()
		ws := filepath.Join(base, "ws")
		outside := filepath.Join(base, "outside-repo")
		mustMkdirAll(t, ws)
		mustMkdirAll(t, filepath.Join(outside, ".git"))
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}

		setupContainedGitDir(t, realWS)
		mustMkdirAll(t, filepath.Join(realWS, "a", "b"))
		mustWriteFile(t, filepath.Join(realWS, "a", "b", "ptr"), "gitdir: ./realgit\n")
		mustWriteFile(t, filepath.Join(realWS, "a", "b", "escape_ptr"), "gitdir: ../outside-repo/.git\n")
		dotGit := filepath.Join(realWS, ".git")
		mustSymlink(t, filepath.Join("a", "b", "ptr"), dotGit)

		s1 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, ctx: context.Background()}
		if _, err := s1.getValidatedGitConfigOverrides(realWS); err != nil {
			t.Fatalf("initial validation failed: %v", err)
		}
		_, _, puts, size := globalGitValidation.stats()
		if puts != 1 || size != 1 {
			t.Fatalf("expected single-hop symlinked .git cached (puts=1 size=1), got puts=%d size=%d", puts, size)
		}

		// Retarget .git symlink to a pointer file escaping the workspace.
		if err := os.Remove(dotGit); err != nil {
			t.Fatalf("remove .git symlink: %v", err)
		}
		mustSymlink(t, filepath.Join("a", "b", "escape_ptr"), dotGit)

		s2 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, ctx: context.Background()}
		_, err = s2.getValidatedGitConfigOverrides(realWS)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping gitdir error after retargeting .git symlink, got: %v", err)
		}
		hits, misses, _, size := globalGitValidation.stats()
		if hits != 0 || misses != 2 || size != 0 {
			t.Fatalf("expected stale cache evicted (hits=0 misses=2 size=0), got hits=%d misses=%d size=%d", hits, misses, size)
		}
	})

	t.Run("multi_hop_and_intermediate_symlink_gitdir_not_cached", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			setup  func(t *testing.T, ws string)
			mutate func(t *testing.T, ws, outside string)
		}{
			{
				name: "two_hop_dotgit_symlink_chain",
				setup: func(t *testing.T, ws string) {
					setupContainedGitDir(t, ws)
					mustMkdirAll(t, filepath.Join(ws, "a", "b"))
					mustWriteFile(t, filepath.Join(ws, "a", "b", "ptr"), "gitdir: ./realgit\n")
					mustWriteFile(t, filepath.Join(ws, "a", "b", "escape_ptr"), "gitdir: ../outside-repo/.git\n")
					mustSymlink(t, filepath.Join("a", "b", "ptr"), filepath.Join(ws, "hop2"))
					mustSymlink(t, "hop2", filepath.Join(ws, ".git"))
				},
				mutate: func(t *testing.T, ws, _ string) {
					hop2 := filepath.Join(ws, "hop2")
					if err := os.Remove(hop2); err != nil {
						t.Fatalf("remove hop2: %v", err)
					}
					mustSymlink(t, filepath.Join("a", "b", "escape_ptr"), hop2)
				},
			},
			{
				name: "intermediate_symlink_dir_in_gitdir_chain",
				setup: func(t *testing.T, ws string) {
					setupContainedGitDir(t, ws)
					mustMkdirAll(t, filepath.Join(ws, "real-dir"))
					mustWriteFile(t, filepath.Join(ws, "real-dir", "ptr"), "gitdir: ../realgit\n")
					mustSymlink(t, "real-dir", filepath.Join(ws, "dir-link"))
					mustWriteFile(t, filepath.Join(ws, ".git"), "gitdir: dir-link/ptr\n")
				},
				mutate: func(t *testing.T, ws, outside string) {
					mustWriteFile(t, filepath.Join(outside, "ptr"), "gitdir: .git\n")
					dirLink := filepath.Join(ws, "dir-link")
					if err := os.Remove(dirLink); err != nil {
						t.Fatalf("remove dir-link: %v", err)
					}
					mustSymlink(t, outside, dirLink)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				globalGitValidation.reset()
				t.Cleanup(globalGitValidation.reset)
				advanceCacheClock(t)

				base := t.TempDir()
				ws := filepath.Join(base, "ws")
				outside := filepath.Join(base, "outside-repo")
				mustMkdirAll(t, ws)
				mustMkdirAll(t, filepath.Join(outside, ".git"))
				realWS, err := filepath.EvalSymlinks(ws)
				if err != nil {
					t.Fatal(err)
				}
				realOutside, err := filepath.EvalSymlinks(outside)
				if err != nil {
					t.Fatal(err)
				}

				tc.setup(t, realWS)

				s1 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, ctx: context.Background()}
				if _, err := s1.getValidatedGitConfigOverrides(realWS); err != nil {
					t.Fatalf("initial validation failed: %v", err)
				}
				_, _, puts, size := globalGitValidation.stats()
				if puts != 0 || size != 0 {
					t.Fatalf("expected multi-hop/intermediate symlink chain not cached (puts=0 size=0), got puts=%d size=%d", puts, size)
				}

				tc.mutate(t, realWS, realOutside)

				s2 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, ctx: context.Background()}
				_, err = s2.getValidatedGitConfigOverrides(realWS)
				if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
					t.Fatalf("expected escaping gitdir error after mutating intermediate symlink, got: %v", err)
				}
			})
		}
	})
}


func TestGlobalGitValidationCacheFiveSitesSymlinkInvalidation(t *testing.T) {
	advanceCacheClock := func(t *testing.T) {
		t.Helper()
		globalGitValidation.mu.Lock()
		prevNow := globalGitValidation.now
		globalGitValidation.now = func() time.Time { return time.Now().Add(15 * time.Second) }
		globalGitValidation.mu.Unlock()
		t.Cleanup(func() {
			globalGitValidation.mu.Lock()
			globalGitValidation.now = prevNow
			globalGitValidation.mu.Unlock()
		})
	}

	canonicalTempDir := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatalf("eval symlinks %q: %v", dir, err)
		}
		return realDir
	}

	setupBaseRepo := func(t *testing.T, gitDir string) {
		t.Helper()
		mustMkdirAll(t, filepath.Join(gitDir, "objects"))
		mustMkdirAll(t, filepath.Join(gitDir, "refs", "heads"))
		mustWriteFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
	}

	repointSymlink := func(t *testing.T, linkPath, target string) {
		t.Helper()
		if err := os.Remove(linkPath); err != nil {
			t.Fatalf("remove %q: %v", linkPath, err)
		}
		mustSymlink(t, target, linkPath)
	}

	t.Run("multi_hop_and_intermediate_symlink_chains_fail_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			setup  func(t *testing.T, ws string)
			mutate func(t *testing.T, ws, outside string)
		}{
			{
				name: "git_config_two_hop_symlink_chain",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					if err := os.Remove(filepath.Join(gitDir, "config")); err != nil {
						t.Fatalf("remove config: %v", err)
					}
					mustWriteFile(t, filepath.Join(ws, "cfg-real"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
					mustSymlink(t, "cfg-real", filepath.Join(ws, "cfg-hop2"))
					mustSymlink(t, "../cfg-hop2", filepath.Join(gitDir, "config"))
				},
				mutate: func(t *testing.T, ws, outside string) {
					evilCfg := filepath.Join(outside, "evil.cfg")
					mustWriteFile(t, evilCfg, "[core]\n\trepositoryformatversion = 0\n")
					repointSymlink(t, filepath.Join(ws, "cfg-hop2"), evilCfg)
				},
			},
			{
				name: "include_path_two_hop_symlink_chain",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					mustWriteFile(t, filepath.Join(ws, "inc-real.cfg"), "[user]\n\tname = test\n")
					mustSymlink(t, "inc-real.cfg", filepath.Join(ws, "inc-hop2.cfg"))
					mustSymlink(t, "inc-hop2.cfg", filepath.Join(ws, "inc-hop1.cfg"))
					mustWriteFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[include]\n\tpath = ../inc-hop1.cfg\n")
				},
				mutate: func(t *testing.T, ws, outside string) {
					evilCfg := filepath.Join(outside, "evil.cfg")
					mustWriteFile(t, evilCfg, "[user]\n\tname = evil\n")
					repointSymlink(t, filepath.Join(ws, "inc-hop2.cfg"), evilCfg)
				},
			},
			{
				name: "include_path_intermediate_symlink_dir",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					mustMkdirAll(t, filepath.Join(ws, "real-parent"))
					mustWriteFile(t, filepath.Join(ws, "real-parent", "extra.cfg"), "[user]\n\tname = test\n")
					mustSymlink(t, "real-parent", filepath.Join(ws, "dir-link"))
					mustWriteFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[include]\n\tpath = ../dir-link/extra.cfg\n")
				},
				mutate: func(t *testing.T, ws, outside string) {
					mustWriteFile(t, filepath.Join(outside, "extra.cfg"), "[user]\n\tname = evil\n")
					repointSymlink(t, filepath.Join(ws, "dir-link"), outside)
				},
			},
			{
				name: "git_refs_two_hop_symlink_chain",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					if err := os.RemoveAll(filepath.Join(gitDir, "refs")); err != nil {
						t.Fatalf("remove refs: %v", err)
					}
					mustMkdirAll(t, filepath.Join(ws, "refs-real", "heads"))
					mustSymlink(t, "refs-real", filepath.Join(ws, "refs-hop2"))
					mustSymlink(t, "../refs-hop2", filepath.Join(gitDir, "refs"))
				},
				mutate: func(t *testing.T, ws, outside string) {
					mustMkdirAll(t, filepath.Join(outside, "heads"))
					repointSymlink(t, filepath.Join(ws, "refs-hop2"), outside)
				},
			},
			{
				name: "git_refs_intermediate_symlink_dir",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					if err := os.RemoveAll(filepath.Join(gitDir, "refs", "heads")); err != nil {
						t.Fatalf("remove refs/heads: %v", err)
					}
					mustMkdirAll(t, filepath.Join(ws, "real-parent", "heads"))
					mustSymlink(t, "real-parent", filepath.Join(ws, "dir-link"))
					mustSymlink(t, "../../dir-link/heads", filepath.Join(gitDir, "refs", "heads"))
				},
				mutate: func(t *testing.T, ws, outside string) {
					mustMkdirAll(t, filepath.Join(outside, "heads"))
					repointSymlink(t, filepath.Join(ws, "dir-link"), outside)
				},
			},
			{
				name: "dot_git_two_hop_symlink_chain",
				setup: func(t *testing.T, ws string) {
					setupBaseRepo(t, filepath.Join(ws, "git-real"))
					mustSymlink(t, "git-real", filepath.Join(ws, "git-hop2"))
					mustSymlink(t, "git-hop2", filepath.Join(ws, ".git"))
				},
				mutate: func(t *testing.T, ws, outside string) {
					repointSymlink(t, filepath.Join(ws, "git-hop2"), outside)
				},
			},
			{
				name: "gitdir_file_intermediate_symlink_dir",
				setup: func(t *testing.T, ws string) {
					setupBaseRepo(t, filepath.Join(ws, "real-parent", "gitdir"))
					mustSymlink(t, "real-parent", filepath.Join(ws, "dir-link"))
					mustWriteFile(t, filepath.Join(ws, ".git"), "gitdir: dir-link/gitdir\n")
				},
				mutate: func(t *testing.T, ws, outside string) {
					mustMkdirAll(t, filepath.Join(outside, "gitdir"))
					repointSymlink(t, filepath.Join(ws, "dir-link"), outside)
				},
			},
			{
				name: "core_worktree_two_hop_symlink_chain",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					mustMkdirAll(t, filepath.Join(ws, "wt-real"))
					mustSymlink(t, "wt-real", filepath.Join(ws, "wt-hop2"))
					mustSymlink(t, "wt-hop2", filepath.Join(ws, "wt-hop1"))
					mustWriteFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = ../wt-hop1\n")
				},
				mutate: func(t *testing.T, ws, outside string) {
					repointSymlink(t, filepath.Join(ws, "wt-hop2"), outside)
				},
			},
			{
				name: "core_worktree_intermediate_symlink_dir",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					mustMkdirAll(t, filepath.Join(ws, "real-parent", "wt"))
					mustSymlink(t, "real-parent", filepath.Join(ws, "dir-link"))
					mustWriteFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = ../dir-link/wt\n")
				},
				mutate: func(t *testing.T, ws, outside string) {
					mustMkdirAll(t, filepath.Join(outside, "wt"))
					repointSymlink(t, filepath.Join(ws, "dir-link"), outside)
				},
			},
			{
				name: "git_objects_two_hop_symlink_chain",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					if err := os.RemoveAll(filepath.Join(gitDir, "objects")); err != nil {
						t.Fatalf("remove objects: %v", err)
					}
					mustMkdirAll(t, filepath.Join(ws, "obj-real"))
					mustSymlink(t, "obj-real", filepath.Join(ws, "obj-hop2"))
					mustSymlink(t, "../obj-hop2", filepath.Join(gitDir, "objects"))
				},
				mutate: func(t *testing.T, ws, outside string) {
					repointSymlink(t, filepath.Join(ws, "obj-hop2"), outside)
				},
			},
			{
				name: "git_objects_intermediate_symlink_dir",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					if err := os.RemoveAll(filepath.Join(gitDir, "objects")); err != nil {
						t.Fatalf("remove objects: %v", err)
					}
					mustMkdirAll(t, filepath.Join(ws, "real-parent", "objects"))
					mustSymlink(t, "real-parent", filepath.Join(ws, "dir-link"))
					mustSymlink(t, "../dir-link/objects", filepath.Join(gitDir, "objects"))
				},
				mutate: func(t *testing.T, ws, outside string) {
					mustMkdirAll(t, filepath.Join(outside, "objects"))
					repointSymlink(t, filepath.Join(ws, "dir-link"), outside)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				globalGitValidation.reset()
				t.Cleanup(globalGitValidation.reset)
				advanceCacheClock(t)

				outside := canonicalTempDir(t)
				ws := canonicalTempDir(t)
				tc.setup(t, ws)

				s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
				if _, err := s1.getValidatedGitConfigOverrides(ws); err != nil {
					t.Fatalf("initial validation failed: %v", err)
				}
				_, _, puts, size := globalGitValidation.stats()
				if puts != 0 || size != 0 {
					t.Fatalf("expected multi-hop/intermediate symlink chain not cached (puts=0 size=0), got puts=%d size=%d", puts, size)
				}

				tc.mutate(t, ws, outside)

				s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
				_, err := s2.getValidatedGitConfigOverrides(ws)
				if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
					t.Fatalf("expected escaping target error after mutating intermediate symlink, got: %v", err)
				}
			})
		}
	})

	t.Run("single_hop_leaf_symlinks_cache_and_invalidate", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			setup  func(t *testing.T, ws string)
			mutate func(t *testing.T, ws, outside string)
		}{
			{
				name: "git_config_single_hop_symlink",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					if err := os.Remove(filepath.Join(gitDir, "config")); err != nil {
						t.Fatalf("remove config: %v", err)
					}
					mustWriteFile(t, filepath.Join(ws, "cfg-real"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
					mustSymlink(t, "../cfg-real", filepath.Join(gitDir, "config"))
				},
				mutate: func(t *testing.T, ws, outside string) {
					evilCfg := filepath.Join(outside, "evil.cfg")
					mustWriteFile(t, evilCfg, "[core]\n\trepositoryformatversion = 0\n")
					repointSymlink(t, filepath.Join(ws, ".git", "config"), evilCfg)
				},
			},
			{
				name: "include_path_single_hop_symlink",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					mustWriteFile(t, filepath.Join(ws, "inc-real.cfg"), "[user]\n\tname = test\n")
					mustSymlink(t, "inc-real.cfg", filepath.Join(ws, "inc-link.cfg"))
					mustWriteFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[include]\n\tpath = ../inc-link.cfg\n")
				},
				mutate: func(t *testing.T, ws, outside string) {
					evilCfg := filepath.Join(outside, "evil.cfg")
					mustWriteFile(t, evilCfg, "[user]\n\tname = evil\n")
					repointSymlink(t, filepath.Join(ws, "inc-link.cfg"), evilCfg)
				},
			},
			{
				name: "git_refs_single_hop_symlink",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					if err := os.RemoveAll(filepath.Join(gitDir, "refs")); err != nil {
						t.Fatalf("remove refs: %v", err)
					}
					mustMkdirAll(t, filepath.Join(ws, "refs-real", "heads"))
					mustSymlink(t, "../refs-real", filepath.Join(gitDir, "refs"))
				},
				mutate: func(t *testing.T, ws, outside string) {
					mustMkdirAll(t, filepath.Join(outside, "heads"))
					repointSymlink(t, filepath.Join(ws, ".git", "refs"), outside)
				},
			},
			{
				name: "dot_git_single_hop_symlink",
				setup: func(t *testing.T, ws string) {
					setupBaseRepo(t, filepath.Join(ws, "git-real"))
					mustSymlink(t, "git-real", filepath.Join(ws, ".git"))
				},
				mutate: func(t *testing.T, ws, outside string) {
					repointSymlink(t, filepath.Join(ws, ".git"), outside)
				},
			},
			{
				name: "core_worktree_single_hop_symlink",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					mustMkdirAll(t, filepath.Join(ws, "wt-real"))
					mustSymlink(t, "wt-real", filepath.Join(ws, "wt-link"))
					mustWriteFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = ../wt-link\n")
				},
				mutate: func(t *testing.T, ws, outside string) {
					repointSymlink(t, filepath.Join(ws, "wt-link"), outside)
				},
			},
			{
				name: "git_objects_single_hop_symlink",
				setup: func(t *testing.T, ws string) {
					gitDir := filepath.Join(ws, ".git")
					setupBaseRepo(t, gitDir)
					if err := os.RemoveAll(filepath.Join(gitDir, "objects")); err != nil {
						t.Fatalf("remove objects: %v", err)
					}
					mustMkdirAll(t, filepath.Join(ws, "obj-real"))
					mustSymlink(t, "../obj-real", filepath.Join(gitDir, "objects"))
				},
				mutate: func(t *testing.T, ws, outside string) {
					repointSymlink(t, filepath.Join(ws, ".git", "objects"), outside)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				globalGitValidation.reset()
				t.Cleanup(globalGitValidation.reset)
				advanceCacheClock(t)

				outside := canonicalTempDir(t)
				ws := canonicalTempDir(t)
				tc.setup(t, ws)

				s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
				if _, err := s1.getValidatedGitConfigOverrides(ws); err != nil {
					t.Fatalf("initial validation failed: %v", err)
				}
				_, _, puts, size := globalGitValidation.stats()
				if puts != 1 || size != 1 {
					t.Fatalf("expected single-hop symlink cached (puts=1 size=1), got puts=%d size=%d", puts, size)
				}

				sHit := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
				if _, err := sHit.getValidatedGitConfigOverrides(ws); err != nil {
					t.Fatalf("cached validation failed: %v", err)
				}
				hits, _, _, _ := globalGitValidation.stats()
				if hits != 1 {
					t.Fatalf("expected cache hit (hits=1), got hits=%d", hits)
				}

				tc.mutate(t, ws, outside)

				s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
				_, err := s2.getValidatedGitConfigOverrides(ws)
				if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
					t.Fatalf("expected escaping target error after repointing single-hop symlink, got: %v", err)
				}
				hits, misses, _, size := globalGitValidation.stats()
				if hits != 1 || misses != 2 || size != 0 {
					t.Fatalf("expected stale cache evicted (hits=1 misses=2 size=0), got hits=%d misses=%d size=%d", hits, misses, size)
				}
			})
		}
	})
}


