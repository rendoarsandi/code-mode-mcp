package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
		if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
			t.Skipf("mkfifo not supported: %v", err)
		}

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

func TestGlobalGitDirProbeCache(t *testing.T) {
	ageDirs := func(t *testing.T, dirs ...string) {
		t.Helper()
		old := time.Now().Add(-15 * time.Second)
		for _, d := range dirs {
			if err := os.Chtimes(d, old, old); err != nil {
				t.Fatalf("chtimes %q: %v", d, err)
			}
		}
	}

	t.Run("warm_fresh_sandbox_hooks_useAuth_hits_cache_regression", func(t *testing.T) {
		globalGitDirProbes.reset()
		t.Cleanup(globalGitDirProbes.reset)

		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		srcDir := filepath.Join(realWS, "src")
		hooksDir := filepath.Join(srcDir, "hooks")
		mustMkdirAll(t, hooksDir)
		ageDirs(t, hooksDir, srcDir, realWS)

		target := filepath.Join(hooksDir, "useAuth.ts")

		// Cold fresh sandbox populates the process-wide stat-verified probe cache.
		s1 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
		if err := s1.checkWriteAllowed(target, "src/hooks/useAuth.ts"); err != nil {
			t.Fatalf("cold checkWriteAllowed failed: %v", err)
		}
		hits1, _, puts1, size1 := globalGitDirProbes.stats()
		if hits1 != 0 || puts1 == 0 || size1 != 3 {
			t.Fatalf("expected cold check to populate 3 ancestor entries (hits=0 puts>0 size=3), got hits=%d puts=%d size=%d", hits1, puts1, size1)
		}

		// Warm fresh sandbox must hit the stat-verified cache for all 3 ancestors
		// (ws/src/hooks, ws/src, ws) with zero new puts, while populating L1 maps.
		s2 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
		if err := s2.checkWriteAllowed(target, "src/hooks/useAuth.ts"); err != nil {
			t.Fatalf("warm checkWriteAllowed failed: %v", err)
		}
		hits2, misses2, puts2, size2 := globalGitDirProbes.stats()
		if hits2 != 3 {
			t.Fatalf("expected warm fresh sandbox on src/hooks/useAuth.ts to hit globalGitDirProbes 3 times (once per ancestor), got hits=%d misses=%d puts=%d size=%d", hits2, misses2, puts2, size2)
		}
		if puts2 != puts1 {
			t.Fatalf("expected zero new puts on warm hit (puts1=%d puts2=%d)", puts1, puts2)
		}
		if cached, ok := s2.commonDirDiskCache[srcDir]; !ok || cached.ok {
			t.Fatalf("expected L1 commonDirDiskCache[%q] populated with negative entry, got ok=%v val=%+v", srcDir, ok, cached)
		}
		if cached, ok := s2.commonDirEntriesDiskCache[srcDir]; !ok || cached {
			t.Fatalf("expected L1 commonDirEntriesDiskCache[%q] populated with false, got ok=%v val=%v", srcDir, ok, cached)
		}

		// Repeated check in the same sandbox must hit L1 without touching globalGitDirProbes.
		if err := s2.checkWriteAllowed(target, "src/hooks/useAuth.ts"); err != nil {
			t.Fatalf("second checkWriteAllowed in same sandbox failed: %v", err)
		}
		hits3, _, _, _ := globalGitDirProbes.stats()
		if hits3 != hits2 {
			t.Fatalf("expected L1 maps to absorb repeat check within same sandbox (hits before=%d after=%d)", hits2, hits3)
		}
	})

	t.Run("modtime_change_invalidates_and_blocks_bare_repo", func(t *testing.T) {
		globalGitDirProbes.reset()
		t.Cleanup(globalGitDirProbes.reset)

		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		srcDir := filepath.Join(realWS, "src")
		hooksDir := filepath.Join(srcDir, "hooks")
		mustMkdirAll(t, hooksDir)
		ageDirs(t, hooksDir, srcDir, realWS)

		target := filepath.Join(hooksDir, "pre-commit")
		s1 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
		if err := s1.checkWriteAllowed(target, "src/hooks/pre-commit"); err != nil {
			t.Fatalf("initial checkWriteAllowed failed: %v", err)
		}

		// External mutation converts srcDir into a bare git repository (changing modTime).
		mustWriteFile(t, filepath.Join(srcDir, "HEAD"), "ref: refs/heads/main\n")
		mustMkdirAll(t, filepath.Join(srcDir, "objects"))

		s2 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
		if err := s2.checkWriteAllowed(target, "src/hooks/pre-commit"); err == nil {
			t.Fatalf("expected write to hooks/pre-commit to be blocked after external bare repo creation")
		}
	})

	t.Run("dev_ino_change_invalidates_even_with_preserved_modtime", func(t *testing.T) {
		globalGitDirProbes.reset()
		t.Cleanup(globalGitDirProbes.reset)

		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		srcDir := filepath.Join(realWS, "src")
		hooksDir := filepath.Join(srcDir, "hooks")
		mustMkdirAll(t, hooksDir)
		ageDirs(t, hooksDir, srcDir, realWS)

		origInfo, err := os.Lstat(srcDir)
		if err != nil {
			t.Fatal(err)
		}
		origMod := origInfo.ModTime()

		target := filepath.Join(hooksDir, "pre-commit")
		s1 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
		if err := s1.checkWriteAllowed(target, "src/hooks/pre-commit"); err != nil {
			t.Fatalf("initial checkWriteAllowed failed: %v", err)
		}

		// Replace srcDir with a brand-new directory containing HEAD + objects,
		// and backdate its modTime to match the original directory's modTime.
		replacement := filepath.Join(realWS, "src-replacement")
		mustMkdirAll(t, filepath.Join(replacement, "hooks"))
		mustWriteFile(t, filepath.Join(replacement, "HEAD"), "ref: refs/heads/main\n")
		mustMkdirAll(t, filepath.Join(replacement, "objects"))
		if err := os.RemoveAll(srcDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, srcDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(srcDir, origMod, origMod); err != nil {
			t.Fatal(err)
		}

		s2 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
		if err := s2.checkWriteAllowed(target, "src/hooks/pre-commit"); err == nil {
			t.Fatalf("expected dev/ino change to invalidate cached probe entry even when modTime is preserved")
		}
	})

	t.Run("rejects_directories_within_guard_window", func(t *testing.T) {
		globalGitDirProbes.reset()
		t.Cleanup(globalGitDirProbes.reset)

		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		srcDir := filepath.Join(realWS, "src")
		hooksDir := filepath.Join(srcDir, "hooks")
		mustMkdirAll(t, hooksDir)
		// Directories were just created (within 2s guard window).

		target := filepath.Join(hooksDir, "useAuth.ts")
		s1 := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
		if err := s1.checkWriteAllowed(target, "src/hooks/useAuth.ts"); err != nil {
			t.Fatalf("checkWriteAllowed failed: %v", err)
		}
		hits, _, puts, size := globalGitDirProbes.stats()
		if hits != 0 || puts != 0 || size != 0 {
			t.Fatalf("expected fresh directories within guard window not to be cached, got hits=%d puts=%d size=%d", hits, puts, size)
		}
	})

	t.Run("dangling_symlinks_never_cached", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			linkName string
			checkBit gitDirNegProbeMask
		}{
			{name: "dangling_HEAD", linkName: "HEAD", checkBit: gitDirNegNoHead},
			{name: "dangling_objects", linkName: "objects", checkBit: gitDirNegNoCommonEntries},
			{name: "dangling_commondir", linkName: "commondir", checkBit: gitDirNegNoCommonDir},
		} {
			t.Run(tc.name, func(t *testing.T) {
				globalGitDirProbes.reset()
				t.Cleanup(globalGitDirProbes.reset)

				ws := t.TempDir()
				realWS, err := filepath.EvalSymlinks(ws)
				if err != nil {
					t.Fatal(err)
				}
				srcDir := filepath.Join(realWS, "src")
				hooksDir := filepath.Join(srcDir, "hooks")
				mustMkdirAll(t, hooksDir)
				mustSymlink(t, filepath.Join(realWS, "nonexistent-target"), filepath.Join(srcDir, tc.linkName))
				ageDirs(t, hooksDir, srcDir, realWS)

				target := filepath.Join(hooksDir, "useAuth.ts")
				s := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
				if err := s.checkWriteAllowed(target, "src/hooks/useAuth.ts"); err != nil {
					t.Fatalf("checkWriteAllowed failed: %v", err)
				}

				globalGitDirProbes.mu.Lock()
				entry, exists := globalGitDirProbes.lru.getLocked(srcDir)
				globalGitDirProbes.mu.Unlock()
				if exists && entry.negMask&tc.checkBit != 0 {
					t.Fatalf("expected dangling symlink %q not to set negMask bit %v, got mask=%v", tc.linkName, tc.checkBit, entry.negMask)
				}
			})
		}
	})

	t.Run("bypasses_when_globalJobs_running_or_committedDataDisabled", func(t *testing.T) {
		globalGitDirProbes.reset()
		t.Cleanup(globalGitDirProbes.reset)

		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		srcDir := filepath.Join(realWS, "src")
		hooksDir := filepath.Join(srcDir, "hooks")
		mustMkdirAll(t, hooksDir)
		ageDirs(t, hooksDir, srcDir, realWS)

		target := filepath.Join(hooksDir, "useAuth.ts")
		// Warm cache first.
		sWarm := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
		if err := sWarm.checkWriteAllowed(target, "src/hooks/useAuth.ts"); err != nil {
			t.Fatalf("warm checkWriteAllowed failed: %v", err)
		}
		hitsBefore, missesBefore, putsBefore, _ := globalGitDirProbes.stats()

		// 1. committedDataDisabled must bypass globalGitDirProbes completely.
		sDisabled := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false, committedDataDisabled: true}
		if err := sDisabled.checkWriteAllowed(target, "src/hooks/useAuth.ts"); err != nil {
			t.Fatalf("disabled checkWriteAllowed failed: %v", err)
		}
		hitsAfterDisabled, missesAfterDisabled, putsAfterDisabled, _ := globalGitDirProbes.stats()
		if hitsAfterDisabled != hitsBefore || missesAfterDisabled != missesBefore || putsAfterDisabled != putsBefore {
			t.Fatalf("expected committedDataDisabled to bypass globalGitDirProbes, stats changed from (%d,%d,%d) to (%d,%d,%d)",
				hitsBefore, missesBefore, putsBefore, hitsAfterDisabled, missesAfterDisabled, putsAfterDisabled)
		}

		// 2. Running background job must bypass globalGitDirProbes completely.
		job, err := globalJobs.Spawn(realWS, "sleep 30", "")
		if err != nil {
			t.Fatalf("spawn background job: %v", err)
		}
		t.Cleanup(func() {
			_, _ = globalJobs.Kill(job.id)
		})
		if !globalJobs.HasRunningJobs() {
			t.Fatalf("expected globalJobs.HasRunningJobs() == true")
		}

		sRunning := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
		if err := sRunning.checkWriteAllowed(target, "src/hooks/useAuth.ts"); err != nil {
			t.Fatalf("running-jobs checkWriteAllowed failed: %v", err)
		}
		hitsAfterJob, missesAfterJob, putsAfterJob, _ := globalGitDirProbes.stats()
		if hitsAfterJob != hitsBefore || missesAfterJob != missesBefore || putsAfterJob != putsBefore {
			t.Fatalf("expected running jobs to bypass globalGitDirProbes, stats changed from (%d,%d,%d) to (%d,%d,%d)",
				hitsBefore, missesBefore, putsBefore, hitsAfterJob, missesAfterJob, putsAfterJob)
		}
	})

	t.Run("invalidation_hooks_evict_affected_entries", func(t *testing.T) {
		globalGitDirProbes.reset()
		t.Cleanup(globalGitDirProbes.reset)

		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		srcDir := filepath.Join(realWS, "src")
		hooksDir := filepath.Join(srcDir, "hooks")
		mustMkdirAll(t, hooksDir)
		ageDirs(t, hooksDir, srcDir, realWS)

		target := filepath.Join(hooksDir, "useAuth.ts")
		prime := func() *sandbox {
			s := &sandbox{root: realWS, realRoot: realWS, configuredRoot: realWS, allowShell: false}
			if err := s.checkWriteAllowed(target, "src/hooks/useAuth.ts"); err != nil {
				t.Fatalf("prime checkWriteAllowed failed: %v", err)
			}
			return s
		}

		hasCached := func(dir string) bool {
			globalGitDirProbes.mu.Lock()
			defer globalGitDirProbes.mu.Unlock()
			_, ok := globalGitDirProbes.lru.getLocked(dir)
			return ok
		}

		// invalidateCommonDirCacheForPathWithHint for HEAD evicts srcDir.
		s := prime()
		if !hasCached(srcDir) {
			t.Fatalf("expected %q cached before invalidation", srcDir)
		}
		s.invalidateCommonDirCacheForPathWithHint(filepath.Join(srcDir, "HEAD"), true)
		if hasCached(srcDir) {
			t.Fatalf("expected %q evicted after HEAD invalidation", srcDir)
		}

		// indexCommittedPathWithHint for objects/aa/bb evicts srcDir.
		s = prime()
		s.indexCommittedPathWithHint(filepath.Join(srcDir, "objects", "aa", "bb"), true)
		if hasCached(srcDir) {
			t.Fatalf("expected %q evicted after objects/aa/bb commit index", srcDir)
		}

		// invalidateCommittedData evicts workspace entries.
		s = prime()
		s.invalidateCommittedData()
		if _, _, _, size := globalGitDirProbes.stats(); size != 0 {
			t.Fatalf("expected globalGitDirProbes empty after invalidateCommittedData, got size=%d", size)
		}

		// disableCommittedData evicts workspace entries.
		s = prime()
		s.disableCommittedData()
		if _, _, _, size := globalGitDirProbes.stats(); size != 0 {
			t.Fatalf("expected globalGitDirProbes empty after disableCommittedData, got size=%d", size)
		}

		// revertAll evicts workspace entries.
		s = prime()
		if _, err := s.revertAll(); err != nil {
			t.Fatalf("revertAll failed: %v", err)
		}
		if _, _, _, size := globalGitDirProbes.stats(); size != 0 {
			t.Fatalf("expected globalGitDirProbes empty after revertAll, got size=%d", size)
		}
	})
}

