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
	prefilteredPatterns := []string{
		`(?i)nonexistent_err|fatal_crash_xyz`,
		`(?i)foo`,
		`alpha|beta`,
		`(?i)\bfoo\b`,
		`\bfoo\b|\bbar\b`,
		`foo|(?i)bar`,
		`aa01|bb02|cc03|dd04|ee05|ff06|gg07|hh08|ii09|jj10|kk11|ll12|mm13|nn14|oo15|pp16`,
	}
	for _, pat := range prefilteredPatterns {
		re := regexp.MustCompile(pat)
		m := newGrepMatcher(re)
		if len(m.prefix) != 0 {
			t.Fatalf("pattern %q: expected empty prefix, got %q", pat, string(m.prefix))
		}
		if len(m.prefilter) == 0 {
			t.Fatalf("pattern %q: expected active prefilter, got none", pat)
		}
		if m.impossible {
			t.Fatalf("pattern %q: expected impossible=false", pat)
		}
	}

	fallbackPatterns := []string{
		`^$`,
		`foo|.*`,
		`foo|`,
		`(?i)k`,
		`(?i)s`,
		`(?i)ks`,
		`(?i)é`,
		"foo\nbar|baz",
		`aa01|bb02|cc03|dd04|ee05|ff06|gg07|hh08|ii09|jj10|kk11|ll12|mm13|nn14|oo15|pp16|qq17`,
		`(aa01|bb02|cc03|dd04|ee05|ff06|gg07|hh08|ii09)|(jj10|kk11|ll12|mm13|nn14|oo15|pp16|qq17)`,
	}
	for _, pat := range fallbackPatterns {
		re := regexp.MustCompile(pat)
		m := newGrepMatcher(re)
		if len(m.prefix) != 0 {
			t.Fatalf("pattern %q: expected empty prefix for per-line fallback, got %q", pat, string(m.prefix))
		}
		if len(m.prefilter) != 0 {
			t.Fatalf("pattern %q: expected empty prefilter for per-line fallback, got %d entries", pat, len(m.prefilter))
		}
		if m.impossible {
			t.Fatalf("pattern %q: expected impossible=false", pat)
		}
	}
}

