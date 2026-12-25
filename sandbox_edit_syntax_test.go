package main

import (
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func buildLargeValidGoFixture(numFuncs int) string {
	var sb strings.Builder
	sb.WriteString("// MARKER_A\n")
	sb.WriteString("package fixture\n\n")
	sb.WriteString("import (\n\t\"fmt\"\n)\n\n")
	for i := range numFuncs {
		fmt.Fprintf(&sb, "func fn%03d(x int) int {\n\t// comment %d\n\tv := x + %d\n\t_ = fmt.Sprint(v)\n\treturn v\n}\n\n", i, i, i)
	}
	return sb.String()
}

func TestScopedGoSyntaxValidEdits(t *testing.T) {
	base := buildLargeValidGoFixture(40)

	cases := []struct {
		name string
		next string
	}{
		{
			name: "edit_inside_single_func",
			next: strings.Replace(base, "v := x + 20", "v := x * 20", 1),
		},
		{
			name: "comment_before_package",
			next: strings.Replace(base, "// MARKER_A", "// MARKER_B", 1),
		},
		{
			name: "comment_between_declarations",
			next: strings.Replace(base, "\nfunc fn015(", "\n// between decls\nfunc fn015(", 1),
		},
		{
			name: "edit_spanning_two_funcs",
			next: strings.Replace(
				strings.Replace(base, "v := x + 10", "v := x + 100", 1),
				"v := x + 11", "v := x + 111", 1,
			),
		},
		{
			name: "delete_entire_func",
			next: strings.Replace(base, "func fn025(x int) int {\n\t// comment 25\n\tv := x + 25\n\t_ = fmt.Sprint(v)\n\treturn v\n}\n\n", "", 1),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkEditedFileSyntaxCandidate(syntaxCandidate{
				rel:         "pkg/sample.go",
				orig:        []byte(base),
				origExisted: true,
				data:        []byte(tc.next),
			})
			if got != "" {
				t.Fatalf("expected no warning, got %q", got)
			}
		})
	}
}

func TestScopedGoSyntaxLexicalErrorsAndHints(t *testing.T) {
	base := buildLargeValidGoFixture(30)

	cases := []struct {
		name     string
		next     string
		wantHint bool
	}{
		{
			name:     "unterminated_string",
			next:     strings.Replace(base, "_ = fmt.Sprint(v)", `_ = fmt.Sprint("unterminated)`, 1),
			wantHint: true,
		},
		{
			name:     "newline_in_string",
			next:     strings.Replace(base, "_ = fmt.Sprint(v)", "_ = fmt.Sprint(\"line1\nline2\")", 1),
			wantHint: true,
		},
		{
			name:     "illegal_character",
			next:     strings.Replace(base, "v := x + 15", "v := x @ 15", 1),
			wantHint: true,
		},
		{
			name:     "unterminated_block_comment",
			next:     strings.Replace(base, "// comment 12", "/* unclosed comment", 1),
			wantHint: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := "pkg/lex.go"
			got := checkEditedFileSyntaxCandidate(syntaxCandidate{
				rel:         rel,
				orig:        []byte(base),
				origExisted: true,
				data:        []byte(tc.next),
			})
			want := parseAndFormatGoSyntaxError(rel, []byte(tc.next))
			if got != want {
				t.Fatalf("diagnostic mismatch:\ngot:  %q\nwant: %q", got, want)
			}
			if got == "" {
				t.Fatalf("expected non-empty syntax warning")
			}
			if tc.wantHint && !strings.Contains(got, "String.raw") {
				t.Fatalf("expected JS escape hint in %q", got)
			}
		})
	}
}

