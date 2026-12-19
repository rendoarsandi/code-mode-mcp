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
			gotCompiled := cg.matchNormalized(normalizeGlobPath(tc.path))
			if gotCompiled != tc.want {
				t.Errorf("compileGlob(%q).matchNormalized(normalizeGlobPath(%q)) = %v, want %v", tc.pattern, tc.path, gotCompiled, tc.want)
			}
		})
	}
}

func TestCompiledGlobZeroValueSafe(t *testing.T) {
	var zero compiledGlob
	if zero.matchNormalized("anything.go") {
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

func TestCompiledGlobMaxDepth(t *testing.T) {
	cases := []struct {
		pattern string
		want    int
	}{
		// Match-all and recursive patterns: unbounded (0)
		{"", 0},
		{"*", 0},
		{"./*", 0},
		{"**", 0},
		{"**/*", 0},
		{"./**/*", 0},
		{"**/*.go", 0},
		{"src/**/index.ts", 0},
		{"vendor/**", 0},
		{"src/{a,b}/**/*.ts", 0},
		{"{a,}", 0},

		// Root globs (depth 1)
		{"*.go", 1},
		{"./*.go", 1},
		{"file?.txt", 1},
		{"main.go", 1},
		{"{a,b}.go", 1},
		{"*.{go,ts}", 1},

		// Prefix and multi-level globs
		{"src/*.ts", 2},
		{"./src/*.ts", 2},
		{"*/*.ts", 2},
		{"pkg/*/*.go", 3},
		{"a/b/c/d.go", 4},

		// Brace alternations with slashes (nested and sequential)
		{"src/{a,b/c}/*.ts", 4},
		{"src/{a,{b/c,d/e/f}}/*.ts", 5},
		{"{a,b/c}/{d,e/f/g}.go", 5},

		// Unbalanced braces and literal commas outside braces
		{"src/{foo,bar/baz", 3},
		{"src/a}b/c.go", 3},
		{"data/a,b.csv", 2},
	}

	for _, tc := range cases {
		t.Run(tc.pattern, func(t *testing.T) {
			g := compileGlob(tc.pattern)
			if g.maxDepth != tc.want {
				t.Errorf("compileGlob(%q).maxDepth = %d, want %d", tc.pattern, g.maxDepth, tc.want)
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
			got := set.shouldSkipDirNormalized(normalizeGlobPath(tc.dir))
			if got != tc.wantSkip {
				t.Errorf("compileGlobSet(%v).shouldSkipDirNormalized(normalizeGlobPath(%q)) = %v, want %v", tc.patterns, tc.dir, got, tc.wantSkip)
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
			gotCompiled := set.matchNormalized(normalizeGlobPath(tc.path))
			if gotCompiled != tc.want {
				t.Errorf("compileGlobSet(%v).matchNormalized(normalizeGlobPath(%q)) = %v, want %v", tc.patterns, tc.path, gotCompiled, tc.want)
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

	for d := range dirs {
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
		for i := range filesPerDir {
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
			if ignoreGlobs.matchNormalized(p) {
				continue
			}
			if includeGlob.matchNormalized(p) {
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

func TestCompiledGlobFastPathVsRegexParity(t *testing.T) {
	patterns := []struct {
		pattern      string
		wantFastPath bool
	}{
		// Exact literals & regex metacharacters
		{"main.go", true},
		{"src/main.go", true},
		{"./src/main.go", true},
		{"v1.0/app.go", true},
		{"a+b(c)|^$[0].txt", true},
		{"data/a,b.csv", true},
		{"vendor", true},

		// Prefix globs
		{"vendor/**", true},
		{"vendor/**/*", true},
		{"a/b/**", true},
		{"a/b/**/*", true},
		{"./vendor/**", true},
		{"/**", true},
		{"foo**", true},
		{"foo**/*", true},

		// Suffix globs
		{"**/*.go", true},
		{"**/*.gen.go", true},
		{"**/*foo/bar.go", true},
		{"**/*/bar.go", true},
		{"**.go", true},

		// Path suffix globs (including dir prune targets)
		{"**/generated", true},
		{"**/Makefile", true},
		{"**/a/b.go", true},
		{"**/", true},

		// Any-depth segment globs
		{"**/generated/**", true},
		{"**/generated/**/*", true},
		{"**/a/b/**", true},

		// Prefix + wildcard + suffix globs
		{"*.go", true},
		{"src/*.go", true},
		{"pkg/auth/foo*.go", true},
		{"vendor/*", true},
		{"a*a", true},
		{"src/**/*.ts", true},
		{"pkg/auth/**/*.go", true},
		{"src/**/index.ts", true},
		{"src**/index.ts", true},
		{"a/**/", true},

		// Brace-expanded fast paths (suffix set, exact set, multi)
		{"**/*.{go,ts,js}", true},
		{"**/*.{js,mjs,html,css}", true},
		{"src/{gen,dist}", true},
		{"src/{gen,dist}/**", true},
		{"{worker,game}/**/*.js", true},
		{"src/{a,b}/*.go", true},
		{"src/{,a}", true},
		{"src/{a}", true},

		// Fallback to regex: ?, nested/unbalanced braces, over-cap braces, multi-star
		{"file?.txt", false},
		{"src/{a,{b,c}}/*.ts", false},
		{"src/{foo,bar", false},
		{"src/a}b.txt", false},
		{"{a,b}/{c,d}/{e,f}/{g,h}/{i,j}", false},
		{"a/*/b/*.go", false},
		{"*foo*", false},
		{"**/**", false},
		{"***", false},
		{"*{,a}*", false},
	}

	paths := []string{
		"",
		".",
		"/",
		"main.go",
		".go",
		"go",
		"a",
		"aa",
		"aba",
		"a/a",
		"a/",
		"a/b/",
		"a/b",
		"a/b/c.go",
		"a/x/b/y.go",
		"src/main.go",
		"./src/main.go",
		"src/index.ts",
		"src/a/b/c/index.ts",
		"src/myindex.ts",
		"src/a/myindex.ts",
		"src/a/b.go",
		"src/.go",
		"src/gen",
		"src/dist",
		"src/app",
		"src/gen/out.go",
		"src/dist/app.js",
		"src/foo",
		"src/bar",
		"src/baz",
		"src/a}b.txt",
		"src/ab.txt",
		"src/",
		"src/a",
		"src/b/index.ts",
		"src/c/index.ts",
		"src/d/index.ts",
		"srcindex.ts",
		"srcfoo/index.ts",
		"srcfooindex.ts",
		"pkg/auth/foo1.go",
		"pkg/auth/sub/foo1.go",
		"pkg/api.gen.go",
		"vendor",
		"vendor/",
		"vendor/a.go",
		"vendor/a/b/c.go",
		"vendor2/a.go",
		"generated",
		"generated/",
		"generated/a.go",
		"web/generated",
		"web/generated/",
		"web/generated/a.go",
		"web/generated2/a.go",
		"web/mygenerated/a.go",
		"/generated",
		"/generated/a.go",
		"/pkg",
		"Makefile",
		"sub/Makefile",
		"sub/myMakefile",
		"x/a/b.go",
		"a/bfoo/bar.go",
		"foo/bar.go",
		"/bar.go",
		"bar.go",
		"worker/room-core.js",
		"game/src/main.js",
		"serve.mjs",
		"README.md",
		"v1.0/app.go",
		"v1x0/app.go",
		"a+b(c)|^$[0].txt",
		"aab(c)|^$[0].txt",
		"data/a,b.csv",
		"data/a.csv",
		"file1.txt",
		"file/.txt",
		"file12.txt",
		"foo",
		"foobar",
		"foo/a/b",
		"a/c/e/g/i",
		"xfooy",
	}

	for _, tc := range patterns {
		t.Run(tc.pattern, func(t *testing.T) {
			cg := compileGlob(tc.pattern)
			if tc.wantFastPath {
				if cg.kind == globKindRegex || cg.re != nil {
					t.Fatalf("compileGlob(%q) unexpectedly fell back to regex (kind=%d, re!=nil:%v)", tc.pattern, cg.kind, cg.re != nil)
				}
			} else {
				if cg.kind != globKindRegex || cg.re == nil {
					t.Fatalf("compileGlob(%q) expected regex fallback, got kind=%d", tc.pattern, cg.kind)
				}
			}

			normPat := normalizeGlobPath(tc.pattern)
			refRe, err := compileGlobRegex(normPat)
			if err != nil {
				t.Fatalf("compileGlobRegex(%q) failed: %v", normPat, err)
			}

			for _, p := range paths {
				normPath := normalizeGlobPath(p)
				want := refRe.MatchString(normPath)
				if got := cg.matchNormalized(normPath); got != want {
					t.Errorf("compileGlob(%q).matchNormalized(%q) = %v, want %v (regex=%q)", tc.pattern, normPath, got, want, refRe.String())
				}
			}
		})
	}

	// Verify compiledGlobSet file matching and directory pruning parity against regex reference.
	dirPruneCases := [][]string{
		{"vendor/**"},
		{"**/generated/**"},
		{"a/b/**/*"},
		{"./vendor/**"},
		{"src/{gen,dist}/**"},
		{"**/*.gen.go"},
		{"vendor/*"},
		{"/**"},
		{"vendor/**", "**/*.gen.go", "**/generated/**"},
	}
	dirs := []string{
		"", ".", "./", "vendor", "./vendor", "vendor2", "generated", "web/generated",
		"web/generated2", "a", "a/b", "a/b/c", "src/gen", "src/dist", "src/app", "pkg/api", "pkg",
	}
	for _, patSet := range dirPruneCases {
		set := compileGlobSet(patSet)
		for _, p := range paths {
			normPath := normalizeGlobPath(p)
			wantMatch := false
			for _, pat := range patSet {
				if pat == "" {
					continue
				}
				refRe, err := compileGlobRegex(normalizeGlobPath(pat))
				if err != nil {
					t.Fatalf("compileGlobRegex(%q): %v", pat, err)
				}
				if refRe.MatchString(normPath) {
					wantMatch = true
					break
				}
			}
			if got := set.matchNormalized(normPath); got != wantMatch {
				t.Errorf("compileGlobSet(%v).matchNormalized(%q) = %v, want %v", patSet, normPath, got, wantMatch)
			}
		}
		for _, d := range dirs {
			normDir := normalizeGlobPath(d)
			wantSkip := false
			if normDir != "" && normDir != "." {
				for _, pat := range patSet {
					if pat == "" {
						continue
					}
					dirPat := extractDirPrunePattern(normalizeGlobPath(pat))
					if dirPat == "" {
						continue
					}
					refRe, err := compileGlobRegex(dirPat)
					if err != nil {
						t.Fatalf("compileGlobRegex(%q): %v", dirPat, err)
					}
					if refRe.MatchString(normDir) {
						wantSkip = true
						break
					}
				}
			}
			if got := set.shouldSkipDirNormalized(normDir); got != wantSkip {
				t.Errorf("compileGlobSet(%v).shouldSkipDirNormalized(%q) = %v, want %v", patSet, normDir, got, wantSkip)
			}
		}
	}
}

func TestCompiledGlobBenchmarkPatternsFastPathZeroAlloc(t *testing.T) {
	_, paths, expectedMatches := build3000FileTree(t)
	pattern := "**/*.{go,ts,js}"
	ignores := []string{"vendor/**", "**/*.gen.go", "**/generated/**"}

	includeGlob := compileGlob(pattern)
	ignoreGlobs := compileGlobSet(ignores)

	if includeGlob.kind == globKindRegex || includeGlob.re != nil {
		t.Fatalf("include pattern %q fell back to regex (kind=%d)", pattern, includeGlob.kind)
	}
	if len(ignoreGlobs.matchers) != len(ignores) {
		t.Fatalf("expected %d ignore matchers, got %d", len(ignores), len(ignoreGlobs.matchers))
	}
	for i, m := range ignoreGlobs.matchers {
		if m.kind == globKindRegex || m.re != nil {
			t.Fatalf("ignore pattern %q fell back to regex (kind=%d)", ignores[i], m.kind)
		}
	}
	if len(ignoreGlobs.dirMatchers) != 2 {
		t.Fatalf("expected 2 dir prune matchers (vendor, **/generated), got %d", len(ignoreGlobs.dirMatchers))
	}
	for i, dm := range ignoreGlobs.dirMatchers {
		if dm.kind == globKindRegex || dm.re != nil {
			t.Fatalf("dir prune matcher[%d] fell back to regex (kind=%d)", i, dm.kind)
		}
	}

	normAllocs := testing.AllocsPerRun(5, func() {
		matched := 0
		for _, p := range paths {
			if ignoreGlobs.matchNormalized(p) {
				continue
			}
			if includeGlob.matchNormalized(p) {
				matched++
			}
		}
		if matched != expectedMatches {
			t.Fatalf("expected %d matched paths, got %d", expectedMatches, matched)
		}
	})
	if normAllocs != 0 {
		t.Fatalf("expected 0 allocs/run for fast-path matchNormalized over 3,000 paths, got %.0f", normAllocs)
	}

	sampleDirs := []string{"vendor", "vendor/pkg00", "web", "web/generated", "src", "src/mod06"}
	dirAllocs := testing.AllocsPerRun(5, func() {
		skipped := 0
		for _, d := range sampleDirs {
			if ignoreGlobs.shouldSkipDirNormalized(d) {
				skipped++
			}
		}
		if skipped != 2 {
			t.Fatalf("expected 2 skipped dirs, got %d", skipped)
		}
	})
	if dirAllocs != 0 {
		t.Fatalf("expected 0 allocs/run for fast-path shouldSkipDirNormalized, got %.0f", dirAllocs)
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
			if ignoreGlobs.matchNormalized(p) {
				continue
			}
			if includeGlob.matchNormalized(p) {
				matched++
			}
		}
		if matched != expectedMatches {
			b.Fatalf("expected %d matched paths, got %d", expectedMatches, matched)
		}
	}
}