func TestGrepMatcherPrefilterEquivalence(t *testing.T) {
	inputs := []struct {
		name string
		data string
	}{
		{
			name: "unicode_simple_fold_edges",
			data: "ordinary ascii line\n" +
				"kelvin sign: \u212Ailo and ta\u017F\u212A\n" +
				"long s: \u017Ftatus and te\u017Ft\n" +
				"only kelvin \u212A here\n" +
				"only long s \u017F here\n" +
				"CAFÉ au lait and café noir\n" +
				"greek ΑΒΓ and αβγ\n" +
				"TASK and TEST\n",
		},
		{
			name: "mixed_alternations_and_crlf",
			data: "Alpha first\r\n" +
				"  foo_decoy BAR  \r\n" +
				"bar only\r\n" +
				"FOO and bar\n" +
				"gamma\r\n" +
				"GAMMA\n" +
				"hh08 hit\n" +
				"qq17 hit\n" +
				"\u212A123_456 marker\n" +
				"trailing a and AB",
		},
		{
			name: "empty",
			data: "",
		},
		{
			name: "only_newlines",
			data: "\n\n\n",
		},
	}

	patterns := []struct {
		name          string
		pattern       string
		wantPrefilter bool
	}{
		{name: "fold_kelvin_only", pattern: `(?i)k`, wantPrefilter: false},
		{name: "fold_long_s_only", pattern: `(?i)s`, wantPrefilter: false},
		{name: "fold_kelvin_and_s", pattern: `(?i)task`, wantPrefilter: true},
		{name: "fold_kelvin_prefix", pattern: `(?i)kilo`, wantPrefilter: true},
		{name: "fold_long_s_middle", pattern: `(?i)test`, wantPrefilter: true},
		{name: "fold_long_s_start", pattern: `(?i)status`, wantPrefilter: true},
		{name: "fold_non_ascii_suffix", pattern: `(?i)café`, wantPrefilter: true},
		{name: "fold_non_ascii_only", pattern: `(?i)αβγ`, wantPrefilter: false},
		{name: "fold_non_letter_run", pattern: `(?i)k123_456`, wantPrefilter: true},
		{name: "fold_single_letter", pattern: `(?i)a`, wantPrefilter: true},
		{name: "fold_two_letters", pattern: `(?i)ab`, wantPrefilter: true},
		{name: "mixed_case_alternation", pattern: `foo|(?i)bar`, wantPrefilter: true},
		{name: "anchored_mixed_alternation", pattern: `^Alpha|(?i)gamma$`, wantPrefilter: true},
		{name: "word_boundary_fold_alt", pattern: `(?i)\bfoo\b|\bbar\b`, wantPrefilter: true},
		{name: "fold_concat_with_alt", pattern: `(?i)(?:foo|bar)baz`, wantPrefilter: true},
		{name: "fold_plus_alt", pattern: `(?i)(?:foo|bar)+`, wantPrefilter: true},
		{name: "fold_with_newline_split", pattern: "(?i)foo\nbar|gamma", wantPrefilter: true},
		{name: "cap_16_branches", pattern: `aa01|bb02|cc03|dd04|ee05|ff06|gg07|hh08|ii09|jj10|kk11|ll12|mm13|nn14|oo15|pp16`, wantPrefilter: true},
		{name: "cap_17_branches_fallback", pattern: `aa01|bb02|cc03|dd04|ee05|ff06|gg07|hh08|ii09|jj10|kk11|ll12|mm13|nn14|oo15|pp16|qq17`, wantPrefilter: false},
	}

	for _, pat := range patterns {
		re := regexp.MustCompile(pat.pattern)
		m := newGrepMatcher(re)
		gotPrefilter := len(m.prefilter) > 0
		if gotPrefilter != pat.wantPrefilter {
			t.Errorf("pattern %s (%q): got prefilter active=%v (len=%d), want %v",
				pat.name, pat.pattern, gotPrefilter, len(m.prefilter), pat.wantPrefilter)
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

	// Verify skipComments works identically on the prefilter path.
	commentData := []byte(
		"\t// FOO comment\n" +
			"\t# bar comment\n" +
			"\tx := FOO()\n" +
			"\ty := bar()\n",
	)
	re := regexp.MustCompile(`(?i)foo|bar`)
	m := newGrepMatcher(re)
	m.skipComments = true
	if len(m.prefilter) == 0 {
		t.Fatalf("expected active prefilter for (?i)foo|bar")
	}
	var gotLines []int
	m.scanLines(commentData, func(lineNum int, _ []byte) bool {
		gotLines = append(gotLines, lineNum)
		return true
	})
	wantLines := []int{3, 4}
	if !reflect.DeepEqual(gotLines, wantLines) {
		t.Fatalf("skipComments with prefilter matched lines %v, want %v", gotLines, wantLines)
	}
}

func TestMakeFoldCasePrefilterLiteralAnchorSelection(t *testing.T) {
	cases := []struct {
		needle              string
		wantFoldCase        bool
		wantAnchor          int
		wantSecondaryAnchor int
	}{
		{needle: "nonexi", wantFoldCase: true, wantAnchor: 4, wantSecondaryAnchor: 0},          // 'x' rarest, 'n' next rarest
		{needle: "handler", wantFoldCase: true, wantAnchor: 3, wantSecondaryAnchor: 4},         // 'd' rarest, 'l' next rarest
		{needle: "quiz", wantFoldCase: true, wantAnchor: 3, wantSecondaryAnchor: 0},            // 'z' rarest, 'q' next rarest
		{needle: "a", wantFoldCase: true, wantAnchor: 0, wantSecondaryAnchor: 0},               // single letter: secondary == anchor
		{needle: "ab", wantFoldCase: true, wantAnchor: 1, wantSecondaryAnchor: 0},              // 'b' rarer than 'a'
		{needle: "ba", wantFoldCase: true, wantAnchor: 0, wantSecondaryAnchor: 1},              // 'b' rarer than 'a'
		{needle: "aa", wantFoldCase: true, wantAnchor: 0, wantSecondaryAnchor: 1},              // repeated letter fallback
		{needle: "uuu", wantFoldCase: true, wantAnchor: 0, wantSecondaryAnchor: 1},             // all identical letters fallback
		{needle: "xxa", wantFoldCase: true, wantAnchor: 0, wantSecondaryAnchor: 2},             // prefers distinct byte 'a' over duplicate 'x'
		{needle: "createu", wantFoldCase: true, wantAnchor: 6, wantSecondaryAnchor: 0},         // 'u' rarest, 'c' next rarest
		{needle: "deleteu", wantFoldCase: true, wantAnchor: 6, wantSecondaryAnchor: 0},         // 'u' rarest, 'd' next rarest
		{needle: "nonexistent_err", wantFoldCase: true, wantAnchor: 11, wantSecondaryAnchor: 4}, // '_' primary, 'x' secondary
		{needle: "foo bar_baz", wantFoldCase: true, wantAnchor: 7, wantSecondaryAnchor: 10},    // '_' primary, 'z' secondary
		{needle: "foo bar", wantFoldCase: true, wantAnchor: 3, wantSecondaryAnchor: 4},         // ' ' primary, 'b' secondary
		{needle: "a_b_c", wantFoldCase: true, wantAnchor: 1, wantSecondaryAnchor: 2},           // prefers distinct 'b' over duplicate '_'
		{needle: "a_1_b", wantFoldCase: true, wantAnchor: 1, wantSecondaryAnchor: 2},           // digit '1' rarer than letters via exactByteFreqRank
		{needle: "123_456", wantFoldCase: false, wantAnchor: 3, wantSecondaryAnchor: 0},        // no letters: '_' rarest exact anchor
	}
	for _, tc := range cases {
		got := makeFoldCasePrefilterLiteral([]byte(tc.needle))
		if got.foldCase != tc.wantFoldCase || got.anchor != tc.wantAnchor || got.secondaryAnchor != tc.wantSecondaryAnchor {
			t.Errorf("makeFoldCasePrefilterLiteral(%q) = {foldCase:%v anchor:%d secondaryAnchor:%d}, want {foldCase:%v anchor:%d secondaryAnchor:%d}",
				tc.needle, got.foldCase, got.anchor, got.secondaryAnchor, tc.wantFoldCase, tc.wantAnchor, tc.wantSecondaryAnchor)
		}
	}
}

func TestIndexFoldASCIIDualIndexByte(t *testing.T) {
	pad := func(n int) string { return strings.Repeat(".", n) }
	cases := []struct {
		name   string
		data   string
		needle string
		anchor int
		want   int
	}{
		{name: "single_letter_lower_start", data: "abcdef", needle: "a", anchor: 0, want: 0},
		{name: "single_letter_upper_before_lower", data: "xxAxxa", needle: "a", anchor: 0, want: 2},
		{name: "single_letter_lower_before_upper", data: "xxaxxA", needle: "a", anchor: 0, want: 2},
		{name: "single_letter_end", data: "bcdefA", needle: "a", anchor: 0, want: 5},
		{name: "single_letter_zero_match", data: "bcdefg", needle: "a", anchor: 0, want: -1},
		{name: "single_letter_8byte_boundary", data: pad(7) + "A" + pad(8), needle: "a", anchor: 0, want: 7},
		{name: "single_letter_32byte_boundary", data: pad(31) + "a" + pad(8), needle: "a", anchor: 0, want: 31},
		{name: "single_letter_after_32byte_in_8byte", data: pad(35) + "A" + pad(10), needle: "a", anchor: 0, want: 35},
		{name: "single_letter_short_tail", data: pad(40) + "A", needle: "a", anchor: 0, want: 40},
		{name: "two_letter_start", data: "Abcd", needle: "ab", anchor: 1, want: 0},
		{name: "two_letter_end", data: "xxxaB", needle: "ab", anchor: 1, want: 3},
		{name: "two_letter_decoys_upper_then_lower", data: "xBxbxBxAbxab", needle: "ab", anchor: 1, want: 7},
		{name: "two_letter_decoys_lower_then_upper", data: "xbxBxbxabxAB", needle: "ab", anchor: 1, want: 7},
		{name: "two_letter_zero_match", data: "bBbBaAaA", needle: "ab", anchor: 1, want: -1},
		{name: "multi_letter_start", data: "NoNeXi rest", needle: "nonexi", anchor: 4, want: 0},
		{name: "multi_letter_end", data: "prefix NONEXI", needle: "nonexi", anchor: 4, want: 7},
		{name: "multi_letter_upper_before_lower", data: "xxx Xxx NoNeXi nonexi", needle: "nonexi", anchor: 4, want: 8},
		{name: "multi_letter_decoys_both_cases", data: "axb XxX nOnExa nOnExI nonexi", needle: "nonexi", anchor: 4, want: 15},
		{name: "multi_letter_zero_match", data: "ordinary x X benchmark line", needle: "nonexi", anchor: 4, want: -1},
		{name: "anchor_negative_guard", data: "zzFoOzz", needle: "foo", anchor: -1, want: 2},
		{name: "anchor_oob_guard", data: "zzFoOzz", needle: "foo", anchor: 99, want: 2},
		{name: "empty_needle", data: "abc", needle: "", anchor: 0, want: 0},
		{name: "data_shorter_than_needle", data: "ab", needle: "abc", anchor: 1, want: -1},
		{name: "exact_length_match_under_8", data: "CrEaT", needle: "creat", anchor: 0, want: 0},
		{name: "cross_8byte_boundary", data: pad(6) + "CrEaTeU" + pad(10), needle: "createu", anchor: 6, want: 6},
		{name: "cross_32byte_boundary", data: pad(29) + "DeLeTeU" + pad(12), needle: "deleteu", anchor: 6, want: 29},
		{name: "match_in_short_tail_after_32bytes", data: pad(41) + "CrEaTeU", needle: "createu", anchor: 6, want: 41},
		{name: "repeated_letter_needle_aa", data: pad(30) + "a.A.aA" + pad(5), needle: "aa", anchor: 0, want: 34},
		{name: "repeated_letter_needle_aaa", data: pad(10) + "aAa" + pad(10), needle: "aaa", anchor: 0, want: 10},
		{name: "repeated_letter_needle_xxa_decoys", data: strings.Repeat("xXx", 12) + "XxA", needle: "xxa", anchor: 0, want: 36},
		{name: "mixed_case_decoys_same_word_order", data: "c....uC....UcrEaTeU", needle: "createu", anchor: 6, want: 12},
		{name: "mycroft_borrow_adjacent_xor_one", data: "utUTutUT" + pad(24) + "CrEaTeU", needle: "createu", anchor: 6, want: 32},
		{name: "non_letter_primary_decoy_rejection", data: "x_b_a" + pad(27) + "_aB", needle: "_ab", anchor: 0, want: 32},
		{name: "secondary_after_anchor_32byte_boundary", data: pad(30) + "aX" + pad(5) + "aXb", needle: "axb", anchor: 0, want: 37},
		{name: "high_bit_bytes_no_false_fold", data: pad(32) + "\xe3reat\xf5" + "CrEaTeU", needle: "createu", anchor: 6, want: 38},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := indexFoldASCII([]byte(tc.data), []byte(tc.needle), tc.anchor)
			if got != tc.want {
				t.Fatalf("indexFoldASCII(%q, %q, %d) = %d, want %d", tc.data, tc.needle, tc.anchor, got, tc.want)
			}
		})
	}

	// Verify direct indexFoldASCIIAnchored calls when a letter primary anchor is
	// paired with a non-letter secondary anchor (exact secondary mask, no 0x20 fold).
	t.Run("direct_non_letter_secondary_exact", func(t *testing.T) {
		// '_' (0x5f) | 0x20 == 0x7f; '@' (0x40) | 0x20 == '`' (0x60).
		// Decoys with 0x7f or '`' must NOT match when secondaryAnchor is non-letter.
		for _, prefixLen := range []int{0, 5, 13, 31, 35, 42} {
			buf := pad(prefixLen) + "a\x7fb" + "A\x7fB" + "A_b"
			got := indexFoldASCIIAnchored([]byte(buf), []byte("a_b"), 0, 1)
			want := prefixLen + 6
			if got != want {
				t.Fatalf("prefixLen=%d: indexFoldASCIIAnchored(_, \"a_b\", 0, 1) = %d, want %d", prefixLen, got, want)
			}

			bufAt := pad(prefixLen) + "a`b" + "A`B" + "a@B"
			gotAt := indexFoldASCIIAnchored([]byte(bufAt), []byte("a@b"), 0, 1)
			wantAt := prefixLen + 6
			if gotAt != wantAt {
				t.Fatalf("prefixLen=%d: indexFoldASCIIAnchored(_, \"a@b\", 0, 1) = %d, want %d", prefixLen, gotAt, wantAt)
			}
		}

		// Borrow FP surviving secondary mask intersection must be rejected by equalFoldASCII.
		borrowData := []byte("xxabcb" + pad(26) + "aCb")
		if got := indexFoldASCIIAnchored(borrowData, []byte("acb"), 2, 0); got != 32 {
			t.Fatalf("mycroft borrow FP: got %d, want 32", got)
		}

		// Invalid secondaryAnchor (negative, OOB, or equal to anchor) is safely normalized.
		for _, badSec := range []int{-1, 0, 99} {
			got := indexFoldASCIIAnchored([]byte(pad(33)+"CrEaTeU"), []byte("createu"), 6, badSec)
			if got != 33 {
				t.Fatalf("badSec=%d: got %d, want 33", badSec, got)
			}
		}
	})

	// Verify Unicode fold-case patterns containing 's'/'S' (U+017F) and 'k'/'K'
	// (U+212A) stay identical to Go regexp with chunked dual bytes.IndexByte
	// prefiltering active.
	t.Run("unicode_foldcase_s_and_k_equivalence", func(t *testing.T) {
		data := []byte(
			pad(40) + "\n" +
				"\treturn createUser(ctx) // ascii mixed\n" +
				"\treturn CREATEU\u017fER(ctx) // long-s fold\n" +
				"\treturn deleteu\u017fer(ctx) // long-s fold alt\n" +
				"\treturn chec\u212a\u212aey(ctx) // kelvin-k fold\n" +
				"\treturn LOO\u212aUPKEY(ctx) // kelvin-k fold alt\n" +
				"\treturn ordinaryFunc(ctx) // no match\n",
		)
		for _, pat := range []string{
			`(?i)(createUser|deleteUser)\(`,
			`(?i)(checkKey|lookupKey)\(`,
			`(?i)kelvin`,
			`(?i)sample`,
		} {
			re := regexp.MustCompile(pat)
			got := matcherScanLines(re, data, 0)
			want := referenceScanLines(re, data, 0)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("pattern %q mismatch:\n got: %+v\nwant: %+v", pat, got, want)
			}
		}
	})

	// Verify chunked dual bytes.IndexByte boundary behavior across foldChunkSize.
	t.Run("chunk_boundaries_and_case_ordering", func(t *testing.T) {
		chunkCases := []struct {
			name   string
			data   string
			needle string
			anchor int
			want   int
		}{
			{
				name:   "single_byte_at_chunk_boundary_upper",
				data:   pad(foldChunkSize-1) + "A" + pad(16),
				needle: "a",
				anchor: 0,
				want:   foldChunkSize - 1,
			},
			{
				name:   "single_byte_later_chunk_upper_before_lower",
				data:   pad(foldChunkSize+100) + "A" + pad(50) + "a" + pad(16),
				needle: "a",
				anchor: 0,
				want:   foldChunkSize + 100,
			},
			{
				name:   "single_byte_later_chunk_lower_before_upper",
				data:   pad(foldChunkSize+100) + "a" + pad(50) + "A" + pad(16),
				needle: "a",
				anchor: 0,
				want:   foldChunkSize + 100,
			},
			{
				name:   "single_byte_at_chunk_start_lower",
				data:   pad(foldChunkSize) + "a" + pad(10) + "A",
				needle: "a",
				anchor: 0,
				want:   foldChunkSize,
			},
			{
				name:   "multi_byte_spanning_chunk_boundary_anchor_end",
				data:   pad(foldChunkSize-3) + "CrEaTeU" + pad(64),
				needle: "createu",
				anchor: 6,
				want:   foldChunkSize - 3,
			},
			{
				name:   "multi_byte_spanning_chunk_boundary_anchor_start",
				data:   pad(foldChunkSize-3) + "cReAtEu" + pad(64),
				needle: "createu",
				anchor: 0,
				want:   foldChunkSize - 3,
			},
			{
				name:   "multi_byte_spanning_chunk_boundary_upper_before_lower_next_chunk",
				data:   pad(foldChunkSize-3) + "CrEaTeU" + pad(32) + "createu" + pad(32),
				needle: "createu",
				anchor: 6,
				want:   foldChunkSize - 3,
			},
			{
				name:   "multi_byte_same_chunk_upper_before_lower_with_decoys",
				data:   pad(128) + "xxxu..xxxU.." + "CrEaTeU" + pad(32) + "createu" + pad(foldChunkSize),
				needle: "createu",
				anchor: 6,
				want:   140,
			},
			{
				name:   "multi_byte_same_chunk_lower_before_upper_with_decoys",
				data:   pad(128) + "xxxU..xxxu.." + "createu" + pad(32) + "CrEaTeU" + pad(foldChunkSize),
				needle: "createu",
				anchor: 6,
				want:   140,
			},
			{
				name:   "multi_byte_later_chunk_upper_before_lower",
				data:   pad(2*foldChunkSize+17) + "DeLeTeU" + pad(20) + "deleteu" + pad(32),
				needle: "deleteu",
				anchor: 6,
				want:   2*foldChunkSize + 17,
			},
			{
				name:   "multi_byte_later_chunk_lower_before_upper",
				data:   pad(2*foldChunkSize+17) + "deleteu" + pad(20) + "DeLeTeU" + pad(32),
				needle: "deleteu",
				anchor: 6,
				want:   2*foldChunkSize + 17,
			},
			{
				name:   "multi_byte_match_at_exact_second_chunk_start",
				data:   pad(foldChunkSize) + "createu" + pad(16) + "CrEaTeU",
				needle: "createu",
				anchor: 6,
				want:   foldChunkSize,
			},
			{
				name:   "multi_byte_zero_match_multi_chunk_with_high_bit_decoys",
				data:   pad(foldChunkSize-4) + "\xe3reat\xf5" + pad(foldChunkSize) + "xxxUxxxu",
				needle: "createu",
				anchor: 6,
				want:   -1,
			},
		}
		for _, tc := range chunkCases {
			t.Run(tc.name, func(t *testing.T) {
				got := indexFoldASCII([]byte(tc.data), []byte(tc.needle), tc.anchor)
				if got != tc.want {
					t.Fatalf("indexFoldASCII(len=%d, %q, %d) = %d, want %d", len(tc.data), tc.needle, tc.anchor, got, tc.want)
				}
			})
		}

		// Direct non-letter secondaryAnchor across chunk boundary (no 0x20 fold).
		buf := pad(foldChunkSize-1) + "a\x7fb" + "A\x7fB" + "A_b" + pad(16)
		if got := indexFoldASCIIAnchored([]byte(buf), []byte("a_b"), 0, 1); got != foldChunkSize+5 {
			t.Fatalf("cross-chunk non-letter secondaryAnchor: got %d, want %d", got, foldChunkSize+5)
		}
	})
}