func TestScopedGoSyntaxUnbalancedDelimiters(t *testing.T) {
	base := buildLargeValidGoFixture(30)

	cases := []struct {
		name string
		next string
	}{
		{
			name: "missing_closing_brace",
			next: strings.Replace(base, "return v\n}\n\nfunc fn018(", "return v\n\nfunc fn018(", 1),
		},
		{
			name: "extra_closing_brace",
			next: strings.Replace(base, "return v\n}\n\nfunc fn018(", "return v\n}}\n\nfunc fn018(", 1),
		},
		{
			name: "mismatched_paren_bracket",
			next: strings.Replace(base, "_ = fmt.Sprint(v)", "_ = fmt.Sprint(v]", 1),
		},
		{
			name: "unclosed_paren",
			next: strings.Replace(base, "func fn010(x int) int {", "func fn010(x int int {", 1),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := "pkg/delim.go"
			got := checkEditedFileSyntaxCandidate(syntaxCandidate{
				rel:         rel,
				orig:        []byte(base),
				origExisted: true,
				data:        []byte(tc.next),
			})
			want := parseAndFormatGoSyntaxError(rel, []byte(tc.next))
			if got != want {
				t.Fatalf("diagnostic mismatch:\ngot:  %q\nwant: %q", got, want)
			}
			if got == "" {
				t.Fatalf("expected non-empty syntax warning")
			}
		})
	}
}

func TestScopedGoSyntaxGrammarErrorsAndLineMapping(t *testing.T) {
	base := buildLargeValidGoFixture(50)
	// Also include a same-line multi-declaration line to verify non-column-1 //line mapping.
	base += "var inlineA = 1; func inlineBad(x int) int { return x + 1 }\n"

	cases := []struct {
		name string
		next string
	}{
		{
			name: "broken_if_condition_deep_in_file",
			next: strings.Replace(base, "v := x + 42", "if { v := x + 42 }", 1),
		},
		{
			name: "pure_deletion_missing_rhs",
			next: strings.Replace(base, "v := x + 33", "v := ", 1),
		},
		{
			name: "broken_return_commas",
			next: strings.Replace(base, "return v\n}\n\nfunc fn030(", "return v, , 1\n}\n\nfunc fn030(", 1),
		},
		{
			name: "non_col1_declaration_error",
			next: strings.Replace(base, "return x + 1", "return x + +", 1),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := "internal/deep/target.go"
			got := checkEditedFileSyntaxCandidate(syntaxCandidate{
				rel:         rel,
				orig:        []byte(base),
				origExisted: true,
				data:        []byte(tc.next),
			})
			want := parseAndFormatGoSyntaxError(rel, []byte(tc.next))
			if got != want {
				t.Fatalf("line-mapped diagnostic mismatch:\ngot:  %q\nwant: %q", got, want)
			}
			if !strings.HasPrefix(got, rel+":") {
				t.Fatalf("expected warning to start with %q, got %q", rel+":", got)
			}
		})
	}
}

func TestScopedGoSyntaxHeaderAndStructuralFallbacks(t *testing.T) {
	base := buildLargeValidGoFixture(30)

	cases := []struct {
		name        string
		orig        []byte
		origExisted bool
		next        string
		wantErr     bool
	}{
		{
			name:        "broken_package_header",
			orig:        []byte(base),
			origExisted: true,
			next:        strings.Replace(base, "package fixture", "package 123", 1),
			wantErr:     true,
		},
		{
			name:        "broken_import_header",
			orig:        []byte(base),
			origExisted: true,
			next:        strings.Replace(base, "\"fmt\"", "fmt", 1),
			wantErr:     true,
		},
		{
			name:        "misplaced_import_after_func",
			orig:        []byte(base),
			origExisted: true,
			next:        strings.Replace(base, "func fn015(", "import \"os\"\nfunc fn015(", 1),
			wantErr:     true,
		},
		{
			name:        "brace_on_next_line_ambiguous_boundary",
			orig:        []byte(base),
			origExisted: true,
			next:        strings.Replace(base, "func fn012(x int) int {", "func fn012(x int) int\n{", 1),
			wantErr:     true,
		},
		{
			name:        "new_go_file_valid",
			orig:        nil,
			origExisted: false,
			next:        "package fresh\n\nfunc Hello() int { return 42 }\n",
			wantErr:     false,
		},
		{
			name:        "new_go_file_broken",
			orig:        nil,
			origExisted: false,
			next:        "package fresh\n\nfunc Broken( {\n",
			wantErr:     true,
		},
		{
			name:        "more_than_half_file_modified",
			orig:        []byte("package p\nfunc a() {}\n"),
			origExisted: true,
			next:        "package p\nfunc a() {}\nfunc b() { if { } }\nfunc c() { _ = 1 }\nfunc d() { _ = 2 }\n",
			wantErr:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := "pkg/fallback.go"
			got := checkEditedFileSyntaxCandidate(syntaxCandidate{
				rel:         rel,
				orig:        tc.orig,
				origExisted: tc.origExisted,
				data:        []byte(tc.next),
			})
			want := parseAndFormatGoSyntaxError(rel, []byte(tc.next))
			if got != want {
				t.Fatalf("fallback diagnostic mismatch:\ngot:  %q\nwant: %q", got, want)
			}
			if tc.wantErr && got == "" {
				t.Fatalf("expected non-empty warning")
			}
			if !tc.wantErr && got != "" {
				t.Fatalf("expected no warning, got %q", got)
			}
		})
	}
}

