package safepath

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveCanonicalPathExistingAndNonExistentSuffixes(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(base): %v", err)
	}

	subDir := filepath.Join(base, "real", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	existingFile := filepath.Join(subDir, "file.txt")
	if err := os.WriteFile(existingFile, []byte("ok"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	dirLink := filepath.Join(base, "dirlink")
	if err := os.Symlink(subDir, dirLink); err != nil {
		t.Fatalf("Symlink dirlink: %v", err)
	}

	cases := []struct {
		name   string
		target string
		want   string
	}{
		{
			name:   "existing file",
			target: existingFile,
			want:   filepath.Join(realBase, "real", "sub", "file.txt"),
		},
		{
			name:   "existing file through symlinked dir",
			target: filepath.Join(dirLink, "file.txt"),
			want:   filepath.Join(realBase, "real", "sub", "file.txt"),
		},
		{
			name:   "single non-existent file",
			target: filepath.Join(subDir, "new.txt"),
			want:   filepath.Join(realBase, "real", "sub", "new.txt"),
		},
		{
			name:   "multi-level non-existent suffix",
			target: filepath.Join(subDir, "a", "b", "c.txt"),
			want:   filepath.Join(realBase, "real", "sub", "a", "b", "c.txt"),
		},
		{
			name:   "non-existent suffix under symlinked dir",
			target: filepath.Join(dirLink, "nested", "future.go"),
			want:   filepath.Join(realBase, "real", "sub", "nested", "future.go"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveCanonicalPath(tc.target)
			if err != nil {
				t.Fatalf("ResolveCanonicalPath(%q) unexpected error: %v", tc.target, err)
			}
			if got != tc.want {
				t.Fatalf("ResolveCanonicalPath(%q) = %q, want %q", tc.target, got, tc.want)
			}
		})
	}
}

func TestResolveCanonicalPathDanglingAndRelativeSymlinkParents(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(base): %v", err)
	}

	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	deepDir := filepath.Join(ws, "a", "b")
	for _, d := range []string{ws, outside, deepDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", d, err)
		}
	}

	// Absolute dangling symlink.
	absDanglingTarget := filepath.Join(outside, "future.txt")
	absDangling := filepath.Join(ws, "dangling_abs")
	if err := os.Symlink(absDanglingTarget, absDangling); err != nil {
		t.Fatalf("Symlink dangling_abs: %v", err)
	}

	// Relative dangling symlink directly inside ws.
	relDangling := filepath.Join(ws, "dangling_rel")
	if err := os.Symlink(filepath.Join("..", "outside", "rel_future.txt"), relDangling); err != nil {
		t.Fatalf("Symlink dangling_rel: %v", err)
	}

	// Symlinked directory inside ws/a/b pointing back to ws (../..).
	// Traversing ws/a/b/rootlink/dangling_rel must canonicalize the parent of
	// dangling_rel to realBase/ws before joining "../outside/rel_future.txt".
	rootLink := filepath.Join(deepDir, "rootlink")
	if err := os.Symlink(filepath.Join("..", ".."), rootLink); err != nil {
		t.Fatalf("Symlink rootlink: %v", err)
	}

	cases := []struct {
		name   string
		target string
		want   string
	}{
		{
			name:   "absolute dangling symlink",
			target: absDangling,
			want:   filepath.Join(realBase, "outside", "future.txt"),
		},
		{
			name:   "absolute dangling symlink with trailing suffix",
			target: filepath.Join(absDangling, "sub", "leaf.txt"),
			want:   filepath.Join(realBase, "outside", "future.txt", "sub", "leaf.txt"),
		},
		{
			name:   "relative dangling symlink",
			target: relDangling,
			want:   filepath.Join(realBase, "outside", "rel_future.txt"),
		},
		{
			name:   "relative dangling symlink through symlinked parent dir",
			target: filepath.Join(rootLink, "dangling_rel"),
			want:   filepath.Join(realBase, "outside", "rel_future.txt"),
		},
		{
			name:   "relative dangling symlink through symlinked parent dir with suffix",
			target: filepath.Join(rootLink, "dangling_rel", "child.txt"),
			want:   filepath.Join(realBase, "outside", "rel_future.txt", "child.txt"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveCanonicalPath(tc.target)
			if err != nil {
				t.Fatalf("ResolveCanonicalPath(%q) unexpected error: %v", tc.target, err)
			}
			if got != tc.want {
				t.Fatalf("ResolveCanonicalPath(%q) = %q, want %q", tc.target, got, tc.want)
			}
		})
	}
}

