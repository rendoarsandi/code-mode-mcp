package main

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dop251/goja"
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

func TestRegExpGuard_ReceiverCacheEvictionAndTurnClear(t *testing.T) {
	vm, budget := newConfiguredVMWithBudget()
	if budget == nil || budget.guard == nil {
		t.Fatalf("expected budget and guard to be initialized")
	}
	g := budget.guard

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	budget.set(ctx, "timeout")

	// Fill receiverCache up to maxRegExpGuardCacheEntries.
	_, err := vm.RunString(fmt.Sprintf(`
		const res = [];
		for (let i = 0; i < %d; i++) {
			const re = new RegExp("item_" + i);
			res.push(re.test("item_" + i));
		}
		if (res.length !== %d || !res.every(Boolean)) {
			throw new Error("unexpected match failure");
		}
	`, maxRegExpGuardCacheEntries, maxRegExpGuardCacheEntries))
	if err != nil {
		t.Fatalf("unexpected error filling receiver cache: %v", err)
	}
	if got := len(g.receiverCache); got != maxRegExpGuardCacheEntries {
		t.Fatalf("expected receiverCache len=%d, got %d", maxRegExpGuardCacheEntries, got)
	}

	// One more distinct RegExp receiver must trigger bounded eviction (clear + insert = 1).
	_, err = vm.RunString(`new RegExp("overflow_item").test("overflow_item")`)
	if err != nil {
		t.Fatalf("unexpected error on overflow receiver: %v", err)
	}
	if got := len(g.receiverCache); got != 1 {
		t.Fatalf("expected receiverCache len=1 after cap eviction, got %d", got)
	}

	// Calling budget.clear() at turn end must clear receiverCache so persistent sessions
	// do not retain dead JS RegExp objects across turns.
	budget.clear()
	if got := len(g.receiverCache); got != 0 {
		t.Fatalf("expected receiverCache len=0 after budget.clear(), got %d", got)
	}

	// Verify persistent session turn completion clears receiverCache automatically.
	tmp := t.TempDir()
	sessID := "regexp-receiver-cache-clear-" + t.Name()
	res := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		SessionId: sessID,
		Code:      `const r = /hello_world/; r.test("hello_world")`,
	})
	if res.Error != "" || res.Result != true {
		t.Fatalf("unexpected session exec result: %+v", res)
	}
	sess := globalSessionPool.acquire(sessID, true, false)
	sess.mu.Lock()
	cacheLen := len(sess.budget.guard.receiverCache)
	sess.mu.Unlock()
	if cacheLen != 0 {
		t.Fatalf("expected persistent session receiverCache to be cleared after turn, got len=%d", cacheLen)
	}
}