func TestSelectExactAnchor(t *testing.T) {
	cases := []struct {
		needle     string
		wantAnchor int
	}{
		{needle: "", wantAnchor: 0},
		{needle: "a", wantAnchor: 0},
		{needle: "nonexistent_err", wantAnchor: 11},  // '_'
		{needle: "fatal_crash_xyz", wantAnchor: 5},   // first '_'
		{needle: "newHandlerContext", wantAnchor: 10}, // 'C' rarer than 'H' and lowercase
		{needle: "nonexistent", wantAnchor: 4},       // 'x'
		{needle: "aaab", wantAnchor: 3},              // 'b' at end
		{needle: "123_456", wantAnchor: 3},           // '_' rarer than digits
		{needle: "a1b2", wantAnchor: 3},              // '2' rarer than '1' and lowercase
		{needle: "café", wantAnchor: 3},              // UTF-8 non-ASCII byte 0xc3
		{needle: "  \t\nfoo", wantAnchor: 4},         // 'f' rarer than whitespace
	}
	for _, tc := range cases {
		if got := selectExactAnchor([]byte(tc.needle)); got != tc.wantAnchor {
			t.Errorf("selectExactAnchor(%q) = %d, want %d", tc.needle, got, tc.wantAnchor)
		}
	}
}

func TestGrepMatcherExactAnchorAssignment(t *testing.T) {
	// 1. newGrepMatcher: literal prefix path.
	for _, pat := range []string{`nonexistent_err`, `newHandlerContext`, `^nonexistent_err$`, `(?:foo)?nonexistent_err`} {
		m := newGrepMatcher(regexp.MustCompile(pat))
		if len(m.prefix) == 0 {
			t.Fatalf("pattern %q: expected non-empty prefix", pat)
		}
		if m.prefixAnchor <= 0 || m.prefixAnchor >= len(m.prefix) {
			t.Fatalf("pattern %q: expected non-zero rare-byte prefixAnchor in [1,%d), got %d", pat, len(m.prefix), m.prefixAnchor)
		}
		if want := selectExactAnchor(m.prefix); m.prefixAnchor != want {
			t.Fatalf("pattern %q: prefixAnchor=%d, want %d", pat, m.prefixAnchor, want)
		}
	}

	// 2. newGrepMatcher: \b<literal>\b word-boundary path.
	wbRe := newGrepMatcher(regexp.MustCompile(`\bnonexistent_err\b`))
	if !wbRe.wordBoundary || wbRe.prefixAnchor != 11 {
		t.Fatalf(`newGrepMatcher(\bnonexistent_err\b): wordBoundary=%v prefixAnchor=%d, want true, 11`, wbRe.wordBoundary, wbRe.prefixAnchor)
	}

	// 3. newWordBoundaryMatcher.
	wbDirect := newWordBoundaryMatcher("nonexistent_err")
	if !wbDirect.wordBoundary || wbDirect.prefixAnchor != 11 {
		t.Fatalf(`newWordBoundaryMatcher("nonexistent_err"): wordBoundary=%v prefixAnchor=%d, want true, 11`, wbDirect.wordBoundary, wbDirect.prefixAnchor)
	}

	// 4. extractPrefilterSyntax: exact-case alternation path.
	alt := newGrepMatcher(regexp.MustCompile(`nonexistent_err|fatal_crash_xyz`))
	if len(alt.prefilter) != 2 {
		t.Fatalf("expected 2 prefilter literals, got %d", len(alt.prefilter))
	}
	wantAnchors := []int{11, 5}
	for i, lit := range alt.prefilter {
		if lit.foldCase {
			t.Fatalf("prefilter[%d] (%q): expected foldCase=false", i, string(lit.needle))
		}
		if lit.anchor != wantAnchors[i] {
			t.Fatalf("prefilter[%d] (%q): anchor=%d, want %d", i, string(lit.needle), lit.anchor, wantAnchors[i])
		}
	}
}

