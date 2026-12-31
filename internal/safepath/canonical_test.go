package safepath

import (
	"errors"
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
		{
			name:    "filesystem root equal to itself",
			root:    string(filepath.Separator),
			target:  string(filepath.Separator),
			wantRel: ".",
			wantOK:  true,
		},
		{
			name:    "filesystem root with direct child",
			root:    string(filepath.Separator),
			target:  filepath.Join(string(filepath.Separator), "workspace"),
			wantRel: "workspace",
			wantOK:  true,
		},
		{
			name:    "filesystem root with nested child",
			root:    string(filepath.Separator),
			target:  filepath.Join(string(filepath.Separator), "workspace", "project", "main.go"),
			wantRel: filepath.Join("workspace", "project", "main.go"),
			wantOK:  true,
		},
		{
			name:    "filesystem root with double-dot prefixed filename",
			root:    string(filepath.Separator),
			target:  filepath.Join(string(filepath.Separator), "..env.local"),
			wantRel: "..env.local",
			wantOK:  true,
		},
		{
			name:    "root with trailing slash",
			root:    root + string(filepath.Separator),
			target:  filepath.Join(root, "sub", "file.go"),
			wantRel: filepath.Join("sub", "file.go"),
			wantOK:  true,
		},
		{
			name:    "target with trailing slash",
			root:    root,
			target:  filepath.Join(root, "sub") + string(filepath.Separator),
			wantRel: "sub",
			wantOK:  true,
		},
		{
			name:    "unclean target staying inside root",
			root:    root,
			target:  root + string(filepath.Separator) + "a" + string(filepath.Separator) + ".." + string(filepath.Separator) + "b" + string(filepath.Separator) + "." + string(filepath.Separator) + "c.go",
			wantRel: filepath.Join("b", "c.go"),
			wantOK:  true,
		},
		{
			name:    "unclean target escaping root via dot-dot",
			root:    root,
			target:  root + string(filepath.Separator) + ".." + string(filepath.Separator) + "project2" + string(filepath.Separator) + "x.go",
			wantRel: "",
			wantOK:  false,
		},
		{
			name:    "unclean target with repeated slashes",
			root:    root,
			target:  root + string(filepath.Separator) + string(filepath.Separator) + "a" + string(filepath.Separator) + string(filepath.Separator) + "b.go",
			wantRel: filepath.Join("a", "b.go"),
			wantOK:  true,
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
	dotDotFile := filepath.Join(nested, "..env.local")
	outsideFile := filepath.Join(outside, "secret.txt")
	for _, f := range []string{file1, file2, dotDotFile, outsideFile} {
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
		{"double-dot prefixed filename", dotDotFile, false},
		{"unclean target with trailing slash", nested + string(filepath.Separator), false},
		{"unclean target with repeated slashes and dot segments", ws + "//a/./b//c/f1.txt", false},
		{"unclean target with dot-dot staying inside", nested + string(filepath.Separator) + ".." + string(filepath.Separator) + "c" + string(filepath.Separator) + "f2.txt", false},
		{"unclean target escaping via symlink", ws + string(filepath.Separator) + "a" + string(filepath.Separator) + "." + string(filepath.Separator) + "escape_dir" + string(filepath.Separator) + "secret.txt", false},
		{"filesystem root target", string(filepath.Separator), false},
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

func TestCleanPathHelpers(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("POSIX clean-path helper tests require '/' separator")
	}

	cleanCases := []struct {
		path string
		want bool
	}{
		{"/", true},
		{"/a", true},
		{"/workspace/project/main.go", true},
		{"/workspace/..env.local", true},
		{"/workspace/.git/HEAD", true},
		{"/workspace/...", true},
		{"", false},
		{"relative/path", false},
		{"//", false},
		{"/a/", false},
		{"/a//b", false},
		{"/.", false},
		{"/..", false},
		{"/a/./b", false},
		{"/a/../b", false},
		{"/a/.", false},
		{"/a/..", false},
	}
	for _, tc := range cleanCases {
		if got := IsCleanAbsPath(tc.path); got != tc.want {
			t.Errorf("IsCleanAbsPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
		if tc.want && (!filepath.IsAbs(tc.path) || filepath.Clean(tc.path) != tc.path) {
			t.Errorf("IsCleanAbsPath(%q) returned true, but filepath.Clean = %q", tc.path, filepath.Clean(tc.path))
		}
	}

	relCases := []struct {
		path string
		want bool
	}{
		{"a", true},
		{"a/b/c.go", true},
		{"..env.local", true},
		{".git/HEAD", true},
		{"...", true},
		{"a/..env.local/.git/...", true},
		{"", false},
		{".", false},
		{"..", false},
		{"/", false},
		{"//", false},
		{"/a", false},
		{"/a/b", false},
		{"a/", false},
		{"a/b/", false},
		{"a//b", false},
		{"./a", false},
		{"../a", false},
		{"a/./b", false},
		{"a/../b", false},
		{"a/.", false},
		{"a/..", false},
	}
	for _, tc := range relCases {
		if got := IsCleanRelPath(tc.path); got != tc.want {
			t.Errorf("IsCleanRelPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
		if tc.want && (filepath.IsAbs(tc.path) || filepath.Clean(tc.path) != tc.path) {
			t.Errorf("IsCleanRelPath(%q) returned true, but filepath.Clean = %q", tc.path, filepath.Clean(tc.path))
		}
	}

	if allocs := testing.AllocsPerRun(100, func() {
		_ = IsCleanAbsPath("/workspace/project/main.go")
		_ = IsCleanRelPath("internal/safepath/canonical.go")
	}); allocs != 0 {
		t.Errorf("IsCleanAbsPath/IsCleanRelPath allocated %.1f times/op, want 0", allocs)
	}

	splitCases := []struct {
		path       string
		wantParent string
		wantLeaf   string
		wantOK     bool
	}{
		{"/a", "/", "a", true},
		{"/a/b/c.txt", "/a/b", "c.txt", true},
		{"/workspace/..env.local", "/workspace", "..env.local", true},
		{"/", "", "", false},
		{"", "", "", false},
		{"/a/", "", "", false},
		{"relative/path", "", "", false},
	}
	for _, tc := range splitCases {
		parent, leaf, ok := splitCleanAbs(tc.path)
		if ok != tc.wantOK || parent != tc.wantParent || leaf != tc.wantLeaf {
			t.Errorf("splitCleanAbs(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.path, parent, leaf, ok, tc.wantParent, tc.wantLeaf, tc.wantOK)
		}
	}

	joinCases := []struct {
		dir   string
		child string
	}{
		{"/", "a"},
		{"/", "..env.local"},
		{"/workspace/project", "main.go"},
		{"/workspace/project", "..env.local"},
		{"/workspace/project/", "main.go"},
		{"/workspace/project", "."},
		{"/workspace/project", ".."},
		{"/workspace/project", "sub/file.go"},
		{"/workspace/project", ""},
		{"relative", "child"},
	}
	for _, tc := range joinCases {
		got := joinCleanChild(tc.dir, tc.child)
		want := filepath.Join(tc.dir, tc.child)
		if got != want {
			t.Errorf("joinCleanChild(%q, %q) = %q, want %q", tc.dir, tc.child, got, want)
		}
	}
}

func TestCanonicalDirCacheSeedRootFastPathAndSymlinkSafety(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(base): %v", err)
	}

	ws := filepath.Join(realBase, "ws")
	outside := filepath.Join(realBase, "outside")
	subDir := filepath.Join(ws, "sub")
	otherDir := filepath.Join(ws, "other")
	for _, d := range []string{ws, outside, subDir, otherDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", d, err)
		}
	}

	rootFile := filepath.Join(ws, "sample.txt")
	subFile := filepath.Join(subDir, "nested.txt")
	otherFile := filepath.Join(otherDir, "sibling.txt")
	outsideFile := filepath.Join(outside, "secret.txt")
	for _, f := range []string{rootFile, subFile, otherFile, outsideFile} {
		if err := os.WriteFile(f, []byte("ok\n"), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", f, err)
		}
	}

	leafEscapeLink := filepath.Join(ws, "escape_leaf")
	if err := os.Symlink(outsideFile, leafEscapeLink); err != nil {
		t.Fatalf("Symlink escape_leaf: %v", err)
	}
	danglingEscapeLink := filepath.Join(ws, "dangling_escape")
	if err := os.Symlink(filepath.Join("..", "outside", "future.txt"), danglingEscapeLink); err != nil {
		t.Fatalf("Symlink dangling_escape: %v", err)
	}
	loop1 := filepath.Join(ws, "loop1")
	loop2 := filepath.Join(ws, "loop2")
	if err := os.Symlink(loop2, loop1); err != nil {
		t.Fatalf("Symlink loop1: %v", err)
	}
	if err := os.Symlink(loop1, loop2); err != nil {
		t.Fatalf("Symlink loop2: %v", err)
	}

	var cache CanonicalDirCache
	cache.SeedRoot(ws)
	if got := cache.SeededRoot(); got != ws {
		t.Fatalf("SeededRoot() = %q, want %q", got, ws)
	}
	if cache.entries != nil || cache.Len() != 0 {
		t.Fatalf("expected nil backing map after SeedRoot, got len=%d nil=%v", cache.Len(), cache.entries == nil)
	}

	// Root-level regular file and missing file must resolve without allocating entries map.
	for _, target := range []string{rootFile, filepath.Join(ws, "missing.txt")} {
		want, err := ResolveCanonicalPath(target)
		if err != nil {
			t.Fatalf("ResolveCanonicalPath(%q): %v", target, err)
		}
		got, err := ResolveCanonicalPathWithCache(ws, target, &cache)
		if err != nil {
			t.Fatalf("ResolveCanonicalPathWithCache(%q): %v", target, err)
		}
		if got != want {
			t.Fatalf("ResolveCanonicalPathWithCache(%q) = %q, want %q", target, got, want)
		}
		if cache.entries != nil || cache.Len() != 0 {
			t.Fatalf("root-level lookup %q allocated backing map (len=%d)", target, cache.Len())
		}
	}

	// Root-level leaf symlink and dangling symlink must still resolve to their outside targets
	// (so callers reject them as escapes) without allocating the backing map.
	for _, target := range []string{leafEscapeLink, danglingEscapeLink} {
		want, err := ResolveCanonicalPath(target)
		if err != nil {
			t.Fatalf("ResolveCanonicalPath(%q): %v", target, err)
		}
		got, err := ResolveCanonicalPathWithCache(ws, target, &cache)
		if err != nil {
			t.Fatalf("ResolveCanonicalPathWithCache(%q): %v", target, err)
		}
		if got != want {
			t.Fatalf("ResolveCanonicalPathWithCache(%q) = %q, want %q", target, got, want)
		}
		if IsWithinRoot(ws, got) {
			t.Fatalf("expected %q to resolve outside %q, got %q", target, ws, got)
		}
		if cache.entries != nil || cache.Len() != 0 {
			t.Fatalf("root-level symlink %q allocated backing map (len=%d)", target, cache.Len())
		}
	}

	// Root-level symlink loop must still fail closed.
	if got, err := ResolveCanonicalPathWithCache(ws, loop1, &cache); err == nil {
		t.Fatalf("expected symlink loop error for %q, got %q", loop1, got)
	}
	if cache.entries != nil || cache.Len() != 0 {
		t.Fatalf("root-level symlink loop allocated backing map (len=%d)", cache.Len())
	}

	// Nested file lookup uses seededRoot to walk sub and populates entries,
	// and a subsequent sibling lookup still hits seededRoot cleanly.
	for _, target := range []string{subFile, otherFile} {
		want, err := ResolveCanonicalPath(target)
		if err != nil {
			t.Fatalf("ResolveCanonicalPath(%q): %v", target, err)
		}
		got, err := ResolveCanonicalPathWithCache(ws, target, &cache)
		if err != nil {
			t.Fatalf("ResolveCanonicalPathWithCache(%q): %v", target, err)
		}
		if got != want {
			t.Fatalf("ResolveCanonicalPathWithCache(%q) = %q, want %q", target, got, want)
		}
	}
	if cache.Len() < 2 {
		t.Fatalf("expected nested lookups to populate backing map, got len=%d", cache.Len())
	}
}

func TestCanonicalDirCacheSeedRootResetOnClearDisableInvalidate(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(base): %v", err)
	}
	ws := filepath.Join(realBase, "ws")
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	var cache CanonicalDirCache
	// Invalid inputs are no-ops.
	cache.SeedRoot("")
	cache.SeedRoot("relative/dir")
	if cache.SeededRoot() != "" {
		t.Fatalf("expected empty SeededRoot for invalid inputs, got %q", cache.SeededRoot())
	}

	// Clear resets seededRoot without disabling.
	cache.SeedRoot(ws)
	if cache.SeededRoot() != ws {
		t.Fatalf("SeededRoot() = %q, want %q", cache.SeededRoot(), ws)
	}
	cache.Clear()
	if cache.SeededRoot() != "" || cache.IsDisabled() {
		t.Fatalf("after Clear: seededRoot=%q disabled=%v, want \"\" false", cache.SeededRoot(), cache.IsDisabled())
	}

	// Invalidate on child preserves seededRoot while evicting child entry.
	cache.SeedRoot(ws)
	if _, err := ResolveCanonicalPathWithCache(ws, filepath.Join(sub, "f.txt"), &cache); err != nil {
		t.Fatalf("ResolveCanonicalPathWithCache: %v", err)
	}
	cache.Invalidate(sub)
	if cache.SeededRoot() != ws {
		t.Fatalf("Invalidate(sub) unexpectedly cleared seededRoot: got %q, want %q", cache.SeededRoot(), ws)
	}
	if cache.Len() != 0 {
		t.Fatalf("expected Invalidate(sub) to evict sub entry, got len=%d", cache.Len())
	}

	// Invalidate on ws root clears seededRoot even when entries is empty.
	cache.Invalidate(ws)
	if cache.SeededRoot() != "" {
		t.Fatalf("expected Invalidate(ws) to clear seededRoot, got %q", cache.SeededRoot())
	}

	// Invalidate on ancestor of ws clears seededRoot.
	cache.SeedRoot(ws)
	cache.Invalidate(realBase)
	if cache.SeededRoot() != "" {
		t.Fatalf("expected Invalidate(ancestor) to clear seededRoot, got %q", cache.SeededRoot())
	}

	// Disable clears seededRoot and blocks subsequent SeedRoot calls.
	cache.SeedRoot(ws)
	cache.Disable()
	if cache.SeededRoot() != "" || !cache.IsDisabled() {
		t.Fatalf("after Disable: seededRoot=%q disabled=%v, want \"\" true", cache.SeededRoot(), cache.IsDisabled())
	}
	cache.SeedRoot(ws)
	if cache.SeededRoot() != "" {
		t.Fatalf("expected SeedRoot on disabled cache to be no-op, got %q", cache.SeededRoot())
	}
}

func TestResolveCanonicalPathWithinRootBoundsAndErrors(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(base): %v", err)
	}

	ws := filepath.Join(realBase, "ws")
	nested := filepath.Join(ws, "a", "b")
	outside := filepath.Join(realBase, "outside")
	outsideUnreadable := filepath.Join(outside, "unreadable")
	insideUnreadable := filepath.Join(ws, "unreadable")
	for _, d := range []string{ws, nested, outside, outsideUnreadable, insideUnreadable} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", d, err)
		}
	}

	insideFile := filepath.Join(ws, "regular.txt")
	nestedFile := filepath.Join(nested, "leaf.txt")
	outsideFile := filepath.Join(outside, "secret.txt")
	for _, f := range []string{insideFile, nestedFile, outsideFile} {
		if err := os.WriteFile(f, []byte("ok\n"), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", f, err)
		}
	}

	if err := os.Chmod(outsideUnreadable, 0o000); err != nil {
		t.Fatalf("Chmod outsideUnreadable: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(outsideUnreadable, 0o755) })
	if err := os.Chmod(insideUnreadable, 0o000); err != nil {
		t.Fatalf("Chmod insideUnreadable: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(insideUnreadable, 0o755) })

	// Outside symlink loop (must never be probed).
	outLoop1 := filepath.Join(outside, "loop1")
	outLoop2 := filepath.Join(outside, "loop2")
	if err := os.Symlink(outLoop2, outLoop1); err != nil {
		t.Fatalf("Symlink outLoop1: %v", err)
	}
	if err := os.Symlink(outLoop1, outLoop2); err != nil {
		t.Fatalf("Symlink outLoop2: %v", err)
	}

	// In-workspace symlink loop.
	inLoop1 := filepath.Join(ws, "in_loop1")
	inLoop2 := filepath.Join(ws, "in_loop2")
	if err := os.Symlink(inLoop2, inLoop1); err != nil {
		t.Fatalf("Symlink inLoop1: %v", err)
	}
	if err := os.Symlink(inLoop1, inLoop2); err != nil {
		t.Fatalf("Symlink inLoop2: %v", err)
	}

	// Valid in-workspace symlinks.
	inDirLink := filepath.Join(ws, "in_dir_link")
	inFileLink := filepath.Join(ws, "in_file_link")
	inRootLink := filepath.Join(ws, "in_root_link")
	inDangling := filepath.Join(ws, "in_dangling")
	for _, s := range []struct{ target, link string }{
		{nested, inDirLink},
		{insideFile, inFileLink},
		{ws, inRootLink},
		{filepath.Join("missing", "leaf.txt"), inDangling},
	} {
		if err := os.Symlink(s.target, s.link); err != nil {
			t.Fatalf("Symlink(%q -> %q): %v", s.link, s.target, err)
		}
	}

	// Escaping symlinks inside workspace.
	outFileLink := filepath.Join(ws, "out_file_link")
	outDirLink := filepath.Join(ws, "out_dir_link")
	outUnreadableLink := filepath.Join(ws, "out_unreadable_link")
	outLoopLink := filepath.Join(ws, "out_loop_link")
	outDanglingRel := filepath.Join(ws, "out_dangling_rel")
	hopOut := filepath.Join(ws, "a", "hop_out")
	twoHopEscape := filepath.Join(ws, "two_hop_escape")
	for _, s := range []struct{ target, link string }{
		{outsideFile, outFileLink},
		{outside, outDirLink},
		{outsideUnreadable, outUnreadableLink},
		{outLoop1, outLoopLink},
		{filepath.Join("..", "outside", "future.txt"), outDanglingRel},
		{filepath.Join("..", "..", "outside", "secret.txt"), hopOut},
		{filepath.Join("a", "hop_out"), twoHopEscape},
	} {
		if err := os.Symlink(s.target, s.link); err != nil {
			t.Fatalf("Symlink(%q -> %q): %v", s.link, s.target, err)
		}
	}

	newCaches := func() []struct {
		name  string
		cache *CanonicalDirCache
	} {
		seeded := &CanonicalDirCache{}
		seeded.SeedRoot(ws)
		disabled := &CanonicalDirCache{}
		disabled.Disable()
		return []struct {
			name  string
			cache *CanonicalDirCache
		}{
			{"nil_cache", nil},
			{"warm_cache", &CanonicalDirCache{}},
			{"seeded_cache", seeded},
			{"disabled_cache", disabled},
		}
	}

	escapeTargets := []struct {
		name   string
		target string
	}{
		{"outside existing file", outsideFile},
		{"outside file with child", filepath.Join(outsideFile, "child")},
		{"outside unreadable dir child", filepath.Join(outsideUnreadable, "child")},
		{"outside missing path", filepath.Join(outside, "missing", "x")},
		{"parent of root", filepath.Dir(ws)},
		{"relative target", "relative/path"},
		{"symlink to outside file", outFileLink},
		{"symlink to outside file with child", filepath.Join(outFileLink, "child")},
		{"symlink to outside dir child", filepath.Join(outDirLink, "secret.txt")},
		{"symlink to outside unreadable dir child", filepath.Join(outUnreadableLink, "child")},
		{"symlink to outside loop", outLoopLink},
		{"symlink to outside loop with child", filepath.Join(outLoopLink, "child")},
		{"dangling relative escape symlink", outDanglingRel},
		{"dangling relative escape symlink with child", filepath.Join(outDanglingRel, "sub")},
		{"two-hop escaping symlink", twoHopEscape},
	}

	for _, cm := range newCaches() {
		t.Run("escapes/"+cm.name, func(t *testing.T) {
			for _, tc := range escapeTargets {
				got, err := ResolveCanonicalPathWithinRootWithCache(ws, tc.target, cm.cache)
				if !errors.Is(err, ErrPathEscapesRoot) {
					t.Errorf("%s (%q): got (%q, %v), want ErrPathEscapesRoot", tc.name, tc.target, got, err)
				}
			}
		})
	}

	validTargets := []struct {
		name   string
		target string
		want   string
	}{
		{"root itself", ws, ws},
		{"regular file", insideFile, insideFile},
		{"nested file", nestedFile, nestedFile},
		{"missing nested suffix", filepath.Join(nested, "new", "file.txt"), filepath.Join(nested, "new", "file.txt")},
		{"in-root dir symlink child", filepath.Join(inDirLink, "leaf.txt"), nestedFile},
		{"in-root dir symlink missing child", filepath.Join(inDirLink, "future.txt"), filepath.Join(nested, "future.txt")},
		{"in-root file symlink", inFileLink, insideFile},
		{"in-root symlink to root child", filepath.Join(inRootLink, "regular.txt"), insideFile},
		{"in-root symlink to root leaf", inRootLink, ws},
		{"in-root dangling symlink", inDangling, filepath.Join(ws, "missing", "leaf.txt")},
		{"in-root dangling symlink with suffix", filepath.Join(inDangling, "child"), filepath.Join(ws, "missing", "leaf.txt", "child")},
	}

	for _, cm := range newCaches() {
		t.Run("valid/"+cm.name, func(t *testing.T) {
			for _, tc := range validTargets {
				got, err := ResolveCanonicalPathWithinRootWithCache(ws, tc.target, cm.cache)
				if err != nil {
					t.Errorf("%s (%q): unexpected error: %v", tc.name, tc.target, err)
					continue
				}
				if got != tc.want {
					t.Errorf("%s (%q): got %q, want %q", tc.name, tc.target, got, tc.want)
				}
			}
		})
	}

	// Legitimate in-workspace errors must be preserved (not masked as ErrPathEscapesRoot).
	for _, cm := range newCaches() {
		t.Run("in_workspace_errors/"+cm.name, func(t *testing.T) {
			linkToFileDot := filepath.Join(ws, "link_file_dot")
			linkToFileSlash := filepath.Join(ws, "link_file_slash")
			linkToFileDotDot := filepath.Join(ws, "link_file_dotdot")
			linkToFileDotDotSibling := filepath.Join(ws, "link_file_dotdot_sibling")
			for _, s := range []struct{ target, link string }{
				{"regular.txt/.", linkToFileDot},
				{"regular.txt/", linkToFileSlash},
				{"regular.txt/..", linkToFileDotDot},
				{"regular.txt/../a/b/leaf.txt", linkToFileDotDotSibling},
			} {
				if _, lerr := os.Lstat(s.link); lerr != nil {
					if serr := os.Symlink(s.target, s.link); serr != nil {
						t.Fatalf("Symlink(%q -> %q): %v", s.link, s.target, serr)
					}
				}
			}
			for _, p := range []string{
				filepath.Join(insideFile, "child"),
				filepath.Join(inFileLink, "child"),
				linkToFileDot,
				linkToFileSlash,
				linkToFileDotDot,
				linkToFileDotDotSibling,
			} {
				_, err := ResolveCanonicalPathWithinRootWithCache(ws, p, cm.cache)
				if err == nil {
					t.Errorf("expected ENOTDIR error for %q, got nil", p)
				} else if errors.Is(err, ErrPathEscapesRoot) {
					t.Errorf("in-workspace ENOTDIR %q should not be ErrPathEscapesRoot: %v", p, err)
				}
			}
			for _, p := range []string{inLoop1, filepath.Join(inLoop1, "sub")} {
				_, err := ResolveCanonicalPathWithinRootWithCache(ws, p, cm.cache)
				if err == nil || !strings.Contains(err.Error(), "too many levels of symbolic links") {
					t.Errorf("expected hop-limit error for %q, got: %v", p, err)
				}
				if errors.Is(err, ErrPathEscapesRoot) {
					t.Errorf("in-workspace loop %q should not be ErrPathEscapesRoot: %v", p, err)
				}
			}
			if os.Geteuid() != 0 {
				_, err := ResolveCanonicalPathWithinRootWithCache(ws, filepath.Join(insideUnreadable, "child"), cm.cache)
				if err == nil || !errors.Is(err, os.ErrPermission) {
					t.Errorf("expected in-workspace EACCES error, got: %v", err)
				}
				if errors.Is(err, ErrPathEscapesRoot) {
					t.Errorf("in-workspace EACCES should not be ErrPathEscapesRoot: %v", err)
				}
			}
		})
	}

	// SeedRoot fast path must not allocate backing map on root-level lookups or escaping leaf symlinks.
	t.Run("seed_root_zero_map_alloc_on_leaf_escape", func(t *testing.T) {
		var c CanonicalDirCache
		c.SeedRoot(ws)
		if _, err := ResolveCanonicalPathWithinRootWithCache(ws, insideFile, &c); err != nil {
			t.Fatalf("insideFile: %v", err)
		}
		if _, err := ResolveCanonicalPathWithinRootWithCache(ws, outFileLink, &c); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("outFileLink: got %v, want ErrPathEscapesRoot", err)
		}
		if c.entries != nil || c.Len() != 0 {
			t.Fatalf("expected nil backing map after root-level lookups, got len=%d", c.Len())
		}
	})

	// Hop limit boundary: maxSymlinkHops succeeds, maxSymlinkHops+1 fails.
	t.Run("hop_limit_boundary", func(t *testing.T) {
		makeChain := func(count int) (string, string, string) {
			dir := t.TempDir()
			realDir, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			finalName := "final_missing.txt"
			for i := count - 1; i >= 0; i-- {
				linkPath := filepath.Join(realDir, fmt.Sprintf("link_%02d", i))
				next := finalName
				if i < count-1 {
					next = fmt.Sprintf("link_%02d", i+1)
				}
				if err := os.Symlink(next, linkPath); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
			}
			return realDir, filepath.Join(realDir, "link_00"), filepath.Join(realDir, finalName)
		}
		r1, start1, want1 := makeChain(maxSymlinkHops)
		got1, err := ResolveCanonicalPathWithinRoot(r1, start1)
		if err != nil || got1 != want1 {
			t.Fatalf("at maxSymlinkHops (%d): got (%q, %v), want (%q, nil)", maxSymlinkHops, got1, err, want1)
		}
		r2, start2, _ := makeChain(maxSymlinkHops + 1)
		if got2, err := ResolveCanonicalPathWithinRoot(r2, start2); err == nil || !strings.Contains(err.Error(), "too many levels of symbolic links") {
			t.Fatalf("at maxSymlinkHops+1: got (%q, %v), want hop limit error", got2, err)
		}
	})

	t.Run("posix_symlink_dotdot_resolution_and_escape", func(t *testing.T) {
		// Ensure symlink targets containing "symlink/.." resolve the intermediate
		// symlink BEFORE applying ".." (matching POSIX EvalSymlinks semantics).
		abc := filepath.Join(ws, "posix", "a", "b", "c")
		if err := os.MkdirAll(abc, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		wantTarget := filepath.Join(ws, "posix", "a", "b", "d.txt")
		if err := os.WriteFile(wantTarget, []byte("from-ab\n"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		decoyTarget := filepath.Join(ws, "d.txt")
		if err := os.WriteFile(decoyTarget, []byte("decoy\n"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		subLink := filepath.Join(ws, "sub_to_abc")
		if err := os.Symlink(filepath.Join("posix", "a", "b", "c"), subLink); err != nil {
			t.Fatalf("Symlink sub_to_abc: %v", err)
		}
		linkDotDot := filepath.Join(ws, "link_via_sub_dotdot")
		if err := os.Symlink("sub_to_abc/../d.txt", linkDotDot); err != nil {
			t.Fatalf("Symlink link_via_sub_dotdot: %v", err)
		}

		got, err := ResolveCanonicalPathWithinRoot(ws, linkDotDot)
		if err != nil {
			t.Fatalf("ResolveCanonicalPathWithinRoot(link_via_sub_dotdot): %v", err)
		}
		if got != wantTarget {
			t.Fatalf("got %q, want %q (must not lexically collapse sub_to_abc/..)", got, wantTarget)
		}

		// Escape attempt: deep/to_root -> ws, deep/escape -> to_root/../outside/secret.txt.
		// Lexical filepath.Join would collapse to_root/.. into deep/outside/secret.txt (inside ws);
		// POSIX resolution follows to_root -> ws then ".." escapes ws and MUST return ErrPathEscapesRoot.
		deepDir := filepath.Join(ws, "deep")
		if err := os.MkdirAll(deepDir, 0o755); err != nil {
			t.Fatalf("MkdirAll deep: %v", err)
		}
		if err := os.Symlink(ws, filepath.Join(deepDir, "to_root")); err != nil {
			t.Fatalf("Symlink to_root: %v", err)
		}
		escapeViaRootLink := filepath.Join(deepDir, "escape_via_root")
		if err := os.Symlink("to_root/../outside/secret.txt", escapeViaRootLink); err != nil {
			t.Fatalf("Symlink escape_via_root: %v", err)
		}
		if got, err := ResolveCanonicalPathWithinRoot(ws, escapeViaRootLink); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("expected ErrPathEscapesRoot for escape_via_root, got (%q, %v)", got, err)
		}

		// Dangling symlink with ".." escaping root after a missing component must also return ErrPathEscapesRoot.
		danglingEscape := filepath.Join(deepDir, "dangling_escape")
		if err := os.Symlink("no_such_dir/../../../outside/secret.txt", danglingEscape); err != nil {
			t.Fatalf("Symlink dangling_escape: %v", err)
		}
		if got, err := ResolveCanonicalPathWithinRoot(ws, danglingEscape); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("expected ErrPathEscapesRoot for dangling_escape, got (%q, %v)", got, err)
		}
	})
}

func TestLstatPathKind(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(base): %v", err)
	}

	dirPath := filepath.Join(realBase, "subdir")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	filePath := filepath.Join(dirPath, "file.txt")
	if err := os.WriteFile(filePath, []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	validLink := filepath.Join(realBase, "valid_link")
	if err := os.Symlink(filePath, validLink); err != nil {
		t.Fatalf("Symlink valid_link: %v", err)
	}
	dirLink := filepath.Join(realBase, "dir_link")
	if err := os.Symlink(dirPath, dirLink); err != nil {
		t.Fatalf("Symlink dir_link: %v", err)
	}
	danglingLink := filepath.Join(realBase, "dangling_link")
	if err := os.Symlink(filepath.Join(realBase, "does_not_exist"), danglingLink); err != nil {
		t.Fatalf("Symlink dangling_link: %v", err)
	}

	t.Run("missing file", func(t *testing.T) {
		kind, err := lstatPathKind(filepath.Join(realBase, "missing.txt"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if kind != pathKindMissing {
			t.Fatalf("got kind=%v, want pathKindMissing", kind)
		}
	})

	t.Run("regular file", func(t *testing.T) {
		kind, err := lstatPathKind(filePath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if kind != pathKindOther {
			t.Fatalf("got kind=%v, want pathKindOther", kind)
		}
	})

	t.Run("directory", func(t *testing.T) {
		kind, err := lstatPathKind(dirPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if kind != pathKindDir {
			t.Fatalf("got kind=%v, want pathKindDir", kind)
		}
	})

	t.Run("symlinks", func(t *testing.T) {
		for _, p := range []string{validLink, dirLink, danglingLink} {
			kind, err := lstatPathKind(p)
			if err != nil {
				t.Fatalf("lstatPathKind(%q) unexpected error: %v", p, err)
			}
			if kind != pathKindSymlink {
				t.Fatalf("lstatPathKind(%q) = %v, want pathKindSymlink", p, kind)
			}
		}
	})

	t.Run("not a directory parent returns non-ErrNotExist error", func(t *testing.T) {
		notDirChild := filepath.Join(filePath, "child")
		_, err := lstatPathKind(notDirChild)
		if err == nil {
			t.Fatalf("expected error for %q, got nil", notDirChild)
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected non-ErrNotExist error for ENOTDIR, got %v", err)
		}
		var pe *os.PathError
		if !errors.As(err, &pe) || pe.Op != "lstat" || pe.Path != notDirChild {
			t.Fatalf("expected *os.PathError{Op:lstat, Path:%q}, got %#v", notDirChild, err)
		}
	})

	t.Run("permission denied", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("skipping permission test as root")
		}
		lockedDir := filepath.Join(realBase, "locked")
		if err := os.MkdirAll(lockedDir, 0o755); err != nil {
			t.Fatalf("MkdirAll locked: %v", err)
		}
		child := filepath.Join(lockedDir, "secret.txt")
		if err := os.WriteFile(child, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile secret: %v", err)
		}
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatalf("Chmod 0000: %v", err)
		}
		defer os.Chmod(lockedDir, 0o755)

		_, err := lstatPathKind(child)
		if err == nil {
			t.Fatalf("expected permission error for %q, got nil", child)
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("expected os.ErrPermission, got %v", err)
		}
		var pe *os.PathError
		if !errors.As(err, &pe) || pe.Op != "lstat" || pe.Path != child {
			t.Fatalf("expected *os.PathError{Op:lstat, Path:%q}, got %#v", child, err)
		}
	})
}

func TestCleanRootContainmentHelpersAndResolveCleanPath(t *testing.T) {
	if filepath.Separator == '/' {
		cases := []struct {
			root    string
			target  string
			wantRel string
			wantOK  bool
		}{
			{"/ws", "/ws", ".", true},
			{"/ws", "/ws/a/b.txt", "a/b.txt", true},
			{"/ws", "/ws2/a.txt", "", false},
			{"/ws", "/etc/passwd", "", false},
			{"/", "/", ".", true},
			{"/", "/tmp/a", "tmp/a", true},
			{"/", "", "", false},
		}
		for _, tc := range cases {
			rel, ok := relWithinCleanRoot(tc.root, tc.target)
			if rel != tc.wantRel || ok != tc.wantOK {
				t.Fatalf("relWithinCleanRoot(%q, %q) = (%q, %v), want (%q, %v)",
					tc.root, tc.target, rel, ok, tc.wantRel, tc.wantOK)
			}
			if got := isWithinCleanRoot(tc.root, tc.target); got != tc.wantOK {
				t.Fatalf("isWithinCleanRoot(%q, %q) = %v, want %v",
					tc.root, tc.target, got, tc.wantOK)
			}
		}
	}

	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(base): %v", err)
	}
	ws := filepath.Join(realBase, "ws")
	outside := filepath.Join(realBase, "outside")
	if err := os.MkdirAll(filepath.Join(ws, "a", "b"), 0o755); err != nil {
		t.Fatalf("MkdirAll ws: %v", err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("MkdirAll outside: %v", err)
	}
	realFile := filepath.Join(ws, "a", "b", "target.txt")
	if err := os.WriteFile(realFile, []byte("ok"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	inLink := filepath.Join(ws, "alias.txt")
	if err := os.Symlink(filepath.Join("a", "b", "target.txt"), inLink); err != nil {
		t.Fatalf("Symlink inLink: %v", err)
	}
	outLink := filepath.Join(ws, "escape.txt")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), outLink); err != nil {
		t.Fatalf("Symlink outLink: %v", err)
	}

	var cache CanonicalDirCache
	cache.SeedRoot(ws)

	for _, c := range []*CanonicalDirCache{nil, &cache} {
		abs, rel, err := ResolveCleanPathWithinRootWithCache(ws, ws, c)
		if err != nil || abs != ws || rel != "." {
			t.Fatalf("root lookup = (%q, %q, %v), want (%q, \".\", nil)", abs, rel, err, ws)
		}

		abs, rel, err = ResolveCleanPathWithinRootWithCache(ws, realFile, c)
		if err != nil || abs != realFile || rel != filepath.Join("a", "b", "target.txt") {
			t.Fatalf("regular lookup = (%q, %q, %v), want (%q, %q, nil)",
				abs, rel, err, realFile, filepath.Join("a", "b", "target.txt"))
		}

		missing := filepath.Join(ws, "a", "b", "new.txt")
		abs, rel, err = ResolveCleanPathWithinRootWithCache(ws, missing, c)
		if err != nil || abs != missing || rel != filepath.Join("a", "b", "new.txt") {
			t.Fatalf("missing lookup = (%q, %q, %v), want (%q, %q, nil)",
				abs, rel, err, missing, filepath.Join("a", "b", "new.txt"))
		}

		abs, rel, err = ResolveCleanPathWithinRootWithCache(ws, inLink, c)
		if err != nil || abs != realFile || rel != filepath.Join("a", "b", "target.txt") {
			t.Fatalf("symlink lookup = (%q, %q, %v), want (%q, %q, nil)",
				abs, rel, err, realFile, filepath.Join("a", "b", "target.txt"))
		}

		if _, _, err := ResolveCleanPathWithinRootWithCache(ws, outLink, c); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("escape symlink err = %v, want ErrPathEscapesRoot", err)
		}

		if _, _, err := ResolveCleanPathWithinRootWithCache(ws, outside, c); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("outside target err = %v, want ErrPathEscapesRoot", err)
		}

		if _, _, err := ResolveCleanPathWithinRootWithCache("", ws, c); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("empty root err = %v, want ErrPathEscapesRoot", err)
		}
	}
}

func TestResolveCleanPathWithinRootWithCache_RejectsUncleanTraversal(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	sub := filepath.Join(realRoot, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	var warmCache CanonicalDirCache
	// Warm cache with root and sub.
	if _, _, err := ResolveCleanPathWithinRootWithCache(realRoot, filepath.Join(sub, "ok.txt"), &warmCache); err != nil {
		t.Fatalf("warm resolve failed: %v", err)
	}

	sep := string(filepath.Separator)
	uncleanEscape := realRoot + sep + "sub" + sep + ".." + sep + ".." + sep + "outside.txt"
	uncleanInRoot := realRoot + sep + "sub" + sep + ".." + sep + "sub" + sep + sep + "in.txt"
	uncleanRoot := realRoot + sep + "sub" + sep + ".."
	wantAbs := filepath.Join(sub, "in.txt")
	wantRel := filepath.Join("sub", "in.txt")

	caches := []struct {
		name  string
		cache *CanonicalDirCache
	}{
		{name: "nil_cache", cache: nil},
		{name: "warm_cache", cache: &warmCache},
	}

	rejectCases := []struct {
		name   string
		root   string
		target string
	}{
		{name: "empty_root", root: "", target: filepath.Join(sub, "ok.txt")},
		{name: "empty_target", root: realRoot, target: ""},
		{name: "empty_both", root: "", target: ""},
		{name: "relative_root_dot", root: ".", target: filepath.Join(sub, "ok.txt")},
		{name: "relative_root_sub", root: "sub", target: filepath.Join(sub, "ok.txt")},
		{name: "relative_root_parent", root: filepath.Join("..", "ws"), target: filepath.Join(sub, "ok.txt")},
		{name: "relative_target_dot", root: realRoot, target: "."},
		{name: "relative_target_sub", root: realRoot, target: filepath.Join("sub", "ok.txt")},
		{name: "relative_target_parent", root: realRoot, target: filepath.Join("..", "outside.txt")},
		{name: "unclean_escape_target", root: realRoot, target: uncleanEscape},
		{name: "unclean_root_with_escape_target", root: uncleanRoot, target: uncleanEscape},
	}

	for _, cm := range caches {
		t.Run(cm.name, func(t *testing.T) {
			for _, tc := range rejectCases {
				t.Run("reject_"+tc.name, func(t *testing.T) {
					got, rel, err := ResolveCleanPathWithinRootWithCache(tc.root, tc.target, cm.cache)
					if !errors.Is(err, ErrPathEscapesRoot) {
						t.Fatalf("ResolveCleanPathWithinRootWithCache(%q, %q) = (%q, %q, %v), want ErrPathEscapesRoot",
							tc.root, tc.target, got, rel, err)
					}
					gotCanon, err := ResolveCanonicalPathWithinRootWithCache(tc.root, tc.target, cm.cache)
					if !errors.Is(err, ErrPathEscapesRoot) {
						t.Fatalf("ResolveCanonicalPathWithinRootWithCache(%q, %q) = (%q, %v), want ErrPathEscapesRoot",
							tc.root, tc.target, gotCanon, err)
					}
				})
			}

			acceptCases := []struct {
				name   string
				root   string
				target string
			}{
				{name: "unclean_in_root_target", root: realRoot, target: uncleanInRoot},
				{name: "unclean_root_clean_target", root: uncleanRoot, target: wantAbs},
				{name: "unclean_root_and_target", root: uncleanRoot, target: uncleanInRoot},
			}

			for _, tc := range acceptCases {
				t.Run("accept_"+tc.name, func(t *testing.T) {
					got, rel, err := ResolveCleanPathWithinRootWithCache(tc.root, tc.target, cm.cache)
					if err != nil {
						t.Fatalf("ResolveCleanPathWithinRootWithCache(%q, %q) unexpected err=%v", tc.root, tc.target, err)
					}
					if got != wantAbs || rel != wantRel {
						t.Fatalf("ResolveCleanPathWithinRootWithCache(%q, %q) = (%q, %q), want (%q, %q)",
							tc.root, tc.target, got, rel, wantAbs, wantRel)
					}
					gotCanon, err := ResolveCanonicalPathWithinRootWithCache(tc.root, tc.target, cm.cache)
					if err != nil {
						t.Fatalf("ResolveCanonicalPathWithinRootWithCache(%q, %q) unexpected err=%v", tc.root, tc.target, err)
					}
					if gotCanon != wantAbs {
						t.Fatalf("ResolveCanonicalPathWithinRootWithCache(%q, %q) = %q, want %q",
							tc.root, tc.target, gotCanon, wantAbs)
					}
				})
			}
		})
	}
}