func TestRegExpGuard_CompileInvalidation(t *testing.T) {
	tmp := t.TempDir()

	t.Run("compile updates cached pattern and flags", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code: `
				const re = /foo/;
				const a = re.test("foo");
				const b = re.test("BAR");
				re.compile("bar", "i");
				const c = re.test("BAR");
				const d = re.test("foo");
				({ a, b, c, d, src: re.source, flags: re.flags });
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		got := marshalCompactNoEscape(res.Result)
		for _, want := range []string{`"a":true`, `"b":false`, `"c":true`, `"d":false`, `"flags":"i"`, `"src":"bar"`} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %s in %s", want, got)
			}
		}
	})

	t.Run("compile from RE2 to backtracking pattern enforces timeout", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code: `
				const re = /a/;
				re.test("a"); // populate receiverCache with RE2 entry
				re.compile("(a+)+\\1$"); // must invalidate cached RE2 entry immediately
				re.test("a".repeat(30) + "!");
			`,
		})
		elapsed := time.Since(start)
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected execution timeout after compile to backtracking pattern, got: %+v", res)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("expected compile-invalidated backtracking regex to abort within 250ms, took %v", elapsed)
		}
	})

	t.Run("compile triggered inside argument toString enforces timeout", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code: `
				const re = /a/;
				re.exec("a"); // populate receiverCache with RE2 entry
				re.exec({
					toString() {
						re.compile("(a+)+\\1$");
						return "a".repeat(30) + "!";
					}
				});
			`,
		})
		elapsed := time.Since(start)
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected execution timeout when toString calls compile, got: %+v", res)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("expected toString-compile regex to abort within 250ms, took %v", elapsed)
		}
	})

	t.Run("compile triggered inside lastIndex valueOf enforces timeout", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code: `
				const re = /a/g;
				re.exec("a"); // populate receiverCache with RE2 global entry
				re.lastIndex = {
					valueOf() {
						re.compile("(a+)+\\1$");
						return 0;
					}
				};
				re.exec("a".repeat(30) + "!");
			`,
		})
		elapsed := time.Since(start)
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected execution timeout when lastIndex.valueOf calls compile, got: %+v", res)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("expected lastIndex-compile regex to abort within 250ms, took %v", elapsed)
		}
	})
}

func TestRegExpGuard_NullPrototypeAndInvalidReceivers(t *testing.T) {
	vm, budget := newConfiguredVMWithBudget()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	budget.set(ctx, "timeout")
	defer budget.clear()

	// Genuine RegExp with null prototype should succeed on miss AND subsequent hit.
	v, err := vm.RunString(`
		const re = Object.setPrototypeOf(/foo(\d+)/, null);
		const m1 = RegExp.prototype.exec.call(re, "foo42");
		const m2 = RegExp.prototype.exec.call(re, "foo99");
		const t1 = RegExp.prototype.test.call(re, "foo7");
		m1[1] + ":" + m2[1] + ":" + t1;
	`)
	if err != nil {
		t.Fatalf("null-prototype RegExp failed: %v", err)
	}
	if v.String() != "42:99:true" {
		t.Fatalf("unexpected null-prototype RegExp result: %q", v.String())
	}
	if len(budget.guard.receiverCache) != 1 {
		t.Fatalf("expected 1 cached null-prototype RegExp receiver, got %d", len(budget.guard.receiverCache))
	}

	// Incompatible receivers must throw TypeError and must not be cached.
	for _, expr := range []string{
		`RegExp.prototype.exec.call({}, "abc")`,
		`RegExp.prototype.exec.call(Object.create(null), "abc")`,
		`RegExp.prototype.exec.call(RegExp.prototype, "abc")`,
		`RegExp.prototype.test.call(123, "abc")`,
	} {
		if _, err := vm.RunString(expr); err == nil || !strings.Contains(err.Error(), "TypeError") {
			t.Fatalf("expected TypeError for %s, got: %v", expr, err)
		}
	}
	if len(budget.guard.receiverCache) != 1 {
		t.Fatalf("invalid receivers must not be cached; expected len=1, got %d", len(budget.guard.receiverCache))
	}
}

func TestRegExpGuard_CustomExecOverridePreserved(t *testing.T) {
	tmp := t.TempDir()
	res := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			let calls = 0;
			const re = /abc/;
			re.exec = function(s) {
				calls++;
				return s === "custom" ? ["custom"] : null;
			};
			const t1 = re.test("custom");
			const t2 = re.test("abc");
			({ calls, t1, t2 });
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	got := marshalCompactNoEscape(res.Result)
	for _, want := range []string{`"calls":2`, `"t1":true`, `"t2":false`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
}

func TestRegExpGuard_DeadlineInterruptionRE2AndRegexp2(t *testing.T) {
	tmp := t.TempDir()

	t.Run("RE2 fast path interrupts on expired atomic budget", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code: `
				const re = /foo[0-9]+/;
				const s = "prefix foo12345 suffix";
				let n = 0;
				while (true) {
					if (re.test(s)) n++;
				}
			`,
		})
		elapsed := time.Since(start)
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected timeout on RE2 loop, got: %+v", res)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("expected RE2 loop to abort within 250ms, took %v", elapsed)
		}
	})

	t.Run("regexp2 path interrupts on backtracking pattern", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code:      `/(a+)+\1$/.exec("a".repeat(30) + "!")`,
		})
		elapsed := time.Since(start)
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected timeout on regexp2 backtracking, got: %+v", res)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("expected regexp2 backtracking to abort within 250ms, took %v", elapsed)
		}
	})

	t.Run("direct checkDeadline interrupts immediately when expired flag is set", func(t *testing.T) {
		vm, budget := newConfiguredVMWithBudget()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		budget.set(ctx, "custom-timeout-msg")
		budget.markExpired()
		defer budget.clear()

		_, err := vm.RunString(`/foo/.test("foo")`)
		if err == nil || !strings.Contains(err.Error(), "custom-timeout-msg") {
			t.Fatalf("expected custom-timeout-msg interrupt error, got: %v", err)
		}
	})

	t.Run("direct newConfiguredVM outside runCodeExec works with default timeout", func(t *testing.T) {
		vm := newConfiguredVM()
		v, err := vm.RunString(`/(?<=hello )\w+/.exec("hello world")[0] + ":" + /foo/.test("foobar")`)
		if err != nil {
			t.Fatalf("direct newConfiguredVM failed: %v", err)
		}
		if v.String() != "world:true" {
			t.Fatalf("unexpected direct VM result: %q", v.String())
		}
	})
}

func BenchmarkCat2_RegExp_GuardOverhead(b *testing.B) {
	const script = `(() => {
		const re = /^func\s+([A-Za-z_][A-Za-z0-9_]*)\(/;
		let hits = 0;
		for (let i = 0; i < 1000; i++) {
			if (re.test("func handleRequest(ctx, req) {")) hits++;
		}
		return hits;
	})()`
	prog := goja.MustCompile("<bench-regexp>", script, false)

	b.Run("raw_goja_1t", func(b *testing.B) {
		vm := goja.New()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			v, err := vm.RunProgram(prog)
			if err != nil || v.ToInteger() != 1000 {
				b.Fatalf("unexpected result: v=%v err=%v", v, err)
			}
		}
	})

	b.Run("guarded_1t", func(b *testing.B) {
		vm, budget := newConfiguredVMWithBudget()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		budget.set(ctx, "timeout")
		defer budget.clear()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			v, err := vm.RunProgram(prog)
			if err != nil || v.ToInteger() != 1000 {
				b.Fatalf("unexpected result: v=%v err=%v", v, err)
			}
		}
	})

	runParallelWorkers := func(b *testing.B, guarded bool, workers int) {
		prev := runtime.GOMAXPROCS(workers)
		defer runtime.GOMAXPROCS(prev)

		vms := make([]*goja.Runtime, workers)
		budgets := make([]*vmRegExpBudget, workers)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for i := 0; i < workers; i++ {
			if guarded {
				vms[i], budgets[i] = newConfiguredVMWithBudget()
				budgets[i].set(ctx, "timeout")
			} else {
				vms[i] = goja.New()
			}
		}
		defer func() {
			for _, bg := range budgets {
				bg.clear()
			}
		}()

		b.ReportAllocs()
		b.ResetTimer()
		var wg sync.WaitGroup
		perWorker := b.N / workers
		rem := b.N % workers
		for w := 0; w < workers; w++ {
			iters := perWorker
			if w < rem {
				iters++
			}
			wg.Add(1)
			go func(idx, n int) {
				defer wg.Done()
				vm := vms[idx]
				for i := 0; i < n; i++ {
					v, err := vm.RunProgram(prog)
					if err != nil || v.ToInteger() != 1000 {
						b.Errorf("unexpected result: v=%v err=%v", v, err)
						return
					}
				}
			}(w, iters)
		}
		wg.Wait()
	}

	b.Run("raw_goja_4w", func(b *testing.B) {
		runParallelWorkers(b, false, 4)
	})

	b.Run("guarded_4w", func(b *testing.B) {
		runParallelWorkers(b, true, 4)
	})
}

func TestRegExpGuard_LastIndexValueOfCompileBypassAndSingleExecGet(t *testing.T) {
	dir := t.TempDir()
	// 1. Non-global RE2 regex mutated via lastIndex.valueOf() calling re.compile() must still time out.
	resNonGlobal := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		TimeoutMs: 120,
		Code: `
			const re = /a/;
			re.test("a");
			re.lastIndex = { valueOf() { re.compile("(a+)+\\1$"); return 0; } };
			re.test("a".repeat(30) + "!");
		`,
	})
	if !strings.Contains(resNonGlobal.Error, "timeout") && !strings.Contains(resNonGlobal.Error, "interrupt") {
		t.Fatalf("non-global lastIndex.valueOf() compile bypass was not stopped: %+v", resNonGlobal)
	}

	// 2. Global RE2 regex lastIndex.valueOf() must only be invoked ONCE (no double coercion or 2nd-call bypass).
	resSingleCoerce := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
			let calls = 0;
			const re = /a/g;
			re.test("a");
			re.lastIndex = { valueOf() { calls++; return 0; } };
			const matched = re.test("a");
			let execGets = 0;
			const rx2 = /a/;
			Object.defineProperty(rx2, "exec", { get() { execGets++; return () => ["a"]; } });
			const customMatched = rx2.test("a");
			({ calls, matched, execGets, customMatched });
		`,
	})
	if resSingleCoerce.Error != "" {
		t.Fatalf("unexpected error: %s", resSingleCoerce.Error)
	}
	m := resSingleCoerce.Result.(map[string]any)
	if m["calls"] != int64(1) || m["matched"] != true {
		t.Fatalf("expected single lastIndex.valueOf() call and match, got %+v", m)
	}
	if m["execGets"] != int64(1) || m["customMatched"] != true {
		t.Fatalf("expected single Get(exec) in RegExp.prototype.test, got %+v", m)
	}
}

