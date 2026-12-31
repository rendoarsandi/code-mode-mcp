//go:build unix

package safepath

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestResolveCanonicalPathSymlinkNonDirProbesReturnENOTDIR(t *testing.T) {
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
	insideFile := filepath.Join(ws, "inside.txt")
	if err := os.WriteFile(insideFile, []byte("secret\n"), 0o644); err != nil {
		t.Fatalf("WriteFile inside: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "secret.txt"), []byte("sibling\n"), 0o644); err != nil {
		t.Fatalf("WriteFile sibling: %v", err)
	}

	targets := []struct {
		name   string
		target string
	}{
		{"dot", "inside.txt/."},
		{"trailing_slash", "inside.txt/"},
		{"dotdot", "inside.txt/.."},
		{"dotdot_sibling", "inside.txt/../sub/secret.txt"},
	}
	links := make([]string, 0, len(targets))
	for _, tc := range targets {
		link := filepath.Join(ws, "lnk_"+tc.name)
		if err := os.Symlink(tc.target, link); err != nil {
			t.Fatalf("Symlink(%s -> %s): %v", link, tc.target, err)
		}
		links = append(links, link)
	}

	seeded := &CanonicalDirCache{}
	seeded.SeedRoot(ws)
	disabled := &CanonicalDirCache{}
	disabled.Disable()
	caches := []struct {
		name  string
		cache *CanonicalDirCache
	}{
		{"nil_cache", nil},
		{"warm_cache", &CanonicalDirCache{}},
		{"seeded_cache", seeded},
		{"disabled_cache", disabled},
	}

	for _, cm := range caches {
		t.Run(cm.name, func(t *testing.T) {
			for i, link := range links {
				got, err := ResolveCanonicalPathWithinRootWithCache(ws, link, cm.cache)
				if err == nil {
					t.Errorf("%s (%s): expected ENOTDIR, got resolved path %q", targets[i].name, link, got)
					continue
				}
				if errors.Is(err, ErrPathEscapesRoot) {
					t.Errorf("%s: should not be ErrPathEscapesRoot: %v", targets[i].name, err)
				}
				if !errors.Is(err, syscall.ENOTDIR) {
					t.Errorf("%s: got %v, want syscall.ENOTDIR", targets[i].name, err)
				}
			}
		})
	}
}
