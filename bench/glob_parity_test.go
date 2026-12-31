package bench

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeWorkspaceGlobMatchesSharedMatcher(t *testing.T) {
	dir := t.TempDir()
	files := []string{
		"src/a.go",
		"src/sub/b.go",
		"srcx/wrong.go",
		"a/x/y/b/z/c.go",
		"pkg/foo.ts",
		"README.md",
	}
	for _, rel := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := NewNativeWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		pattern string
		want    string
	}{
		{"src/**/*.go", "src/a.go\nsrc/sub/b.go"},
		{"a/**/b/**/c.go", "a/x/y/b/z/c.go"},
		{"**/*.{go,ts}", "a/x/y/b/z/c.go\npkg/foo.ts\nsrc/a.go\nsrc/sub/b.go\nsrcx/wrong.go"},
		{"*.md", "README.md"},
	}
	for _, tc := range cases {
		got, err := ws.Glob(tc.pattern)
		if err != nil {
			t.Fatalf("Glob(%q) err: %v", tc.pattern, err)
		}
		got = strings.TrimSpace(got)
		if got != tc.want {
			t.Errorf("Glob(%q) = %q, want %q", tc.pattern, got, tc.want)
		}
	}
}
