package main

import (
	"archive/zip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompiledGlobParity(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		path    string
		want    bool
	}{
		// Match-all fast paths
		{"empty pattern", "", "a/b/c.go", true},
		{"star match-all", "*", "a/b/c.go", true},
		{"doublestar match-all", "**", "a/b/c.go", true},
		{"doublestar slash star match-all", "**/*", "a/b/c.go", true},
		{"dot-slash empty match-all", "./", "a/b/c.go", true},
		{"dot-slash star match-all", "./*", "a/b/c.go", true},
		{"dot-slash doublestar match-all", "./**/*", "a/b/c.go", true},

		// ** and **/ segments
		{"recursive prefix at root", "**/*.go", "main.go", true},
		{"recursive prefix nested", "**/*.go", "pkg/sub/main.go", true},
		{"recursive prefix non-match", "**/*.go", "pkg/sub/main.ts", false},
		{"recursive middle zero dirs", "src/**/index.ts", "src/index.ts", true},
		{"recursive middle deep dirs", "src/**/index.ts", "src/a/b/c/index.ts", true},
		{"recursive trailing doublestar", "vendor/**", "vendor/a/b/c.go", true},
		{"recursive trailing doublestar empty", "vendor/**", "vendor/", true},
		{"single star does not cross slash", "src/*.go", "src/a/b.go", false},
		{"single star matches segment", "src/*.go", "src/main.go", true},

		// ? single-character wildcard
		{"question mark match", "file?.txt", "file1.txt", true},
		{"question mark no slash", "file?.txt", "file/.txt", false},
		{"question mark length", "file?.txt", "file12.txt", false},

		// Brace alternation, nested braces, unbalanced braces, literal commas
		{"brace alternation match 1", "**/*.{js,mjs,html,css}", "game/src/main.js", true},
		{"brace alternation match 2", "**/*.{js,mjs,html,css}", "serve.mjs", true},
		{"brace alternation non-match", "**/*.{js,mjs,html,css}", "README.md", false},
		{"nested braces match 1", "src/{a,{b,c}}/*.ts", "src/b/index.ts", true},
		{"nested braces match 2", "src/{a,{b,c}}/*.ts", "src/c/index.ts", true},
		{"nested braces non-match", "src/{a,{b,c}}/*.ts", "src/d/index.ts", false},
		{"unbalanced open brace", "src/{foo,bar", "src/bar", true},
		{"unbalanced open brace non-match", "src/{foo,bar", "src/baz", false},
		{"unbalanced close brace literal", "src/a}b.txt", "src/a}b.txt", true},
		{"unbalanced close brace non-match", "src/a}b.txt", "src/ab.txt", false},
		{"literal comma outside braces", "data/a,b.csv", "data/a,b.csv", true},
		{"literal comma outside braces non-match", "data/a,b.csv", "data/a.csv", false},

		// Escaped regex metacharacters
		{"dot literal", "v1.0/app.go", "v1x0/app.go", false},
		{"dot literal match", "v1.0/app.go", "v1.0/app.go", true},
		{"plus parens pipe caret dollar brackets", "a+b(c)|^$[0].txt", "a+b(c)|^$[0].txt", true},
		{"metachar non-match", "a+b(c)|^$[0].txt", "aab(c)|^$[0].txt", false},

		// Leading ./ prefix normalization
		{"dot-slash on pattern", "./src/*.go", "src/main.go", true},
		{"dot-slash on path", "src/*.go", "./src/main.go", true},
		{"dot-slash on both", "./src/*.go", "./src/main.go", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cg := compileGlob(tc.pattern)
			gotCompiled := cg.match(tc.path)
			gotWrapper := matchGlob(tc.pattern, tc.path)
			if gotCompiled != tc.want {
				t.Errorf("compileGlob(%q).match(%q) = %v, want %v", tc.pattern, tc.path, gotCompiled, tc.want)
			}
			if gotWrapper != gotCompiled {
				t.Errorf("matchGlob(%q, %q) = %v, compileGlob = %v", tc.pattern, tc.path, gotWrapper, gotCompiled)
			}
		})
	}
}