func TestRegExpGuard_UTF16View_EnsureU16(t *testing.T) {
	t.Run("ASCII string skips UTF-16 encoding", func(t *testing.T) {
		v := newJSStringUTF16View("hello")
		v.ensureU16()
		if !v.ascii || v.u16Loaded || len(v.u16) != 0 {
			t.Fatalf("expected ASCII view to skip ensureU16, got ascii=%v loaded=%v len=%d", v.ascii, v.u16Loaded, len(v.u16))
		}
	})

	t.Run("BMP non-ASCII lazy loads and is idempotent", func(t *testing.T) {
		v := newJSStringUTF16View("café日本語")
		if v.ascii || v.u16Loaded {
			t.Fatalf("expected non-ASCII view to defer UTF-16 loading")
		}
		v.ensureU16()
		if !v.u16Loaded || len(v.u16) != 7 {
			t.Fatalf("expected 7 UTF-16 code units, got loaded=%v len=%d", v.u16Loaded, len(v.u16))
		}
		firstSlicePtr := &v.u16[0]
		v.ensureU16()
		if &v.u16[0] != firstSlicePtr {
			t.Fatalf("expected second ensureU16 call to be a no-op")
		}
	})

	t.Run("astral surrogate pairs encode to two UTF-16 code units each", func(t *testing.T) {
		v := newJSStringUTF16View("a😀b🚀")
		v.ensureU16()
		if !v.u16Loaded || len(v.u16) != 6 {
			t.Fatalf("expected 6 UTF-16 code units for a😀b🚀, got loaded=%v len=%d", v.u16Loaded, len(v.u16))
		}
		if v.u16[1] != 0xD83D || v.u16[2] != 0xDE00 || v.u16[4] != 0xD83D || v.u16[5] != 0xDE80 {
			t.Fatalf("unexpected UTF-16 surrogate encoding: %X", v.u16)
		}
	})
}