func TestIndexExactAnchoredEquivalence(t *testing.T) {
	cases := []struct {
		name   string
		data   string
		needle string
		anchor int
	}{
		{name: "empty_both", data: "", needle: "", anchor: 0},
		{name: "empty_needle", data: "abcdef", needle: "", anchor: 0},
		{name: "empty_data", data: "", needle: "abc", anchor: 1},
		{name: "shorter_than_needle", data: "ab", needle: "abc", anchor: 2},
		{name: "single_byte_start", data: "abcdef", needle: "a", anchor: 0},
		{name: "single_byte_end", data: "abcdef", needle: "f", anchor: 0},
		{name: "single_byte_miss", data: "abcdef", needle: "z", anchor: 0},
		{name: "single_byte_oob_anchor", data: "abcdef", needle: "d", anchor: 5},
		{name: "anchor_at_start", data: "xx_foo_bar", needle: "_bar", anchor: 0},
		{name: "anchor_at_middle", data: "decoy_decoy nonexistent_err tail", needle: "nonexistent_err", anchor: 11},
		{name: "anchor_at_end_overlap", data: "aaaaaab", needle: "aaab", anchor: 3},
		{name: "overlapping_abab", data: "ababababac", needle: "ababac", anchor: 5},
		{name: "overlapping_repeated_decoys", data: "ab_cd_ef_nonexistent_x_nonexistent_err", needle: "nonexistent_err", anchor: 11},
		{name: "match_at_start", data: "nonexistent_err rest", needle: "nonexistent_err", anchor: 11},
		{name: "match_at_end", data: "prefix nonexistent_err", needle: "nonexistent_err", anchor: 11},
		{name: "zero_match_with_anchor_decoys", data: "___x___y___z___", needle: "nonexistent_err", anchor: 11},
		{name: "utf8_non_ascii_anchor", data: "ascii café_au_lait café", needle: "café", anchor: 3},
		{name: "utf8_non_ascii_miss", data: "ascii cafe_au_lait", needle: "café", anchor: 3},
		{name: "negative_anchor_fallback", data: "zzfoo_barzz", needle: "foo_bar", anchor: -1},
		{name: "oob_anchor_fallback", data: "zzfoo_barzz", needle: "foo_bar", anchor: 99},
		{name: "zero_value_anchor", data: "zzfoo_barzz", needle: "foo_bar", anchor: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.data)
			needle := []byte(tc.needle)
			want := bytes.Index(data, needle)
			if got := indexExactAnchored(data, needle, tc.anchor); got != want {
				t.Fatalf("indexExactAnchored(%q, %q, %d) = %d, want %d", tc.data, tc.needle, tc.anchor, got, want)
			}
			// Also verify every valid anchor position produces identical results.
			for a := 0; a < len(needle); a++ {
				if got := indexExactAnchored(data, needle, a); got != want {
					t.Fatalf("indexExactAnchored(%q, %q, %d) = %d, want %d", tc.data, tc.needle, a, got, want)
				}
			}
		})
	}

	// Verify zero-value grepMatcher{prefix: ...} (prefixAnchor == 0) still works.
	m := grepMatcher{prefix: []byte("nonexistent_err"), complete: true}
	var got []int
	m.scanLines([]byte("line1\nmatch nonexistent_err here\nline3\n"), func(lineNum int, _ []byte) bool {
		got = append(got, lineNum)
		return true
	})
	if !reflect.DeepEqual(got, []int{2}) {
		t.Fatalf("zero-value prefixAnchor scanLines = %v, want [2]", got)
	}
}

