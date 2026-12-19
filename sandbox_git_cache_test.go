package main

import (
	"context"
	"fmt"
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