func TestCheckEditedFilesSyntaxParallelEarlyStop(t *testing.T) {
	// Use 2 workers to exercise the parallel worker pool while guaranteeing at most
	// maxSyntaxCheckWarnings + (workers - 1) = 11 candidates can be claimed out of 15.
	prevProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prevProcs)

	const totalBroken = 15
	candidates := make([]syntaxCandidate, totalBroken)
	for i := range totalBroken {
		candidates[i] = syntaxCandidate{
			rel:         fmt.Sprintf("broken_%02d.go", i),
			origExisted: false,
			data:        []byte(fmt.Sprintf("package demo\nfunc broken%02d( {\n", i)),
		}
	}

	var checked atomic.Int64
	hook := func(_ string) {
		checked.Add(1)
	}
	syntaxCheckCandidateHook.Store(&hook)
	defer func() {
		syntaxCheckCandidateHook.Store(nil)
	}()

	warnings := checkEditedFilesSyntaxParallel(candidates)
	if len(warnings) != maxSyntaxCheckWarnings {
		t.Fatalf("expected %d warnings, got %d: %v", maxSyntaxCheckWarnings, len(warnings), warnings)
	}
	for i, warn := range warnings {
		wantPrefix := fmt.Sprintf("broken_%02d.go:", i)
		if !strings.HasPrefix(warn, wantPrefix) {
			t.Fatalf("warning[%d] order mismatch: got %q, want prefix %q", i, warn, wantPrefix)
		}
	}
	if gotChecked := checked.Load(); gotChecked >= totalBroken {
		t.Fatalf("expected parallel workers to stop early before checking all %d candidates, checked %d", totalBroken, gotChecked)
	}
}

func TestScopedGoSyntaxUTF8BOM(t *testing.T) {
	base := "\xef\xbb\xbf" + buildLargeValidGoFixture(30)

	// Valid edit in BOM-prefixed file should scan cleanly with zero warnings.
	validNext := strings.Replace(base, "v := x + 15", "v := x * 15", 1)
	var declBuf [64]goDeclSpan
	summary := scanGoFileStructure([]byte(validNext), declBuf[:0])
	if !summary.ok {
		t.Fatalf("expected scanGoFileStructure to accept UTF-8 BOM file")
	}
	if len(summary.decls) != 30 {
		t.Fatalf("expected 30 decls, got %d", len(summary.decls))
	}
	if got := checkEditedFileSyntaxCandidate(syntaxCandidate{
		rel:         "pkg/bom.go",
		orig:        []byte(base),
		origExisted: true,
		data:        []byte(validNext),
	}); got != "" {
		t.Fatalf("expected no warning for valid BOM edit, got %q", got)
	}

	// Syntax error deep in a BOM-prefixed file must match full-file parser diagnostics.
	badNext := strings.Replace(base, "v := x + 20", "if { v := x + 20 }", 1)
	got := checkEditedFileSyntaxCandidate(syntaxCandidate{
		rel:         "pkg/bom.go",
		orig:        []byte(base),
		origExisted: true,
		data:        []byte(badNext),
	})
	want := parseAndFormatGoSyntaxError("pkg/bom.go", []byte(badNext))
	if got != want || got == "" {
		t.Fatalf("BOM diagnostic mismatch:\ngot:  %q\nwant: %q", got, want)
	}

	// Same-line declaration on line 1 after UTF-8 BOM must preserve exact column mapping.
	line1Orig := "\xef\xbb\xbfpackage p; func f() { _ = 1 }\n" + strings.Repeat("func pad() {}\n", 10)
	line1Bad := strings.Replace(line1Orig, "_ = 1", "if { _ = 1 }", 1)
	gotLine1 := checkEditedFileSyntaxCandidate(syntaxCandidate{
		rel:         "pkg/bom_line1.go",
		orig:        []byte(line1Orig),
		origExisted: true,
		data:        []byte(line1Bad),
	})
	wantLine1 := parseAndFormatGoSyntaxError("pkg/bom_line1.go", []byte(line1Bad))
	if gotLine1 != wantLine1 || gotLine1 == "" {
		t.Fatalf("BOM line-1 diagnostic mismatch:\ngot:  %q\nwant: %q", gotLine1, wantLine1)
	}
}