func TestResolveCanonicalPathSymlinkLoops(t *testing.T) {
	base := t.TempDir()

	// Direct 2-node symlink loop.
	loop1 := filepath.Join(base, "loop1")
	loop2 := filepath.Join(base, "loop2")
	if err := os.Symlink(loop2, loop1); err != nil {
		t.Fatalf("Symlink loop1: %v", err)
	}
	if err := os.Symlink(loop1, loop2); err != nil {
		t.Fatalf("Symlink loop2: %v", err)
	}

	// Dangling symlink cycle with non-existent child components.
	dloop1 := filepath.Join(base, "dloop1")
	dloop2 := filepath.Join(base, "dloop2")
	if err := os.Symlink(filepath.Join(dloop2, "x"), dloop1); err != nil {
		t.Fatalf("Symlink dloop1: %v", err)
	}
	if err := os.Symlink(filepath.Join(dloop1, "y"), dloop2); err != nil {
		t.Fatalf("Symlink dloop2: %v", err)
	}

	cases := []struct {
		name   string
		target string
	}{
		{"direct symlink loop", loop1},
		{"nested path through symlink loop", filepath.Join(loop1, "sub", "file.txt")},
		{"dangling symlink cycle", dloop1},
		{"dangling symlink cycle with suffix", filepath.Join(dloop1, "sub", "file.txt")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveCanonicalPath(tc.target)
			if err == nil {
				t.Fatalf("ResolveCanonicalPath(%q) expected error, got %q", tc.target, got)
			}
		})
	}
}

func TestResolveCanonicalPathHopLimits(t *testing.T) {
	// Build a chain of N dangling symlinks pointing to a non-existent final target
	// so each hop is resolved iteratively by ResolveCanonicalPath rather than
	// succeeding immediately in filepath.EvalSymlinks.
	makeDanglingChain := func(t *testing.T, count int) (startPath, wantTarget string) {
		t.Helper()
		dir := t.TempDir()
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatalf("EvalSymlinks(dir): %v", err)
		}
		finalName := "nonexistent_final_target.txt"
		for i := count - 1; i >= 0; i-- {
			linkPath := filepath.Join(dir, fmt.Sprintf("link_%02d", i))
			var next string
			if i == count-1 {
				next = finalName
			} else {
				next = fmt.Sprintf("link_%02d", i+1)
			}
			if err := os.Symlink(next, linkPath); err != nil {
				t.Fatalf("Symlink(%q -> %q): %v", linkPath, next, err)
			}
		}
		return filepath.Join(dir, "link_00"), filepath.Join(realDir, finalName)
	}

	t.Run("at maxSymlinkHops succeeds", func(t *testing.T) {
		start, want := makeDanglingChain(t, maxSymlinkHops)
		got, err := ResolveCanonicalPath(start)
		if err != nil {
			t.Fatalf("ResolveCanonicalPath at %d hops unexpected error: %v", maxSymlinkHops, err)
		}
		if got != want {
			t.Fatalf("ResolveCanonicalPath at %d hops = %q, want %q", maxSymlinkHops, got, want)
		}
	})

	t.Run("exceeding maxSymlinkHops fails", func(t *testing.T) {
		start, _ := makeDanglingChain(t, maxSymlinkHops+1)
		got, err := ResolveCanonicalPath(start)
		if err == nil {
			t.Fatalf("ResolveCanonicalPath at %d hops expected error, got %q", maxSymlinkHops+1, got)
		}
		if !strings.Contains(err.Error(), "too many levels of symbolic links") {
			t.Fatalf("expected hop limit error message, got: %v", err)
		}
	})
}

