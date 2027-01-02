package safepath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestStitchBatch5WindowsSymlinkParserContainment(t *testing.T) {
	const root = `C:\Work\Repo`

	cases := []struct {
		name     string
		root     string
		target   string
		wantAbs  bool
		wantSegs []string
		wantErr  error
	}{
		{
			name:     "forward_slash_relative_split",
			root:     root,
			target:   "../../secret/file.txt",
			wantAbs:  false,
			wantSegs: []string{"..", "..", "secret", "file.txt"},
		},
		{
			name:     "mixed_slash_relative_split",
			root:     root,
			target:   `sub/..\other/file.txt`,
			wantAbs:  false,
			wantSegs: []string{"sub", "..", "other", "file.txt"},
		},
		{
			name:    "drive_relative_rejected",
			root:    root,
			target:  `C:secret.txt`,
			wantErr: ErrPathEscapesRoot,
		},
		{
			name:    "other_drive_relative_rejected",
			root:    root,
			target:  `D:outside\file.txt`,
			wantErr: ErrPathEscapesRoot,
		},
		{
			name:    "root_relative_outside_rejected",
			root:    root,
			target:  `\Windows\System32\drivers`,
			wantErr: ErrPathEscapesRoot,
		},
		{
			name:    "root_relative_forward_slash_outside_rejected",
			root:    root,
			target:  `/Windows/System32`,
			wantErr: ErrPathEscapesRoot,
		},
		{
			name:     "root_relative_inside_allowed",
			root:     root,
			target:   `\work\repo\pkg\a.go`,
			wantAbs:  true,
			wantSegs: []string{"pkg", "a.go"},
		},
		{
			name:     "mixed_case_drive_absolute_inside_allowed",
			root:     root,
			target:   `c:\WORK\repo\sub\ok.go`,
			wantAbs:  true,
			wantSegs: []string{"sub", "ok.go"},
		},
		{
			name:     "extended_length_prefix_inside_allowed",
			root:     root,
			target:   `\\?\C:\work\repo\sub\ok.go`,
			wantAbs:  true,
			wantSegs: []string{"sub", "ok.go"},
		},
		{
			name:     "nt_junction_prefix_inside_allowed",
			root:     root,
			target:   `\??\c:\Work\Repo\dir`,
			wantAbs:  true,
			wantSegs: []string{"dir"},
		},
		{
			name:    "nt_junction_prefix_outside_rejected",
			root:    root,
			target:  `\??\C:\Windows\System32`,
			wantErr: ErrPathEscapesRoot,
		},
		{
			name:    "drive_absolute_prefix_sibling_rejected",
			root:    root,
			target:  `C:\Work\Repo2\evil.go`,
			wantErr: ErrPathEscapesRoot,
		},
		{
			name:     "unc_inside_allowed",
			root:     `\\srv\share\repo`,
			target:   `\\?\UNC\SRV\SHARE\REPO\a\b.go`,
			wantAbs:  true,
			wantSegs: []string{"a", "b.go"},
		},
		{
			name:    "unc_outside_rejected",
			root:    `\\srv\share\repo`,
			target:  `\\srv\other\secret`,
			wantErr: ErrPathEscapesRoot,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isAbs, segs, err := parseSymlinkTargetWithinRoot(tc.root, tc.target, true)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("parseSymlinkTargetWithinRoot(%q, %q) err = %v, want %v", tc.root, tc.target, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if isAbs != tc.wantAbs || !slices.Equal(segs, tc.wantSegs) {
				t.Fatalf("got (abs=%v, segs=%v), want (abs=%v, segs=%v)", isAbs, segs, tc.wantAbs, tc.wantSegs)
			}
		})
	}
}

func TestStitchBatch5CrossPlatformRootTypedErrors(t *testing.T) {
	base := t.TempDir()
	wsDir := filepath.Join(base, "ws")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(wsDir, "sub"), outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(realWS, "file.txt")
	if err := os.WriteFile(regFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	// Parent component is a regular file (not a directory): must wrap a typed *os.PathError.
	if _, err := root.Lstat(filepath.Join(regFile, "child")); err == nil {
		t.Fatal("expected error statting through file parent")
	} else {
		var pe *os.PathError
		if !errors.As(err, &pe) {
			t.Fatalf("expected *os.PathError for non-dir parent, got %T: %v", err, err)
		}
	}

	// Removing a directory must return an error wrapping *os.PathError.
	if err := root.RemoveFile(filepath.Join(realWS, "sub")); err == nil {
		t.Fatal("expected error removing directory via RemoveFile")
	} else {
		var pe *os.PathError
		if !errors.As(err, &pe) {
			t.Fatalf("expected *os.PathError removing directory, got %T: %v", err, err)
		}
	}

	// Symlink parent check (skipped only if symlink creation is unsupported).
	parentLink := filepath.Join(realWS, "link_dir")
	if err := os.Symlink(outsideDir, parentLink); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if _, err := root.Lstat(filepath.Join(parentLink, "child")); err == nil {
		t.Fatal("expected error statting through symlink parent")
	} else {
		var pe *os.PathError
		if !errors.As(err, &pe) {
			t.Fatalf("expected *os.PathError for symlink parent, got %T: %v", err, err)
		}
	}
}

func TestStitchBatch5CanonicalDirCacheEvictionAndIndexedInvalidate(t *testing.T) {
	cache := &CanonicalDirCache{maxSize: 4}
	entries := []dirCacheEntry{
		{logical: "/ws/a", canonical: "/ws/a"},
		{logical: "/ws/b", canonical: "/ws/b"},
		{logical: "/ws/c", canonical: "/ws/c"},
		{logical: "/ws/d", canonical: "/ws/d"},
	}
	cache.putBatch(entries)
	if cache.Len() != 4 {
		t.Fatalf("len = %d, want 4", cache.Len())
	}
	// Inserting a 5th entry must evict only 1 entry (not cliff-wipe all 4).
	cache.putBatch([]dirCacheEntry{{logical: "/ws/e", canonical: "/ws/e"}})
	if cache.Len() != 4 {
		t.Fatalf("expected non-cliff eviction keeping 4 entries, got %d", cache.Len())
	}
	if _, _, _, ok := cache.lookupDeepestAncestor("/ws/e"); !ok {
		t.Fatal("expected newly inserted /ws/e to be present")
	}
	if _, _, _, ok := cache.lookupDeepestAncestor("/ws/d"); !ok {
		t.Fatal("expected recent entry /ws/d to survive single-entry eviction")
	}

	// Subtree & canonical invalidation must remove nested and symlink-aliased entries while preserving siblings.
	c2 := &CanonicalDirCache{maxSize: 32}
	c2.putBatch([]dirCacheEntry{
		{logical: "/ws/pkg/a", canonical: "/ws/pkg/a"},
		{logical: "/ws/pkg/a/sub", canonical: "/ws/pkg/a/sub"},
		{logical: "/ws/link_to_a", canonical: "/ws/pkg/a"},
		{logical: "/ws/other", canonical: "/ws/other"},
	})
	c2.Invalidate("/ws/unrelated/file.go")
	if c2.Len() != 4 {
		t.Fatalf("unrelated invalidate changed len to %d, want 4", c2.Len())
	}
	c2.Invalidate("/ws/pkg/a")
	if c2.Len() != 1 {
		t.Fatalf("after invalidating /ws/pkg/a, len = %d, want 1 (/ws/other only)", c2.Len())
	}
	if _, _, _, ok := c2.lookupDeepestAncestor("/ws/other"); !ok {
		t.Fatal("expected /ws/other to survive /ws/pkg/a invalidation")
	}
}