func TestRegExpGuard_UTF16View_Advance(t *testing.T) {
	cases := []struct {
		name    string
		s       string
		pos     int64
		unicode bool
		want    int64
	}{
		{name: "ASCII non-unicode", s: "abc", pos: 0, unicode: false, want: 1},
		{name: "ASCII unicode", s: "abc", pos: 1, unicode: true, want: 2},
		{name: "BMP non-ASCII unicode", s: "café", pos: 3, unicode: true, want: 4},
		{name: "astral non-unicode advances by 1", s: "😀a", pos: 0, unicode: false, want: 1},
		{name: "astral high surrogate unicode advances by 2", s: "😀a", pos: 0, unicode: true, want: 2},
		{name: "astral mid-string high surrogate unicode advances by 2", s: "a😀b", pos: 1, unicode: true, want: 3},
		{name: "astral low surrogate unicode advances by 1", s: "😀a", pos: 1, unicode: true, want: 2},
		{name: "last code unit unicode advances by 1", s: "😀", pos: 1, unicode: true, want: 2},
		{name: "past end unicode advances by 1", s: "😀", pos: 2, unicode: true, want: 3},
		{name: "negative pos unicode advances by 1", s: "😀a", pos: -1, unicode: true, want: 0},
		{name: "lone surrogate rune advances by 1", s: string(rune(0xD800)) + "a", pos: 0, unicode: true, want: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := newJSStringUTF16View(tc.s)
			if got := v.advance(tc.pos, tc.unicode); got != tc.want {
				t.Fatalf("view(%q).advance(%d, %v) = %d, want %d", tc.s, tc.pos, tc.unicode, got, tc.want)
			}
		})
	}
}

