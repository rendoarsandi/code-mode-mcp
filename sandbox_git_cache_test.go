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
		if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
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

		if err := os.MkdirAll(filepath.Join(ws, "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "refs", "heads"), 0755); err != nil {
			t.Fatal(err)
		}
		cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n", outside)
		if err := os.WriteFile(filepath.Join(ws, "config"), []byte(cfg), 0644); err != nil {
			t.Fatal(err)
		}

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
		if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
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
		if err := os.MkdirAll(filepath.Join(commonDir, "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(commonDir, "refs", "heads"), 0755); err != nil {
			t.Fatal(err)
		}
		cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n", outside)
		if err := os.WriteFile(filepath.Join(commonDir, "config"), []byte(cfg), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "commondir"), []byte("common-git\n"), 0644); err != nil {
			t.Fatal(err)
		}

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
					if err := os.Symlink(filepath.Join(ws, "head-target"), filepath.Join(ws, "HEAD")); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Join(ws, "objects"), 0755); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Join(ws, "refs", "heads"), 0755); err != nil {
						t.Fatal(err)
					}
					cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n", outside)
					if err := os.WriteFile(filepath.Join(ws, "config"), []byte(cfg), 0644); err != nil {
						t.Fatal(err)
					}
				},
				mutate: func(t *testing.T, ws, _ string) {
					if err := os.WriteFile(filepath.Join(ws, "head-target"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "dangling_objects_symlink",
				setup: func(t *testing.T, ws, outside string) {
					headPath := filepath.Join(ws, "HEAD")
					if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0644); err != nil {
						t.Fatal(err)
					}
					ageFile(t, headPath)
					if err := os.Symlink(filepath.Join(ws, "objects-target"), filepath.Join(ws, "objects")); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Join(ws, "refs", "heads"), 0755); err != nil {
						t.Fatal(err)
					}
					cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n", outside)
					if err := os.WriteFile(filepath.Join(ws, "config"), []byte(cfg), 0644); err != nil {
						t.Fatal(err)
					}
				},
				mutate: func(t *testing.T, ws, _ string) {
					if err := os.MkdirAll(filepath.Join(ws, "objects-target"), 0755); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "dangling_commondir_symlink",
				setup: func(t *testing.T, ws, outside string) {
					headPath := filepath.Join(ws, "HEAD")
					if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0644); err != nil {
						t.Fatal(err)
					}
					ageFile(t, headPath)
					if err := os.Symlink(filepath.Join(ws, "commondir-target"), filepath.Join(ws, "commondir")); err != nil {
						t.Fatal(err)
					}
					commonDir := filepath.Join(ws, "common-git")
					if err := os.MkdirAll(filepath.Join(commonDir, "objects"), 0755); err != nil {
						t.Fatal(err)
					}
					cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = %s\n", outside)
					if err := os.WriteFile(filepath.Join(commonDir, "config"), []byte(cfg), 0644); err != nil {
						t.Fatal(err)
					}
				},
				mutate: func(t *testing.T, ws, _ string) {
					if err := os.WriteFile(filepath.Join(ws, "commondir-target"), []byte("common-git\n"), 0644); err != nil {
						t.Fatal(err)
					}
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
		if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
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
		if err := os.MkdirAll(filepath.Join(ws, "HEAD"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ws, "missing-commondir"), filepath.Join(ws, "commondir")); err != nil {
			t.Fatal(err)
		}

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
					if err := os.MkdirAll(filepath.Join(ws, "objects"), 0755); err != nil {
						t.Fatal(err)
					}
					ageFile(t, filepath.Join(ws, "objects"))
				},
			},
			{
				name: "commondir_file_present",
				setup: func(t *testing.T, ws string) {
					cdPath := filepath.Join(ws, "commondir")
					if err := os.WriteFile(cdPath, []byte("common-git\n"), 0644); err != nil {
						t.Fatal(err)
					}
					ageFile(t, cdPath)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ws := t.TempDir()
				headPath := filepath.Join(ws, "HEAD")
				if err := os.WriteFile(headPath, []byte("ref: refs/heads/main\n"), 0644); err != nil {
					t.Fatal(err)
				}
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