func TestScopedGoSyntaxLineDirectivesFallback(t *testing.T) {
	base := buildLargeValidGoFixture(30)

	cases := []struct {
		name      string
		directive string
		wantFile  string
	}{
		{
			name:      "slash_slash_line_directive",
			directive: "//line virtual_line.go:100\n",
			wantFile:  "pkg/virtual_line.go:",
		},
		{
			name:      "block_comment_line_directive",
			directive: "/*line virtual_block.go:200*/\n",
			wantFile:  "pkg/virtual_block.go:",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origWithDir := strings.Replace(base, "func fn015(", tc.directive+"func fn015(", 1)
			badWithDir := strings.Replace(origWithDir, "v := x + 15", "if { v := x + 15 }", 1)

			var declBuf [64]goDeclSpan
			if summary := scanGoFileStructure([]byte(badWithDir), declBuf[:0]); summary.ok {
				t.Fatalf("expected scanGoFileStructure to reject %s and trigger full-file fallback", tc.name)
			}

			rel := "pkg/directive.go"
			got := checkEditedFileSyntaxCandidate(syntaxCandidate{
				rel:         rel,
				orig:        []byte(origWithDir),
				origExisted: true,
				data:        []byte(badWithDir),
			})
			want := parseAndFormatGoSyntaxError(rel, []byte(badWithDir))
			if got != want || got == "" {
				t.Fatalf("directive diagnostic mismatch:\ngot:  %q\nwant: %q", got, want)
			}
			if !strings.HasPrefix(got, tc.wantFile) {
				t.Fatalf("expected directive-mapped filename prefix %q, got %q", tc.wantFile, got)
			}
		})
	}
}

func TestScopedGoSyntaxInvalidEscapesAndNumbers(t *testing.T) {
	base := buildLargeValidGoFixture(30)

	cases := []struct {
		name string
		next string
	}{
		{
			name: "invalid_string_escape_unknown",
			next: strings.Replace(base, "_ = fmt.Sprint(v)", `_ = fmt.Sprint("\z")`, 1),
		},
		{
			name: "invalid_string_escape_short_hex",
			next: strings.Replace(base, "_ = fmt.Sprint(v)", `_ = fmt.Sprint("\x1")`, 1),
		},
		{
			name: "invalid_string_escape_short_unicode",
			next: strings.Replace(base, "_ = fmt.Sprint(v)", `_ = fmt.Sprint("\u123")`, 1),
		},
		{
			name: "invalid_string_escape_max_rune",
			next: strings.Replace(base, "_ = fmt.Sprint(v)", `_ = fmt.Sprint("\U00110000")`, 1),
		},
		{
			name: "invalid_rune_escape_octal_overflow",
			next: strings.Replace(base, "_ = fmt.Sprint(v)", `_ = fmt.Sprint('\777')`, 1),
		},
		{
			name: "invalid_octal_literal",
			next: strings.Replace(base, "v := x + 15", "v := x + 08", 1),
		},
		{
			name: "invalid_binary_literal",
			next: strings.Replace(base, "v := x + 15", "v := x + 0b2", 1),
		},
		{
			name: "invalid_prefixed_octal_literal",
			next: strings.Replace(base, "v := x + 15", "v := x + 0o8", 1),
		},
		{
			name: "invalid_double_underscore_number",
			next: strings.Replace(base, "v := x + 15", "v := x + 1__2", 1),
		},
		{
			name: "invalid_hex_float_missing_exponent",
			next: strings.Replace(base, "v := x + 15", "v := x + int(0x1.0)", 1),
		},
		{
			name: "invalid_exponent_missing_digits",
			next: strings.Replace(base, "v := x + 15", "v := x + int(1e)", 1),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var declBuf [64]goDeclSpan
			if summary := scanGoFileStructure([]byte(tc.next), declBuf[:0]); summary.ok {
				t.Fatalf("expected scanGoFileStructure to reject %s", tc.name)
			}
			rel := "pkg/literals.go"
			got := checkEditedFileSyntaxCandidate(syntaxCandidate{
				rel:         rel,
				orig:        []byte(base),
				origExisted: true,
				data:        []byte(tc.next),
			})
			want := parseAndFormatGoSyntaxError(rel, []byte(tc.next))
			if got != want || got == "" {
				t.Fatalf("diagnostic mismatch:\ngot:  %q\nwant: %q", got, want)
			}
		})
	}
}

