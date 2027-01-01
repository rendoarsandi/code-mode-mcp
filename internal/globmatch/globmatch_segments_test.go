package globmatch

import "testing"

func TestGlobSegmentsParityWithRegex(t *testing.T) {
	patterns := []string{
		"**/internal/*.go",
		"src/*/*/*.go",
		"pkg/*/dir_01/*.go",
		"a/**/b/**/c/*.go",
		"a/**",
		"a/**/",
		"a/**/**",
		"**/b",
		"**/",
		"a/**/b",
		"a/b?/c*.go",
		"a/*b*c*/*.go",
		"a/caf?/*.go",
		"dir[0]/a+b/(c)|d$^/*.go",
		"**/foo/*bar*/baz?.ts",
		"a//b/*.go",
		"/abs/*/file.go",
		"*/*/*",
		"**/*/*.go",
		"a/b/c",
	}
	paths := []string{
		"",
		"a",
		"a/",
		"a/b",
		"a/b/",
		"a/b/c",
		"a/b/c/d.go",
		"a/x/b/y/c/z.go",
		"a/b/c/z.go",
		"internal/foo.go",
		"pkg/internal/foo.go",
		"pkg/sub/internal/foo.go",
		"pkg/sub/internal/nested/foo.go",
		"src/a/b/c.go",
		"src/a/b/c/d.go",
		"src/a/b.go",
		"pkg/sub_01/dir_01/file_001.go",
		"pkg/sub_01/dir_02/file_001.go",
		"b",
		"x/b",
		"x/y/b",
		"xb",
		"a/bx/c.go",
		"a/bxx/c.go",
		"a/b/c.go",
		"a/xbycz/d.go",
		"a/café/x.go",
		"a/cafe/x.go",
		"a/caf/x.go",
		"dir[0]/a+b/(c)|d$^/x.go",
		"foo/xbarx/baz1.ts",
		"x/foo/bar/baz12.ts",
		"a//b/x.go",
		"/abs/dir/file.go",
		"x/y/z",
		"x/y",
		"a/b/c.go",
		"a/c.go",
		"c.go",
	}
	for _, pat := range patterns {
		g := Compile(pat)
		if g.kind == globKindRegex {
			t.Fatalf("pattern %q fell back to globKindRegex", pat)
		}
		re, err := compileGlobRegex(NormalizePath(pat))
		if err != nil {
			t.Fatalf("compileGlobRegex(%q): %v", pat, err)
		}
		for _, p := range paths {
			got := g.MatchNormalized(p)
			want := re.MatchString(p)
			if got != want {
				t.Fatalf("parity mismatch for pat=%q path=%q: got=%v want=%v (kind=%d)", pat, p, got, want, g.kind)
			}
		}
	}

	// Verify mixed "**" inside segment still falls back safely and matches regex.
	for _, pat := range []string{"a**b/*.go", "foo**.go"} {
		g := Compile(pat)
		re, _ := compileGlobRegex(NormalizePath(pat))
		for _, p := range []string{"ab/x.go", "axxb/x.go", "a/b/x.go", "foo.go", "foo/bar.go"} {
			if got, want := g.MatchNormalized(p), re.MatchString(p); got != want {
				t.Fatalf("mixed fallback mismatch pat=%q path=%q: got=%v want=%v", pat, p, got, want)
			}
		}
	}
}

func TestUTF8StarBacktrackParityAndWindowsNormalize(t *testing.T) {
	utf8Cases := []struct {
		pat  string
		path string
		want bool
	}{
		{"*??ab", "中ab", false},
		{"*??ab", "🚀ab", false},
		{"a/*??ab", "a/中ab", false},
		{"a/*??xy", "a/中xy", false},
		{"*??ab", "éab", false},
		{"*??ab", "中xab", true},
		{"*??ab", "🚀éab", true},
		{"*??ab", "aab", false},
		{"*é", "èé", true},
		{"*é", "é", true},
		{"*è", "é", false},
		{"*??ab", "\xff\xfeab", true},
		{"*??ab", "\xc3ab", false},
	}
	for _, tc := range utf8Cases {
		g := Compile(tc.pat)
		if g.kind == globKindRegex {
			t.Fatalf("pattern %q fell back to regex", tc.pat)
		}
		re, err := compileGlobRegex(NormalizePath(tc.pat))
		if err != nil {
			t.Fatalf("compileGlobRegex(%q): %v", tc.pat, err)
		}
		got := g.MatchNormalized(tc.path)
		reWant := re.MatchString(tc.path)
		if got != tc.want || got != reWant {
			t.Fatalf("pat=%q path=%q: got=%v want=%v regex=%v", tc.pat, tc.path, got, tc.want, reWant)
		}
	}

	winCases := []struct {
		in         string
		wantNorm   string
		wantLit    string
		wantPrefix string
	}{
		{`.\src\*.go`, "src/*.go", "", "src"},
		{`.\**\*.go`, "**/*.go", "", ""},
		{`.\`, "", "", ""},
		{`.\src\main.go`, "src/main.go", "src/main.go", "src"},
		{`..\src\*.go`, "../src/*.go", "", ""},
		{`.gitignore`, ".gitignore", ".gitignore", ""},
		{`pkg/./handler.go`, "pkg/./handler.go", "", ""},
	}
	for _, tc := range winCases {
		norm := normalizePathWithSep(tc.in, '\\')
		if norm != tc.wantNorm {
			t.Fatalf("normalizePathWithSep(%q, '\\\\') = %q, want %q", tc.in, norm, tc.wantNorm)
		}
		lit, prefix := analyzeGlobPrefix(norm)
		if lit != tc.wantLit || prefix != tc.wantPrefix {
			t.Fatalf("analyzeGlobPrefix(%q) = (%q, %q), want (%q, %q)", norm, lit, prefix, tc.wantLit, tc.wantPrefix)
		}
		if tc.in == `.\src\*.go` {
			g := Compile(norm)
			if !g.MatchNormalized("src/main.go") {
				t.Fatalf("expected %q (norm %q) to match src/main.go", tc.in, norm)
			}
		}
		if tc.in == `.\` {
			g := Compile(norm)
			if g.kind != globKindMatchAll {
				t.Fatalf("expected empty normalized pattern to compile as globKindMatchAll, got %d", g.kind)
			}
		}
	}
}