func TestCompiledGlobZeroValueSafe(t *testing.T) {
	var zero compiledGlob
	if zero.match("anything.go") {
		t.Fatalf("zero-value compiledGlob should return false without panicking")
	}
}

func TestCompiledGlobPrefixAndLiteralAnalysis(t *testing.T) {
	cases := []struct {
		pattern    string
		wantLit    string
		wantPrefix string
	}{
		{"", "", ""},
		{"*", "", ""},
		{"**", "", ""},
		{"**/*", "", ""},
		{"handler.go", "handler.go", ""},
		{"./handler.go", "handler.go", ""},
		{"pkg/auth/handler.go", "pkg/auth/handler.go", "pkg/auth"},
		{"./pkg/auth/handler.go", "pkg/auth/handler.go", "pkg/auth"},
		{"pkg/auth/**/*.go", "", "pkg/auth"},
		{"./pkg/auth/**/*.go", "", "pkg/auth"},
		{"pkg/auth/*.go", "", "pkg/auth"},
		{"pkg/auth/foo*.go", "", "pkg/auth"},
		{"pkg/auth/**", "", "pkg/auth"},
		{"pkg/{a,b}/*.go", "", "pkg"},
		{"pkg/a?b/*.go", "", "pkg"},
		{"**/*.go", "", ""},
		{"*.go", "", ""},
		{"pkg/../handler.go", "", ""},
		{"pkg/./handler.go", "", ""},
		{"pkg/auth/", "", ""},
		{"/etc/passwd", "", ""},
		{"pkg/a}b/c.go", "", "pkg"},
		{"data/a,b.csv", "data/a,b.csv", "data"},
	}

	for _, tc := range cases {
		t.Run(tc.pattern, func(t *testing.T) {
			g := compileGlob(tc.pattern)
			if g.literal != tc.wantLit || g.staticPrefix != tc.wantPrefix {
				t.Errorf("compileGlob(%q) = (literal=%q, staticPrefix=%q), want (literal=%q, staticPrefix=%q)",
					tc.pattern, g.literal, g.staticPrefix, tc.wantLit, tc.wantPrefix)
			}
		})
	}
}

func TestCompiledGlobSetDirPruning(t *testing.T) {
	cases := []struct {
		name     string
		patterns []string
		dir      string
		wantSkip bool
	}{
		{"vendor subtree pruned", []string{"vendor/**"}, "vendor", true},
		{"vendor sibling not pruned", []string{"vendor/**"}, "vendor2", false},
		{"nested generated pruned at root", []string{"**/generated/**"}, "generated", true},
		{"nested generated pruned deep", []string{"**/generated/**"}, "web/generated", true},
		{"nested generated sibling not pruned", []string{"**/generated/**"}, "web/generated2", false},
		{"slash star recursive pruned", []string{"a/b/**/*"}, "a/b", true},
		{"slash star parent not pruned", []string{"a/b/**/*"}, "a", false},
		{"dot-slash prefix pruned", []string{"./vendor/**"}, "vendor", true},
		{"brace dir prune", []string{"src/{gen,dist}/**"}, "src/gen", true},
		{"brace dir prune non-match", []string{"src/{gen,dist}/**"}, "src/app", false},
		{"file-level ignore never prunes dirs", []string{"**/*.gen.go"}, "pkg/api", false},
		{"single-star ignore never prunes dirs", []string{"vendor/*"}, "vendor", false},
		{"leading slash double star does not prune all", []string{"/**"}, "pkg", false},
		{"match-all prunes any dir", []string{"**/*"}, "pkg", true},
		{"empty set never prunes", nil, "pkg", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set := compileGlobSet(tc.patterns)
			got := set.shouldSkipDir(tc.dir)
			if got != tc.wantSkip {
				t.Errorf("compileGlobSet(%v).shouldSkipDir(%q) = %v, want %v", tc.patterns, tc.dir, got, tc.wantSkip)
			}
		})
	}
}