func TestRegExpGuard_UTF16View_ByteOffset(t *testing.T) {
	t.Run("ASCII offsets including <=0 and past end", func(t *testing.T) {
		v := newJSStringUTF16View("hello")
		for _, tc := range []struct {
			pos  int
			want int
		}{
			{-2, 0},
			{0, 0},
			{2, 2},
			{5, 5},
			{99, 5},
		} {
			if got := v.byteOffset(tc.pos); got != tc.want {
				t.Fatalf("ASCII byteOffset(%d) = %d, want %d", tc.pos, got, tc.want)
			}
		}
	})

	t.Run("BMP CJK monotonic forward and backward cache reset", func(t *testing.T) {
		s := "café日本語"
		// c(1) a(1) f(1) é(2) 日(3) 本(3) 語(3) -> total 14 bytes, 7 UTF-16 units
		v := newJSStringUTF16View(s)
		queries := []struct {
			pos  int
			want int
		}{
			{0, 0},
			{3, 3},   // before é
			{4, 5},   // after é
			{6, 11},  // after 日本
			{7, 14},  // end
			{99, 14}, // past end
			{4, 5},   // backward reset
			{5, 8},   // forward from reset
		}
		for _, q := range queries {
			if got := v.byteOffset(q.pos); got != q.want {
				t.Fatalf("BMP byteOffset(%d) = %d, want %d", q.pos, got, q.want)
			}
		}
	})

	t.Run("astral emoji forward, backward, and past-end offsets", func(t *testing.T) {
		s := "a😀b🚀c"
		// a(1) 😀(4, 2 u16) b(1) 🚀(4, 2 u16) c(1) -> total 11 bytes, 7 UTF-16 units
		v := newJSStringUTF16View(s)
		queries := []struct {
			pos  int
			want int
		}{
			{-1, 0},
			{0, 0},
			{1, 1},   // start of 😀
			{3, 5},   // start of b (after 😀)
			{4, 6},   // start of 🚀
			{6, 10},  // start of c (after 🚀)
			{7, 11},  // end
			{20, 11}, // past end
			{1, 1},   // backward reset to start of 😀
			{3, 5},   // forward again
		}
		for _, q := range queries {
			if got := v.byteOffset(q.pos); got != q.want {
				t.Fatalf("astral byteOffset(%d) = %d, want %d", q.pos, got, q.want)
			}
		}
	})
}

func TestRegExpGuard_SymbolReplaceAndSplitUnicode(t *testing.T) {
	vm, budget := newConfiguredVMWithBudget()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	budget.set(ctx, "timeout")
	defer budget.clear()

	rawVM := goja.New()

	cases := []struct {
		name string
		expr string
	}{
		{
			name: "Symbol.replace global unicode on emoji and CJK with template escapes",
			expr: `"a😀b日本語c🚀d".replace(/(?<sym>😀|🚀|日本)/gu, "[$$:$&:$` + "`" + `:$':$<sym>]")`,
		},
		{
			name: "Symbol.replace global unicode with functional replacer on emoji and CJK",
			expr: `
				(() => {
					const log = [];
					const out = "😀日本語🚀".replace(/(😀|🚀)/gu, (m, g1, off) => {
						log.push(g1 + "@" + off);
						return "*";
					});
					return out + "|" + log.join(",");
				})()
			`,
		},
		{
			name: "Symbol.replace zero-length global /gu skips surrogate pairs",
			expr: `"😀a🚀".replace(/(?:)/gu, "|")`,
		},
		{
			name: "Symbol.replace zero-length global /g steps through UTF-16 code units",
			expr: `
				(() => {
					const offs = [];
					"😀a🚀".replace(/(?:)/g, (m, off) => { offs.push(off); return ""; });
					return offs.join(",");
				})()
			`,
		},
		{
			name: "Symbol.replace lone UTF-16 surrogates with /g and /gu",
			expr: `
				(() => {
					const s = "\uD83Da\uDE00";
					const gOffs = [];
					const guOffs = [];
					s.replace(/(?:)/g, (m, off) => { gOffs.push(off); return ""; });
					s.replace(/(?:)/gu, (m, off) => { guOffs.push(off); return ""; });
					return gOffs.join(",") + "|" + guOffs.join(",");
				})()
			`,
		},
		{
			name: "Symbol.split global/unicode on emoji and CJK with captures and limits",
			expr: `
				JSON.stringify([
					"😀a日本語b🚀c".split(/(😀|🚀)/u),
					"😀a日本語b🚀c".split(/(😀|🚀)/u, 3),
					"😀a日本語b🚀c".split(/日本/u, 0),
					"😀a日本語b🚀c".split(/日本/u, -1),
					"".split(/a/u),
					"".split(/(?:)/u)
				])
			`,
		},
		{
			name: "Symbol.split zero-length /(?:)/u keeps surrogate pairs intact",
			expr: `JSON.stringify("😀a🚀日本".split(/(?:)/u))`,
		},
		{
			name: "Symbol.split zero-length /(?:)/ non-unicode splits code units",
			expr: `JSON.stringify("a😀b".split(/(?:)/).map(s => s.length))`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, gotErr := vm.RunString(tc.expr)
			want, wantErr := rawVM.RunString(tc.expr)
			if gotErr != nil || wantErr != nil {
				t.Fatalf("error mismatch for %s:\n  guarded err: %v\n  raw err:     %v", tc.name, gotErr, wantErr)
			}
			if got.String() != want.String() {
				t.Fatalf("parity mismatch for %s:\n  guarded: %q\n  raw:     %q", tc.name, got.String(), want.String())
			}
		})
	}

	t.Run("Symbol.split lone UTF-16 surrogates with /u terminates and preserves element boundaries", func(t *testing.T) {
		got, err := vm.RunString(`
			(() => {
				const parts = "\uD83Da\uDE00".split(/(?:)/u);
				return JSON.stringify({ len: parts.length, mid: parts[1] });
			})()
		`)
		if err != nil {
			t.Fatalf("unexpected error splitting lone surrogates: %v", err)
		}
		if got.String() != `{"len":3,"mid":"a"}` {
			t.Fatalf("unexpected lone surrogate split result: %s", got.String())
		}
	})
}