func TestGrepMatcherAllLetterFoldCaseEquivalence(t *testing.T) {
	inputs := []struct {
		name string
		data string
	}{
		{name: "start_and_end_single_line", data: "NonExi"},
		{name: "single_letter_edges", data: "Z\nz\nxxxZ\nxxxz\nyyy\n"},
		{name: "two_letter_mixed_decoys", data: "bBxbxB\naB\nAb\nab\nAB\nba\n"},
		{name: "multi_letter_decoys_and_mixed", data: "x X xXx\nnoneXi\nNONEXI\nnonexi\nordinary line with x and X\nfooHandlerBar\nHANDLER\nhandler"},
		{name: "zero_match_dense_decoys", data: strings.Repeat("\tv += HelperWork(x + 1) // X decoy line\n", 50)},
	}

	patterns := []string{
		`(?i)z`,
		`(?i)a`,
		`(?i)ab`,
		`(?i)nonexi`,
		`(?i)nonexistent`,
		`(?i)handler`,
		`(?i)quiz`,
	}

	for _, pat := range patterns {
		re := regexp.MustCompile(pat)
		m := newGrepMatcher(re)
		if len(m.prefilter) == 0 {
			t.Fatalf("pattern %q: expected active prefilter", pat)
		}
		if m.prefilter[0].anchor < 0 {
			t.Fatalf("pattern %q: expected non-negative anchor, got %d", pat, m.prefilter[0].anchor)
		}
		for _, in := range inputs {
			for _, maxHits := range []int{0, 1, 2} {
				got := matcherScanLines(re, []byte(in.data), maxHits)
				want := referenceScanLines(re, []byte(in.data), maxHits)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("mismatch for pattern=%q input=%s maxHits=%d:\n got: %+v\nwant: %+v",
						pat, in.name, maxHits, got, want)
				}
			}
		}
	}
}

func TestGrepMatcherWordBoundaryEquivalence(t *testing.T) {
	modeCases := []struct {
		pattern          string
		wantWordBoundary bool
		wantPrefix       string
	}{
		{pattern: `\bfoo\b`, wantWordBoundary: true, wantPrefix: "foo"},
		{pattern: `\bfoo\.bar\b`, wantWordBoundary: true, wantPrefix: "foo.bar"},
		{pattern: `\b(foo)\b`, wantWordBoundary: true, wantPrefix: "foo"},
		{pattern: `(\bfoo\b)`, wantWordBoundary: true, wantPrefix: "foo"},
		{pattern: `\b(foo)(bar)\b`, wantWordBoundary: true, wantPrefix: "foobar"},
		{pattern: `(?i)\bfoo\b`, wantWordBoundary: false, wantPrefix: ""},
		{pattern: `\bfoo\b|\bbar\b`, wantWordBoundary: false, wantPrefix: ""},
		{pattern: "\\bfoo\nbar\\b", wantWordBoundary: false, wantPrefix: ""},
		{pattern: `\b\b`, wantWordBoundary: false, wantPrefix: ""},
		{pattern: `\bfoo\bbar\b`, wantWordBoundary: false, wantPrefix: "foo"},
		{pattern: `\bfoo`, wantWordBoundary: false, wantPrefix: "foo"},
	}
	for _, tc := range modeCases {
		re := regexp.MustCompile(tc.pattern)
		m := newGrepMatcher(re)
		if m.wordBoundary != tc.wantWordBoundary || string(m.prefix) != tc.wantPrefix || m.complete {
			t.Errorf("pattern %q: got wordBoundary=%v prefix=%q complete=%v; want wordBoundary=%v prefix=%q complete=false",
				tc.pattern, m.wordBoundary, string(m.prefix), m.complete, tc.wantWordBoundary, tc.wantPrefix)
		}
	}

	inputs := []struct {
		name string
		data string
	}{
		{
			name: "decoys_and_multiple_occurrences",
			data: "TargetDecoy + MyTargetHelper\n" +
				"TargetDecoy + Target()\n" +
				"MyTarget + TargetDecoy + Target + Target2\n" +
				"Target\n" +
				"foo_Target_bar\n" +
				"a+Target-b\n",
		},
		{
			name: "crlf_and_boundaries",
			data: "Target\r\n" +
				"TargetDecoy\r\n" +
				"  Target  \r\n" +
				"TargetDecoy + Target\r\n" +
				"xTarget\r\n" +
				"Target",
		},
		{
			name: "non_word_edges_and_overlaps",
			data: "a.foo\n" +
				" .foo\n" +
				".foo\n" +
				"foo.a\n" +
				"foo. \n" +
				"foo.\n" +
				"a.foo.b\n" +
				" .a.a.y\n" +
				"x.a.a.y\n" +
				" .a. \n" +
				"a-b\n" +
				" - \n",
		},
		{
			name: "utf8_neighbors",
			data: "éTargeté\n" +
				"αTarget\n" +
				"Targetβ\n" +
				"aéTarget\n" +
				"Targetéa\n" +
				"éTargetDecoy\n" +
				"xéfoo\n" +
				" éfoo\n" +
				"fooéx\n" +
				"fooé \n",
		},
	}

	symbols := []string{
		"Target",
		".foo",
		"foo.",
		".foo.",
		".a.",
		"-",
		"éfoo",
		"fooé",
		"foo\nbar",
	}

	for _, sym := range symbols {
		re := regexp.MustCompile(`\b` + regexp.QuoteMeta(sym) + `\b`)
		regexMatcher := newGrepMatcher(re)
		directMatcher := newWordBoundaryMatcher(sym)

		for _, in := range inputs {
			for _, maxHits := range []int{0, 1, 2} {
				want := referenceScanLines(re, []byte(in.data), maxHits)

				var gotRegex []lineMatch
				regexMatcher.scanLines([]byte(in.data), func(lineNum int, lineBytes []byte) bool {
					gotRegex = append(gotRegex, lineMatch{lineNum: lineNum, text: string(lineBytes)})
					return maxHits <= 0 || len(gotRegex) < maxHits
				})
				if !reflect.DeepEqual(gotRegex, want) {
					t.Fatalf("newGrepMatcher mismatch sym=%q input=%s maxHits=%d:\n got: %+v\nwant: %+v",
						sym, in.name, maxHits, gotRegex, want)
				}

				var gotDirect []lineMatch
				directMatcher.scanLines([]byte(in.data), func(lineNum int, lineBytes []byte) bool {
					gotDirect = append(gotDirect, lineMatch{lineNum: lineNum, text: string(lineBytes)})
					return maxHits <= 0 || len(gotDirect) < maxHits
				})
				if !reflect.DeepEqual(gotDirect, want) {
					t.Fatalf("newWordBoundaryMatcher mismatch sym=%q input=%s maxHits=%d:\n got: %+v\nwant: %+v",
						sym, in.name, maxHits, gotDirect, want)
				}
			}
		}
	}
}

