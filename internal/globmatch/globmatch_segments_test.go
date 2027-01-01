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