func TestRelWithinRootAndIsWithinRoot(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "workspace", "project")

	cases := []struct {
		name    string
		root    string
		target  string
		wantRel string
		wantOK  bool
	}{
		{
			name:    "equal root and target",
			root:    root,
			target:  root,
			wantRel: ".",
			wantOK:  true,
		},
		{
			name:    "direct child file",
			root:    root,
			target:  filepath.Join(root, "main.go"),
			wantRel: "main.go",
			wantOK:  true,
		},
		{
			name:    "nested child file",
			root:    root,
			target:  filepath.Join(root, "internal", "safepath", "file.go"),
			wantRel: filepath.Join("internal", "safepath", "file.go"),
			wantOK:  true,
		},
		{
			name:    "double-dot prefixed filename inside root",
			root:    root,
			target:  filepath.Join(root, "..env.local"),
			wantRel: "..env.local",
			wantOK:  true,
		},
		{
			name:    "nested double-dot prefixed filename inside root",
			root:    root,
			target:  filepath.Join(root, "config", "..secret"),
			wantRel: filepath.Join("config", "..secret"),
			wantOK:  true,
		},
		{
			name:    "direct parent escape",
			root:    root,
			target:  filepath.Dir(root),
			wantRel: "",
			wantOK:  false,
		},
		{
			name:    "sibling directory escape",
			root:    root,
			target:  filepath.Join(filepath.Dir(root), "other", "file.txt"),
			wantRel: "",
			wantOK:  false,
		},
		{
			name:    "prefix collision sibling directory",
			root:    root,
			target:  root + "2",
			wantRel: "",
			wantOK:  false,
		},
		{
			name:    "prefix collision sibling file",
			root:    root,
			target:  filepath.Join(root+"-extra", "a.txt"),
			wantRel: "",
			wantOK:  false,
		},
		{
			name:    "relative root with absolute target fails closed",
			root:    "relative/root",
			target:  root,
			wantRel: "",
			wantOK:  false,
		},
		{
			name:    "absolute root with relative target fails closed",
			root:    root,
			target:  "relative/target",
			wantRel: "",
			wantOK:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotRel, gotOK := RelWithinRoot(tc.root, tc.target)
			if gotOK != tc.wantOK || gotRel != tc.wantRel {
				t.Fatalf("RelWithinRoot(%q, %q) = (%q, %v), want (%q, %v)",
					tc.root, tc.target, gotRel, gotOK, tc.wantRel, tc.wantOK)
			}
			if gotWithin := IsWithinRoot(tc.root, tc.target); gotWithin != tc.wantOK {
				t.Fatalf("IsWithinRoot(%q, %q) = %v, want %v",
					tc.root, tc.target, gotWithin, tc.wantOK)
			}
		})
	}
}

func TestResolveCanonicalPathWithCacheMatchesUncached(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(base): %v", err)
	}

	ws := filepath.Join(realBase, "ws")
	outside := filepath.Join(realBase, "outside")
	nested := filepath.Join(ws, "a", "b", "c")
	for _, d := range []string{ws, outside, nested} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", d, err)
		}
	}

	file1 := filepath.Join(nested, "f1.txt")
	file2 := filepath.Join(nested, "f2.txt")
	outsideFile := filepath.Join(outside, "secret.txt")
	for _, f := range []string{file1, file2, outsideFile} {
		if err := os.WriteFile(f, []byte("ok"), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", f, err)
		}
	}

	inRootDirLink := filepath.Join(ws, "dirlink")
	if err := os.Symlink(nested, inRootDirLink); err != nil {
		t.Fatalf("Symlink dirlink: %v", err)
	}
	inRootFileLink := filepath.Join(nested, "filelink.txt")
	if err := os.Symlink(file1, inRootFileLink); err != nil {
		t.Fatalf("Symlink filelink: %v", err)
	}
	escapeDirLink := filepath.Join(ws, "a", "escape_dir")
	if err := os.Symlink(outside, escapeDirLink); err != nil {
		t.Fatalf("Symlink escape_dir: %v", err)
	}
	escapeFileLink := filepath.Join(nested, "escape_file")
	if err := os.Symlink(outsideFile, escapeFileLink); err != nil {
		t.Fatalf("Symlink escape_file: %v", err)
	}
	danglingEscape := filepath.Join(nested, "dangling_escape")
	if err := os.Symlink(filepath.Join("..", "..", "..", "..", "outside", "future.txt"), danglingEscape); err != nil {
		t.Fatalf("Symlink dangling_escape: %v", err)
	}
	danglingInRoot := filepath.Join(nested, "dangling_inroot")
	if err := os.Symlink("missing_leaf.txt", danglingInRoot); err != nil {
		t.Fatalf("Symlink dangling_inroot: %v", err)
	}
	loop1 := filepath.Join(nested, "loop1")
	loop2 := filepath.Join(nested, "loop2")
	if err := os.Symlink(loop2, loop1); err != nil {
		t.Fatalf("Symlink loop1: %v", err)
	}
	if err := os.Symlink(loop1, loop2); err != nil {
		t.Fatalf("Symlink loop2: %v", err)
	}

	var cache CanonicalDirCache

	targets := []struct {
		name    string
		target  string
		wantErr bool
	}{
		{"nested file cold", file1, false},
		{"nested file warm", file2, false},
		{"nested dir itself", nested, false},
		{"in-root file symlink", inRootFileLink, false},
		{"in-root dir symlink child 1", filepath.Join(inRootDirLink, "f1.txt"), false},
		{"in-root dir symlink child 2", filepath.Join(inRootDirLink, "f2.txt"), false},
		{"in-root dir symlink leaf", inRootDirLink, false},
		{"missing single leaf", filepath.Join(nested, "does_not_exist.txt"), false},
		{"missing multi-level suffix", filepath.Join(nested, "x", "y", "z.txt"), false},
		{"missing suffix under dir symlink", filepath.Join(inRootDirLink, "newdir", "new.txt"), false},
		{"escaping dir symlink child", filepath.Join(escapeDirLink, "secret.txt"), false},
		{"escaping file symlink", escapeFileLink, false},
		{"dangling escaping symlink", danglingEscape, false},
		{"dangling escaping symlink with suffix", filepath.Join(danglingEscape, "sub", "leaf.txt"), false},
		{"dangling in-root symlink", danglingInRoot, false},
		{"direct outside path", outsideFile, false},
		{"symlink loop", loop1, true},
		{"symlink loop with suffix", filepath.Join(loop1, "sub", "file.txt"), true},
		{"not a dir through regular file", filepath.Join(file1, "child.txt"), true},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			want, wantErr := ResolveCanonicalPath(tc.target)
			got, gotErr := ResolveCanonicalPathWithCache(ws, tc.target, &cache)
			if tc.wantErr {
				if wantErr == nil || gotErr == nil {
					t.Fatalf("expected errors for %q: uncached=(%q, %v), cached=(%q, %v)", tc.target, want, wantErr, got, gotErr)
				}
				return
			}
			if wantErr != nil {
				t.Fatalf("uncached ResolveCanonicalPath(%q) unexpected error: %v", tc.target, wantErr)
			}
			if gotErr != nil {
				t.Fatalf("cached ResolveCanonicalPathWithCache(%q) unexpected error: %v", tc.target, gotErr)
			}
			if got != want {
				t.Fatalf("ResolveCanonicalPathWithCache(%q) = %q, want %q", tc.target, got, want)
			}
		})
	}

	// Verify no outside-root or non-existent paths were cached.
	cache.mu.RLock()
	for k, v := range cache.entries {
		if !IsWithinRoot(ws, v) {
			t.Errorf("cached value %q (for key %q) is outside root %q", v, k, ws)
		}
		if strings.Contains(k, "does_not_exist") || strings.Contains(k, "newdir") || strings.Contains(k, "outside") {
			t.Errorf("unexpected non-existent or outside key cached: %q -> %q", k, v)
		}
	}
	cache.mu.RUnlock()
}

