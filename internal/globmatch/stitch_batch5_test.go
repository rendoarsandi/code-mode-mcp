package globmatch

import (
	"slices"
	"testing"
)

func TestStitchBatch5BraceGlobsNoRegexAndMultiRootPrefixes(t *testing.T) {
	patterns := []struct {
		pat          string
		wantPrefixes []string
		samples      []string
	}{
		{
			pat:          "{*.go,*.ts}",
			wantPrefixes: nil,
			samples:      []string{"main.go", "app.ts", "README.md", "pkg/a.go", "pkg/b.ts"},
		},
		{
			pat:          "{cmd,internal}/**/*.go",
			wantPrefixes: []string{"cmd", "internal"},
			samples:      []string{"cmd/bench/main.go", "internal/globmatch/globmatch.go", "bench/live.go", "main.go", "cmd/a.go"},
		},
		{
			pat:          "src/{api,web}/*.{ts,tsx}",
			wantPrefixes: []string{"src/api", "src/web"},
			samples:      []string{"src/api/client.ts", "src/web/App.tsx", "src/cli/main.ts", "src/api/nested/x.ts"},
		},
		{
			pat:          "{cmd,cmd/bench}/**/*.go",
			wantPrefixes: []string{"cmd"},
			samples:      []string{"cmd/bench/main.go", "cmd/foo.go", "internal/a.go"},
		},
		{
			pat:          "**/{*_test.go,*.spec.ts}",
			wantPrefixes: nil,
			samples:      []string{"main_test.go", "pkg/foo_test.go", "ui/app.spec.ts", "pkg/foo.go"},
		},
	}

	for _, tc := range patterns {
		t.Run(tc.pat, func(t *testing.T) {
			g := Compile(tc.pat)
			if g.IsRegex() {
				t.Fatalf("Compile(%q) unexpectedly fell back to regex", tc.pat)
			}
			gotPrefixes := g.StaticPrefixes()
			if !slices.Equal(gotPrefixes, tc.wantPrefixes) {
				t.Fatalf("Compile(%q).StaticPrefixes() = %v, want %v", tc.pat, gotPrefixes, tc.wantPrefixes)
			}
			re, err := compileGlobRegex(NormalizePath(tc.pat))
			if err != nil {
				t.Fatalf("compileGlobRegex(%q): %v", tc.pat, err)
			}
			for _, s := range tc.samples {
				got := g.MatchNormalized(s)
				want := re.MatchString(s)
				if got != want {
					t.Fatalf("Compile(%q).MatchNormalized(%q) = %v, want %v (regex parity)", tc.pat, s, got, want)
				}
			}
		})
	}
}
