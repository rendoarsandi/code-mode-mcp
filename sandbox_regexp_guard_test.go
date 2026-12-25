package main

import (
	"strings"
	"testing"
)

func TestRegExpGuard_DecodeHex4(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		want   int
		wantOK bool
	}{
		{name: "zero decimal", input: "0000", want: 0x0000, wantOK: true},
		{name: "decimal digits", input: "1234", want: 0x1234, wantOK: true},
		{name: "max decimal digits", input: "9876", want: 0x9876, wantOK: true},
		{name: "lowercase hex", input: "abcd", want: 0xabcd, wantOK: true},
		{name: "lowercase hex f", input: "beef", want: 0xbeef, wantOK: true},
		{name: "uppercase hex", input: "ABCD", want: 0xABCD, wantOK: true},
		{name: "uppercase surrogate high", input: "D83D", want: 0xD83D, wantOK: true},
		{name: "uppercase max", input: "FFFF", want: 0xFFFF, wantOK: true},
		{name: "mixed decimal lower upper", input: "0aF9", want: 0x0aF9, wantOK: true},
		{name: "empty string", input: "", want: 0, wantOK: false},
		{name: "too short", input: "123", want: 0, wantOK: false},
		{name: "too long", input: "12345", want: 0, wantOK: false},
		{name: "invalid lowercase g", input: "000g", want: 0, wantOK: false},
		{name: "invalid uppercase G", input: "00G0", want: 0, wantOK: false},
		{name: "invalid below zero", input: "00/0", want: 0, wantOK: false},
		{name: "invalid above nine", input: "00:0", want: 0, wantOK: false},
		{name: "invalid before A", input: "00@0", want: 0, wantOK: false},
		{name: "invalid before a", input: "00`0", want: 0, wantOK: false},
		{name: "invalid non-ASCII", input: "00\x800", want: 0, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := decodeHex4(tc.input)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("decodeHex4(%q) = (0x%X, %v), want (0x%X, %v)", tc.input, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestRegExpGuard_WriteHex4Escape(t *testing.T) {
	cases := []struct {
		name string
		val  int
		want string
	}{
		{name: "min zero", val: 0x0000, want: `\u0000`},
		{name: "low nibble hex", val: 0x000A, want: `\u000a`},
		{name: "mid decimal", val: 0x1234, want: `\u1234`},
		{name: "high surrogate", val: 0xD83D, want: `\ud83d`},
		{name: "low surrogate", val: 0xDE00, want: `\ude00`},
		{name: "max uint16", val: 0xFFFF, want: `\uffff`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sb strings.Builder
			writeHex4Escape(&sb, tc.val)
			if got := sb.String(); got != tc.want {
				t.Fatalf("writeHex4Escape(0x%04X) = %q, want %q", tc.val, got, tc.want)
			}
		})
	}

	t.Run("multiple escapes appended sequentially", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("pre:")
		writeHex4Escape(&sb, 0xD83D)
		writeHex4Escape(&sb, 0xDE00)
		sb.WriteString(":post")
		want := `pre:\ud83d\ude00:post`
		if got := sb.String(); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestRegExpGuard_ConvertRegExpPatternToUnicode(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		want    string
	}{
		{
			name:    "single uppercase escaped surrogate pair",
			pattern: `\uD83D\uDE00`,
			want:    "😀",
		},
		{
			name:    "single lowercase escaped surrogate pair",
			pattern: `\ud83d\ude00`,
			want:    "😀",
		},
		{
			name:    "surrogate pair with prefix and suffix",
			pattern: `(?<=\uD83D\uDE00)\w+`,
			want:    `(?<=😀)\w+`,
		},
		{
			name:    "multiple surrogate pairs",
			pattern: `\uD83D\uDE00-\uD83D\uDE80`,
			want:    "😀-🚀",
		},
		{
			name:    "non-ASCII prefix before surrogate pair",
			pattern: `café\uD83D\uDE00!`,
			want:    "café😀!",
		},
		{
			name:    "lone high surrogate followed by BMP",
			pattern: `\uD83D\u0041`,
			want:    `\uD83D\u0041`,
		},
		{
			name:    "lone low surrogate followed by high surrogate",
			pattern: `\uDE00\uD83D`,
			want:    `\uDE00\uD83D`,
		},
		{
			name:    "two high surrogates",
			pattern: `\uD83D\uD83D`,
			want:    `\uD83D\uD83D`,
		},
		{
			name:    "invalid hex in first escape",
			pattern: `\uD83G\uDE00`,
			want:    `\uD83G\uDE00`,
		},
		{
			name:    "invalid hex in second escape",
			pattern: `\uD83D\uDE0Z`,
			want:    `\uD83D\uDE0Z`,
		},
		{
			name:    "escaped backslash prevents decoding",
			pattern: `\\uD83D\uDE00`,
			want:    `\\uD83D\uDE00`,
		},
		{
			name:    "escaped backslash followed by valid surrogate pair",
			pattern: `\\\uD83D\uDE00`,
			want:    `\\😀`,
		},
		{
			name:    "short pattern empty",
			pattern: ``,
			want:    ``,
		},
		{
			name:    "short pattern under 12 bytes",
			pattern: `\uD83D\uDE0`,
			want:    `\uD83D\uDE0`,
		},
		{
			name:    "plain regex without surrogate escapes",
			pattern: `(?<=[a-z]+)\d{2,4}`,
			want:    `(?<=[a-z]+)\d{2,4}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := convertRegExpPatternToUnicode(tc.pattern); got != tc.want {
				t.Fatalf("convertRegExpPatternToUnicode(%q) = %q, want %q", tc.pattern, got, tc.want)
			}
		})
	}
}

func TestRegExpGuard_ConvertRegExpPatternToUTF16(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		want    string
	}{
		{
			name:    "single literal non-BMP rune",
			pattern: "😀",
			want:    `\ud83d\ude00`,
		},
		{
			name:    "non-BMP rune inside lookbehind",
			pattern: `(?<=😀)\w+`,
			want:    `(?<=\ud83d\ude00)\w+`,
		},
		{
			name:    "multiple non-BMP runes",
			pattern: "a😀b🚀c",
			want:    `a\ud83d\ude00b\ud83d\ude80c`,
		},
		{
			name:    "escaped non-BMP rune doubles preceding backslash",
			pattern: `\😀`,
			want:    `\\\ud83d\ude00`,
		},
		{
			name:    "escaped non-BMP rune with surrounding text",
			pattern: `x\😀y`,
			want:    `x\\\ud83d\ude00y`,
		},
		{
			name:    "pure ASCII pattern unchanged",
			pattern: `(?<=foo)\d+`,
			want:    `(?<=foo)\d+`,
		},
		{
			name:    "pure BMP non-ASCII pattern unchanged",
			pattern: `café-日本語`,
			want:    `café-日本語`,
		},
		{
			name:    "empty pattern unchanged",
			pattern: "",
			want:    "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := convertRegExpPatternToUTF16(tc.pattern); got != tc.want {
				t.Fatalf("convertRegExpPatternToUTF16(%q) = %q, want %q", tc.pattern, got, tc.want)
			}
		})
	}
}

func TestRegExpGuard_AdvanceJSStringIndex(t *testing.T) {
	cases := []struct {
		name    string
		s       string
		pos     int64
		unicode bool
		want    int64
	}{
		{
			name:    "ASCII unicode false",
			s:       "abc",
			pos:     0,
			unicode: false,
			want:    1,
		},
		{
			name:    "ASCII unicode true",
			s:       "abc",
			pos:     1,
			unicode: true,
			want:    2,
		},
		{
			name:    "surrogate pair with unicode false advances by 1",
			s:       "😀a",
			pos:     0,
			unicode: false,
			want:    1,
		},
		{
			name:    "BMP non-ASCII rune with unicode true advances by 1",
			s:       "éa",
			pos:     0,
			unicode: true,
			want:    1,
		},
		{
			name:    "surrogate pair at start with unicode true advances by 2",
			s:       "😀a",
			pos:     0,
			unicode: true,
			want:    2,
		},
		{
			name:    "surrogate pair mid-string with unicode true advances by 2",
			s:       "a😀b",
			pos:     1,
			unicode: true,
			want:    3,
		},
		{
			name:    "trailing surrogate position advances by 1",
			s:       "😀a",
			pos:     1,
			unicode: true,
			want:    2,
		},
		{
			name:    "lone surrogate rune advances by 1",
			s:       string(rune(0xD800)) + "a",
			pos:     0,
			unicode: true,
			want:    1,
		},
		{
			name:    "negative index on non-ASCII advances by 1",
			s:       "😀a",
			pos:     -1,
			unicode: true,
			want:    0,
		},
		{
			name:    "end position at last code unit advances by 1",
			s:       "😀",
			pos:     1,
			unicode: true,
			want:    2,
		},
		{
			name:    "position past end of non-ASCII string advances by 1",
			s:       "😀",
			pos:     2,
			unicode: true,
			want:    3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := advanceJSStringIndex(tc.s, tc.pos, tc.unicode); got != tc.want {
				t.Fatalf("advanceJSStringIndex(%q, %d, %v) = %d, want %d", tc.s, tc.pos, tc.unicode, got, tc.want)
			}
		})
	}
}

func TestGojaRegExpGuard_MatchAllEdgeCases(t *testing.T) {
	tmp := t.TempDir()

	t.Run("non-global Symbol.matchAll and post-exhaustion next calls", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code: `
const out = {};

// Non-global matching pattern via RegExp.prototype[Symbol.matchAll].call
const iter = RegExp.prototype[Symbol.matchAll].call(/a/, "aba");
const s1 = iter.next();
const s2 = iter.next();
const s3 = iter.next();
out.nonGlobalHit = {
	firstVal: s1.value[0],
	firstIdx: s1.value.index,
	firstDone: s1.done,
	secondUndef: s2.value === undefined,
	secondDone: s2.done,
	thirdUndef: s3.value === undefined,
	thirdDone: s3.done,
};

// Non-global non-matching pattern + post-exhaustion next()
const missIter = RegExp.prototype[Symbol.matchAll].call(/z/, "aba");
const m1 = missIter.next();
const m2 = missIter.next();
out.nonGlobalMiss = {
	firstUndef: m1.value === undefined,
	firstDone: m1.done,
	secondUndef: m2.value === undefined,
	secondDone: m2.done,
};

// Global iterator post-exhaustion next()
const gIter = "ab".matchAll(/a/g);
const g1 = gIter.next();
const g2 = gIter.next();
const g3 = gIter.next();
out.globalExhausted = {
	firstVal: g1.value[0],
	firstDone: g1.done,
	secondUndef: g2.value === undefined,
	secondDone: g2.done,
	thirdUndef: g3.value === undefined,
	thirdDone: g3.done,
};

out;
`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		got := marshalCompactNoEscape(res.Result)
		for _, want := range []string{
			`"nonGlobalHit":{"firstDone":false,"firstIdx":0,"firstVal":"a","secondDone":true,"secondUndef":true,"thirdDone":true,"thirdUndef":true}`,
			`"nonGlobalMiss":{"firstDone":true,"firstUndef":true,"secondDone":true,"secondUndef":true}`,
			`"globalExhausted":{"firstDone":false,"firstVal":"a","secondDone":true,"secondUndef":true,"thirdDone":true,"thirdUndef":true}`,
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing expected output %s in %s", want, got)
			}
		}
	})

	t.Run("zero-length global matchAll on ASCII and surrogate-pair strings", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code: `
const out = {};

// ASCII with /g: empty matches at 0, 1, 2
out.asciiG = [..."ab".matchAll(/(?:)/g)].map(m => ({ v: m[0], i: m.index }));

// Surrogate pair with /g (non-unicode): advances 1 UTF-16 code unit at a time (0, 1, 2, 3)
out.surrogateG = [..."😀a".matchAll(/(?:)/g)].map(m => ({ v: m[0], i: m.index }));

// Surrogate pair with /gu (unicode): advances 2 code units across 😀, then 1 across a (0, 2, 3)
out.surrogateGU = [..."😀a".matchAll(/(?:)/gu)].map(m => ({ v: m[0], i: m.index }));

// Zero-length lookahead via regexp2 path with /gu on surrogate pair
out.lookaheadGU = [..."😀a".matchAll(/(?=.)/gu)].map(m => ({ v: m[0], i: m.index }));

out;
`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		got := marshalCompactNoEscape(res.Result)
		for _, want := range []string{
			`"asciiG":[{"i":0,"v":""},{"i":1,"v":""},{"i":2,"v":""}]`,
			`"surrogateG":[{"i":0,"v":""},{"i":1,"v":""},{"i":2,"v":""},{"i":3,"v":""}]`,
			`"surrogateGU":[{"i":0,"v":""},{"i":2,"v":""},{"i":3,"v":""}]`,
			`"lookaheadGU":[{"i":0,"v":""},{"i":2,"v":""}]`,
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing expected output %s in %s", want, got)
			}
		}
	})
}

func TestGojaRegExpGuard_EnsureRegexp2UnicodePaths(t *testing.T) {
	tmp := t.TempDir()

	res := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		TimeoutMs: 2000,
		Code: `
const out = {};

// Non-RE2 lookbehind with escaped surrogate pair under /u -> ensureRegexp2 -> convertRegExpPatternToUnicode
const uniEscRe = new RegExp("(?<=\\uD83D\\uDE00)\\w+", "u");
const uniEscMatch = uniEscRe.exec("😀hello");
out.uniEsc = { val: uniEscMatch[0], index: uniEscMatch.index };

// Non-RE2 lookbehind with literal non-BMP rune without /u -> ensureRegexp2 -> convertRegExpPatternToUTF16
const utf16LitRe = /(?<=😀)\w+/;
const utf16LitMatch = utf16LitRe.exec("😀world");
out.utf16Lit = { val: utf16LitMatch[0], index: utf16LitMatch.index };

// Global matchAll with lookbehind + escaped surrogate pair (/gu)
const uniAllRe = new RegExp("(?<=\\uD83D\\uDE00)\\w+", "gu");
out.uniAll = [..."😀one 😀two".matchAll(uniAllRe)].map(m => ({ val: m[0], index: m.index }));

// Global matchAll with lookbehind + literal non-BMP rune (/g, no /u)
out.utf16All = [..."😀alpha 😀beta".matchAll(/(?<=😀)\w+/g)].map(m => ({ val: m[0], index: m.index }));

out;
`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	got := marshalCompactNoEscape(res.Result)
	for _, want := range []string{
		`"uniEsc":{"index":2,"val":"hello"}`,
		`"utf16Lit":{"index":2,"val":"world"}`,
		`"uniAll":[{"index":2,"val":"one"},{"index":8,"val":"two"}]`,
		`"utf16All":[{"index":2,"val":"alpha"},{"index":10,"val":"beta"}]`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing expected output %s in %s", want, got)
		}
	}
}