func TestCanonicalDirCacheBoundsInvalidationAndDisable(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	subA := filepath.Join(realBase, "a")
	subB := filepath.Join(realBase, "b")
	subC := filepath.Join(realBase, "c")
	subD := filepath.Join(realBase, "d")
	for _, d := range []string{subA, subB, subC, subD} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
	}

	// Test bounded size reset on overflow.
	cache := CanonicalDirCache{maxSize: 2}
	for _, d := range []string{subA, subB, subC, subD} {
		if _, err := ResolveCanonicalPathWithCache(realBase, filepath.Join(d, "f.txt"), &cache); err != nil {
			t.Fatalf("ResolveCanonicalPathWithCache(%q): %v", d, err)
		}
		if cache.Len() > 2 {
			t.Fatalf("cache.Len() = %d, exceeds maxSize 2", cache.Len())
		}
	}

	// Test Invalidate removes both logical key and canonical value matches.
	linkToA := filepath.Join(realBase, "link_a")
	if err := os.Symlink(subA, linkToA); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	var c2 CanonicalDirCache
	if _, err := ResolveCanonicalPathWithCache(realBase, filepath.Join(linkToA, "x.txt"), &c2); err != nil {
		t.Fatalf("ResolveCanonicalPathWithCache: %v", err)
	}
	if c2.Len() == 0 {
		t.Fatal("expected cache to be populated")
	}
	c2.Invalidate(subA)
	c2.mu.RLock()
	_, hasLink := c2.entries[linkToA]
	_, hasSubA := c2.entries[subA]
	c2.mu.RUnlock()
	if hasLink || hasSubA {
		t.Fatalf("expected Invalidate(subA) to evict both link_a and subA, got hasLink=%v hasSubA=%v", hasLink, hasSubA)
	}

	// Test Clear does not disable, and Disable is permanent even after Clear.
	c2.Clear()
	if c2.Len() != 0 || c2.IsDisabled() {
		t.Fatalf("after Clear: len=%d disabled=%v, want 0 false", c2.Len(), c2.IsDisabled())
	}
	c2.Disable()
	if !c2.IsDisabled() {
		t.Fatal("expected IsDisabled() == true after Disable()")
	}
	c2.Clear()
	if !c2.IsDisabled() {
		t.Fatal("expected IsDisabled() to remain true after Clear()")
	}
	if _, err := ResolveCanonicalPathWithCache(realBase, filepath.Join(subA, "x.txt"), &c2); err != nil {
		t.Fatalf("ResolveCanonicalPathWithCache when disabled: %v", err)
	}
	if c2.Len() != 0 {
		t.Fatalf("expected disabled cache to remain empty, got len=%d", c2.Len())
	}
}
