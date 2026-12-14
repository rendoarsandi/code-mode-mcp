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
