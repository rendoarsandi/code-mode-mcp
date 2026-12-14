package main

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

type lineMatch struct {
	lineNum int
	text    string
}

// referenceScanLines is the baseline per-line re.Match loop used to verify exact
// functional equivalence with grepMatcher.scanLines.
func referenceScanLines(re *regexp.Regexp, data []byte, maxHits int) []lineMatch {
	var out []lineMatch
	lineIdx := 0
	rem := data
	for {
		nl := bytes.IndexByte(rem, '\n')
		var lineBytes []byte
		if nl >= 0 {
			lineBytes = rem[:nl]
		} else {
			lineBytes = rem
		}
		if re.Match(lineBytes) {
			out = append(out, lineMatch{lineNum: lineIdx + 1, text: string(lineBytes)})
			if maxHits > 0 && len(out) >= maxHits {
				break
			}
		}
		if nl < 0 {
			break
		}
		rem = rem[nl+1:]
		lineIdx++
	}
	return out
}

func matcherScanLines(re *regexp.Regexp, data []byte, maxHits int) []lineMatch {
	m := newGrepMatcher(re)
	var out []lineMatch
	m.scanLines(data, func(lineNum int, lineBytes []byte) bool {
		out = append(out, lineMatch{lineNum: lineNum, text: string(lineBytes)})
		return maxHits <= 0 || len(out) < maxHits
	})
	return out
}

func TestGrepMatcherEquivalence(t *testing.T) {
	sparseBuf := strings.Repeat("ordinary filler line without target\n", 200) +
		"line with foo and bar\n" +
		strings.Repeat("more filler content\n", 150) +
		"foo only on this line\n" +
		strings.Repeat("trailing filler\n", 100) +
		"end foo"

	inputs := []struct {
		name string
		data string
	}{
		{name: "empty", data: ""},
		{name: "single_line_no_nl", data: "foo bar baz"},
		{name: "single_line_with_nl", data: "foo bar baz\n"},
		{name: "only_newlines", data: "\n\n\n"},
		{name: "crlf_lines", data: "first\r\nfoo\r\n  foo bar  \r\nFOO\r\nfoo\nbar\r\n"},
		{name: "multi_occ_same_line", data: "foo foo_miss foo_bar\nbar foo_bar foo\nfoo\n"},
		{name: "anchors_and_empty", data: "foo\n  foo\nfoo  \n\nbar\na\nb\nfoo_end"},
		{name: "sparse_large", data: sparseBuf},
		{name: "no_match_text", data: "alpha\nbeta\ngamma\ndelta\n"},
	}

	patterns := []struct {
		name           string
		pattern        string
		wantPrefix     string
		wantComplete   bool
		wantImpossible bool
	}{
		{name: "literal", pattern: `foo`, wantPrefix: "foo", wantComplete: true},
		{name: "literal_prefix", pattern: `foo.*bar`, wantPrefix: "foo", wantComplete: false},
		{name: "anchor_start", pattern: `^foo`, wantPrefix: "foo", wantComplete: false},
		{name: "anchor_end", pattern: `foo$`, wantPrefix: "foo", wantComplete: false},
		{name: "anchor_both", pattern: `^foo$`, wantPrefix: "foo", wantComplete: false},
		{name: "word_boundary", pattern: `\bfoo\b`, wantPrefix: "foo", wantComplete: false},
		{name: "word_boundary_escaped", pattern: `\bfoo\.bar\b`, wantPrefix: "foo.bar", wantComplete: false},
		{name: "word_boundary_capture", pattern: `\b(foo)\b`, wantPrefix: "foo", wantComplete: false},
		{name: "word_boundary_foldcase", pattern: `(?i)\bfoo\b`, wantPrefix: "", wantComplete: false},
		{name: "word_boundary_alternation", pattern: `\bfoo\b|\bbar\b`, wantPrefix: "", wantComplete: false},
		{name: "optional_only", pattern: `(?:foo)?`, wantPrefix: "", wantComplete: false},
		{name: "optional_plus_required", pattern: `(?:bar)?foo`, wantPrefix: "foo", wantComplete: false},
		{name: "word_boundary_newline_literal", pattern: "\\bfoo\nbar\\b", wantPrefix: "", wantComplete: false},
		{name: "escaped_literal", pattern: `foo\.bar`, wantPrefix: "foo.bar", wantComplete: true},
		{name: "multiline_anchor", pattern: `(?m)^foo`, wantPrefix: "foo", wantComplete: false},
		{name: "case_insensitive", pattern: `(?i)foo`, wantPrefix: "", wantComplete: false},
		{name: "alternation", pattern: `a|b`, wantPrefix: "", wantComplete: false},
		{name: "multiline_literal", pattern: "foo\nbar", wantPrefix: "", wantComplete: false, wantImpossible: true},
		{name: "empty_line", pattern: `^$`, wantPrefix: "", wantComplete: false},
		{name: "empty_pattern", pattern: ``, wantPrefix: "", wantComplete: false},
		{name: "crlf_carriage_return", pattern: "foo\r$", wantPrefix: "foo\r", wantComplete: false},
	}

	for _, pat := range patterns {
		re := regexp.MustCompile(pat.pattern)
		m := newGrepMatcher(re)
		if string(m.prefix) != pat.wantPrefix || m.complete != pat.wantComplete || m.impossible != pat.wantImpossible {
			t.Errorf("pattern %s (%q): got prefix=%q complete=%v impossible=%v; want prefix=%q complete=%v impossible=%v",
				pat.name, pat.pattern, string(m.prefix), m.complete, m.impossible,
				pat.wantPrefix, pat.wantComplete, pat.wantImpossible)
		}

		for _, in := range inputs {
			for _, maxHits := range []int{0, 1, 2, 5} {
				got := matcherScanLines(re, []byte(in.data), maxHits)
				want := referenceScanLines(re, []byte(in.data), maxHits)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("mismatch for pattern=%s (%q) input=%s maxHits=%d:\n got: %+v\nwant: %+v",
						pat.name, pat.pattern, in.name, maxHits, got, want)
				}
			}
		}
	}
}