func TestCompiledGlobSetParity(t *testing.T) {
	cases := []struct {
		name     string
		patterns []string
		path     string
		want     bool
	}{
		{"nil patterns", nil, "src/main.go", false},
		{"empty slice", []string{}, "src/main.go", false},
		{"only empty strings skipped", []string{"", ""}, "src/main.go", false},
		{"empty entry with valid ignore match", []string{"", "vendor/**", ""}, "vendor/pkg/a.go", true},
		{"empty entry with valid ignore non-match", []string{"", "vendor/**", ""}, "src/main.go", false},
		{"multiple ignores match second", []string{"vendor/**", "**/*.gen.go", "**/dist/**"}, "pkg/api.gen.go", true},
		{"multiple ignores match third with dot-slash", []string{"vendor/**", "**/*.gen.go", "**/dist/**"}, "./web/dist/app.js", true},
		{"match-all ignore star", []string{"vendor/**", "*"}, "src/main.go", true},
		{"match-all ignore dot-slash", []string{"./"}, "src/main.go", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set := compileGlobSet(tc.patterns)
			gotCompiled := set.match(tc.path)
			gotWrapper := matchesAnyGlob(tc.patterns, tc.path)
			if gotCompiled != tc.want {
				t.Errorf("compileGlobSet(%v).match(%q) = %v, want %v", tc.patterns, tc.path, gotCompiled, tc.want)
			}
			if gotWrapper != gotCompiled {
				t.Errorf("matchesAnyGlob(%v, %q) = %v, compileGlobSet = %v", tc.patterns, tc.path, gotWrapper, gotCompiled)
			}
		})
	}
}