func TestIsCommentOnlyLine(t *testing.T) {
	lines := []string{
		"",
		"   ",
		"\t\r ",
		"// Target()",
		"\t  // Target()",
		"/* Target() */",
		"   * Target()",
		"# Target()",
		"\t# Target()",
		"/",
		"  / Target()",
		"\tTarget() // trailing comment",
		"x := Target()",
		"\u00a0// nbsp comment",
		"\u3000\t* ideographic space doc",
		"\u00a0\u3000",
		"\t\u00a0Target()",
		"éTarget()",
	}
	for _, line := range lines {
		b := []byte(line)
		trimmed := bytes.TrimSpace(b)
		want := len(trimmed) == 0 ||
			trimmed[0] == '#' ||
			trimmed[0] == '*' ||
			(len(trimmed) >= 2 && trimmed[0] == '/' && (trimmed[1] == '/' || trimmed[1] == '*'))
		if got := isCommentOnlyLine(b); got != want {
			t.Errorf("isCommentOnlyLine(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestWordBoundaryMatcherSkipComments(t *testing.T) {
	data := []byte(
		"\t// Target comment\n" +
			"\t/* Target block */\n" +
			"\t * Target doc\n" +
			"\t# Target py\n" +
			"\u00a0// Target nbsp\n" +
			"\tv += TargetDecoy(x)\n" +
			"\tv += Target(x) // inline comment\n" +
			"\tv += TargetDecoy(x) + Target(y)\r\n",
	)
	m := newWordBoundaryMatcher("Target")
	m.skipComments = true
	var got []int
	m.scanLines(data, func(lineNum int, _ []byte) bool {
		got = append(got, lineNum)
		return true
	})
	want := []int{7, 8}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("skipComments matched lines %v, want %v", got, want)
	}
}

func TestScanLinesDirectBoundaryAndLazyNewlines(t *testing.T) {
	t.Run("mixed_decoys_comments_crlf_and_eof_without_newline", func(t *testing.T) {
		data := []byte(
			"plain header\n" +
				"\t// Target comment before match\n" +
				"\t// TargetDecoy_000 Target comment with decoy then real\r\n" +
				"\tTargetDecoy_001 + MyTargetHelper\n" +
				"\tTargetDecoy_002 Target\r\n" +
				"\tTargetDecoy_003\n" +
				"\t/* Target block */\n" +
				"\tTargetDecoy_004 + MyTarget + Target",
		)

		re := regexp.MustCompile(`\bTarget\b`)
		wantNoSkip := referenceScanLines(re, data, 0)
		for _, m := range []grepMatcher{newGrepMatcher(re), newWordBoundaryMatcher("Target")} {
			var got []lineMatch
			m.scanLines(data, func(lineNum int, lineBytes []byte) bool {
				got = append(got, lineMatch{lineNum: lineNum, text: string(lineBytes)})
				return true
			})
			if !reflect.DeepEqual(got, wantNoSkip) {
				t.Fatalf("no skipComments mismatch:\n got: %+v\nwant: %+v", got, wantNoSkip)
			}
		}

		// With skipComments enabled, comment lines (2, 3, 7) are skipped while
		// exact 1-based line numbers (5, 8) and full lineBytes are preserved.
		wantSkip := []lineMatch{
			{lineNum: 5, text: "\tTargetDecoy_002 Target\r"},
			{lineNum: 8, text: "\tTargetDecoy_004 + MyTarget + Target"},
		}
		for _, m := range []grepMatcher{newGrepMatcher(re), newWordBoundaryMatcher("Target")} {
			m.skipComments = true
			var got []lineMatch
			m.scanLines(data, func(lineNum int, lineBytes []byte) bool {
				got = append(got, lineMatch{lineNum: lineNum, text: string(lineBytes)})
				return true
			})
			if !reflect.DeepEqual(got, wantSkip) {
				t.Fatalf("skipComments mismatch:\n got: %+v\nwant: %+v", got, wantSkip)
			}
		}

		// Early termination after skipped comments/decoys must stop immediately.
		m := newWordBoundaryMatcher("Target")
		m.skipComments = true
		var gotEarly []lineMatch
		m.scanLines(data, func(lineNum int, lineBytes []byte) bool {
			gotEarly = append(gotEarly, lineMatch{lineNum: lineNum, text: string(lineBytes)})
			return false
		})
		if !reflect.DeepEqual(gotEarly, wantSkip[:1]) {
			t.Fatalf("early stop mismatch:\n got: %+v\nwant: %+v", gotEarly, wantSkip[:1])
		}
	})

	t.Run("overlapping_prefixes_and_non_word_boundaries", func(t *testing.T) {
		cases := []struct {
			name string
			sym  string
			data string
		}{
			{
				name: "overlapping_word_prefix",
				sym:  "aa",
				data: "aaa\nbaa\naab\naaa aa\naa",
			},
			{
				name: "overlapping_non_word_prefix",
				sym:  ".a.",
				data: ".a.a.\n .a.a.y\nx.a.a. \n .a.a.y\r\nx.a.y",
			},
			{
				name: "non_word_trailing_and_eof",
				sym:  "foo.",
				data: "foo.\nfoo. \nfoo.a\nfoo. foo.b\nbar foo.x",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				re := regexp.MustCompile(`\b` + regexp.QuoteMeta(tc.sym) + `\b`)
				buf := []byte(tc.data)
				for _, maxHits := range []int{0, 1, 2} {
					want := referenceScanLines(re, buf, maxHits)
					for _, m := range []grepMatcher{newGrepMatcher(re), newWordBoundaryMatcher(tc.sym)} {
						var got []lineMatch
						m.scanLines(buf, func(lineNum int, lineBytes []byte) bool {
							got = append(got, lineMatch{lineNum: lineNum, text: string(lineBytes)})
							return maxHits <= 0 || len(got) < maxHits
						})
						if !reflect.DeepEqual(got, want) {
							t.Fatalf("sym=%q maxHits=%d:\n got: %+v\nwant: %+v", tc.sym, maxHits, got, want)
						}
					}
				}
			})
		}
	})

	t.Run("prefilter_lazy_newlines_comments_and_early_stop", func(t *testing.T) {
		data := []byte(
			"line 1\n" +
				"\t// FOO comment\n" +
				"FOO_decoy\r\n" +
				"\t# bar comment\r\n" +
				"ok FOO\r\n" +
				"no match\n" +
				"ok bar",
		)
		re := regexp.MustCompile(`(?i)\bfoo\b|\bbar\b`)
		m := newGrepMatcher(re)
		if len(m.prefix) != 0 || len(m.prefilter) == 0 {
			t.Fatalf("expected prefilter path for %q", re.String())
		}

		// Without skipComments, matches referenceScanLines exactly.
		for _, maxHits := range []int{0, 1, 2} {
			want := referenceScanLines(re, data, maxHits)
			var got []lineMatch
			m.scanLines(data, func(lineNum int, lineBytes []byte) bool {
				got = append(got, lineMatch{lineNum: lineNum, text: string(lineBytes)})
				return maxHits <= 0 || len(got) < maxHits
			})
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("prefilter maxHits=%d:\n got: %+v\nwant: %+v", maxHits, got, want)
			}
		}

		// With skipComments, skips comment lines 2 & 4 and decoy line 3.
		m.skipComments = true
		var got []lineMatch
		m.scanLines(data, func(lineNum int, lineBytes []byte) bool {
			got = append(got, lineMatch{lineNum: lineNum, text: string(lineBytes)})
			return true
		})
		want := []lineMatch{
			{lineNum: 5, text: "ok FOO\r"},
			{lineNum: 7, text: "ok bar"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("prefilter skipComments:\n got: %+v\nwant: %+v", got, want)
		}
	})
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
		mustMkdirAll(t, filepath.Dir(full))
		mustWriteFile(t, full, content)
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

func BenchmarkGrepMatcher_FoldCaseAndAlternation_ZeroMatch(b *testing.B) {
	buf := makeBenchBuffer(400)
	cases := []struct {
		name    string
		pattern string
	}{
		{name: "foldcase_with_anchor", pattern: `(?i)nonexistent_err`},
		{name: "foldcase_all_letters", pattern: `(?i)nonexistent`},
		{name: "alternation_exact", pattern: `nonexistent_err|fatal_crash_xyz`},
		{name: "alternation_foldcase", pattern: `(?i)nonexistent_err|fatal_crash_xyz`},
	}
	for _, tc := range cases {
		re := regexp.MustCompile(tc.pattern)
		m := newGrepMatcher(re)
		b.Run(tc.name, func(b *testing.B) {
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
	}
}

func BenchmarkGrepMatcher_ExactCommonPrefix_ZeroMatch(b *testing.B) {
	buf := makeBenchBuffer(400)
	needle := []byte("nonexistent_err")

	b.Run("bytes_Index_unanchored", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if idx := bytes.Index(buf, needle); idx >= 0 {
				b.Fatalf("expected -1, got %d", idx)
			}
		}
	})

	cases := []struct {
		name    string
		matcher grepMatcher
	}{
		{name: "exact_literal", matcher: newGrepMatcher(regexp.MustCompile(`nonexistent_err`))},
		{name: "exact_word_boundary_regex", matcher: newGrepMatcher(regexp.MustCompile(`\bnonexistent_err\b`))},
		{name: "exact_word_boundary_direct", matcher: newWordBoundaryMatcher("nonexistent_err")},
	}
	for _, tc := range cases {
		m := tc.matcher
		b.Run(tc.name, func(b *testing.B) {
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
	}
}

func TestGrepMatcherLongestLiteralSelection(t *testing.T) {
	cases := []struct {
		name              string
		pattern           string
		wantPrefix        string
		wantComplete      bool
		wantImpossible    bool
		wantPrefilterLen  int
		wantPrefilterLit  string
		wantPrefilterFold bool
	}{
		{
			name:       "comment_short_prefix",
			pattern:    `//.*NonExistentTarget`,
			wantPrefix: "NonExistentTarget",
		},
		{
			name:       "if_short_prefix",
			pattern:    `if .*NonExistentErr`,
			wantPrefix: "NonExistentErr",
		},
		{
			name:       "func_short_prefix",
			pattern:    `func .*NonExistentTarget`,
			wantPrefix: "NonExistentTarget",
		},
		{
			name:       "type_short_prefix",
			pattern:    `type .*NonExistentConfig`,
			wantPrefix: "NonExistentConfig",
		},
		{
			name:       "anchored_short_prefix",
			pattern:    `^func .*NonExistentTarget$`,
			wantPrefix: "NonExistentTarget",
		},
		{
			name:       "repeated_plus_after_short_prefix",
			pattern:    `//.*(NonExistentTarget)+`,
			wantPrefix: "NonExistentTarget",
		},
		{
			name:       "repeated_min2_after_short_prefix",
			pattern:    `//.*(NonExistentTarget){2,}`,
			wantPrefix: "NonExistentTarget",
		},
		{
			name:              "foldcase_after_short_prefix",
			pattern:           `func (?i)NonExistentTarget`,
			wantPrefix:        "",
			wantPrefilterLen:  1,
			wantPrefilterLit:  "tenttarget",
			wantPrefilterFold: true,
		},
		{
			name:              "foldcase_clean_ascii_after_short_prefix",
			pattern:           `//.*(?i)UniqueTarget`,
			wantPrefix:        "",
			wantPrefilterLen:  1,
			wantPrefilterLit:  "uniquetarget",
			wantPrefilterFold: true,
		},
		{
			name:       "foldcase_non_letter_longer_than_prefix",
			pattern:    `//.*(?i)k123_456`,
			wantPrefix: "123_456",
		},
		{
			name:       "foldcase_shorter_retains_prefix",
			pattern:    `func (?i)abc`,
			wantPrefix: "func ",
		},
		{
			name:       "equal_length_retains_prefix",
			pattern:    `foo.*bar`,
			wantPrefix: "foo",
		},
		{
			name:       "alternation_does_not_replace_single_prefix",
			pattern:    `//.*(AlphaTarget|BetaTarget)`,
			wantPrefix: "//",
		},
		{
			name:       "alternation_factored_common_prefix",
			pattern:    `//.*(NonExistentAlpha|NonExistentBeta)`,
			wantPrefix: "NonExistent",
		},
		{
			name:         "pure_literal_keeps_complete",
			pattern:      `foo`,
			wantPrefix:   "foo",
			wantComplete: true,
		},
		{
			name:           "multiline_prefix_impossible",
			pattern:        "foo\nbar",
			wantImpossible: true,
		},
		{
			name:           "multiline_prefix_with_suffix_impossible",
			pattern:        "foo\nbar.*NonExistentTarget",
			wantImpossible: true,
		},
		{
			name:       "multiline_suffix_ignored_retains_prefix",
			pattern:    "func .*NonExistentTarget\nbar",
			wantPrefix: "func ",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			re := regexp.MustCompile(tc.pattern)
			m := newGrepMatcher(re)
			if string(m.prefix) != tc.wantPrefix || m.complete != tc.wantComplete || m.impossible != tc.wantImpossible {
				t.Fatalf("pattern %q: got prefix=%q complete=%v impossible=%v; want prefix=%q complete=%v impossible=%v",
					tc.pattern, string(m.prefix), m.complete, m.impossible,
					tc.wantPrefix, tc.wantComplete, tc.wantImpossible)
			}
			if len(m.prefilter) != tc.wantPrefilterLen {
				t.Fatalf("pattern %q: got prefilter len=%d (%+v); want %d",
					tc.pattern, len(m.prefilter), m.prefilter, tc.wantPrefilterLen)
			}
			if tc.wantPrefilterLen > 0 {
				if string(m.prefilter[0].needle) != tc.wantPrefilterLit || m.prefilter[0].foldCase != tc.wantPrefilterFold {
					t.Fatalf("pattern %q: got prefilter[0]={needle:%q foldCase:%v}; want {needle:%q foldCase:%v}",
						tc.pattern, string(m.prefilter[0].needle), m.prefilter[0].foldCase,
						tc.wantPrefilterLit, tc.wantPrefilterFold)
				}
			}
		})
	}
}

func TestGrepMatcherShortPrefixEquivalence(t *testing.T) {
	inputs := []struct {
		name string
		data string
	}{
		{
			name: "go_like_mixed_lines",
			data: "package demo\n" +
				"// ordinary comment\n" +
				"// hit NonExistentTarget here\n" +
				"// NONEXISTENTTARGET uppercase\n" +
				"if err != nil {\n" +
				"\tif err == NonExistentErr {\n" +
				"\t\treturn NonExistentErr\n" +
				"\t}\n" +
				"}\n" +
				"func Alpha() {}\n" +
				"func HandleNonExistentTarget(x int) int {\r\n" +
				"\t// NonExistentTarget NonExistentTarget repeated\r\n" +
				"\treturn x\r\n" +
				"}\n" +
				"func handle_nonexistenttarget_lower() {}\n" +
				"type PlainConfig struct{}\n" +
				"type CustomNonExistentConfig struct{}\n" +
				"// UniqueTarget and UNIQUETARGET\n" +
				"// Alpha NonExistentAlpha or NonExistentBeta\n" +
				"foo\nbar\n",
		},
		{name: "empty", data: ""},
		{name: "no_trailing_newline", data: "func HandleNonExistentTarget()"},
	}

	patterns := []string{
		`//.*NonExistentTarget`,
		`if .*NonExistentErr`,
		`func .*NonExistentTarget`,
		`type .*NonExistentConfig`,
		`//.*(NonExistentTarget)+`,
		`//.*(NonExistentTarget){2,}`,
		`func (?i)NonExistentTarget`,
		`//.*(?i)UniqueTarget`,
		`^func .*NonExistentTarget`,
		`(?m)^type .*NonExistentConfig struct\{\}$`,
		`//.*(NonExistentAlpha|NonExistentBeta)`,
		"foo\nbar.*NonExistentTarget",
		"func .*NonExistentTarget\nbar",
	}

	for _, pat := range patterns {
		re := regexp.MustCompile(pat)
		for _, in := range inputs {
			for _, maxHits := range []int{0, 1, 2} {
				got := matcherScanLines(re, []byte(in.data), maxHits)
				want := referenceScanLines(re, []byte(in.data), maxHits)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("mismatch for pattern=%q input=%s maxHits=%d:\n got: %+v\nwant: %+v",
						pat, in.name, maxHits, got, want)
				}
			}
		}
	}
}

func makeShortPrefixBenchBuffer(lines int) []byte {
	var b strings.Builder
	for i := range lines {
		switch i % 3 {
		case 0:
			fmt.Fprintf(&b, "\t// ordinary comment line %04d for short-prefix benchmark\n", i)
		case 1:
			fmt.Fprintf(&b, "\tif err := checkWork(%d); err != nil { return err }\n", i)
		default:
			fmt.Fprintf(&b, "func HandleItem_%04d(x int) int { return x + %d }\n", i, i)
		}
	}
	return []byte(b.String())
}

func BenchmarkGrepMatcher_ShortPrefix_ZeroMatch(b *testing.B) {
	buf := makeShortPrefixBenchBuffer(600)
	cases := []struct {
		name    string
		pattern string
	}{
		{name: "comment_short_prefix", pattern: `//.*NonExistentTarget`},
		{name: "comment_forced_required", pattern: `.*//.*NonExistentTarget`},
		{name: "if_short_prefix", pattern: `if .*NonExistentErr`},
		{name: "if_forced_required", pattern: `.*if .*NonExistentErr`},
		{name: "func_short_prefix", pattern: `func .*NonExistentTarget`},
		{name: "func_forced_required", pattern: `.*func .*NonExistentTarget`},
	}
	for _, tc := range cases {
		re := regexp.MustCompile(tc.pattern)
		m := newGrepMatcher(re)
		b.Run(tc.name, func(b *testing.B) {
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
	}
}

func BenchmarkFsGrep_ShortPrefix_200Files(b *testing.B) {
	root := makeLargeGoRepo(b, 200)
	cases := []struct {
		name string
		code string
	}{
		{name: "comment_short_prefix", code: `fs.grep("//.*NonExistentTarget", "**/*.go");`},
		{name: "comment_forced_required", code: `fs.grep(".*//.*NonExistentTarget", "**/*.go");`},
		{name: "func_short_prefix", code: `fs.grep("func .*NonExistentTarget", "**/*.go");`},
		{name: "func_forced_required", code: `fs.grep(".*func .*NonExistentTarget", "**/*.go");`},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			benchSearchCode(b, root, tc.code)
		})
	}
}

func TestGrepMatcherMultibyteAlternationPrefilterSelection(t *testing.T) {
	cases := []struct {
		name           string
		pattern        string
		wantPrefix     string
		wantPrefilters []string
		wantFoldCase   bool
	}{
		{
			name:           "call_alternation_suffixed_paren",
			pattern:        `(handleRequest|processEvent|dispatchJob)\(`,
			wantPrefilters: []string{"handleRequest", "processEvent", "dispatchJob"},
		},
		{
			name:           "comment_tags_suffixed_colon",
			pattern:        `(TODO|FIXME|HACK):`,
			wantPrefilters: []string{"TODO", "FIXME", "HACK"},
		},
		{
			name:           "comment_tags_prefixed_colon",
			pattern:        `:(TODO|FIXME|HACK)`,
			wantPrefilters: []string{"TODO", "FIXME", "HACK"},
		},
		{
			name:           "foldcase_alternation_suffixed_paren",
			pattern:        `(?i)(createUser|deleteUser)\(`,
			wantPrefilters: []string{"createu", "deleteu"},
			wantFoldCase:   true,
		},
		{
			name:       "single_byte_alternation_keeps_single_exact",
			pattern:    `(a|b)x`,
			wantPrefix: "x",
		},
		{
			name:       "mixed_single_and_multibyte_alternation_keeps_single_exact",
			pattern:    `(a|bb)x`,
			wantPrefix: "x",
		},
		{
			name:       "multibyte_exact_prefix_beats_alternation",
			pattern:    `func (handleRequest|processEvent|dispatchJob)\(`,
			wantPrefix: "func ",
		},
		{
			name:       "two_byte_exact_prefix_beats_alternation",
			pattern:    `//.*(TODO|FIXME|HACK):`,
			wantPrefix: "//",
		},
		{
			name:       "alternation_over_cap_falls_back_to_single_exact",
			pattern:    `(aa01|bb02|cc03|dd04|ee05|ff06|gg07|hh08|ii09|jj10|kk11|ll12|mm13|nn14|oo15|pp16|qq17):`,
			wantPrefix: ":",
		},
	}

	inputs := []struct {
		name string
		data string
	}{
		{
			name: "go_like_mixed_lines",
			data: "package demo\n" +
				"\t// ordinary line with (parens) and :colons:\n" +
				"\thandleRequest(ctx)\n" +
				"\thandleRequest // missing paren\n" +
				"\tprocessEvent(ev)\r\n" +
				"\tdispatchJob(job)\n" +
				"\t// TODO: fix this\n" +
				"\t// FIXME: edge case\r\n" +
				"\t// HACK: temporary\n" +
				"\t// label:TODO and :FIXME and :HACK\n" +
				"\t// TODO without colon\n" +
				"\tCreateUser(req)\n" +
				"\tDELETEUSER(id)\r\n" +
				"\tcreateu\u017fer(u)\n" +
				"\tdeleteUser // missing paren\n" +
				"\tax bx cx bbx\n" +
				"\tfunc handleRequest(ctx context.Context) {}\n" +
				"\tqq17: matched\n",
		},
		{name: "empty", data: ""},
		{name: "no_trailing_newline", data: "dispatchJob(x)"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			re := regexp.MustCompile(tc.pattern)
			m := newGrepMatcher(re)
			if string(m.prefix) != tc.wantPrefix {
				t.Fatalf("pattern %q: got prefix=%q (prefilter=%+v), want prefix=%q",
					tc.pattern, string(m.prefix), m.prefilter, tc.wantPrefix)
			}
			if len(m.prefilter) != len(tc.wantPrefilters) {
				t.Fatalf("pattern %q: got prefilter len=%d (%+v), want %d (%v)",
					tc.pattern, len(m.prefilter), m.prefilter, len(tc.wantPrefilters), tc.wantPrefilters)
			}
			for i, wantLit := range tc.wantPrefilters {
				if string(m.prefilter[i].needle) != wantLit || m.prefilter[i].foldCase != tc.wantFoldCase {
					t.Fatalf("pattern %q: prefilter[%d]={needle:%q foldCase:%v}, want {needle:%q foldCase:%v}",
						tc.pattern, i, string(m.prefilter[i].needle), m.prefilter[i].foldCase, wantLit, tc.wantFoldCase)
				}
			}

			for _, in := range inputs {
				for _, maxHits := range []int{0, 1, 2} {
					got := matcherScanLines(re, []byte(in.data), maxHits)
					want := referenceScanLines(re, []byte(in.data), maxHits)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("mismatch for pattern=%q input=%s maxHits=%d:\n got: %+v\nwant: %+v",
							tc.pattern, in.name, maxHits, got, want)
					}
				}
			}
		})
	}
}

func BenchmarkGrepMatcher_PunctuationAlternation_ZeroMatch(b *testing.B) {
	buf := makeShortPrefixBenchBuffer(8000) // ~512 KiB Go buffer with '(' and ':' on most lines
	cases := []struct {
		name    string
		pattern string
	}{
		{name: "call_alt_paren", pattern: `(handleRequest|processEvent|dispatchJob)\(`},
		{name: "call_alt_no_paren", pattern: `(handleRequest|processEvent|dispatchJob)`},
		{name: "tags_alt_colon", pattern: `(TODO|FIXME|HACK):`},
		{name: "tags_alt_no_colon", pattern: `(TODO|FIXME|HACK)`},
		{name: "foldcase_alt_paren", pattern: `(?i)(createUser|deleteUser)\(`},
		{name: "foldcase_alt_no_paren", pattern: `(?i)(createUser|deleteUser)`},
	}
	for _, tc := range cases {
		re := regexp.MustCompile(tc.pattern)
		m := newGrepMatcher(re)
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(buf)))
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
	}
}