func TestGrepMatcherNonLiteralUsesPerLineFallback(t *testing.T) {
	nonLiteralPatterns := []string{
		`(?i)nonexistent_err|fatal_crash_xyz`,
		`(?i)foo`,
		`alpha|beta`,
		`^$`,
	}
	for _, pat := range nonLiteralPatterns {
		re := regexp.MustCompile(pat)
		m := newGrepMatcher(re)
		if len(m.prefix) != 0 {
			t.Fatalf("pattern %q: expected empty prefix for per-line fallback, got %q", pat, string(m.prefix))
		}
		if m.impossible {
			t.Fatalf("pattern %q: expected impossible=false", pat)
		}
	}
}

func TestGrepToolsEndToEndEquivalence(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"pkg/a.go": "package pkg\n\nfunc Alpha() {\n\tfoo := 1\n\tfooBar := foo + 2\n\t_ = fooBar\n}\n\nfunc Beta() {\n\t// FOO uppercase\n\t// a or b\n\tfoo := 3\n\t_ = foo\n}\n",
		"pkg/b.go": "package pkg\r\n\r\nfunc Gamma() {\r\n\tfoo := 10\r\n\tfooBar := 20\r\n\t_ = foo + fooBar\r\n}\r\n",
		"pkg/c.go": "package pkg\n\nfunc Empty() {\n}\n",
	}
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Build a zip containing the same files for zip.grep testing.
	zipPath := filepath.Join(dir, "repo.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	for _, rel := range []string{"pkg/a.go", "pkg/b.go", "pkg/c.go"} {
		w, err := zw.Create(rel)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(files[rel])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zf.Close(); err != nil {
		t.Fatal(err)
	}

	// 1. Verify fs.grep across literal, literal-prefix, anchored, case-insensitive,
	// alternation, multiline-literal, empty-match, and truncation.
	grepCases := []struct {
		name     string
		code     string
		wantLen  int
		wantTrnc bool
	}{
		{
			name:     "literal_all",
			code:     `const r = fs.grep("foo", "**/*.go"); ({ len: r.length, truncated: r.truncated, first: r[0] })`,
			wantLen:  8,
			wantTrnc: false,
		},
		{
			name:     "literal_truncated",
			code:     `const r = fs.grep("foo", "**/*.go", { maxHits: 2 }); ({ len: r.length, truncated: r.truncated })`,
			wantLen:  2,
			wantTrnc: true,
		},
		{
			name:     "literal_prefix",
			code:     `const r = fs.grep("foo.*2", "**/*.go"); ({ len: r.length, truncated: r.truncated })`,
			wantLen:  2,
			wantTrnc: false,
		},
		{
			name:     "anchored_start",
			code:     `const r = fs.grep("^func ", "**/*.go"); ({ len: r.length, truncated: r.truncated })`,
			wantLen:  4,
			wantTrnc: false,
		},
		{
			name:     "case_insensitive",
			code:     `const r = fs.grep(/foo/i, "**/*.go"); ({ len: r.length, truncated: r.truncated })`,
			wantLen:  9,
			wantTrnc: false,
		},
		{
			name:     "alternation",
			code:     `const r = fs.grep("Alpha|Gamma", "**/*.go"); ({ len: r.length, truncated: r.truncated })`,
			wantLen:  2,
			wantTrnc: false,
		},
		{
			name:     "multiline_literal_zero",
			code:     `const r = fs.grep("foo\\nbar", "**/*.go"); ({ len: r.length, truncated: r.truncated })`,
			wantLen:  0,
			wantTrnc: false,
		},
		{
			name:     "empty_line_match",
			code:     `const r = fs.grep("^$", "pkg/c.go"); ({ len: r.length, truncated: r.truncated })`,
			wantLen:  2,
			wantTrnc: false,
		},
	}

	for _, tc := range grepCases {
		t.Run("fs.grep/"+tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, Code: tc.code})
			if res.Error != "" {
				t.Fatalf("code error: %s", res.Error)
			}
			m, ok := res.Result.(map[string]any)
			if !ok {
				t.Fatalf("unexpected result: %#v", res.Result)
			}
			if got := m["len"]; got != int64(tc.wantLen) {
				t.Fatalf("len=%v, want %d", got, tc.wantLen)
			}
			if got := m["truncated"]; got != tc.wantTrnc {
				t.Fatalf("truncated=%v, want %v", got, tc.wantTrnc)
			}
		})
	}

	// 2. Verify fs.grepFn multi-hit function grouping and truncation.
	resFn := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			const all = fs.grepFn("foo", "**/*.go");
			const capped = fs.grepFn("foo", "**/*.go", { maxFns: 2 });
			({
				allCount: all.length,
				allTrunc: all.truncated,
				alphaHits: Array.from(all[0].hitLines),
				alphaSym: all[0].symbol,
				betaHits: Array.from(all[1].hitLines),
				gammaHits: Array.from(all[2].hitLines),
				cappedCount: capped.length,
				cappedTrunc: capped.truncated
			})
		`,
	})
	if resFn.Error != "" {
		t.Fatalf("fs.grepFn error: %s", resFn.Error)
	}
	fnMap := resFn.Result.(map[string]any)
	if fnMap["allCount"] != int64(3) || fnMap["allTrunc"] != false {
		t.Fatalf("unexpected all grepFn result: %#v", fnMap)
	}
	if fnMap["alphaSym"] != "Alpha" {
		t.Fatalf("expected Alpha first, got %#v", fnMap["alphaSym"])
	}
	if !reflect.DeepEqual(fnMap["alphaHits"], []any{int64(4), int64(5), int64(6)}) {
		t.Fatalf("unexpected Alpha hitLines: %#v", fnMap["alphaHits"])
	}
	if !reflect.DeepEqual(fnMap["betaHits"], []any{int64(12), int64(13)}) {
		t.Fatalf("unexpected Beta hitLines: %#v", fnMap["betaHits"])
	}
	if !reflect.DeepEqual(fnMap["gammaHits"], []any{int64(4), int64(5), int64(6)}) {
		t.Fatalf("unexpected Gamma hitLines: %#v", fnMap["gammaHits"])
	}
	if fnMap["cappedCount"] != int64(2) || fnMap["cappedTrunc"] != true {
		t.Fatalf("unexpected capped grepFn result: %#v", fnMap)
	}

	// 3. Verify grepZipArchive directly against referenceScanLines for all pattern types.
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()

	for _, pat := range []string{`foo`, `foo.*2`, `^func `, `(?i)foo`, `Alpha|Gamma`, "foo\nbar", `^$`} {
		re := regexp.MustCompile(pat)
		hits, truncated, _, _, err := grepZipArchive(context.Background(), nil, &zr.Reader, re, compileGlob("**/*.go"), compileGlobSet(nil), 200, false)
		if err != nil {
			t.Fatalf("grepZipArchive(%q) error: %v", pat, err)
		}
		if truncated {
			t.Fatalf("grepZipArchive(%q) unexpectedly truncated", pat)
		}
		var want []zipGrepHit
		for _, rel := range []string{"pkg/a.go", "pkg/b.go", "pkg/c.go"} {
			for _, m := range referenceScanLines(re, []byte(files[rel]), 0) {
				trimmed := strings.TrimSpace(m.text)
				if len(trimmed) > 200 {
					trimmed = trimmed[:200] + "..."
				}
				want = append(want, zipGrepHit{Entry: rel, Line: m.lineNum, Text: trimmed})
			}
		}
		if len(want) == 0 && len(hits) == 0 {
			continue
		}
		if !reflect.DeepEqual(hits, want) {
			t.Fatalf("grepZipArchive(%q) mismatch:\n got: %+v\nwant: %+v", pat, hits, want)
		}
	}
}

func makeBenchBuffer(lines int) []byte {
	var b strings.Builder
	for i := range lines {
		fmt.Fprintf(&b, "\tv += HelperWork(x + %d) // ordinary benchmark line %04d\n", i, i)
	}
	return []byte(b.String())
}

func BenchmarkGrepMatcher_NonLiteral_ZeroMatch(b *testing.B) {
	buf := makeBenchBuffer(400)
	re := regexp.MustCompile(`(?i)nonexistent_err|fatal_crash_xyz`)
	m := newGrepMatcher(re)

	b.Run("grepMatcher", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			hits := 0
			m.scanLines(buf, func(int, []byte) bool {
				hits++
				return true
			})
			if hits != 0 {
				b.Fatalf("expected 0 hits, got %d", hits)
			}
		}
	})

	b.Run("referencePerLine", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			hits := 0
			rem := buf
			for {
				nl := bytes.IndexByte(rem, '\n')
				var lineBytes []byte
				if nl >= 0 {
					lineBytes = rem[:nl]
				} else {
					lineBytes = rem
				}
				if re.Match(lineBytes) {
					hits++
				}
				if nl < 0 {
					break
				}
				rem = rem[nl+1:]
			}
			if hits != 0 {
				b.Fatalf("expected 0 hits, got %d", hits)
			}
		}
	})
}