func TestZipListAndGrepCompiledGlobs(t *testing.T) {
	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "bundle.zip")

	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	entries := map[string]string{
		"src/app.js":        "const needle = 1;\n",
		"src/util.ts":       "export const needle = 2;\n",
		"vendor/lib.js":     "const needle = 3;\n",
		"dist/app.min.js":   "const needle = 4;\n",
		"docs/readme.md":    "needle in docs\n",
	}
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: `
			var listed = zip.list("bundle.zip", { glob: "**/*.{js,ts}", ignore: ["", "vendor/**", "dist/**"] });
			var hits = zip.grep("bundle.zip", "needle", { glob: "**/*.{js,ts}", ignore: ["", "vendor/**", "dist/**"] });
			({
				listed: listed.map(function(e) { return e.name; }).sort(),
				hits: hits.map(function(h) { return h.entry; }).sort()
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("zip test failed: %s", res.Error)
	}
	got := fmt.Sprintf("%v", res.Result)
	if !strings.Contains(got, "src/app.js") || !strings.Contains(got, "src/util.ts") {
		t.Fatalf("expected src/app.js and src/util.ts in result, got: %s", got)
	}
	if strings.Contains(got, "vendor/lib.js") || strings.Contains(got, "dist/app.min.js") || strings.Contains(got, "docs/readme.md") {
		t.Fatalf("ignored or non-matching zip entries leaked into result: %s", got)
	}
}

func build3000FileTree(tb testing.TB) (string, []string, int) {
	tb.Helper()
	root := tb.TempDir()
	const dirs = 30
	const filesPerDir = 100
	paths := make([]string, 0, dirs*filesPerDir)
	expectedMatches := 0

	for d := 0; d < dirs; d++ {
		var dirRel string
		switch {
		case d < 3:
			dirRel = filepath.Join("vendor", fmt.Sprintf("pkg%02d", d))
		case d < 6:
			dirRel = filepath.Join("web", "generated", fmt.Sprintf("chunk%02d", d))
		default:
			dirRel = filepath.Join("src", fmt.Sprintf("mod%02d", d))
		}
		absDir := filepath.Join(root, dirRel)
		if err := os.MkdirAll(absDir, 0755); err != nil {
			tb.Fatal(err)
		}
		for i := 0; i < filesPerDir; i++ {
			var name string
			switch i % 4 {
			case 0:
				name = fmt.Sprintf("file_%03d.go", i)
			case 1:
				name = fmt.Sprintf("file_%03d.gen.go", i)
			case 2:
				name = fmt.Sprintf("file_%03d.ts", i)
			default:
				name = fmt.Sprintf("file_%03d.md", i)
			}
			absFile := filepath.Join(absDir, name)
			if err := os.WriteFile(absFile, nil, 0644); err != nil {
				tb.Fatal(err)
			}
			relSlash := filepath.ToSlash(filepath.Join(dirRel, name))
			paths = append(paths, relSlash)
			if d >= 6 && (i%4 == 0 || i%4 == 2) {
				expectedMatches++
			}
		}
	}
	return root, paths, expectedMatches
}

func TestWalkFiles_3000Files_3Ignores_NoPerFileRecompile(t *testing.T) {
	root, paths, expectedMatches := build3000FileTree(t)
	sb := &sandbox{ctx: context.Background(), root: root}
	pattern := "**/*.{go,ts,js}"
	ignores := []string{"vendor/**", "**/*.gen.go", "**/generated/**"}

	files, truncated, err := sb.walkFiles(pattern, 5000, ignores)
	if err != nil {
		t.Fatalf("walkFiles failed: %v", err)
	}
	if truncated {
		t.Fatalf("expected truncated=false, got true")
	}
	if len(files) != expectedMatches {
		t.Fatalf("expected %d matched files, got %d", expectedMatches, len(files))
	}

	// Verify pure compiled matching across 3,000 paths avoids per-path regex compilation
	// (~0 allocs without -race; under -race sync.Pool drops scratch state causing ~6k allocs,
	// still orders of magnitude below ~585k allocs from per-path compilation).
	includeGlob := compileGlob(pattern)
	ignoreGlobs := compileGlobSet(ignores)
	matchAllocs := testing.AllocsPerRun(5, func() {
		matched := 0
		for _, p := range paths {
			if ignoreGlobs.match(p) {
				continue
			}
			if includeGlob.match(p) {
				matched++
			}
		}
		if matched != expectedMatches {
			t.Fatalf("expected %d matched paths, got %d", expectedMatches, matched)
		}
	})
	if matchAllocs > 20000 {
		t.Fatalf("compiled matching over 3,000 paths allocated %.0f objects (per-path regex compilation regression?)", matchAllocs)
	}

	// Verify end-to-end walkFiles does not recompile regexes per file (~596k allocs/op before fix vs ~10k after).
	walkAllocs := testing.AllocsPerRun(2, func() {
		got, _, walkErr := sb.walkFiles(pattern, 5000, ignores)
		if walkErr != nil {
			t.Fatalf("walkFiles error: %v", walkErr)
		}
		if len(got) != expectedMatches {
			t.Fatalf("expected %d matched files, got %d", expectedMatches, len(got))
		}
	})
	if walkAllocs > 50000 {
		t.Fatalf("walkFiles allocated %.0f objects on 3,000 files (per-file regex compilation regression?)", walkAllocs)
	}
}

func BenchmarkWalkFiles_3000Files_3Ignores(b *testing.B) {
	root, _, expectedMatches := build3000FileTree(b)
	sb := &sandbox{ctx: context.Background(), root: root}
	pattern := "**/*.{go,ts,js}"
	ignores := []string{"vendor/**", "**/*.gen.go", "**/generated/**"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		files, _, err := sb.walkFiles(pattern, 5000, ignores)
		if err != nil {
			b.Fatal(err)
		}
		if len(files) != expectedMatches {
			b.Fatalf("expected %d files, got %d", expectedMatches, len(files))
		}
	}
}

func BenchmarkCompiledGlob_3000Paths_3Ignores(b *testing.B) {
	_, paths, expectedMatches := build3000FileTree(b)
	pattern := "**/*.{go,ts,js}"
	ignores := []string{"vendor/**", "**/*.gen.go", "**/generated/**"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		includeGlob := compileGlob(pattern)
		ignoreGlobs := compileGlobSet(ignores)
		matched := 0
		for _, p := range paths {
			if ignoreGlobs.match(p) {
				continue
			}
			if includeGlob.match(p) {
				matched++
			}
		}
		if matched != expectedMatches {
			b.Fatalf("expected %d matched paths, got %d", expectedMatches, matched)
		}
	}
}