func TestRegExpGuard_SymbolSplitAndReplaceFastPathParity(t *testing.T) {
	vm, budget := newConfiguredVMWithBudget()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	budget.set(ctx, "timeout")
	defer budget.clear()

	rawVM := goja.New()

	cases := []struct {
		name string
		expr string
	}{
		{
			name: "split lines CRLF and LF",
			expr: `JSON.stringify("line1\nline2\r\nline3\n".split(/\r?\n/))`,
		},
		{
			name: "split with matched and unmatched optional capture groups",
			expr: `JSON.stringify("a,b;c,d".split(/(,)|(;)/).map(v => v === undefined ? "<undef>" : v))`,
		},
		{
			name: "split with limit bounds",
			expr: `JSON.stringify([
				"a,b,c,d".split(/,/, 0),
				"a,b,c,d".split(/,/, 1),
				"a,b,c,d".split(/,/, 2),
				"a,b,c,d".split(/(,)/, 3),
				"a,b,c,d".split(/,/, -1),
				"a,b,c,d".split(/,/, 99)
			])`,
		},
		{
			name: "split with zero-length RE2 patterns",
			expr: `JSON.stringify([
				"abc".split(/(?:)/),
				"ab".split(/a*/),
				"aab".split(/a?/),
				"aba".split(/a*/),
				"abb".split(/a*|b/),
				"ba".split(/a*/),
				"foo bar".split(/\b/)
			])`,
		},
		{
			name: "split with anchors ^ and $ and multiline",
			expr: `JSON.stringify([
				"a\nb\nc".split(/^/m),
				"a\nb\nc".split(/$/m),
				"abc".split(/^/),
				"abc".split(/$/)
			])`,
		},
		{
			name: "split with sticky flag preserves ES6 non-sticky split semantics",
			expr: `
				(() => {
					const re = /,/y;
					re.lastIndex = 5;
					return JSON.stringify({ out: "a,b,c".split(re), li: re.lastIndex });
				})()
			`,
		},
		{
			name: "split with non-RE2 lookbehind and lookahead",
			expr: `JSON.stringify([
				"a,b,c".split(/(?<=,)/),
				"abc".split(/(?=.)/),
				"a1b2c".split(/(?<=\d)/),
				"fooBarBaz".split(/(?=[A-Z])/),
				"a,b,c".split(/(?<=,)/, 2),
				"".split(/(?=.)/),
				"".split(/(?=)/)
			])`,
		},
		{
			name: "split with astral surrogate pairs with and without /u",
			expr: `JSON.stringify([
				"a😀b🚀c".split(/😀|🚀/u),
				"a😀b🚀c".split(/(😀)/u),
				"a😀b🚀c".split(/b/),
				"a😀b🚀c".split(/./).length,
				"a😀b🚀c".split(/./u).length,
				"😀a🚀".split(/(?<=😀)/u)
			])`,
		},
		{
			name: "split with custom Symbol.species",
			expr: `
				(() => {
					let speciesCalls = 0;
					class CustomRx extends RegExp {
						static get [Symbol.species]() {
							return function(rx, flags) {
								speciesCalls++;
								return new RegExp(rx.source, flags);
							};
						}
					}
					const out = "a,b,c".split(new CustomRx(","));
					return JSON.stringify({ speciesCalls, out });
				})()
			`,
		},
		{
			name: "split with custom prototype exec",
			expr: `
				(() => {
					let calls = 0;
					const orig = RegExp.prototype.exec;
					RegExp.prototype.exec = function(s) {
						calls++;
						return orig.call(this, s);
					};
					try {
						const out = "a,b".split(/,/);
						return JSON.stringify({ calls, out });
					} finally {
						RegExp.prototype.exec = orig;
					}
				})()
			`,
		},
		{
			name: "split with overridden flags property",
			expr: `
				(() => {
					const re = /a/;
					Object.defineProperty(re, "flags", { value: "i" });
					return JSON.stringify("xAxa".split(re));
				})()
			`,
		},
		{
			name: "replace global and non-global with anchors, captures, and templates",
			expr: `JSON.stringify([
				"foo bar foo".replace(/\bfoo\b/g, "baz"),
				"foo bar foo".replace(/\bfoo\b/, "baz"),
				"a1 b2 c3".replace(/([a-z])(\d)/g, "$2:$1:$$:$&:$` + "`" + `:$'"),
				"a1 b".replace(/([a-z])(\d)?/g, (m, g1, g2, off) => g1 + ":" + (g2 === undefined ? "_" : g2) + "@" + off)
			])`,
		},
		{
			name: "replace global with zero-length RE2 patterns matches ES6",
			expr: `JSON.stringify([
				"ab".replace(/(?:)/g, "|"),
				"ab".replace(/a*/g, "X"),
				"a".replace(/a|$/g, "X"),
				"a".replace(/a|\b/g, "X"),
				"foo bar".replace(/\b/g, "|"),
				"a\nb".replace(/^/gm, ">")
			])`,
		},
		{
			name: "replace with non-RE2 lookarounds and backreferences",
			expr: `JSON.stringify([
				"a1 b2 c3".replace(/(?<=[a-z])\d/g, "#"),
				"aa bb cc".replace(/([a-z])\1/g, "[$1]"),
				"😀one 😀two".replace(/(?<=😀)(\w+)/gu, (m, g1, off) => g1.toUpperCase() + "@" + off)
			])`,
		},
		{
			name: "replace with astral surrogate pairs with and without /u",
			expr: `JSON.stringify([
				"a😀b🚀c".replace(/😀|🚀/gu, "X"),
				"a😀b🚀c".replace(/./g, "x").length,
				"a😀b🚀c".replace(/./gu, "x").length,
				"a😀b🚀c".replace(/(b)/gu, (m, g1, off) => g1 + "@" + off)
			])`,
		},
		{
			name: "replace with custom exec override",
			expr: `
				(() => {
					const re = /a/g;
					let calls = 0;
					re.exec = function(s) {
						calls++;
						if (calls === 1) {
							const r = ["a"];
							r.index = 0;
							return r;
						}
						return null;
					};
					return JSON.stringify({ out: "aba".replace(re, "Z"), calls });
				})()
			`,
		},
		{
			name: "replace with non-writable lastIndex throws TypeError on global",
			expr: `
				(() => {
					const re = /a/g;
					Object.defineProperty(re, "lastIndex", { value: 0, writable: false });
					try {
						"aba".replace(re, "x");
						return "no-throw";
					} catch (e) {
						return e.name;
					}
				})()
			`,
		},
		{
			name: "replace resets lastIndex to 0 before calling replacer function",
			expr: `
				(() => {
					const re = /a/g;
					re.lastIndex = 99;
					const seen = [];
					const out = "aba".replace(re, (m) => { seen.push(re.lastIndex); return "X"; });
					return JSON.stringify({ out, seen, finalLI: re.lastIndex });
				})()
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, gotErr := vm.RunString(tc.expr)
			want, wantErr := rawVM.RunString(tc.expr)
			if gotErr != nil || wantErr != nil {
				t.Fatalf("error mismatch for %s:\n  guarded err: %v\n  raw err:     %v", tc.name, gotErr, wantErr)
			}
			if got.String() != want.String() {
				t.Fatalf("parity mismatch for %s:\n  guarded: %q\n  raw:     %q", tc.name, got.String(), want.String())
			}
		})
	}
}

func TestRegExpGuard_FastPathTimeoutAndCompileSideEffects(t *testing.T) {
	tmp := t.TempDir()

	t.Run("split non-RE2 backtracking enforces timeout", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code:      `("a".repeat(30) + "!").split(/(a+)+\1$/)`,
		})
		elapsed := time.Since(start)
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected timeout on backtracking split, got: %+v", res)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("expected backtracking split to abort within 250ms, took %v", elapsed)
		}
	})

	t.Run("replace non-RE2 backtracking enforces timeout", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code:      `("a".repeat(30) + "!").replace(/(a+)+\1$/g, "x")`,
		})
		elapsed := time.Since(start)
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected timeout on backtracking replace, got: %+v", res)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("expected backtracking replace to abort within 250ms, took %v", elapsed)
		}
	})

	t.Run("replace toString calling compile enforces timeout", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code: `
				const re = /a/g;
				"a".replace(re, "b");
				re[Symbol.replace]({
					toString() {
						re.compile("(a+)+\\1$", "g");
						return "a".repeat(30) + "!";
					}
				}, "x");
			`,
		})
		elapsed := time.Since(start)
		if !strings.Contains(res.Error, "execution timeout exceeded") {
			t.Fatalf("expected timeout when replace toString calls compile, got: %+v", res)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("expected toString-compile replace to abort within 250ms, took %v", elapsed)
		}
	})

	t.Run("split and replace enforce maxBytes allocation limit", func(t *testing.T) {
		vm, budget := newConfiguredVMWithBudget()
		budget.maxAllocBytes = 1024
		budget.guard.maxBytes = 1024
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		budget.set(ctx, "timeout")
		defer budget.clear()

		if _, err := vm.RunString(`"a\n".repeat(2000).split(/\r?\n/)`); err == nil || !strings.Contains(err.Error(), "RangeError") {
			t.Fatalf("expected RangeError on oversized split, got: %v", err)
		}
		if _, err := vm.RunString(`"foo ".repeat(500).replace(/\bfoo\b/g, "barbazqux")`); err == nil || !strings.Contains(err.Error(), "RangeError") {
			t.Fatalf("expected RangeError on oversized replace, got: %v", err)
		}
	})
}

func BenchmarkProbe_RegExpSymbolSplitAndReplace(b *testing.B) {
	line := "func handleRequest(ctx context.Context, req *Request) error { return foo(req) }\n"
	text16KB := strings.Repeat(line, 210) // ~16.8 KB
	text64KB := strings.Repeat(line, 840) // ~67.2 KB

	runBench := func(b *testing.B, guarded bool, text string, script string) {
		prog := goja.MustCompile("<bench-split-replace>", script, false)
		var vm *goja.Runtime
		var budget *vmRegExpBudget
		if guarded {
			vm, budget = newConfiguredVMWithBudget()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			budget.set(ctx, "timeout")
			defer budget.clear()
		} else {
			vm = goja.New()
		}
		_ = vm.Set("text", text)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := vm.RunProgram(prog); err != nil {
				b.Fatalf("unexpected error: %v", err)
			}
		}
	}

	b.Run("split_lines_16KB/raw_goja", func(b *testing.B) {
		runBench(b, false, text16KB, `text.split(/\r?\n/).length`)
	})
	b.Run("split_lines_16KB/guarded", func(b *testing.B) {
		runBench(b, true, text16KB, `text.split(/\r?\n/).length`)
	})
	b.Run("split_lines_64KB/raw_goja", func(b *testing.B) {
		runBench(b, false, text64KB, `text.split(/\r?\n/).length`)
	})
	b.Run("split_lines_64KB/guarded", func(b *testing.B) {
		runBench(b, true, text64KB, `text.split(/\r?\n/).length`)
	})
	b.Run("replace_global_16KB/raw_goja", func(b *testing.B) {
		runBench(b, false, text16KB, `text.replace(/\bfoo\b/g, "bar").length`)
	})
	b.Run("replace_global_16KB/guarded", func(b *testing.B) {
		runBench(b, true, text16KB, `text.replace(/\bfoo\b/g, "bar").length`)
	})
}