func TestScopedGoSyntaxExplicitSemicolons(t *testing.T) {
	base := "package semi; import \"fmt\";\n" +
		"var a = 1; func first(x int) int { _ = fmt.Sprint(x); return x + a }; func second(y int) int { return y + 2 };\n" +
		strings.Repeat("func pad(v int) int { return v }\n", 15)

	var declBuf [64]goDeclSpan
	summary := scanGoFileStructure([]byte(base), declBuf[:0])
	if !summary.ok {
		t.Fatalf("expected scanGoFileStructure to accept explicit semicolons")
	}
	if gotHeader := base[summary.pkgStart:summary.headerEnd]; gotHeader != `package semi; import "fmt";` {
		t.Fatalf("unexpected header span %q", gotHeader)
	}
	if len(summary.decls) != 18 {
		t.Fatalf("expected 18 decls, got %d", len(summary.decls))
	}
	if gotDecl0 := base[summary.decls[0].start:summary.decls[0].end]; gotDecl0 != "var a = 1;" {
		t.Fatalf("unexpected decl[0] span %q", gotDecl0)
	}
	if gotDecl1 := base[summary.decls[1].start:summary.decls[1].end]; gotDecl1 != "func first(x int) int { _ = fmt.Sprint(x); return x + a };" {
		t.Fatalf("unexpected decl[1] span %q", gotDecl1)
	}
	if summary.decls[1].startLine != 2 || summary.decls[2].startLine != 2 {
		t.Fatalf("unexpected start lines for same-line decls: %d, %d", summary.decls[1].startLine, summary.decls[2].startLine)
	}

	// Valid edit inside an explicit-semicolon declaration.
	validNext := strings.Replace(base, "return y + 2", "return y + 3", 1)
	if got := checkEditedFileSyntaxCandidate(syntaxCandidate{
		rel:         "pkg/semi.go",
		orig:        []byte(base),
		origExisted: true,
		data:        []byte(validNext),
	}); got != "" {
		t.Fatalf("expected no warning for valid explicit-semicolon edit, got %q", got)
	}

	// Invalid edit inside the third declaration on line 2 must report exact line and column.
	badNext := strings.Replace(base, "return y + 2", "if { return y + 2 }", 1)
	got := checkEditedFileSyntaxCandidate(syntaxCandidate{
		rel:         "pkg/semi.go",
		orig:        []byte(base),
		origExisted: true,
		data:        []byte(badNext),
	})
	want := parseAndFormatGoSyntaxError("pkg/semi.go", []byte(badNext))
	if got != want || got == "" {
		t.Fatalf("explicit semicolon diagnostic mismatch:\ngot:  %q\nwant: %q", got, want)
	}
}

func TestScanGoFileStructureZeroAllocs(t *testing.T) {
	if summary := scanGoFileStructure(nil, nil); summary.ok {
		t.Fatalf("expected empty input to return ok=false")
	}

	data := []byte(buildLargeValidGoFixture(40))
	var declBuf [64]goDeclSpan
	var lastSummary goScanSummary
	allocs := testing.AllocsPerRun(50, func() {
		lastSummary = scanGoFileStructure(data, declBuf[:0])
	})
	if !lastSummary.ok || len(lastSummary.decls) != 40 {
		t.Fatalf("unexpected scan summary: ok=%v decls=%d", lastSummary.ok, len(lastSummary.decls))
	}
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op in scanGoFileStructure, got %.1f", allocs)
	}
}
