package main

import (
	"fmt"
	"context"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
)

func newAllocLimitedVM(t *testing.T, maxBytes int64) (*goja.Runtime, *vmRegExpBudget) {
	t.Helper()
	vm := goja.New()
	budget := newVMRegExpBudget()
	budget.maxAllocBytes = maxBytes
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(func() {
		budget.clear()
		cancel()
	})
	budget.set(ctx, "timeout")
	installBuiltinAllocLimits(vm, maxBytes, budget)
	installRegExpGuard(vm, budget)
	return vm, budget
}

func runParityExpr(t *testing.T, wrappedVM *goja.Runtime, rawVM *goja.Runtime, expr string) (goja.Value, goja.Value) {
	t.Helper()
	got, gotErr := wrappedVM.RunString(expr)
	want, wantErr := rawVM.RunString(expr)
	if (gotErr != nil) != (wantErr != nil) {
		t.Fatalf("error mismatch for %s:\n  wrapped err: %v\n  raw err:     %v", expr, gotErr, wantErr)
	}
	if gotErr != nil {
		return nil, nil
	}
	return got, want
}

func assertParityString(t *testing.T, wrappedVM *goja.Runtime, rawVM *goja.Runtime, name, expr string) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		got, want := runParityExpr(t, wrappedVM, rawVM, expr)
		if got == nil && want == nil {
			return
		}
		if goja.IsUndefined(got) != goja.IsUndefined(want) {
			t.Fatalf("undefined mismatch for %s: wrapped=%v, raw=%v", expr, got, want)
		}
		if goja.IsUndefined(got) {
			return
		}
		if got.String() != want.String() {
			t.Fatalf("result mismatch for %s:\n  wrapped: %q\n  raw:     %q", expr, got.String(), want.String())
		}
	})
}

func TestGojaLimits_ToJSUint32(t *testing.T) {
	vm := goja.New()
	valueOfObj, err := vm.RunString(`({ valueOf() { return -5; } })`)
	if err != nil {
		t.Fatalf("failed to create valueOf object: %v", err)
	}

	cases := []struct {
		name string
		val  goja.Value
		want uint32
	}{
		{name: "nil", val: nil, want: 0},
		{name: "undefined", val: goja.Undefined(), want: 0},
		{name: "null", val: goja.Null(), want: 0},
		{name: "NaN", val: vm.ToValue(math.NaN()), want: 0},
		{name: "+Inf", val: vm.ToValue(math.Inf(1)), want: 0},
		{name: "-Inf", val: vm.ToValue(math.Inf(-1)), want: 0},
		{name: "zero", val: vm.ToValue(0), want: 0},
		{name: "negative zero", val: vm.ToValue(math.Copysign(0, -1)), want: 0},
		{name: "positive int", val: vm.ToValue(42), want: 42},
		{name: "positive fraction truncated", val: vm.ToValue(3.9), want: 3},
		{name: "negative fraction truncated toward zero", val: vm.ToValue(-0.9), want: 0},
		{name: "negative one wraps to MaxUint32", val: vm.ToValue(-1), want: math.MaxUint32},
		{name: "negative fraction wraps", val: vm.ToValue(-1.9), want: math.MaxUint32},
		{name: "negative exact 2^32 wraps to 0", val: vm.ToValue(-4294967296.0), want: 0},
		{name: "negative 2^32+1 wraps to MaxUint32", val: vm.ToValue(-4294967297.0), want: math.MaxUint32},
		{name: "max uint32", val: vm.ToValue(float64(math.MaxUint32)), want: math.MaxUint32},
		{name: "exact 2^32 wraps to 0", val: vm.ToValue(4294967296.0), want: 0},
		{name: "2^32+1 wraps to 1", val: vm.ToValue(4294967297.0), want: 1},
		{name: "2*2^32+7 wraps to 7", val: vm.ToValue(8589934599.0), want: 7},
		{name: "numeric string", val: vm.ToValue("123"), want: 123},
		{name: "negative numeric string", val: vm.ToValue("-2"), want: math.MaxUint32 - 1},
		{name: "non-numeric string", val: vm.ToValue("abc"), want: 0},
		{name: "boolean true", val: vm.ToValue(true), want: 1},
		{name: "boolean false", val: vm.ToValue(false), want: 0},
		{name: "object with valueOf", val: valueOfObj, want: math.MaxUint32 - 4},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := toJSUint32(tc.val); got != tc.want {
				t.Fatalf("toJSUint32(%v) = %d, want %d", tc.val, got, tc.want)
			}
		})
	}
}

func TestGojaLimits_ByteOffsetToUTF16Pos(t *testing.T) {
	cases := []struct {
		name    string
		s       string
		byteOff int
		want    int
	}{
		{name: "empty string zero offset", s: "", byteOff: 0, want: 0},
		{name: "negative offset", s: "abc", byteOff: -5, want: 0},
		{name: "zero offset", s: "😀abc", byteOff: 0, want: 0},
		{name: "ASCII mid", s: "hello", byteOff: 3, want: 3},
		{name: "ASCII past end clamped", s: "hello", byteOff: 99, want: 5},
		{name: "2-byte UTF-8 BMP", s: "café!", byteOff: 5, want: 4},
		{name: "3-byte UTF-8 CJK", s: "日本語a", byteOff: 6, want: 2},
		{name: "3-byte UTF-8 CJK end", s: "日本語a", byteOff: 9, want: 3},
		{name: "astral surrogate pair before", s: "a😀b🚀c", byteOff: 1, want: 1},
		{name: "astral surrogate pair after first emoji", s: "a😀b🚀c", byteOff: 5, want: 3},
		{name: "astral surrogate pair before second emoji", s: "a😀b🚀c", byteOff: 6, want: 4},
		{name: "astral surrogate pair after second emoji", s: "a😀b🚀c", byteOff: 10, want: 6},
		{name: "astral surrogate pair past end", s: "a😀b🚀c", byteOff: 100, want: 7},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := byteOffsetToUTF16Pos(tc.s, tc.byteOff); got != tc.want {
				t.Fatalf("byteOffsetToUTF16Pos(%q, %d) = %d, want %d", tc.s, tc.byteOff, got, tc.want)
			}
		})
	}
}

func TestGojaLimits_ClampRelativeIndex(t *testing.T) {
	cases := []struct {
		name   string
		idx    int64
		inf    int
		length int64
		want   int64
	}{
		{name: "negative infinity", idx: 0, inf: -1, length: 10, want: 0},
		{name: "positive infinity", idx: 0, inf: 1, length: 10, want: 10},
		{name: "negative within bounds", idx: -3, inf: 0, length: 10, want: 7},
		{name: "negative exact -length", idx: -10, inf: 0, length: 10, want: 0},
		{name: "negative below -length clamped to 0", idx: -25, inf: 0, length: 10, want: 0},
		{name: "zero", idx: 0, inf: 0, length: 10, want: 0},
		{name: "positive within bounds", idx: 4, inf: 0, length: 10, want: 4},
		{name: "positive equal to length", idx: 10, inf: 0, length: 10, want: 10},
		{name: "positive above length clamped", idx: 42, inf: 0, length: 10, want: 10},
		{name: "zero length positive", idx: 5, inf: 0, length: 0, want: 0},
		{name: "zero length negative", idx: -5, inf: 0, length: 0, want: 0},
		{name: "zero length positive inf", idx: 0, inf: 1, length: 0, want: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clampRelativeIndex(tc.idx, tc.inf, tc.length); got != tc.want {
				t.Fatalf("clampRelativeIndex(%d, %d, %d) = %d, want %d", tc.idx, tc.inf, tc.length, got, tc.want)
			}
		})
	}
}

func TestGojaLimits_ExpandReplacementTemplateDirect(t *testing.T) {
	vm := goja.New()
	rangeErrorCtor := vm.Get("RangeError")
	namedObj := vm.NewObject()
	_ = namedObj.Set("tag", "TAG")
	_ = namedObj.Set("empty", goja.Undefined())

	captures := make([]goja.Value, 12)
	for i := range captures {
		captures[i] = vm.ToValue("c" + string(rune('a'+i)))
	}
	captures[1] = goja.Undefined() // $2 is undefined

	cases := []struct {
		name          string
		template      string
		matched       string
		str           string
		posByte       int
		captures      []goja.Value
		namedCaptures goja.Value
		want          string
	}{
		{
			name:     "no dollar fast path",
			template: "plain",
			matched:  "b",
			str:      "abc",
			posByte:  1,
			want:     "plain",
		},
		{
			name:     "trailing dollar",
			template: "end$",
			matched:  "b",
			str:      "abc",
			posByte:  1,
			want:     "end$",
		},
		{
			name:     "double dollar, match, prefix, suffix",
			template: "$$|[$&]|[$`]|[$']",
			matched:  "b",
			str:      "abc",
			posByte:  1,
			want:     "$|[b]|[a]|[c]",
		},
		{
			name:     "prefix with posByte beyond len(str) clamped",
			template: "[$`][$']",
			matched:  "",
			str:      "abc",
			posByte:  99,
			want:     "[abc][]",
		},
		{
			name:          "named capture undefined groups object keeps literal",
			template:      "$<tag>",
			matched:       "b",
			str:           "abc",
			posByte:       1,
			namedCaptures: goja.Undefined(),
			want:          "$<tag>",
		},
		{
			name:          "named capture unclosed bracket keeps literal",
			template:      "$<tag",
			matched:       "b",
			str:           "abc",
			posByte:       1,
			namedCaptures: namedObj,
			want:          "$<tag",
		},
		{
			name:          "named capture present and undefined property",
			template:      "[$<tag>][$<empty>][$<missing>]",
			matched:       "b",
			str:           "abc",
			posByte:       1,
			namedCaptures: namedObj,
			want:          "[TAG][][]",
		},
		{
			name:     "two-digit capture $10 and $12, single-digit fallback $19 and $99, undefined $2, out-of-range $0 and $00",
			template: "$1|$2|$10|$12|$19|$0|$00|$99|$z",
			matched:  "b",
			str:      "abc",
			posByte:  1,
			captures: captures,
			want:     "ca||cj|cl|ca9|$0|$00|ci9|$z",
		},
		{
			name:     "out-of-range single digit $9 with only 2 captures keeps literal",
			template: "$1|$9|$29",
			matched:  "b",
			str:      "abc",
			posByte:  1,
			captures: captures[:2],
			want:     "ca|$9|9",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newBoundedStringBuilder(vm, rangeErrorCtor, "test", defaultMaxJSAllocBytes)
			expandReplacementTemplate(b, tc.template, tc.matched, tc.str, tc.posByte, tc.captures, tc.namedCaptures)
			if got := b.String(); got != tc.want {
				t.Fatalf("expandReplacementTemplate(%q) = %q, want %q", tc.template, got, tc.want)
			}
		})
	}
}

func TestGojaLimits_StringReplaceAndReplaceAll(t *testing.T) {
	wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
	rawVM := goja.New()

	cases := []struct {
		name string
		expr string
	}{
		{
			name: "replace literal with $$, $&, $`, $' and unknown $q",
			expr: `"pre-mid-post".replace("mid", "$$|$&|$` + "`" + `|$'|$q|$")`,
		},
		{
			name: "replaceAll literal with template escapes",
			expr: `"aXbXc".replaceAll("X", "[$$:$&:$` + "`" + `:$']")`,
		},
		{
			name: "replace with 10+ captures exercising $10 and $1 fallback",
			expr: `"abcdefghijk".replace(/(a)(b)(c)(d)(e)(f)(g)(h)(i)(j)(k)/, "$11-$10-$1-$19-$0-$99")`,
		},
		{
			name: "replace with named capture $<name>, missing, and unclosed $<",
			expr: `"hello world".replace(/(?<first>\w+) (?<second>\w+)/, "$<second>, $<first> [$<none>] $<unclosed")`,
		},
		{
			name: "replace with undefined capture group",
			expr: `"ac".replace(/(a)(b)?(c)/, "[$1][$2][$3]")`,
		},
		{
			name: "replace with function replacer on multi-byte UTF-8 and astral emoji (UTF-16 offset)",
			expr: `
				(() => {
					const seen = [];
					const out = "a😀b日本語c🚀d".replace("日本語", (m, off, s) => {
						seen.push(m + "@" + off + "/" + s.length);
						return "JP";
					});
					return out + "|" + seen.join(",");
				})()
			`,
		},
		{
			name: "replace with function replacer after astral pair",
			expr: `
				(() => {
					let gotOff = -1;
					const out = "😀🚀target!".replace("target", (m, off) => {
						gotOff = off;
						return "OK";
					});
					return out + "@" + gotOff;
				})()
			`,
		},
		{
			name: "replaceAll with function replacer on astral string",
			expr: `
				(() => {
					const offs = [];
					const out = "😀x🚀x日本語x".replaceAll("x", (m, off) => {
						offs.push(off);
						return "Y";
					});
					return out + "|" + offs.join(",");
				})()
			`,
		},
		{
			name: "replaceAll empty search with function replacer on astral string",
			expr: `
				(() => {
					const offs = [];
					const out = "a😀b".replaceAll("", (m, off) => {
						offs.push(off);
						return "|";
					});
					return offs.join(",") + ":" + out.length;
				})()
			`,
		},
	}

	for _, tc := range cases {
		assertParityString(t, wrappedVM, rawVM, tc.name, tc.expr)
	}
}

func TestGojaLimits_StringSplit(t *testing.T) {
	wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
	rawVM := goja.New()

	cases := []struct {
		name string
		expr string
	}{
		{name: "undefined limit", expr: `JSON.stringify("a,b,c".split(",", undefined))`},
		{name: "zero limit", expr: `JSON.stringify("a,b,c".split(",", 0))`},
		{name: "negative limit wraps via ToUint32", expr: `JSON.stringify("a,b,c".split(",", -1))`},
		{name: "fractional limit truncated", expr: `JSON.stringify("a,b,c,d".split(",", 2.9))`},
		{name: "NaN limit becomes 0", expr: `JSON.stringify("a,b,c".split(",", NaN))`},
		{name: "Infinity limit becomes 0", expr: `JSON.stringify("a,b,c".split(",", Infinity))`},
		{name: "modulo 2^32 limit wraps to 2", expr: `JSON.stringify("a,b,c,d".split(",", 4294967298))`},
		{name: "undefined separator with zero limit", expr: `JSON.stringify("abc".split(undefined, 0))`},
		{name: "undefined separator with nonzero limit", expr: `JSON.stringify("abc".split(undefined, 2))`},
		{name: "empty separator on ASCII", expr: `JSON.stringify("abcd".split("", 3))`},
		{name: "empty separator on BMP Unicode", expr: `JSON.stringify("café".split(""))`},
	}

	for _, tc := range cases {
		assertParityString(t, wrappedVM, rawVM, tc.name, tc.expr)
	}
}

func TestGojaLimits_ArrayFill(t *testing.T) {
	wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
	rawVM := goja.New()

	cases := []struct {
		name string
		expr string
	}{
		{name: "default start and end", expr: `JSON.stringify([1, 2, 3, 4].fill(9))`},
		{name: "negative start and end", expr: `JSON.stringify([1, 2, 3, 4, 5].fill(0, -3, -1))`},
		{name: "start below -length clamped to 0", expr: `JSON.stringify([1, 2, 3].fill(7, -100, 2))`},
		{name: "end above length clamped to length", expr: `JSON.stringify([1, 2, 3].fill(7, 1, 100))`},
		{name: "negative and positive infinity bounds", expr: `JSON.stringify([1, 2, 3].fill(8, -Infinity, Infinity))`},
		{name: "NaN start becomes 0", expr: `JSON.stringify([1, 2, 3].fill(5, NaN, 2))`},
		{name: "start >= end is no-op", expr: `JSON.stringify([1, 2, 3].fill(5, 2, 1))`},
		{name: "undefined start and end", expr: `JSON.stringify([1, 2, 3].fill(6, undefined, undefined))`},
	}

	for _, tc := range cases {
		assertParityString(t, wrappedVM, rawVM, tc.name, tc.expr)
	}
}

func TestGojaLimits_ArraySpeciesCreate(t *testing.T) {
	wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
	rawVM := goja.New()

	cases := []struct {
		name string
		expr string
	}{
		{
			name: "subclass with custom Symbol.species via concat and slice",
			expr: `
				(() => {
					class Custom extends Array {}
					class Sub extends Array {
						static get [Symbol.species]() { return Custom; }
					}
					const s = new Sub(1, 2);
					const c = s.concat([3]);
					const sl = s.slice(0, 1);
					return [c instanceof Custom, c.join(","), sl instanceof Custom, sl.join(",")].join("|");
				})()
			`,
		},
		{
			name: "Symbol.species returning null falls back to Array",
			expr: `
				(() => {
					class Sub extends Array {
						static get [Symbol.species]() { return null; }
					}
					const s = new Sub(1, 2);
					const c = s.concat([3]);
					return [Array.isArray(c), !(c instanceof Sub), c.join(",")].join("|");
				})()
			`,
		},
		{
			name: "Symbol.species returning undefined falls back to Array",
			expr: `
				(() => {
					class Sub extends Array {
						static get [Symbol.species]() { return undefined; }
					}
					const s = new Sub(1, 2);
					const c = s.concat([3]);
					return [Array.isArray(c), !(c instanceof Sub), c.join(",")].join("|");
				})()
			`,
		},
		{
			name: "non-array receiver on concat produces plain Array",
			expr: `
				(() => {
					const obj = { 0: "a", length: 1, [Symbol.isConcatSpreadable]: true };
					const c = Array.prototype.concat.call(obj, "b");
					return [Array.isArray(c), c.join(",")].join("|");
				})()
			`,
		},
		{
			name: "array with constructor set to undefined falls back to Array",
			expr: `
				(() => {
					const a = [1, 2];
					a.constructor = undefined;
					const c = a.concat([3]);
					return [Array.isArray(c), c.join(",")].join("|");
				})()
			`,
		},
	}

	for _, tc := range cases {
		assertParityString(t, wrappedVM, rawVM, tc.name, tc.expr)
	}

	errorCases := []struct {
		name string
		expr string
	}{
		{
			name: "non-object numeric constructor throws TypeError",
			expr: `(() => { const a = [1]; a.constructor = 42; return a.concat([2]); })()`,
		},
		{
			name: "non-object string constructor throws TypeError",
			expr: `(() => { const a = [1]; a.constructor = "bad"; return a.concat([2]); })()`,
		},
		{
			name: "null constructor throws TypeError",
			expr: `(() => { const a = [1]; a.constructor = null; return a.concat([2]); })()`,
		},
		{
			name: "non-constructible Symbol.species throws TypeError",
			expr: `(() => { const a = [1]; a.constructor = { [Symbol.species]: 123 }; return a.concat([2]); })()`,
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, gotErr := wrappedVM.RunString(tc.expr)
			_, wantErr := rawVM.RunString(tc.expr)
			if gotErr == nil || !strings.Contains(gotErr.Error(), "TypeError") {
				t.Fatalf("expected TypeError from wrapped VM for %s, got: %v", tc.name, gotErr)
			}
			if wantErr == nil || !strings.Contains(wantErr.Error(), "TypeError") {
				t.Fatalf("expected TypeError from raw VM for %s, got: %v", tc.name, wantErr)
			}
		})
	}
}

func TestGojaLimits_JSONStringifyOptions(t *testing.T) {
	wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
	rawVM := goja.New()

	cases := []struct {
		name string
		expr string
	}{
		{
			name: "function replacer transforms values and omits undefined",
			expr: `
				JSON.stringify(
					{ a: 1, b: "skip", c: [1, "skip", 3], nested: { d: 4 } },
					function(k, v) {
						if (v === "skip") return undefined;
						if (typeof v === "number") return v * 10;
						return v;
					}
				)
			`,
		},
		{
			name: "propertyList deduplicates and accepts String/Number wrappers",
			expr: `
				JSON.stringify(
					{ a: 1, b: 2, "3": 3, "4": 4, c: 5 },
					["b", new String("a"), "b", 3, new Number(4), new Number(3), null, undefined, true, {}, Symbol("s")]
				)
			`,
		},
		{
			name: "numeric space clamping: negative, zero, fraction, 2, 10, 20, -Infinity, NaN, Number wrapper",
			expr: `
				(() => {
					const obj = { a: [1, 2], b: { c: 3 } };
					const spaces = [-5, 0, 2.9, 2, 10, 20, -Infinity, NaN, new Number(4)];
					return spaces.map(sp => JSON.stringify(obj, null, sp)).join("||");
				})()
			`,
		},
		{
			name: "string space clamping: empty, tab, long ASCII, String wrapper",
			expr: `
				(() => {
					const obj = { a: [1], b: 2 };
					const spaces = ["", "\t", "123456789012345", new String(".."), true, {}];
					return spaces.map(sp => JSON.stringify(obj, null, sp)).join("||");
				})()
			`,
		},
		{
			name: "toJSON hook receives key and transforms object",
			expr: `
				JSON.stringify({
					x: { toJSON(k) { return "key=" + k; } },
					arr: [{ toJSON(k) { return Number(k) + 100; } }]
				})
			`,
		},
		{
			name: "wrapper objects Number, String, Boolean in values",
			expr: `
				JSON.stringify({
					n: new Number(42),
					s: new String("hi"),
					bt: new Boolean(true),
					bf: new Boolean(false),
					nan: NaN,
					inf: Infinity,
					negZero: -0
				})
			`,
		},
		{
			name: "control character escaping and non-ASCII strings",
			expr: `JSON.stringify({ s: "\"\\\b\f\n\r\t\u0000\u001f café 日本語 😀" })`,
		},
		{
			name: "top-level undefined, function, and symbol return undefined",
			expr: `
				[
					JSON.stringify(undefined) === undefined,
					JSON.stringify(() => {}) === undefined,
					JSON.stringify(Symbol("x")) === undefined
				].join(",")
			`,
		},
		{
			name: "BigInt with custom toJSON hook succeeds",
			expr: `
				(() => {
					const prev = BigInt.prototype.toJSON;
					BigInt.prototype.toJSON = function() { return this.toString() + "n"; };
					try {
						return JSON.stringify({ n: 12345678901234567890n, arr: [1n, 2n] });
					} finally {
						if (prev === undefined) {
							delete BigInt.prototype.toJSON;
						} else {
							BigInt.prototype.toJSON = prev;
						}
					}
				})()
			`,
		},
	}

	for _, tc := range cases {
		assertParityString(t, wrappedVM, rawVM, tc.name, tc.expr)
	}

	errorCases := []struct {
		name    string
		expr    string
		wantErr string
	}{
		{
			name:    "BigInt without toJSON throws TypeError",
			expr:    `JSON.stringify({ n: 42n })`,
			wantErr: "TypeError",
		},
		{
			name:    "top-level BigInt without toJSON throws TypeError",
			expr:    `JSON.stringify(42n)`,
			wantErr: "TypeError",
		},
		{
			name:    "circular reference throws TypeError",
			expr:    `(() => { const a = {}; a.self = a; return JSON.stringify(a); })()`,
			wantErr: "TypeError",
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, gotErr := wrappedVM.RunString(tc.expr)
			_, wantErr := rawVM.RunString(tc.expr)
			if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantErr) {
				t.Fatalf("expected %s from wrapped VM for %s, got: %v", tc.wantErr, tc.name, gotErr)
			}
			if wantErr == nil || !strings.Contains(wantErr.Error(), tc.wantErr) {
				t.Fatalf("expected %s from raw VM for %s, got: %v", tc.wantErr, tc.name, wantErr)
			}
		})
	}

	t.Run("ES262 space clamping for +Infinity and UTF-16 astral emoji", func(t *testing.T) {
		gotInf, err := wrappedVM.RunString(`JSON.stringify({ a: 1 }, null, Infinity)`)
		if err != nil {
			t.Fatalf("unexpected error for +Infinity space: %v", err)
		}
		wantInf := "{\n          \"a\": 1\n}"
		if gotInf.String() != wantInf {
			t.Fatalf("JSON.stringify with +Infinity space = %q, want %q", gotInf.String(), wantInf)
		}

		// 6 emoji = 12 UTF-16 code units; ES262 clamps to 10 UTF-16 code units = 5 emoji.
		gotEmoji, err := wrappedVM.RunString(`JSON.stringify({ a: 1 }, null, "😀😀😀😀😀😀")`)
		if err != nil {
			t.Fatalf("unexpected error for emoji space: %v", err)
		}
		wantEmoji := "{\n😀😀😀😀😀\"a\": 1\n}"
		if gotEmoji.String() != wantEmoji {
			t.Fatalf("JSON.stringify with emoji space = %q, want %q", gotEmoji.String(), wantEmoji)
		}
	})

	t.Run("oversized propertyList enforces allocation limit", func(t *testing.T) {
		tightVM, _ := newAllocLimitedVM(t, 256)
		_, err := tightVM.RunString(`
			const props = [];
			for (let i = 0; i < 40; i++) props.push("key_" + i);
			JSON.stringify({ a: 1 }, props);
		`)
		if err == nil || !strings.Contains(err.Error(), "RangeError") {
			t.Fatalf("expected RangeError for oversized propertyList, got: %v", err)
		}
	})
}

func TestGojaLimits_ArrayProtoRemainingBuiltins(t *testing.T) {
	wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
	rawVM := goja.New()

	parityCases := []struct {
		name string
		expr string
	}{
		// indexOf
		{
			name: "indexOf dense and fromIndex variants",
			expr: `JSON.stringify([
				[1, 2, 3, 2, 1].indexOf(2),
				[1, 2, 3, 2, 1].indexOf(2, 2),
				[1, 2, 3, 2, 1].indexOf(2, -2),
				[1, 2, 3, 2, 1].indexOf(2, -100),
				[1, 2, 3, 2, 1].indexOf(2, 100),
				[1, 2, 3, 2, 1].indexOf(2, Infinity),
				[1, 2, 3, 2, 1].indexOf(2, -Infinity),
				[1, 2, 3, 2, 1].indexOf(2, undefined),
				[].indexOf(1),
				[NaN, -0].indexOf(NaN),
				[NaN, -0].indexOf(+0),
			])`,
		},
		{
			name: "indexOf skips holes and checks prototype chain",
			expr: `(() => {
				const sparse = [1, , 3];
				const proto = { 1: "inherited" };
				const obj = Object.create(proto);
				obj.length = 3;
				obj[0] = "a";
				return JSON.stringify([
					sparse.indexOf(undefined),
					[1, undefined, 3].indexOf(undefined),
					Array.prototype.indexOf.call(obj, "inherited"),
					Array.prototype.indexOf.call("abc", "b"),
				]);
			})()`,
		},
		// lastIndexOf
		{
			name: "lastIndexOf dense and fromIndex variants",
			expr: `JSON.stringify([
				[1, 2, 3, 2, 1].lastIndexOf(2),
				[1, 2, 3, 2, 1].lastIndexOf(2, 2),
				[1, 2, 3, 2, 1].lastIndexOf(2, -2),
				[1, 2, 3, 2, 1].lastIndexOf(2, -3),
				[1, 2, 3, 2, 1].lastIndexOf(2, -100),
				[1, 2, 3, 2, 1].lastIndexOf(2, 100),
				[1, 2, 3, 2, 1].lastIndexOf(2, Infinity),
				[1, 2, 3, 2, 1].lastIndexOf(2, -Infinity),
				[1, 2, 1].lastIndexOf(1, undefined),
				[2, 1].lastIndexOf(1, undefined),
				[].lastIndexOf(1),
				[NaN, -0].lastIndexOf(NaN),
				[NaN, -0].lastIndexOf(+0),
			])`,
		},
		{
			name: "lastIndexOf skips holes and checks prototype chain",
			expr: `(() => {
				const sparse = [1, , 3];
				const proto = { 1: "inherited" };
				const obj = Object.create(proto);
				obj.length = 3;
				obj[2] = "z";
				return JSON.stringify([
					sparse.lastIndexOf(undefined),
					[1, undefined, 3].lastIndexOf(undefined),
					Array.prototype.lastIndexOf.call(obj, "inherited"),
				]);
			})()`,
		},
		// includes
		{
			name: "includes dense, NaN, holes, and fromIndex variants",
			expr: `JSON.stringify([
				[1, 2, 3].includes(2),
				[1, 2, 3].includes(2, 2),
				[1, 2, 3].includes(2, -2),
				[1, 2, 3].includes(2, -100),
				[1, 2, 3].includes(2, 100),
				[1, 2, 3].includes(2, Infinity),
				[1, 2, 3].includes(2, -Infinity),
				[1, 2, 3].includes(2, undefined),
				[].includes(undefined),
				[1, NaN, 3].includes(NaN),
				[+0].includes(-0),
				[1, , 3].includes(undefined),
				Array.prototype.includes.call({ 0: "a", length: 2 }, undefined),
			])`,
		},
		// forEach
		{
			name: "forEach dense, sparse hole skipping, thisArg, and args order",
			expr: `(() => {
				const log = [];
				const ctx = { tag: "T" };
				const arr = [10, , 30];
				const ret = arr.forEach(function(v, i, a) {
					log.push(this.tag + ":" + i + "=" + v + ":" + (a === arr));
				}, ctx);
				return JSON.stringify([ret === undefined, log]);
			})()`,
		},
		{
			name: "forEach checks prototype chain on array-like",
			expr: `(() => {
				const proto = { 1: "p" };
				const obj = Object.create(proto);
				obj.length = 3;
				obj[0] = "a";
				const seen = [];
				Array.prototype.forEach.call(obj, (v, i) => seen.push(i + ":" + v));
				return JSON.stringify(seen);
			})()`,
		},
		// some
		{
			name: "some short-circuits, skips holes, respects thisArg",
			expr: `(() => {
				const visited = [];
				const ctx = { target: 20 };
				const hit = [10, , 20, 30].some(function(v, i) {
					visited.push(i);
					return v === this.target;
				}, ctx);
				const miss = [1, , 3].some(v => v === undefined);
				const empty = [].some(() => true);
				return JSON.stringify([hit, visited, miss, empty]);
			})()`,
		},
		// every
		{
			name: "every short-circuits, skips holes, respects thisArg",
			expr: `(() => {
				const visited = [];
				const ctx = { min: 10 };
				const ok = [10, , 20, 30].every(function(v, i) {
					visited.push(i);
					return v >= this.min;
				}, ctx);
				const failVisited = [];
				const fail = [10, 5, 20].every(function(v, i) {
					failVisited.push(i);
					return v >= this.min;
				}, ctx);
				const empty = [].every(() => false);
				return JSON.stringify([ok, visited, fail, failVisited, empty]);
			})()`,
		},
		// reduce
		{
			name: "reduce with/without initialValue, explicit undefined, and holes",
			expr: `(() => {
				const steps = [];
				const sum = [1, , 3, 4].reduce((acc, v, i, a) => {
					steps.push(i + ":" + acc + "+" + v + ":" + (a.length));
					return acc + v;
				});
				const withInit = [, 2, , 4].reduce((acc, v) => acc + v, 10);
				const undefInit = [1, 2].reduce((acc, v) => String(acc) + "," + v, undefined);
				const single = [, , 42, ,].reduce(() => { throw new Error("should not call"); });
				const emptyWithInit = [].reduce(() => { throw new Error("should not call"); }, "init");
				return JSON.stringify([sum, steps, withInit, undefInit, single, emptyWithInit]);
			})()`,
		},
		// reduceRight
		{
			name: "reduceRight with/without initialValue, explicit undefined, and holes",
			expr: `(() => {
				const steps = [];
				const joined = ["a", , "c", "d"].reduceRight((acc, v, i, a) => {
					steps.push(i + ":" + acc + "+" + v + ":" + (a.length));
					return acc + v;
				});
				const withInit = [, "b", , "d"].reduceRight((acc, v) => acc + v, "X:");
				const undefInit = ["a", "b"].reduceRight((acc, v) => String(acc) + "," + v, undefined);
				const single = [, 99, ,].reduceRight(() => { throw new Error("should not call"); });
				const emptyWithInit = [].reduceRight(() => { throw new Error("should not call"); }, "init");
				return JSON.stringify([joined, steps, withInit, undefInit, single, emptyWithInit]);
			})()`,
		},
		// unshift
		{
			name: "unshift dense, sparse hole preservation, zero-arg, and array-like",
			expr: `(() => {
				const a = [2, , 4];
				const len1 = a.unshift(0, 1);
				const holePreserved = !(3 in a) && (2 in a) && (4 in a);
				const len2 = a.unshift();
				const obj = { 0: "x", length: 2 };
				const objLen = Array.prototype.unshift.call(obj, "pre");
				return JSON.stringify([len1, len2, holePreserved, a[0], a[1], a[2], a[4], objLen, obj[0], obj[1], 2 in obj, obj.length]);
			})()`,
		},
		// shift
		{
			name: "shift dense, sparse hole preservation, empty, and array-like",
			expr: `(() => {
				const a = ["first", , "third"];
				const v1 = a.shift();
				const holeAt0 = !(0 in a) && (1 in a) && a[1] === "third" && a.length === 2;
				const empty = [];
				const vEmpty = empty.shift();
				const obj = { 0: "a", 2: "c", length: 3 };
				const ov = Array.prototype.shift.call(obj);
				return JSON.stringify([v1, holeAt0, vEmpty === undefined, empty.length, ov, 0 in obj, obj[1], 2 in obj, obj.length]);
			})()`,
		},
	}

	for _, tc := range parityCases {
		assertParityString(t, wrappedVM, rawVM, tc.name, tc.expr)
	}

	t.Run("includes ES262 SameValueZero signed zero and NaN", func(t *testing.T) {
		got, err := wrappedVM.RunString(`JSON.stringify([[-0].includes(+0), [+0].includes(-0), [NaN].includes(NaN), [-0].includes(-0)])`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.String() != "[true,true,true,true]" {
			t.Fatalf("expected all true for SameValueZero, got %s", got.String())
		}
	})

	errorCases := []struct {
		name    string
		expr    string
		wantErr string
	}{
		{name: "indexOf null this", expr: `Array.prototype.indexOf.call(null, 1)`, wantErr: "TypeError"},
		{name: "indexOf undefined this", expr: `Array.prototype.indexOf.call(undefined, 1)`, wantErr: "TypeError"},
		{name: "lastIndexOf null this", expr: `Array.prototype.lastIndexOf.call(null, 1)`, wantErr: "TypeError"},
		{name: "includes null this", expr: `Array.prototype.includes.call(null, 1)`, wantErr: "TypeError"},
		{name: "forEach null this", expr: `Array.prototype.forEach.call(null, () => {})`, wantErr: "TypeError"},
		{name: "forEach non-function cb", expr: `[1].forEach(123)`, wantErr: "TypeError"},
		{name: "some null this", expr: `Array.prototype.some.call(null, () => true)`, wantErr: "TypeError"},
		{name: "some non-function cb", expr: `[1].some(null)`, wantErr: "TypeError"},
		{name: "every null this", expr: `Array.prototype.every.call(null, () => true)`, wantErr: "TypeError"},
		{name: "every non-function cb", expr: `[1].every({})`, wantErr: "TypeError"},
		{name: "reduce null this", expr: `Array.prototype.reduce.call(null, () => 0, 0)`, wantErr: "TypeError"},
		{name: "reduce non-function cb", expr: `[1].reduce(42)`, wantErr: "TypeError"},
		{name: "reduce empty no initial", expr: `[].reduce((a, b) => a + b)`, wantErr: "TypeError"},
		{name: "reduce all-hole no initial", expr: `Array(5).reduce((a, b) => a + b)`, wantErr: "TypeError"},
		{name: "reduceRight null this", expr: `Array.prototype.reduceRight.call(null, () => 0, 0)`, wantErr: "TypeError"},
		{name: "reduceRight non-function cb", expr: `[1].reduceRight(42)`, wantErr: "TypeError"},
		{name: "reduceRight empty no initial", expr: `[].reduceRight((a, b) => a + b)`, wantErr: "TypeError"},
		{name: "reduceRight all-hole no initial", expr: `Array(5).reduceRight((a, b) => a + b)`, wantErr: "TypeError"},
		{name: "unshift null this", expr: `Array.prototype.unshift.call(null, 1)`, wantErr: "TypeError"},
		{name: "shift null this", expr: `Array.prototype.shift.call(null)`, wantErr: "TypeError"},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, gotErr := wrappedVM.RunString(tc.expr)
			_, wantErr := rawVM.RunString(tc.expr)
			if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantErr) {
				t.Fatalf("expected %s from wrapped VM for %s, got: %v", tc.wantErr, tc.name, gotErr)
			}
			if wantErr == nil || !strings.Contains(wantErr.Error(), tc.wantErr) {
				t.Fatalf("expected %s from raw VM for %s, got: %v", tc.wantErr, tc.name, wantErr)
			}
		})
	}

	t.Run("oversized sparse array-like rejected fast in code_read and code_exec", func(t *testing.T) {
		dir := t.TempDir()
		allowFalse := false
		oversizedCases := []struct {
			name string
			code string
		}{
			{name: "indexOf", code: `Array.prototype.indexOf.call({length: 1000000000}, 1)`},
			{name: "lastIndexOf", code: `Array.prototype.lastIndexOf.call({length: 1000000000}, 1)`},
			{name: "includes", code: `Array.prototype.includes.call({length: 1000000000}, 1)`},
			{name: "forEach", code: `Array.prototype.forEach.call({length: 1000000000}, function() {})`},
			{name: "some", code: `Array.prototype.some.call({length: 1000000000}, function() { return false; })`},
			{name: "every", code: `Array.prototype.every.call({length: 1000000000}, function() { return true; })`},
			{name: "reduce", code: `Array.prototype.reduce.call({length: 1000000000}, function(a) { return a; }, 0)`},
			{name: "reduceRight", code: `Array.prototype.reduceRight.call({length: 1000000000}, function(a) { return a; }, 0)`},
			{name: "unshift", code: `Array.prototype.unshift.call({length: 100000000}, 1)`},
			{name: "shift", code: `Array.prototype.shift.call({length: 100000000})`},
		}

		for _, mode := range []struct {
			name     string
			readOnly bool
		}{
			{name: "code_read", readOnly: true},
			{name: "code_exec", readOnly: false},
		} {
			for _, tc := range oversizedCases {
				t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
					start := time.Now()
					res := runCodeExec(ExecRequest{
						Code:       tc.code,
						Cwd:        dir,
						ReadOnly:   mode.readOnly,
						AllowShell: &allowFalse,
						TimeoutMs:  300,
					})
					elapsed := time.Since(start)
					if res.Error == "" || !strings.Contains(res.Error, "RangeError") {
						t.Fatalf("expected RangeError for %s/%s, got error=%q result=%v (elapsed %v)", mode.name, tc.name, res.Error, res.Result, elapsed)
					}
					if elapsed > 1*time.Second {
						t.Fatalf("expected fast rejection for %s/%s, took %v", mode.name, tc.name, elapsed)
					}
				})
			}
		}
	})

	t.Run("unshift rejects l + argCount exceeding maxElems", func(t *testing.T) {
		tightVM, _ := newAllocLimitedVM(t, 256) // maxElems = 16
		_, err := tightVM.RunString(`Array.prototype.unshift.call({length: 15}, 1, 2)`)
		if err == nil || !strings.Contains(err.Error(), "RangeError") {
			t.Fatalf("expected RangeError when l+argCount > maxElems, got: %v", err)
		}
	})

	t.Run("deadline expiration interrupts within-limit scans", func(t *testing.T) {
		expiredCases := []struct {
			name string
			code string
		}{
			{name: "indexOf", code: `Array.prototype.indexOf.call({length: 10000}, 1)`},
			{name: "lastIndexOf", code: `Array.prototype.lastIndexOf.call({length: 10000}, 1)`},
			{name: "includes", code: `Array.prototype.includes.call({length: 10000}, 1)`},
			{name: "forEach", code: `Array.prototype.forEach.call({length: 10000}, function() {})`},
			{name: "some", code: `Array.prototype.some.call({length: 10000}, function() { return false; })`},
			{name: "every", code: `Array.prototype.every.call({length: 10000}, function() { return true; })`},
			{name: "reduce", code: `Array.prototype.reduce.call({length: 10000}, function(a) { return a; }, 0)`},
			{name: "reduceRight", code: `Array.prototype.reduceRight.call({length: 10000}, function(a) { return a; }, 0)`},
			{name: "unshift", code: `Array.prototype.unshift.call({length: 10000}, 1)`},
			{name: "shift", code: `Array.prototype.shift.call({length: 10000})`},
		}

		for _, tc := range expiredCases {
			t.Run(tc.name, func(t *testing.T) {
				vm, budget := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
				budget.markExpired()
				_, err := vm.RunString(tc.code)
				if err == nil || !strings.Contains(err.Error(), "timeout") {
					t.Fatalf("expected timeout interrupt for %s, got: %v", tc.name, err)
				}
			})
		}
	})
}

func TestGojaLimits_ArrayCopyMethodsParity(t *testing.T) {
	wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
	rawVM := goja.New()

	cases := []struct {
		name string
		expr string
	}{
		{
			name: "toReversed non-mutating and dense sparse conversion",
			expr: `
				(() => {
					const a = [1, , 3];
					const r = a.toReversed();
					return [
						a.length, 1 in a, a[0], a[2],
						r.length, 0 in r, 1 in r, 2 in r,
						r[0], String(r[1]), r[2],
						r !== a, Array.isArray(r)
					].join("|");
				})()
			`,
		},
		{
			name: "toReversed array-like and subclass returns plain Array",
			expr: `
				(() => {
					class Sub extends Array {
						static get [Symbol.species]() { return Sub; }
					}
					const sub = new Sub("x", "y");
					const r1 = sub.toReversed();
					const r2 = Array.prototype.toReversed.call({ 0: "a", 2: "c", length: 3 });
					return [
						Array.isArray(r1), !(r1 instanceof Sub), r1.join(","),
						r2.length, 1 in r2, r2.map(v => String(v)).join(",")
					].join("|");
				})()
			`,
		},
		{
			name: "toSorted default lexicographical, undefined/holes at end, non-mutating",
			expr: `
				(() => {
					const a = [10, undefined, 2, , 1];
					const s = a.toSorted();
					return [
						a[0], a[2], 3 in a,
						s.length, 3 in s, 4 in s,
						s.map(v => String(v)).join(","),
						s !== a
					].join("|");
				})()
			`,
		},
		{
			name: "toSorted custom comparator stability and skips undefined",
			expr: `
				(() => {
					const calls = [];
					const a = [
						{ k: 2, id: "a" },
						undefined,
						{ k: 1, id: "b" },
						{ k: 2, id: "c" },
						{ k: 1, id: "d" }
					];
					const s = a.toSorted((x, y) => {
						calls.push(x.id + ":" + y.id);
						return x.k - y.k;
					});
					const hasUndefCall = calls.some(c => c.includes("undefined"));
					return [
						hasUndefCall,
						s.slice(0, 4).map(o => o.id).join(","),
						s[4] === undefined, 4 in s,
						a[0].id
					].join("|");
				})()
			`,
		},
		{
			name: "toSorted length 0 and 1 return new plain Array",
			expr: `
				(() => {
					const empty = [];
					const one = [42];
					const se = empty.toSorted();
					const so = one.toSorted();
					const sparseOne = Array.prototype.toSorted.call({ length: 1 });
					return [
						se !== empty, se.length,
						so !== one, so[0],
						sparseOne.length, 0 in sparseOne, String(sparseOne[0])
					].join("|");
				})()
			`,
		},
		{
			name: "toSpliced various arg counts, negative/clamped bounds, dense output, non-mutating",
			expr: `
				(() => {
					const a = [1, , 3, 4];
					const r0 = a.toSpliced();
					const r1 = a.toSpliced(2);
					const r2 = a.toSpliced(1, 2, "x", "y", "z");
					const r3 = a.toSpliced(-2, 1, 99);
					const r4 = a.toSpliced(-100, -5, "head");
					const r5 = a.toSpliced(100, Infinity, "tail");
					const r6 = a.toSpliced(1, undefined, "ins");
					const r7 = Array.prototype.toSpliced.call({ 0: "a", 2: "c", length: 3 }, 1, 1, "b");
					return [
						1 in a, a.length,
						r0 !== a, 1 in r0, r0.map(String).join(","),
						r1.map(String).join(","),
						r2.map(String).join(","),
						r3.map(String).join(","),
						r4.map(String).join(","),
						r5.map(String).join(","),
						r6.map(String).join(","),
						r7.join(",")
					].join("|");
				})()
			`,
		},
		{
			name: "with positive/negative/fractional/NaN/undefined index, dense output, skips getter at target",
			expr: `
				(() => {
					const a = [10, , 30];
					const w1 = a.with(0, 99);
					const w2 = a.with(-1, 77);
					const w3 = a.with(1.9, 55);
					const w4 = a.with(NaN, 11);
					const w5 = a.with(undefined, 22);
					let readIdx1 = false;
					const obj = {
						length: 3,
						0: "a",
						get 1() { readIdx1 = true; return "boom"; },
						2: "c"
					};
					const w6 = Array.prototype.with.call(obj, 1, "B");
					return [
						1 in a, a[0],
						1 in w1, w1.map(String).join(","),
						w2.map(String).join(","),
						w3.map(String).join(","),
						w4.map(String).join(","),
						w5.map(String).join(","),
						readIdx1, w6.join(",")
					].join("|");
				})()
			`,
		},
	}

	for _, tc := range cases {
		assertParityString(t, wrappedVM, rawVM, tc.name, tc.expr)
	}

	errorCases := []struct {
		name    string
		expr    string
		wantErr string
	}{
		{name: "toReversed null this", expr: `Array.prototype.toReversed.call(null)`, wantErr: "TypeError"},
		{name: "toReversed undefined this", expr: `Array.prototype.toReversed.call(undefined)`, wantErr: "TypeError"},
		{name: "toSorted null this", expr: `Array.prototype.toSorted.call(null)`, wantErr: "TypeError"},
		{name: "toSorted undefined this", expr: `Array.prototype.toSorted.call(undefined)`, wantErr: "TypeError"},
		{name: "toSorted non-callable comparator", expr: `[1, 2].toSorted(123)`, wantErr: "TypeError"},
		{name: "toSorted null comparator", expr: `[1, 2].toSorted(null)`, wantErr: "TypeError"},
		{name: "toSpliced null this", expr: `Array.prototype.toSpliced.call(null, 0, 0)`, wantErr: "TypeError"},
		{name: "toSpliced undefined this", expr: `Array.prototype.toSpliced.call(undefined, 0, 0)`, wantErr: "TypeError"},
		{name: "with null this", expr: `Array.prototype.with.call(null, 0, 1)`, wantErr: "TypeError"},
		{name: "with undefined this", expr: `Array.prototype.with.call(undefined, 0, 1)`, wantErr: "TypeError"},
		{name: "with index equal to length", expr: `[1, 2].with(2, 9)`, wantErr: "RangeError"},
		{name: "with index below -length", expr: `[1, 2].with(-3, 9)`, wantErr: "RangeError"},
		{name: "with +Infinity index", expr: `[1, 2].with(Infinity, 9)`, wantErr: "RangeError"},
		{name: "with -Infinity index", expr: `[1, 2].with(-Infinity, 9)`, wantErr: "RangeError"},
		{name: "with empty array index 0", expr: `[].with(0, 1)`, wantErr: "RangeError"},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, gotErr := wrappedVM.RunString(tc.expr)
			_, wantErr := rawVM.RunString(tc.expr)
			if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantErr) {
				t.Fatalf("expected %s from wrapped VM for %s, got: %v", tc.wantErr, tc.name, gotErr)
			}
			if wantErr == nil || !strings.Contains(wantErr.Error(), tc.wantErr) {
				t.Fatalf("expected %s from raw VM for %s, got: %v", tc.wantErr, tc.name, wantErr)
			}
		})
	}
}

func TestGojaLimits_ArrayCopyMethodsSmallCapBoundaries(t *testing.T) {
	// 256 bytes => maxJSElems = 16.
	tightVM, _ := newAllocLimitedVM(t, 256)

	okCases := []struct {
		name string
		expr string
		want string
	}{
		{name: "toReversed exact cap 16", expr: `Array.prototype.toReversed.call({ length: 16, 0: "a" }).length`, want: "16"},
		{name: "toSorted exact cap 16", expr: `Array.prototype.toSorted.call({ length: 16, 0: "a" }).length`, want: "16"},
		{name: "toSpliced exact cap 16", expr: `Array.prototype.toSpliced.call({ length: 14 }, 0, 0, 1, 2).length`, want: "16"},
		{name: "with exact cap 16", expr: `Array.prototype.with.call({ length: 16 }, 15, "z")[15]`, want: "z"},
	}
	for _, tc := range okCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tightVM.RunString(tc.expr)
			if err != nil {
				t.Fatalf("unexpected error for %s: %v", tc.name, err)
			}
			if got.String() != tc.want {
				t.Fatalf("%s = %q, want %q", tc.name, got.String(), tc.want)
			}
		})
	}

	rejectCases := []struct {
		name        string
		expr        string
		wantBuiltin string
	}{
		{name: "toReversed over cap 17", expr: `Array.prototype.toReversed.call({ length: 17 })`, wantBuiltin: "Array.prototype.toReversed"},
		{name: "toSorted over cap 17", expr: `Array.prototype.toSorted.call({ length: 17 })`, wantBuiltin: "Array.prototype.toSorted"},
		{name: "toSpliced source length over cap 17", expr: `Array.prototype.toSpliced.call({ length: 17 }, 0, 17)`, wantBuiltin: "Array.prototype.toSpliced"},
		{name: "toSpliced newLen overflow 15+2=17", expr: `Array.prototype.toSpliced.call({ length: 15 }, 0, 0, 1, 2)`, wantBuiltin: "Array.prototype.toSpliced"},
		{name: "with over cap 17", expr: `Array.prototype.with.call({ length: 17 }, 0, 1)`, wantBuiltin: "Array.prototype.with"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tightVM.RunString(tc.expr)
			if err == nil || !strings.Contains(err.Error(), "RangeError") || !strings.Contains(err.Error(), tc.wantBuiltin) {
				t.Fatalf("expected RangeError(%s) for %s, got: %v", tc.wantBuiltin, tc.name, err)
			}
		})
	}
}

func TestGojaLimits_ArrayCopyMethodsSandboxAndTimeout(t *testing.T) {
	tmp := t.TempDir()
	limitStr := fmt.Sprintf("%d", defaultMaxJSAllocBytes)

	allocCases := []struct {
		name        string
		code        string
		wantBuiltin string
	}{
		{name: "toReversed_2M", code: `return Array.prototype.toReversed.call({length: 2000000}).length;`, wantBuiltin: "Array.prototype.toReversed"},
		{name: "toSorted_2M", code: `return Array.prototype.toSorted.call({length: 2000000}).length;`, wantBuiltin: "Array.prototype.toSorted"},
		{name: "toSpliced_2M", code: `return Array.prototype.toSpliced.call({length: 2000000}, 0, 0).length;`, wantBuiltin: "Array.prototype.toSpliced"},
		{name: "with_2M", code: `return Array.prototype.with.call({length: 2000000}, 0, 1).length;`, wantBuiltin: "Array.prototype.with"},
	}

	for _, readOnly := range []bool{true, false} {
		mode := "code_exec"
		if readOnly {
			mode = "code_read"
		}
		for _, tc := range allocCases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				start := time.Now()
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  readOnly,
					TimeoutMs: 5000,
					Code:      tc.code,
				})
				elapsed := time.Since(start)
				if res.Error == "" || !strings.Contains(res.Error, "RangeError") || !strings.Contains(res.Error, tc.wantBuiltin) || !strings.Contains(res.Error, limitStr) {
					t.Fatalf("expected RangeError(%s, %s), got err=%q res=%#v", tc.wantBuiltin, limitStr, res.Error, res.Result)
				}
				if elapsed > 1000*time.Millisecond {
					t.Fatalf("%s did not fail fast: took %v", tc.name, elapsed)
				}
			})
		}

		t.Run(mode+"/toReversed_5M_timeout300_fails_fast", func(t *testing.T) {
			start := time.Now()
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				TimeoutMs: 300,
				Code:      `return Array.prototype.toReversed.call({length: 5000000}).length;`,
			})
			elapsed := time.Since(start)
			if !strings.Contains(res.Error, "RangeError") || !strings.Contains(res.Error, "Array.prototype.toReversed") {
				t.Fatalf("expected RangeError for toReversed(5M), got err=%q res=%#v", res.Error, res.Result)
			}
			if elapsed > 500*time.Millisecond {
				t.Fatalf("toReversed(5M) did not fail fast: took %v", elapsed)
			}
		})

		t.Run(mode+"/hardening_non_configurable_non_writable", func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  readOnly,
				TimeoutMs: 5000,
				Code: `
					for (const name of ["toReversed", "toSorted", "toSpliced", "with"]) {
						delete Array.prototype[name];
						Array.prototype[name] = function() { return []; };
					}
					const results = [];
					for (const fn of [
						() => Array.prototype.toReversed.call({length: 2000000}),
						() => Array.prototype.toSorted.call({length: 2000000}),
						() => Array.prototype.toSpliced.call({length: 2000000}, 0, 0),
						() => Array.prototype.with.call({length: 2000000}, 0, 1),
					]) {
						try { fn(); results.push(false); } catch (e) { results.push(e instanceof RangeError); }
					}
					return results.every(Boolean);
				`,
			})
			if res.Error != "" || res.Result != true {
				t.Fatalf("hardening check failed (mode=%s): err=%q res=%#v", mode, res.Error, res.Result)
			}
		})
	}

	// Verify deadline checks abort large valid inputs within timeoutMs and
	// that a persistent session recovers cleanly afterwards.
	timeoutCases := []struct {
		name string
		code string
	}{
		{
			name: "toReversed",
			code: `
				const arr = new Array(500000);
				for (let i = 0; i < 100; i++) arr.toReversed();
				return "done";
			`,
		},
		{
			name: "toSorted",
			code: `
				const arr = new Array(500000);
				for (let i = 0; i < 100; i++) arr.toSorted();
				return "done";
			`,
		},
		{
			name: "toSpliced",
			code: `
				const arr = new Array(500000);
				for (let i = 0; i < 100; i++) arr.toSpliced(0, 0);
				return "done";
			`,
		},
		{
			name: "with",
			code: `
				const arr = new Array(500000);
				for (let i = 0; i < 100; i++) arr.with(0, 1);
				return "done";
			`,
		},
	}

	for _, tc := range timeoutCases {
		t.Run("timeout_and_session_recovery/"+tc.name, func(t *testing.T) {
			sessID := fmt.Sprintf("es2023-copy-timeout-%s-%d", tc.name, time.Now().UnixNano())
			start := time.Now()
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				SessionId: sessID,
				TimeoutMs: 80,
				Code:      tc.code,
			})
			elapsed := time.Since(start)
			if res.Error == "" || !strings.Contains(strings.ToLower(res.Error), "timeout") {
				t.Fatalf("expected timeout error for %s, got err=%q res=%#v", tc.name, res.Error, res.Result)
			}
			if elapsed > 2000*time.Millisecond {
				t.Fatalf("%s ignored timeoutMs: took %v", tc.name, elapsed)
			}

			// Verify persistent session recovers cleanly after vm.ClearInterrupt.
			okRes := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				SessionId: sessID,
				TimeoutMs: 2000,
				Code:      `return [3, 1, 2].toSorted().join(",");`,
			})
			if okRes.Error != "" || okRes.Result != "1,2,3" {
				t.Fatalf("session did not recover cleanly after %s timeout: err=%q res=%#v", tc.name, okRes.Error, okRes.Result)
			}
		})
	}
}

func TestGojaLimits_ArrayAndTypedArrayToLocaleString(t *testing.T) {
	wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
	rawVM := goja.New()

	parityCases := []struct {
		name string
		expr string
	}{
		{
			name: "empty array",
			expr: `[].toLocaleString()`,
		},
		{
			name: "single element array",
			expr: `[42].toLocaleString()`,
		},
		{
			name: "mixed primitive array",
			expr: `[1, "two", true, false, -0, NaN, Infinity].toLocaleString()`,
		},
		{
			name: "sparse holes and nullish elements",
			expr: `(() => { const a = [1, , null, undefined, 2]; return a.toLocaleString(); })()`,
		},
		{
			name: "array-like object with holes",
			expr: `Array.prototype.toLocaleString.call({ 0: "a", 2: "c", length: 3 })`,
		},
		{
			name: "nested arrays",
			expr: `[1, [2, 3], [null, [4]]].toLocaleString()`,
		},
		{
			name: "symbol element",
			expr: `[Symbol("s")].toLocaleString()`,
		},
		{
			name: "empty TypedArray",
			expr: `new Uint8Array(0).toLocaleString()`,
		},
		{
			name: "Uint8Array",
			expr: `new Uint8Array([0, 1, 255]).toLocaleString()`,
		},
		{
			name: "Int32Array",
			expr: `new Int32Array([-10, 0, 123456]).toLocaleString()`,
		},
		{
			name: "Uint32Array",
			expr: `new Uint32Array([1, 1234567890]).toLocaleString()`,
		},
		{
			name: "Float64Array",
			expr: `new Float64Array([1.5, -0, NaN, Infinity]).toLocaleString()`,
		},
		{
			name: "BigInt64Array",
			expr: `new BigInt64Array([-1n, 0n, 42n]).toLocaleString()`,
		},
	}

	for _, tc := range parityCases {
		assertParityString(t, wrappedVM, rawVM, tc.name, tc.expr)
	}

	t.Run("cyclic arrays return empty string for back-edges", func(t *testing.T) {
		got, err := wrappedVM.RunString(`
			(() => {
				const a = [1];
				a.push(a);
				const selfRes = a.toLocaleString();

				const x = ["x"];
				const y = ["y", x];
				x.push(y);
				const mutualRes = x.toLocaleString();

				// Verify active set is cleaned up after a thrown error.
				const bad = [{ toLocaleString() { throw new Error("boom"); } }];
				bad.push(bad);
				try { bad.toLocaleString(); } catch (_) {}
				bad[0] = "ok";
				const recoveredRes = bad.toLocaleString();

				return [selfRes, mutualRes, recoveredRes].join("|");
			})()
		`)
		if err != nil {
			t.Fatalf("unexpected error on cyclic arrays: %v", err)
		}
		if got.String() != "1,|x,y,|ok," {
			t.Fatalf("cyclic arrays result = %q, want %q", got.String(), "1,|x,y,|ok,")
		}
	})

	t.Run("forwards locale arguments to element toLocaleString and preserves primitive this", func(t *testing.T) {
		got, err := wrappedVM.RunString(`
			(() => {
				const arr = [
					{ toLocaleString(loc, opts) { return loc + ":" + opts.style; } },
					null,
					{ toLocaleString(loc, opts) { return loc + "/" + opts.currency; } },
				];
				const arrRes = arr.toLocaleString("en-US", { style: "currency", currency: "USD" });

				const origNum = Number.prototype.toLocaleString;
				Number.prototype.toLocaleString = function(loc, opts) {
					"use strict";
					return typeof this + ":" + String(this) + ":" + loc + ":" + opts.tag;
				};
				try {
					const taRes = new Uint16Array([7, 8]).toLocaleString("de-DE", { tag: "ok" });
					return arrRes + "||" + taRes;
				} finally {
					Number.prototype.toLocaleString = origNum;
				}
			})()
		`)
		if err != nil {
			t.Fatalf("unexpected error forwarding arguments: %v", err)
		}
		want := "en-US:currency,,en-US/USD||number:7:de-DE:ok,number:8:de-DE:ok"
		if got.String() != want {
			t.Fatalf("argument forwarding result = %q, want %q", got.String(), want)
		}
	})

	t.Run("invalid receivers and non-callable toLocaleString throw TypeError", func(t *testing.T) {
		errCases := []struct {
			name string
			expr string
		}{
			{name: "Array null this", expr: `Array.prototype.toLocaleString.call(null)`},
			{name: "Array undefined this", expr: `Array.prototype.toLocaleString.call(undefined)`},
			{name: "non-callable element toLocaleString", expr: `[{ toLocaleString: 123 }].toLocaleString()`},
			{name: "null-prototype element without toLocaleString", expr: `[Object.create(null)].toLocaleString()`},
			{name: "element toLocaleString returning Symbol", expr: `[{ toLocaleString() { return Symbol("x"); } }].toLocaleString()`},
			{name: "TypedArray null this", expr: `Uint8Array.prototype.toLocaleString.call(null)`},
			{name: "TypedArray undefined this", expr: `Uint8Array.prototype.toLocaleString.call(undefined)`},
			{name: "TypedArray plain object receiver", expr: `Uint8Array.prototype.toLocaleString.call({ length: 2, 0: 1, 1: 2 })`},
			{name: "TypedArray Array receiver", expr: `Uint8Array.prototype.toLocaleString.call([1, 2, 3])`},
			{name: "TypedArray primitive receiver", expr: `Uint8Array.prototype.toLocaleString.call(42)`},
		}
		for _, tc := range errCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := wrappedVM.RunString(tc.expr)
				if err == nil || !strings.Contains(err.Error(), "TypeError") {
					t.Fatalf("expected TypeError for %s, got: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("mutating callback returning large strings is bounded", func(t *testing.T) {
		tightVM, _ := newAllocLimitedVM(t, 1024)
		_, err := tightVM.RunString(`
			const arr = [
				{ toLocaleString() { arr.push("z"); return "a".repeat(600); } },
				{ toLocaleString() { return "b".repeat(600); } },
			];
			arr.toLocaleString();
		`)
		if err == nil || !strings.Contains(err.Error(), "RangeError") {
			t.Fatalf("expected RangeError for mutating oversized toLocaleString, got: %v", err)
		}
	})

	t.Run("in-loop deadline enforcement for Array and TypedArray", func(t *testing.T) {
		tmp := t.TempDir()
		for _, tc := range []struct {
			name string
			code string
		}{
			{
				name: "Array.prototype.toLocaleString",
				code: `Array.prototype.toLocaleString.call({ length: 10000000 })`,
			},
			{
				name: "TypedArray.prototype.toLocaleString",
				code: `new Uint8Array(6000000).toLocaleString()`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				start := time.Now()
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  true,
					TimeoutMs: 100,
					Code:      tc.code,
				})
				elapsed := time.Since(start)
				if res.Error == "" {
					t.Fatalf("expected timeout error for %s, got result=%#v", tc.name, res.Result)
				}
				if !strings.Contains(res.Error, "timeout") {
					t.Fatalf("expected timeout error for %s, got: %s", tc.name, res.Error)
				}
				if elapsed > 2*time.Second {
					t.Fatalf("%s hung for %v despite 100ms timeout", tc.name, elapsed)
				}
			})
		}
	})

	t.Run("sandbox code_read blocks all three exploit payloads", func(t *testing.T) {
		tmp := t.TempDir()

		t.Run("Array.prototype.toLocaleString oversized allocation", func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 5000,
				Code:      `const chunk = "a".repeat(1024 * 1024); return new Array(25).fill(chunk).toLocaleString().length;`,
			})
			if !strings.Contains(res.Error, "RangeError") || !strings.Contains(res.Error, "Array.prototype.toLocaleString") {
				t.Fatalf("expected RangeError from Array.prototype.toLocaleString, got error=%q result=%#v", res.Error, res.Result)
			}
		})

		t.Run("Uint32Array.prototype.toLocaleString oversized allocation", func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 5000,
				Code:      `return new Uint32Array(2 * 1024 * 1024).fill(1234567890).toLocaleString().length;`,
			})
			if !strings.Contains(res.Error, "RangeError") || !strings.Contains(res.Error, "TypedArray.prototype.toLocaleString") {
				t.Fatalf("expected RangeError from TypedArray.prototype.toLocaleString, got error=%q result=%#v", res.Error, res.Result)
			}
		})

		t.Run("Array.prototype.toLocaleString huge array-like does not hang", func(t *testing.T) {
			start := time.Now()
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 300,
				Code:      `Array.prototype.toLocaleString.call({length: 50000000}); return "done";`,
			})
			elapsed := time.Since(start)
			if res.Error == "" {
				t.Fatalf("expected error for huge array-like toLocaleString, got result=%#v", res.Result)
			}
			if !strings.Contains(res.Error, "RangeError") {
				t.Fatalf("expected RangeError for huge array-like toLocaleString, got: %s", res.Error)
			}
			if elapsed > time.Second {
				t.Fatalf("huge array-like toLocaleString took %v (expected immediate rejection)", elapsed)
			}
		})
	})
}

func TestGojaLimits_TypedArrayToLocaleStringRespectsPriorTurnPrototypeOverride(t *testing.T) {
	ws := t.TempDir()
	sessID := "ta-tolocale-override-" + t.Name()
	r1 := runCodeExec(ExecRequest{
		Cwd:       ws,
		ReadOnly:  true,
		SessionId: sessID,
		Code:      `Number.prototype.toLocaleString = function() { return "N:" + this; }; "ok"`,
	})
	if r1.Error != "" {
		t.Fatalf("turn 1 failed: %s", r1.Error)
	}
	r2 := runCodeExec(ExecRequest{
		Cwd:       ws,
		ReadOnly:  true,
		SessionId: sessID,
		Code:      `new Uint8Array([1, 2, 3]).toLocaleString()`,
	})
	if r2.Error != "" {
		t.Fatalf("turn 2 failed: %s", r2.Error)
	}
	if got, _ := r2.Result.(string); got != "N:1,N:2,N:3" {
		t.Fatalf("expected prior-turn Number.prototype.toLocaleString override to apply, got %q", got)
	}
}

func TestGojaLimits_StringNormalizeAndCaseMappingParity(t *testing.T) {
	// Use a cap that forces streaming for strings > 16 KiB while still allowing
	// large multi-chunk inputs (~128 KiB) to succeed and match raw Goja output.
	wrappedVM, _ := newAllocLimitedVM(t, 1024*1024)
	rawVM := goja.New()

	cases := []struct {
		name string
		expr string
	}{
		{name: "normalize ASCII default", expr: `"hello world 123!".normalize()`},
		{name: "normalize ASCII explicit NFKD", expr: `"hello world".normalize("NFKD")`},
		{name: "normalize default NFC", expr: `("e\u0301").normalize()`},
		{name: "normalize undefined form defaults to NFC", expr: `("e\u0301").normalize(undefined)`},
		{name: "normalize NFD", expr: `("\u00E9").normalize("NFD")`},
		{name: "normalize NFKC ligature", expr: `("\uFB03\uFDFA").normalize("NFKC")`},
		{name: "normalize NFKD ligature", expr: `("\uFB03\uFDFA").normalize("NFKD")`},
		{name: "normalize object form coercion", expr: `("e\u0301").normalize({ toString() { return "NFD"; } })`},
		{name: "normalize non-string this coerced once", expr: `(() => { let n = 0; const r = String.prototype.normalize.call({ toString() { n++; return "e\u0301"; } }); return r + ":" + n; })()`},
		{name: "normalize multi-chunk combining boundary NFC", expr: `("a" + "e\u0301".repeat(16000) + "o\u0308\u0304").normalize("NFC")`},
		{name: "normalize multi-chunk combining boundary NFD", expr: `("\u00E9".repeat(17000) + "\u1E09").normalize("NFD")`},
		{name: "normalize multi-chunk NFKD U+FDFA within cap", expr: `("\uFDFA".repeat(10000)).normalize("NFKD")`},
		{name: "toUpperCase ASCII", expr: `"Hello, World! 123".toUpperCase()`},
		{name: "toLowerCase ASCII", expr: `"Hello, World! 123".toLowerCase()`},
		{name: "toLocaleUpperCase ASCII", expr: `"Hello, World!".toLocaleUpperCase()`},
		{name: "toLocaleLowerCase ASCII", expr: `"Hello, World!".toLocaleLowerCase()`},
		{name: "toUpperCase SpecialCasing U+0390 U+FB03 sharp s", expr: `("\u0390\uFB03\u00DF").toUpperCase()`},
		{name: "toLowerCase SpecialCasing U+0130", expr: `("\u0130").toLowerCase()`},
		{name: "toLowerCase Greek final sigma small", expr: `("\u039F\u0394\u039F\u03A3 \u03A3\u039F\u03A3 \u03A3").toLowerCase()`},
		{name: "toLowerCase Greek final sigma across 32KiB chunk boundary", expr: `("A".repeat(32766) + "\u03A3 " + "A".repeat(32766) + "\u03A3A " + "\u039F\u0394\u039F\u03A3").toLowerCase()`},
		{name: "toLowerCase Goja U+0345 U+03C2 workaround across chunk boundary", expr: `("\u0391\u0345\u03A3 \u0392\u0345\u03A3 " + "a".repeat(32765) + "\u0391\u0345\u03A3 " + "a".repeat(32765) + "\u0392\u0345\u03A3").toLowerCase()`},
		{name: "toUpperCase multi-chunk U+0390 and Deseret astral surrogate pairs", expr: `("\u0390\uD801\uDC28😀".repeat(8000)).toUpperCase()`},
		{name: "toLowerCase multi-chunk U+0130 and Deseret astral surrogate pairs", expr: `("\u0130\uD801\uDC00😀".repeat(8000)).toLowerCase()`},
		{name: "toLocaleUpperCase multi-chunk non-ASCII", expr: `("\u0390\u00DF".repeat(8000)).toLocaleUpperCase()`},
		{name: "toUpperCase non-string this coerced once", expr: `(() => { let n = 0; const r = String.prototype.toUpperCase.call({ toString() { n++; return "\u0390"; } }); return r + ":" + n; })()`},
		{name: "toLowerCase non-string this coerced once", expr: `(() => { let n = 0; const r = String.prototype.toLowerCase.call({ toString() { n++; return "\u0130"; } }); return r + ":" + n; })()`},
	}

	for _, tc := range cases {
		assertParityString(t, wrappedVM, rawVM, tc.name, tc.expr)
	}

	t.Run("toLocaleLowerCase multi-chunk Greek final sigma preserves all 4000 words", func(t *testing.T) {
		if err := wrappedVM.Set("greekInput", strings.Repeat("\u0130\u039F\u0394\u039F\u03A3 ", 4000)); err != nil {
			t.Fatalf("failed to set greekInput: %v", err)
		}
		got, err := wrappedVM.RunString(`greekInput.toLocaleLowerCase()`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := strings.Repeat("i\u0307\u03BF\u03B4\u03BF\u03C2 ", 4000)
		if got.String() != want {
			t.Fatalf("multi-chunk toLocaleLowerCase did not preserve all Greek final sigmas (got len=%d, want len=%d)", len(got.String()), len(want))
		}
	})

	errorCases := []struct {
		name    string
		expr    string
		wantErr string
	}{
		{name: "normalize null this throws TypeError before form check", expr: `String.prototype.normalize.call(null, "INVALID")`, wantErr: "TypeError"},
		{name: "normalize undefined this throws TypeError", expr: `String.prototype.normalize.call(undefined)`, wantErr: "TypeError"},
		{name: "normalize Symbol this throws TypeError", expr: `String.prototype.normalize.call(Symbol("x"))`, wantErr: "TypeError"},
		{name: "normalize Symbol form throws TypeError", expr: `"a".normalize(Symbol("NFC"))`, wantErr: "TypeError"},
		{name: "normalize invalid form throws RangeError", expr: `"a".normalize("INVALID")`, wantErr: "RangeError"},
		{name: "normalize null form throws RangeError", expr: `"a".normalize(null)`, wantErr: "RangeError"},
		{name: "toUpperCase null this throws TypeError", expr: `String.prototype.toUpperCase.call(null)`, wantErr: "TypeError"},
		{name: "toUpperCase undefined this throws TypeError", expr: `String.prototype.toUpperCase.call(undefined)`, wantErr: "TypeError"},
		{name: "toUpperCase Symbol this throws TypeError", expr: `String.prototype.toUpperCase.call(Symbol("x"))`, wantErr: "TypeError"},
		{name: "toLowerCase null this throws TypeError", expr: `String.prototype.toLowerCase.call(null)`, wantErr: "TypeError"},
		{name: "toLowerCase undefined this throws TypeError", expr: `String.prototype.toLowerCase.call(undefined)`, wantErr: "TypeError"},
		{name: "toLocaleUpperCase null this throws TypeError", expr: `String.prototype.toLocaleUpperCase.call(null)`, wantErr: "TypeError"},
		{name: "toLocaleLowerCase undefined this throws TypeError", expr: `String.prototype.toLocaleLowerCase.call(undefined)`, wantErr: "TypeError"},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, gotErr := wrappedVM.RunString(tc.expr)
			_, wantErr := rawVM.RunString(tc.expr)
			if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantErr) {
				t.Fatalf("expected %s from wrapped VM for %s, got: %v", tc.wantErr, tc.name, gotErr)
			}
			if wantErr == nil || !strings.Contains(wantErr.Error(), tc.wantErr) {
				t.Fatalf("expected %s from raw VM for %s, got: %v", tc.wantErr, tc.name, wantErr)
			}
		})
	}
}

func TestGojaLimits_StringNormalizeAndCaseMappingAllocCap(t *testing.T) {
	t.Parallel()
	t.Run("small cap rejects expanding normalize and case mappings", func(t *testing.T) {
		const smallCap = 4096
		vm, _ := newAllocLimitedVM(t, smallCap)

		cases := []struct {
			name string
			expr string
		}{
			{name: "normalize NFKD U+FDFA", expr: `"\uFDFA".repeat(200).normalize("NFKD")`},
			{name: "normalize NFKC U+FDFA", expr: `"\uFDFA".repeat(200).normalize("NFKC")`},
			{name: "toUpperCase U+0390", expr: `"\u0390".repeat(800).toUpperCase()`},
			{name: "toUpperCase U+FB03 with non-ASCII UTF-16 expansion", expr: `("\u00E9" + "\uFB03".repeat(800)).toUpperCase()`},
			{name: "toLowerCase U+0130", expr: `"\u0130".repeat(1200).toLowerCase()`},
			{name: "toLocaleUpperCase U+0390", expr: `"\u0390".repeat(800).toLocaleUpperCase()`},
			{name: "toLocaleLowerCase U+0130", expr: `"\u0130".repeat(1200).toLocaleLowerCase()`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := vm.RunString(tc.expr)
				if err == nil || !strings.Contains(err.Error(), "RangeError") {
					t.Fatalf("expected RangeError for %s, got: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("default 16MiB cap rejects reported Unicode expansion payloads", func(t *testing.T) {
		cases := []struct {
			name string
			expr string
		}{
			{name: "normalize NFKD 1M U+FDFA (37.7MB)", expr: `"\uFDFA".repeat(1024 * 1024).normalize("NFKD")`},
			{name: "toUpperCase 4M U+0390 (25.2MB)", expr: `"\u0390".repeat(4 * 1024 * 1024).toUpperCase()`},
			{name: "toUpperCase 3M U+FB03 with non-ASCII prefix (18MB UTF-16)", expr: `("\u00E9" + "\uFB03".repeat(3 * 1024 * 1024)).toUpperCase()`},
			{name: "toLowerCase 7M U+0130 (29.4MB)", expr: `"\u0130".repeat(7 * 1024 * 1024).toLowerCase()`},
			{name: "toLocaleUpperCase 4M U+0390 (25.2MB)", expr: `"\u0390".repeat(4 * 1024 * 1024).toLocaleUpperCase()`},
			{name: "toLocaleLowerCase 7M U+0130 (29.4MB)", expr: `"\u0130".repeat(7 * 1024 * 1024).toLocaleLowerCase()`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				vm := goja.New()
				budget := newVMRegExpBudget()
				budget.maxAllocBytes = defaultMaxJSAllocBytes
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer func() {
					budget.clear()
					cancel()
				}()
				budget.set(ctx, "timeout")
				installBuiltinAllocLimits(vm, defaultMaxJSAllocBytes, budget)
				installRegExpGuard(vm, budget)

				_, err := vm.RunString(tc.expr)
				if err == nil || !strings.Contains(err.Error(), "RangeError") {
					t.Fatalf("expected RangeError for %s, got: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("deadline expiration aborts normalize and case mapping promptly", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			expr string
		}{
			{name: "normalize", expr: `s.normalize("NFKD")`},
			{name: "toUpperCase", expr: `s.toUpperCase()`},
			{name: "toLowerCase", expr: `s.toLowerCase()`},
			{name: "toLocaleUpperCase", expr: `s.toLocaleUpperCase()`},
			{name: "toLocaleLowerCase", expr: `s.toLocaleLowerCase()`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				vm := goja.New()
				budget := newVMRegExpBudget()
				budget.maxAllocBytes = defaultMaxJSAllocBytes
				installBuiltinAllocLimits(vm, defaultMaxJSAllocBytes, budget)
				installRegExpGuard(vm, budget)

				// Pre-populate a 1 MiB non-ASCII input string, then expire the budget before calling.
				if err := vm.Set("s", strings.Repeat("\u0390", 512*1024)); err != nil {
					t.Fatalf("failed to set s: %v", err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				budget.set(ctx, "execution timeout exceeded")
				cancel()
				// Wait briefly for the watcher goroutine or set expired directly.
				budget.expired.Store(true)
				defer budget.clear()

				start := time.Now()
				_, err := vm.RunString(tc.expr)
				if err == nil || !strings.Contains(err.Error(), "execution timeout exceeded") {
					t.Fatalf("expected timeout error for %s, got: %v", tc.name, err)
				}
				if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
					t.Fatalf("expected prompt timeout abort for %s, took %v", tc.name, elapsed)
				}
			})
		}
	})
}

func TestGojaLimits_StringCaseLookaheadCapAndLoneSurrogateFastPath(t *testing.T) {
	vm := goja.New()
	budget := newVMRegExpBudget()
	installBuiltinAllocLimits(vm, 64*1024, budget)
	// Long Case_Ignorable lookahead after Sigma exceeding 64 KiB cap must fail closed with RangeError.
	_, err := vm.RunString(`("A\u03A3" + "'".repeat(80000)).toLowerCase()`)
	if err == nil || !strings.Contains(err.Error(), "RangeError") {
		t.Fatalf("expected RangeError for oversized Sigma Case_Ignorable lookahead, got: %v", err)
	}
	// Short primitive strings with lone UTF-16 surrogates must match raw Goja exactly.
	rawVM := goja.New()
	for _, expr := range []string{
		`"\uD800a".toUpperCase().charCodeAt(0)`,
		`"\uD800A".toLowerCase().charCodeAt(0)`,
		`"\uD800".normalize("NFC").charCodeAt(0)`,
	} {
		want, rerr := rawVM.RunString(expr)
		got, werr := vm.RunString(expr)
		if rerr != nil || werr != nil || want.ToInteger() != got.ToInteger() {
			t.Fatalf("%s mismatch: got=%v (%v), raw=%v (%v)", expr, got, werr, want, rerr)
		}
	}
}

func TestGojaLimits_StringRaw(t *testing.T) {
	vm := goja.New()
	budget := newVMRegExpBudget()
	budget.maxAllocBytes = 1024
	installBaselineAllocLimits(vm, 1024, budget)

	val, err := vm.RunString(`(function() {
		function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }
		function assertThrows(fn, typ, m) {
			let ok = false;
			try { fn(); } catch (e) { ok = e instanceof typ; }
			if (!ok) throw new Error("expected " + typ.name + ": " + m);
		}
		assert(String.raw` + "`a\\nb${1+2}c\\td`" + ` === "a\\nb3c\\td", "tagged template");
		assert(String.raw({ raw: ["a", "b", "c"] }, "X") === "aXbc", "fewer subs");
		assert(String.raw({ raw: ["a", "b"] }, "X", "Y") === "aXb", "extra subs");
		assert(String.raw({ raw: [] }) === "", "empty");
		assert(String.raw({ raw: { length: 0 } }) === "", "zero length");
		assert(String.raw({ raw: { length: 2, 0: "hi" } }) === "hiundefined", "sparse");
		assert(String.raw({ raw: ["a", "b"] }, null) === "anullb", "null sub");
		assertThrows(() => String.raw(null), TypeError, "null template");
		assertThrows(() => String.raw(undefined), TypeError, "undefined template");
		assertThrows(() => String.raw({}), TypeError, "missing raw");
		assertThrows(() => String.raw({ raw: null }), TypeError, "null raw");
		assertThrows(() => String.raw({ raw: [Symbol("x")] }), TypeError, "symbol segment");
		assertThrows(() => String.raw({ raw: { length: 50000000 } }), RangeError, "absurd length");
		assertThrows(() => String.raw({ raw: ["a", "b"] }, "x".repeat(1024)), RangeError, "byte cap");
		return true;
	})()`)
	if err != nil || !val.ToBoolean() {
		t.Fatalf("String.raw semantics/cap checks failed: val=%v err=%v", val, err)
	}

	// Verify deadline check interrupts raw iteration promptly.
	ctx, cancel := context.WithCancel(context.Background())
	budget.set(ctx, "execution timeout exceeded")
	cancel()
	budget.expired.Store(true)
	defer budget.clear()
	_, err = vm.RunString(`String.raw({ raw: { length: 5, 0: "", 1: "", 2: "", 3: "", 4: "" } })`)
	if err == nil || !strings.Contains(err.Error(), "execution timeout exceeded") {
		t.Fatalf("expected timeout interrupt from String.raw, got: %v", err)
	}
}

func TestGojaLimits_ArrayFindFamily(t *testing.T) {
	vm := goja.New()
	budget := newVMRegExpBudget()
	budget.maxAllocBytes = 1024
	installBaselineAllocLimits(vm, 1024, budget)

	val, err := vm.RunString(`(function() {
		function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }
		function assertThrows(fn, typ, m) {
			let ok = false;
			try { fn(); } catch (e) { ok = e instanceof typ; }
			if (!ok) throw new Error("expected " + typ.name + ": " + m);
		}
		const seenF = [];
		const sparse = [, 10, , 20];
		assert(sparse.find((v, i) => { seenF.push([i, v]); return false; }) === undefined, "find miss");
		assert(seenF.length === 4 && seenF[0][0] === 0 && seenF[0][1] === undefined && seenF[2][1] === undefined, "find visits holes");
		assert(sparse.findIndex(v => v === undefined) === 0, "findIndex hole");
		assert(sparse.findIndex(v => v === 999) === -1, "findIndex miss");

		const seenL = [];
		assert(sparse.findLast((v, i) => { seenL.push([i, v]); return false; }) === undefined, "findLast miss");
		assert(seenL.length === 4 && seenL[0][0] === 3 && seenL[1][0] === 2 && seenL[1][1] === undefined, "findLast visits holes");
		assert(sparse.findLastIndex(v => v === undefined) === 2, "findLastIndex hole");
		assert(sparse.findLastIndex(v => v === 999) === -1, "findLastIndex miss");

		const ctx = { target: 20 };
		assert(sparse.find(function(v) { return v === this.target; }, ctx) === 20, "find thisArg");
		assert(sparse.findLastIndex(function(v) { return v === this.target; }, ctx) === 3, "findLastIndex thisArg");

		for (const m of ["find", "findIndex", "findLast", "findLastIndex"]) {
			assertThrows(() => Array.prototype[m].call(null, () => true), TypeError, m + " null this");
			assertThrows(() => [1][m](123), TypeError, m + " non-callable");
			assertThrows(() => Array.prototype[m].call({ length: 50000000 }, () => false), RangeError, m + " huge len");
		}
		return true;
	})()`)
	if err != nil || !val.ToBoolean() {
		t.Fatalf("Array.prototype.find* checks failed: val=%v err=%v", val, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	budget.set(ctx, "execution timeout exceeded")
	cancel()
	budget.expired.Store(true)
	defer budget.clear()
	for _, m := range []string{"find", "findIndex", "findLast", "findLastIndex"} {
		_, err = vm.RunString(`[1, 2, 3].` + m + `(() => false)`)
		if err == nil || !strings.Contains(err.Error(), "execution timeout exceeded") {
			t.Fatalf("expected timeout interrupt from %s, got: %v", m, err)
		}
	}
}

func TestGojaLimits_IteratorsAndIterableConsumers(t *testing.T) {
	tmp := t.TempDir()
	defer globalSessionPool.closeAll()

	// Semantics & identity checks via full runCodeExec path.
	res := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		TimeoutMs: 2000,
		Code: `
			function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }
			function assertThrows(fn, typ, m) {
				let ok = false;
				try { fn(); } catch (e) { ok = e instanceof typ; }
				if (!ok) throw new Error("expected " + typ.name + ": " + m);
			}

			// Array iterator identity & prototypes.
			assert(Array.prototype[Symbol.iterator] === Array.prototype.values, "Array sym.iter === values");
			const av = [10, 20].values();
			const ak = [10, 20].keys();
			const ae = [10, 20].entries();
			assert(Object.getPrototypeOf(av) === Object.getPrototypeOf(ak), "array iter proto values/keys");
			assert(Object.getPrototypeOf(av) === Object.getPrototypeOf(ae), "array iter proto values/entries");
			assert(av[Symbol.iterator]() === av, "array iter self-iterable");
			assertThrows(() => Object.getPrototypeOf([].values()).next.call(av), TypeError, "proto.next bypass rejected");
			assert(av.next().value === 10 && av.next().value === 20 && av.next().done === true, "array values seq");
			assert([...ak].join(",") === "0,1", "array keys spread");
			assert(JSON.stringify([...ae]) === '[[0,10],[1,20]]', "array entries spread");

			// String & TypedArray iterator identity & prototypes.
			const s1 = "ab"[Symbol.iterator]();
			const s2 = "cd"[Symbol.iterator]();
			assert(Object.getPrototypeOf(s1) === Object.getPrototypeOf(s2), "string iter proto");
			assert(s1[Symbol.iterator]() === s1, "string iter self-iterable");
			assert([...s1].join(",") === "a,b", "string iter spread");

			const u = new Uint8Array([3, 4]);
			assert(u[Symbol.iterator] === u.values, "TA sym.iter === values");
			assert(Object.getPrototypeOf(u.values()) === Object.getPrototypeOf([].values()), "TA iter proto === array iter proto");
			assert([...u.entries()].length === 2, "TA entries spread");

			// Set/Map/WeakSet/WeakMap normal semantics, instanceof, constructor, subclassing, custom adder.
			const s = new Set([1, 2, 2, 3]);
			assert(s instanceof Set && s.size === 3 && Set.prototype.constructor === Set, "Set normal");
			class MySet extends Set {
				add(v) { return super.add(v * 10); }
			}
			const ms = new MySet([1, 2]);
			assert(ms instanceof MySet && ms instanceof Set && ms.has(10) && ms.has(20), "MySet subclass");

			const m = new Map([["a", 1], ["b", 2]]);
			assert(m instanceof Map && m.get("b") === 2 && Map.prototype.constructor === Map, "Map normal");
			class MyMap extends Map {
				set(k, v) { return super.set(k, v + 1); }
			}
			const mm = new MyMap([["k", 5]]);
			assert(mm instanceof MyMap && mm instanceof Map && mm.get("k") === 6, "MyMap subclass");

			const keyObj = {};
			const ws = new WeakSet([keyObj]);
			assert(ws instanceof WeakSet && ws.has(keyObj) && WeakSet.prototype.constructor === WeakSet, "WeakSet normal");
			const wm = new WeakMap([[keyObj, 7]]);
			assert(wm instanceof WeakMap && wm.get(keyObj) === 7 && WeakMap.prototype.constructor === WeakMap, "WeakMap normal");

			assert(JSON.stringify(Object.fromEntries([["x", 1], ["y", 2]])) === '{"x":1,"y":2}', "Object.fromEntries array");
			assert(JSON.stringify(Object.fromEntries(new Map([["z", 9]]))) === '{"z":9}', "Object.fromEntries Map");
			assertThrows(() => Set([1]), TypeError, "Set requires new");
			assertThrows(() => Map([["a", 1]]), TypeError, "Map requires new");
			true;
		`,
	})
	if res.Error != "" || res.Result != true {
		t.Fatalf("iterator/consumer checks failed: res=%#v err=%q", res.Result, res.Error)
	}

	// Infinite-iterable consumer rejections & Promise combinator rejection semantics under 1 KiB cap (instant).
	vmInf, bInf := newAllocLimitedVM(t, 1024)
	_ = bInf
	infVal, err := vmInf.RunString(`(function() {
		function assertThrows(fn, typ, m) {
			let ok = false;
			try { fn(); } catch (e) { ok = e instanceof typ; }
			if (!ok) throw new Error("expected " + typ.name + ": " + m);
		}
		const inf = { [Symbol.iterator]() { return { next() { return { done: false, value: 1 }; } }; } };
		assertThrows(() => new Set(inf), RangeError, "Set inf");
		assertThrows(() => new Map({ [Symbol.iterator]() { return { next() { return { done: false, value: ["a", 1] }; } }; } }), RangeError, "Map inf");
		assertThrows(() => new WeakSet({ [Symbol.iterator]() { return { next() { return { done: false, value: {} }; } }; } }), RangeError, "WeakSet inf");
		assertThrows(() => new WeakMap({ [Symbol.iterator]() { return { next() { return { done: false, value: [{}, 1] }; } }; } }), RangeError, "WeakMap inf");
		assertThrows(() => Object.fromEntries({ [Symbol.iterator]() { return { next() { return { done: false, value: ["a", 1] }; } }; } }), RangeError, "fromEntries inf");

		let allErr = null, settledErr = null, raceErr = null, anyErr = null;
		Promise.all(inf).catch(e => { allErr = e; });
		Promise.allSettled(inf).catch(e => { settledErr = e; });
		Promise.race(inf).catch(e => { raceErr = e; });
		Promise.any(inf).catch(e => { anyErr = e; });
		return { check: () => allErr instanceof RangeError && settledErr instanceof RangeError && raceErr instanceof RangeError && anyErr instanceof RangeError };
	})()`)
	if err != nil {
		t.Fatalf("infinite iterable consumer checks failed: %v", err)
	}
	checkFn, ok := goja.AssertFunction(infVal.ToObject(vmInf).Get("check"))
	if !ok {
		t.Fatalf("missing check function")
	}
	okVal, err := checkFn(goja.Undefined())
	if err != nil || !okVal.ToBoolean() {
		t.Fatalf("Promise combinators did not reject with RangeError: ok=%v err=%v", okVal, err)
	}

	// Verify infinite iterable via Promise.all under default 16 MiB cap aborts promptly on timeoutMs.
	tRes := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		TimeoutMs: 120,
		Code: `
			const inf = { [Symbol.iterator]() { return { next() { return { done: false, value: 1 }; } }; } };
			Promise.all(inf).catch(() => "swallowed");
		`,
	})
	if !strings.Contains(tRes.Error, "timeout") {
		t.Fatalf("expected timeout error from Promise.all(inf), got res=%#v err=%q", tRes.Result, tRes.Error)
	}

	// Verify timeout InterruptError is NOT swallowed into Promise rejection by Promise.all.
	vm := goja.New()
	budget := newVMRegExpBudget()
	budget.maxAllocBytes = defaultMaxJSAllocBytes
	installBaselineAllocLimits(vm, defaultMaxJSAllocBytes, budget)
	installCollectionAllocLimits(vm, defaultMaxJSAllocBytes, budget)
	ctx, cancel := context.WithCancel(context.Background())
	budget.set(ctx, "execution timeout exceeded")
	cancel()
	budget.expired.Store(true)
	defer budget.clear()
	_, err = vm.RunString(`Promise.all([1, 2, 3]).catch(() => "swallowed")`)
	if err == nil || !strings.Contains(err.Error(), "execution timeout exceeded") {
		t.Fatalf("expected uncatchable timeout interrupt from Promise.all, got: %v", err)
	}

	// Verify direct spread/for-of on huge array hits RangeError or timeout under small maxBytes.
	vm2 := goja.New()
	b2 := newVMRegExpBudget()
	b2.maxAllocBytes = 1024
	installBaselineAllocLimits(vm2, 1024, b2)
	_, err = vm2.RunString(`[...new Array(500)]`)
	if err == nil || !strings.Contains(err.Error(), "RangeError") {
		t.Fatalf("expected RangeError spreading oversized array, got: %v", err)
	}
	_, err = vm2.RunString(`[..."a".repeat(500)]`)
	if err == nil || !strings.Contains(err.Error(), "RangeError") {
		t.Fatalf("expected RangeError spreading oversized string, got: %v", err)
	}
}

func TestGojaLimits_BigIntGuards(t *testing.T) {
	tmp := t.TempDir()
	defer globalSessionPool.closeAll()

	exploits := []struct {
		name string
		code string
	}{
		{"shl_huge", `1n << 200000000n`},
		{"sar_negative_huge", `1n >> -200000000n`},
		{"neg_shl_huge", `(-1n) << 200000000n`},
		{"neg_sar_negative_huge", `(-1n) >> -200000000n`},
		{"exp_huge", `2n ** 200000000n`},
		{"exp_base3_over_cap", `3n ** 50000n`},
		{"mul_over_cap", `(1n << 40000n) * (1n << 40000n)`},
		{"add_over_cap", `(1n << 65535n) + (1n << 65535n)`},
		{"sub_over_cap", `(1n << 65535n) - (-(1n << 65535n))`},
		{"shl_assign", `let x = 1n; x <<= 200000000n`},
		{"shr_neg_assign", `let x = 1n; x >>= -200000000n`},
		{"exp_assign", `let x = 2n; x **= 200000n`},
		{"mul_assign", `let x = 1n << 40000n; x *= (1n << 40000n)`},
		{"add_assign", `let x = 1n << 65535n; x += (1n << 65535n)`},
		{"sub_assign", `let x = 1n << 65535n; x -= -(1n << 65535n)`},
		{"bigint_str_dec", `BigInt("1".repeat(100000))`},
		{"bigint_str_bin", `BigInt("0b" + "1".repeat(70000))`},
		{"bigint_str_oct", `BigInt("0o" + "7".repeat(25000))`},
		{"bigint_str_hex", `BigInt("0x" + "f".repeat(20000))`},
		{"asUintN_neg_huge", `BigInt.asUintN(200000000, -1n)`},
		{"asUintN_str_huge", `BigInt.asUintN(16, "1".repeat(100000))`},
	}
	for _, tc := range exploits {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  true,
				TimeoutMs: 2000,
				Code:      tc.code,
			})
			if !strings.Contains(res.Error, "RangeError") {
				t.Fatalf("%s: expected RangeError, got res=%#v err=%q", tc.name, res.Result, res.Error)
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("%s: took too long (%v)", tc.name, elapsed)
			}
		})
	}

	// Normal semantics, parens, compound assignment evaluation order, and edge cases.
	res := runCodeExec(ExecRequest{
		Cwd:       tmp,
		ReadOnly:  true,
		TimeoutMs: 2000,
		Code: `
			function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }
			function assertThrows(fn, typ, m) {
				let ok = false;
				try { fn(); } catch (e) { ok = e instanceof typ; }
				if (!ok) throw new Error("expected " + typ.name + ": " + m);
			}
			assert((1n << 4n) === 16n, "1n << 4n");
			assert((16n >> 2n) === 4n, "16n >> 2n");
			assert(((-9n) >> 3n) === -2n, "-9n >> 3n");
			assert(((-9n) >> 4n) === -1n, "-9n >> 4n");
			assert((0n << 1000000000n) === 0n, "0n << huge");
			assert((1n << -1000000000n) === 0n, "1n << -huge");
			assert(((-1n) >> 1000000000n) === -1n, "-1n >> huge");
			assert(((-1n) ** 1000000000n) === 1n, "-1n ** even huge");
			assert(((-1n) ** 1000000001n) === -1n, "-1n ** odd huge");
			assert((0n ** 0n) === 1n, "0n ** 0n");
			assert((((1n) + (2n)) * (3n)) === 9n, "parens mul add");
			assert((1n << ((1n) + 2n)) === 8n, "parens nested shift");
			assert(BigInt.asUintN(200000000, 1n) === 1n, "asUintN fast identity");
			assert(BigInt.asIntN(200000000, 1n) === 1n, "asIntN pos identity");
			assert(BigInt.asIntN(200000000, -1n) === -1n, "asIntN neg identity");
			assert(BigInt.asIntN(8, 255n) === -1n, "asIntN wrap");
			assert(BigInt.asUintN(8, -1n) === 255n, "asUintN wrap");
			assert(BigInt("  -42  ") === -42n && BigInt("") === 0n && BigInt("000010") === 10n, "BigInt str");
			assert(BigInt("0b1010") === 10n && BigInt("0o17") === 15n && BigInt("0xff") === 255n, "BigInt radices");
			assert(BigInt(123).toString(16) === "7b", "BigInt toString");
			assert(BigInt(42).toLocaleString() === "42", "BigInt toLocaleString");
			assertThrows(() => new BigInt(1), TypeError, "new BigInt throws");
			assertThrows(() => 1n + 1, TypeError, "mix BigInt and Number");

			// Compound assignment single evaluation order: a[i++] <<= 1n
			const arr = [3n, 5n];
			let idxCalls = 0;
			arr[idxCalls++] <<= 2n;
			assert(idxCalls === 1 && arr[0] === 12n && arr[1] === 5n, "compound single eval");

			let x = 1n;
			x += (x = 10n, 2n);
			assert(x === 3n, "identifier compound reads old x before rhs");

			// Non-BigInt parity
			assert("a" + "b" === "ab" && 1 + 2 === 3 && (1 << 2) === 4 && (2 ** 10) === 1024, "non-BigInt ops");
			let vo = 0;
			assert(({ valueOf() { vo++; return 5; } }) + 3 === 8 && vo === 1, "valueOf called once");
			assert(typeof (new Date(0) + 1) === "string", "Date default hint string");
			true;
		`,
	})
	if res.Error != "" || res.Result != true {
		t.Fatalf("BigInt normal semantics failed: res=%#v err=%q", res.Result, res.Error)
	}

	// Verify BigInt.prototype.toString/toLocaleString respect small maxBytes cap.
	vm := goja.New()
	b := newVMRegExpBudget()
	b.maxAllocBytes = 64
	installBigIntAllocLimits(vm, 64, b)
	for _, expr := range []string{`(1n << 100n).toString(2)`, `(1n << 220n).toLocaleString()`} {
		// Pass pre-computed big.Int via vm.Set since vm.RunString isn't AST-rewritten.
		if strings.Contains(expr, "100n") {
			_ = vm.Set("bigVal", new(big.Int).Lsh(big.NewInt(1), 100))
			_, err := vm.RunString(`bigVal.toString(2)`)
			if err == nil || !strings.Contains(err.Error(), "RangeError") {
				t.Fatalf("expected RangeError for bigVal.toString(2), got: %v", err)
			}
		} else {
			_ = vm.Set("bigVal2", new(big.Int).Lsh(big.NewInt(1), 220))
			_, err := vm.RunString(`bigVal2.toLocaleString()`)
			if err == nil || !strings.Contains(err.Error(), "RangeError") {
				t.Fatalf("expected RangeError for bigVal2.toLocaleString(), got: %v", err)
			}
		}
	}
}

func TestGojaLimits_JSONParseParityAndErrors(t *testing.T) {
	wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
	rawVM := goja.New()

	parityCases := []struct {
		name string
		expr string
	}{
		{
			name: "primitives and numbers including negative zero",
			expr: `JSON.stringify([
				JSON.parse("null"),
				JSON.parse("true"),
				JSON.parse("false"),
				JSON.parse("0"),
				Object.is(JSON.parse("-0"), -0),
				JSON.parse("42"),
				JSON.parse("-1234567890123"),
				JSON.parse("3.14159"),
				JSON.parse("1.5e-3"),
				JSON.parse("9007199254740991") === 9007199254740991
			])`,
		},
		{
			name: "strings with escapes, unicode, and surrogate pairs",
			expr: `JSON.stringify(JSON.parse('"hello\\n\\t\\"\\\\\\/\\u00e9\\uD83D\\uDE00"'))`,
		},
		{
			name: "nested arrays and objects with duplicate keys",
			expr: `JSON.stringify(JSON.parse('{"a":1,"b":[true,false,null,{"c":"x"}],"a":2}'))`,
		},
		{
			name: "non-string first argument coercion",
			expr: `JSON.stringify([
				JSON.parse(123),
				JSON.parse(true),
				JSON.parse(null),
				JSON.parse({ toString() { return "[1,2,3]"; } })
			])`,
		},
		{
			name: "non-callable reviver is ignored",
			expr: `JSON.stringify([
				JSON.parse('{"a":1}', 42),
				JSON.parse('{"a":1}', {})
			])`,
		},
		{
			name: "reviver transforms, deletes properties and elements, and binds holder",
			expr: `(() => {
				const keys = [];
				const res = JSON.parse('{"a":1,"drop":2,"arr":[10,20,30]}', function(k, v) {
					keys.push(k);
					if (k === "drop" || v === 20) return undefined;
					if (typeof v === "number") return v * 2;
					return v;
				});
				return JSON.stringify({ res, keys, hasDrop: Object.prototype.hasOwnProperty.call(res, "drop"), hole: !(1 in res.arr) });
			})()`,
		},
		{
			name: "reviver returning undefined at root returns undefined",
			expr: `String(JSON.parse('{"a":1}', () => undefined) === undefined)`,
		},
		{
			name: "__proto__ creates own data property without prototype mutation",
			expr: `(() => {
				const obj = JSON.parse('{"__proto__":{"polluted":true},"ok":1}');
				return JSON.stringify({
					hasOwn: Object.prototype.hasOwnProperty.call(obj, "__proto__"),
					protoIsObjectProto: Object.getPrototypeOf(obj) === Object.prototype,
					pollutedOnObj: obj.polluted === undefined,
					pollutedOnProto: ({}).polluted === undefined,
					ownPolluted: obj["__proto__"].polluted === true,
					ok: obj.ok
				});
			})()`,
		},
		{
			name: "__proto__ with reviver preserves own data property",
			expr: `(() => {
				const obj = JSON.parse('{"__proto__":{"x":1},"a":2}', (k, v) => v);
				return JSON.stringify({
					hasOwn: Object.prototype.hasOwnProperty.call(obj, "__proto__"),
					protoIsObjectProto: Object.getPrototypeOf(obj) === Object.prototype,
					x: obj["__proto__"].x
				});
			})()`,
		},
	}

	for _, tc := range parityCases {
		assertParityString(t, wrappedVM, rawVM, tc.name, tc.expr)
	}

	t.Run("ES262 overflow number parses to Infinity and null reviver is ignored", func(t *testing.T) {
		v, err := wrappedVM.RunString(`JSON.parse("1e400") === Infinity && JSON.parse("-1e400") === -Infinity && JSON.stringify(JSON.parse('{"a":1}', null)) === '{"a":1}'`)
		if err != nil || !v.ToBoolean() {
			t.Fatalf("expected ES262 overflow numbers and null reviver to succeed, got val=%v err=%v", v, err)
		}
	})

	syntaxErrorCases := []struct {
		name string
		expr string
	}{
		{name: "empty string", expr: `JSON.parse("")`},
		{name: "whitespace only", expr: `JSON.parse("   \t\n\r ")`},
		{name: "unterminated object", expr: `JSON.parse("{bad")`},
		{name: "unterminated array", expr: `JSON.parse("[1, 2")`},
		{name: "trailing number token", expr: `JSON.parse("123 456")`},
		{name: "trailing object token", expr: `JSON.parse("{}{}")`},
		{name: "trailing comma", expr: `JSON.parse("[1,]")`},
		{name: "stray closing bracket", expr: `JSON.parse("]")`},
		{name: "stray closing brace", expr: `JSON.parse("}")`},
		{name: "non-JSON NBSP whitespace", expr: `JSON.parse("\u00a01")`},
		{name: "missing argument", expr: `JSON.parse()`},
		{name: "undefined argument", expr: `JSON.parse(undefined)`},
	}

	for _, tc := range syntaxErrorCases {
		t.Run("SyntaxError/"+tc.name, func(t *testing.T) {
			v, err := wrappedVM.RunString(`(() => { try { ` + tc.expr + `; return "no-error"; } catch (e) { return e instanceof SyntaxError ? "SyntaxError" : String(e); } })()`)
			if err != nil {
				t.Fatalf("unexpected outer error for %s: %v", tc.name, err)
			}
			if v.String() != "SyntaxError" {
				t.Fatalf("expected SyntaxError for %s, got %q", tc.name, v.String())
			}
		})
	}

	t.Run("Symbol argument throws TypeError", func(t *testing.T) {
		v, err := wrappedVM.RunString(`(() => { try { JSON.parse(Symbol("x")); return "no-error"; } catch (e) { return e instanceof TypeError ? "TypeError" : String(e); } })()`)
		if err != nil {
			t.Fatalf("unexpected outer error: %v", err)
		}
		if v.String() != "TypeError" {
			t.Fatalf("expected TypeError for Symbol arg, got %q", v.String())
		}
	})
}

func TestGojaLimits_JSONParseGuards(t *testing.T) {
	t.Run("amplification rejected fast with RangeError in code_read and code_exec", func(t *testing.T) {
		tmp := t.TempDir()
		code := `
			const s = "[" + "[],".repeat(800000) + "[]]";
			JSON.parse(s);
		`
		for _, readOnly := range []bool{true, false} {
			mode := "code_exec"
			if readOnly {
				mode = "code_read"
			}
			t.Run(mode, func(t *testing.T) {
				start := time.Now()
				res := runCodeExec(ExecRequest{
					Cwd:       tmp,
					ReadOnly:  readOnly,
					TimeoutMs: 5000,
					Code:      code,
				})
				elapsed := time.Since(start)
				if res.Error == "" || !strings.Contains(res.Error, "RangeError") {
					t.Fatalf("%s: expected RangeError for JSON.parse amplification, got res=%+v", mode, res)
				}
				if elapsed > 2*time.Second {
					t.Fatalf("%s: JSON.parse amplification took too long (%v), expected fast RangeError", mode, elapsed)
				}
			})
		}
	})

	t.Run("oversized input string rejected with RangeError", func(t *testing.T) {
		tightVM, _ := newAllocLimitedVM(t, 1024)
		_, err := tightVM.RunString(`JSON.parse('"' + 'a'.repeat(2048) + '"')`)
		if err == nil || !strings.Contains(err.Error(), "RangeError") {
			t.Fatalf("expected RangeError for oversized input string, got: %v", err)
		}
	})

	t.Run("deep nesting rejected with RangeError while depth 500 succeeds", func(t *testing.T) {
		vm, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)

		_, err := vm.RunString(`JSON.parse("[".repeat(600) + "]".repeat(600))`)
		if err == nil || !strings.Contains(err.Error(), "RangeError") {
			t.Fatalf("expected RangeError for 600-deep array, got: %v", err)
		}

		_, err = vm.RunString(`JSON.parse('{"a":'.repeat(600) + '1' + '}'.repeat(600))`)
		if err == nil || !strings.Contains(err.Error(), "RangeError") {
			t.Fatalf("expected RangeError for 600-deep object, got: %v", err)
		}

		okVal, err := vm.RunString(`Array.isArray(JSON.parse("[".repeat(500) + "]".repeat(500)))`)
		if err != nil || !okVal.ToBoolean() {
			t.Fatalf("expected 500-deep array to succeed, got val=%v err=%v", okVal, err)
		}
	})

	t.Run("deadline enforced during decode and native Boolean reviver", func(t *testing.T) {
		// Decode deadline check: pre-expired budget must abort JSON.parse immediately.
		vmDecode, budgetDecode := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
		budgetDecode.timeoutMsg = "execution timeout exceeded"
		budgetDecode.expired.Store(true)
		_, err := vmDecode.RunString(`JSON.parse("[1,2,3,4,5]")`)
		if err == nil || !strings.Contains(err.Error(), "execution timeout exceeded") {
			t.Fatalf("expected timeout error during decode with expired budget, got: %v", err)
		}

		// Native Boolean reviver deadline check via Sandbox.Exec with a short timeout.
		tmp := t.TempDir()
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 50,
			Code: `
				const s = "[" + "1,".repeat(400000) + "1]";
				for (let i = 0; i < 100; i++) {
					JSON.parse(s, Boolean);
				}
			`,
		})
		elapsed := time.Since(start)
		if res.Error == "" || !strings.Contains(res.Error, "timeout") {
			t.Fatalf("expected timeout error with native Boolean reviver, got res=%+v", res)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("native Boolean reviver blocked past timeout: elapsed=%v", elapsed)
		}
	})

	t.Run("runtime SyntaxError does not attach source snippet", func(t *testing.T) {
		tmp := t.TempDir()
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     "const raw = \"{bad\";\nJSON.parse(raw);",
		})
		if !strings.Contains(res.Error, "SyntaxError") {
			t.Fatalf("expected SyntaxError, got: %q", res.Error)
		}
		if strings.Contains(res.Error, "> 1 | ") || strings.Contains(res.Error, "> 2 | ") {
			t.Fatalf("runtime JSON.parse SyntaxError should not attach source snippet, got:\n%s", res.Error)
		}
	})
}

func TestGojaLimits_NativeArrayFastPathGuardrails(t *testing.T) {
	t.Run("proxy wrapping array preserves has and get trap order", func(t *testing.T) {
		wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)

		// Verify Proxy receivers stay on the guarded Go loop (which invokes the
		// ES262 `has` trap before `get` on sparse elements, unlike Goja's native
		// Array.prototype.map/filter/forEach/reduce/slice) and preserve exact trap order.
		expr := `(() => {
			const check = (name, op, wantRes, wantLog) => {
				const log = [];
				const target = [1, , 3];
				const proxy = new Proxy(target, {
					has(t, prop) {
						log.push("has:" + String(prop));
						return Reflect.has(t, prop);
					},
					get(t, prop, recv) {
						log.push("get:" + String(prop));
						return Reflect.get(t, prop, recv);
					},
				});
				const res = op(proxy);
				if (JSON.stringify(res) !== JSON.stringify(wantRes)) {
					throw new Error(name + " result mismatch: got " + JSON.stringify(res) + " want " + JSON.stringify(wantRes));
				}
				if (JSON.stringify(log) !== JSON.stringify(wantLog)) {
					throw new Error(name + " trap order mismatch: got " + JSON.stringify(log) + " want " + JSON.stringify(wantLog));
				}
			};
			check("map", p => p.map(x => x * 2), [2, null, 6], ["get:map", "get:length", "get:constructor", "has:0", "get:0", "has:1", "has:2", "get:2"]);
			check("filter", p => p.filter(x => x > 1), [3], ["get:filter", "get:length", "get:constructor", "has:0", "get:0", "has:1", "has:2", "get:2"]);
			check("forEach", p => { const out = []; p.forEach(x => out.push(x)); return out; }, [1, 3], ["get:forEach", "get:length", "has:0", "get:0", "has:1", "has:2", "get:2"]);
			check("reduce", p => p.reduce((a, b) => a + b, 0), 4, ["get:reduce", "get:length", "has:0", "get:0", "has:1", "has:2", "get:2"]);
			check("reduceRight", p => p.reduceRight((a, b) => a - b, 10), 6, ["get:reduceRight", "get:length", "has:2", "get:2", "has:1", "has:0", "get:0"]);
			check("slice", p => p.slice(0, 3), [1, null, 3], ["get:slice", "get:length", "get:constructor", "has:0", "get:0", "has:1", "has:2", "get:2"]);
			check("indexOf", p => p.indexOf(3), 2, ["get:indexOf", "get:length", "has:0", "get:0", "has:1", "has:2", "get:2"]);
			check("lastIndexOf", p => p.lastIndexOf(1), 0, ["get:lastIndexOf", "get:length", "has:2", "get:2", "has:1", "has:0", "get:0"]);
			check("includes", p => p.includes(3), true, ["get:includes", "get:length", "get:0", "get:1", "get:2"]);
			check("some", p => p.some(x => x === 3), true, ["get:some", "get:length", "has:0", "get:0", "has:1", "has:2", "get:2"]);
			check("every", p => p.every(x => x > 0), true, ["get:every", "get:length", "has:0", "get:0", "has:1", "has:2", "get:2"]);
			check("concat", p => p.concat([9]), [1, null, 3, 9], ["get:concat", "get:constructor", "get:Symbol(Symbol.isConcatSpreadable)", "get:length", "has:0", "get:0", "has:1", "has:2", "get:2"]);
			check("unshift", p => p.unshift(0), 4, ["get:unshift", "get:length", "has:2", "get:2", "has:1", "has:0", "get:0"]);
			check("shift", p => p.shift(), 1, ["get:shift", "get:length", "get:0", "has:1", "has:2", "get:2"]);
			check("splice", p => p.splice(1, 1, 7), [null], ["get:splice", "get:length", "get:constructor", "has:1"]);
			return true;
		})()`
		v, err := wrappedVM.RunString(expr)
		if err != nil || !v.ToBoolean() {
			t.Fatalf("proxy trap order check failed: val=%v err=%v", v, err)
		}
	})

	t.Run("mutating length getter never triggers TOCTOU and fails fast on oversized", func(t *testing.T) {
		wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)

		// 1. Getter returning 5 on first read, 50000000 on second read: must only read length once.
		methods := []string{
			`Array.prototype.map.call(obj, x => x)`,
			`Array.prototype.filter.call(obj, () => true)`,
			`Array.prototype.forEach.call(obj, () => {})`,
			`Array.prototype.reduce.call(obj, (a) => a, 0)`,
			`Array.prototype.reduceRight.call(obj, (a) => a, 0)`,
			`Array.prototype.slice.call(obj)`,
			`Array.prototype.splice.call(obj, 0, 1)`,
			`Array.prototype.concat.call(obj)`,
			`Array.prototype.indexOf.call(obj, 1)`,
			`Array.prototype.lastIndexOf.call(obj, 1)`,
			`Array.prototype.includes.call(obj, 1)`,
			`Array.prototype.some.call(obj, () => false)`,
			`Array.prototype.every.call(obj, () => true)`,
			`Array.prototype.copyWithin.call(obj, 0, 1)`,
			`Array.prototype.reverse.call(obj)`,
			`Array.prototype.fill.call(obj, 0)`,
			`Array.prototype.unshift.call(obj, 1)`,
			`Array.prototype.shift.call(obj)`,
		}
		for _, callExpr := range methods {
			code := fmt.Sprintf(`(() => {
				let reads = 0;
				const obj = {
					0: 1, 1: 2, 2: 3, 3: 4, 4: 5,
					[Symbol.isConcatSpreadable]: true,
					get length() {
						reads++;
						return reads === 1 ? 5 : 50000000;
					},
					set length(v) {},
				};
				%s;
				return reads;
			})()`, callExpr)
			v, err := wrappedVM.RunString(code)
			if err != nil {
				t.Fatalf("unexpected error for %s: %v", callExpr, err)
			}
			if v.ToInteger() != 1 {
				t.Fatalf("expected length getter to be read once for %s, got %d", callExpr, v.ToInteger())
			}
		}

		// 2. Getter returning 50000000 on first read: must fail fast with RangeError.
		for _, callExpr := range methods {
			code := fmt.Sprintf(`(() => {
				const obj = {
					[Symbol.isConcatSpreadable]: true,
					get length() { return 50000000; },
					set length(v) {},
				};
				%s;
			})()`, callExpr)
			start := time.Now()
			_, err := wrappedVM.RunString(code)
			elapsed := time.Since(start)
			if err == nil || !strings.Contains(err.Error(), "RangeError") {
				t.Fatalf("expected RangeError for oversized getter on %s, got: %v", callExpr, err)
			}
			if elapsed > 1*time.Second {
				t.Fatalf("expected fast RangeError on %s, took %v", callExpr, elapsed)
			}
		}
	})

	t.Run("Symbol.species and sparse holes parity on fast and fallback paths", func(t *testing.T) {
		wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
		rawVM := goja.New()

		for _, size := range []int{5, 4096, 4097, 4200} {
			expr := fmt.Sprintf(`(() => {
				class Custom extends Array {}
				class Sub extends Array {
					static get [Symbol.species]() { return Custom; }
				}
				const a = new Sub(%d);
				a[0] = 1;
				a[2] = 3;
				a[%d] = 9;
				const mapped = a.map(x => x * 10);
				const filtered = a.filter(x => x > 1);
				const sliced = a.slice(0, 4);
				const concatted = a.concat([100]);
				const copy = a.slice();
				const spliced = copy.splice(0, 3, 7);
				return JSON.stringify([
					mapped instanceof Custom, mapped.length, mapped[0], (1 in mapped), mapped[2], mapped[%d],
					filtered instanceof Custom, filtered.length, filtered[0], filtered[1],
					sliced instanceof Custom, sliced.length, sliced[0], (1 in sliced), sliced[2], (3 in sliced),
					concatted instanceof Custom, concatted.length, concatted[0], (1 in concatted), concatted[%d],
					spliced instanceof Custom, spliced.length, spliced[0], (1 in spliced), spliced[2],
					copy.length, copy[0],
				]);
			})()`, size, size-1, size-1, size)
			assertParityString(t, wrappedVM, rawVM, fmt.Sprintf("size_%d", size), expr)
		}
	})

	t.Run("small maxBytes cap rejects 17-element native arrays with exact builtin name", func(t *testing.T) {
		tightVM, _ := newAllocLimitedVM(t, 256) // maxElems = 16

		cases := []struct {
			name        string
			code        string
			wantBuiltin string
		}{
			{name: "map", code: `new Array(17).fill(1, 0, 16); Array(17).map(x => x)`, wantBuiltin: "Array.prototype.map"},
			{name: "filter", code: `Array(17).filter(() => true)`, wantBuiltin: "Array.prototype.filter"},
			{name: "slice", code: `Array(17).slice()`, wantBuiltin: "Array.prototype.slice"},
			{name: "splice", code: `Array(17).splice(0, 17)`, wantBuiltin: "Array.prototype.splice"},
			{name: "splice_grow", code: `Array(16).splice(0, 0, 1)`, wantBuiltin: "Array.prototype.splice"},
			{name: "concat_self", code: `Array(17).concat()`, wantBuiltin: "Array.prototype.concat"},
			{name: "concat_sum", code: `Array(10).concat(Array(7))`, wantBuiltin: "Array.prototype.concat"},
			{name: "unshift_len", code: `Array(17).unshift()`, wantBuiltin: "Array.prototype.unshift"},
			{name: "unshift_grow", code: `Array(15).unshift(1, 2)`, wantBuiltin: "Array.prototype.unshift"},
			{name: "shift", code: `Array(17).shift()`, wantBuiltin: "Array.prototype.shift"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := tightVM.RunString(tc.code)
				if err == nil {
					t.Fatalf("expected RangeError for %s", tc.name)
				}
				if !strings.Contains(err.Error(), "RangeError") || !strings.Contains(err.Error(), tc.wantBuiltin) {
					t.Fatalf("expected RangeError mentioning %q for %s, got: %v", tc.wantBuiltin, tc.name, err)
				}
			})
		}

		// Subrange slice on larger native array and array-like still works via guarded fallback.
		got, err := tightVM.RunString(`(() => {
			const a = new Array(100);
			a[90] = "x";
			const s1 = a.slice(90, 95);
			const s2 = Array.prototype.slice.call({ length: 100, 90: "x" }, 90, 95);
			return JSON.stringify([s1.length, s1[0], s2.length, s2[0]]);
		})()`)
		if err != nil {
			t.Fatalf("expected subrange slice to succeed under small cap, got: %v", err)
		}
		if got.String() != `[5,"x",5,"x"]` {
			t.Fatalf("unexpected subrange slice result: %s", got.String())
		}
	})

	t.Run("pre-expired budget aborts bounded and unbounded native arrays", func(t *testing.T) {
		expiredOps := []struct {
			name string
			op   string
		}{
			{name: "map", op: `arr.map(x => x)`},
			{name: "filter", op: `arr.filter(() => true)`},
			{name: "forEach", op: `arr.forEach(() => {})`},
			{name: "reduce", op: `arr.reduce((a, b) => a + b, 0)`},
			{name: "reduceRight", op: `arr.reduceRight((a, b) => a + b, 0)`},
			{name: "slice", op: `arr.slice()`},
			{name: "splice", op: `arr.splice(0, 1)`},
			{name: "concat", op: `arr.concat([1])`},
			{name: "indexOf", op: `arr.indexOf(999)`},
			{name: "lastIndexOf", op: `arr.lastIndexOf(999)`},
			{name: "includes", op: `arr.includes(999)`},
			{name: "some", op: `arr.some(() => false)`},
			{name: "every", op: `arr.every(() => true)`},
			{name: "copyWithin", op: `arr.copyWithin(0, 1)`},
			{name: "reverse", op: `arr.reverse()`},
			{name: "fill", op: `arr.fill(0)`},
			{name: "unshift", op: `arr.unshift(1)`},
			{name: "shift", op: `arr.shift()`},
		}

		for _, size := range []int{10, 5000} {
			for _, tc := range expiredOps {
				t.Run(fmt.Sprintf("len_%d/%s", size, tc.name), func(t *testing.T) {
					vm, budget := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
					if _, err := vm.RunString(fmt.Sprintf(`var arr = new Array(%d); arr[0] = 1;`, size)); err != nil {
						t.Fatalf("setup failed: %v", err)
					}
					budget.markExpired()
					_, err := vm.RunString(tc.op)
					if err == nil || !strings.Contains(err.Error(), "timeout") {
						t.Fatalf("expected timeout error for len=%d %s, got: %v", size, tc.name, err)
					}
				})
			}
		}
	})

	t.Run("no double argument coercion on fast or fallback paths", func(t *testing.T) {
		wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
		rawVM := goja.New()

		for _, size := range []int{10, 4100} {
			expr := fmt.Sprintf(`(() => {
				const counts = [];
				const mk = (v) => {
					const state = { n: 0 };
					counts.push(state);
					return { valueOf() { state.n++; return v; } };
				};
				const base = new Array(%d);
				base[1] = "a";
				base[2] = "b";
				base.slice(mk(1), mk(3));
				base.slice().splice(mk(1), mk(1), "z");
				base.slice().fill("x", mk(0), mk(2));
				base.slice().copyWithin(mk(0), mk(1), mk(3));
				base.indexOf("b", mk(1));
				base.lastIndexOf("b", mk(3));
				base.includes("b", mk(1));
				return JSON.stringify(counts.map(c => c.n));
			})()`, size)
			assertParityString(t, wrappedVM, rawVM, fmt.Sprintf("coercion_%d", size), expr)
		}
	})

	t.Run("concat Symbol.isConcatSpreadable and non-array object parity", func(t *testing.T) {
		wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
		rawVM := goja.New()

		expr := `(() => {
			const noSpread = [1, 2];
			noSpread[Symbol.isConcatSpreadable] = false;
			const spreadObj = { 0: "x", 1: "y", length: 2, [Symbol.isConcatSpreadable]: true };
			const plainObj = { a: 1 };
			return JSON.stringify([
				[0].concat(noSpread),
				noSpread.concat([3]),
				[0].concat(spreadObj, plainObj, 42, "hi", null, undefined),
			]);
		})()`
		assertParityString(t, wrappedVM, rawVM, "concat spreadable", expr)
	})

	t.Run("typedDynamicArray parity on fast path", func(t *testing.T) {
		wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
		rawVM := goja.New()

		hits := make([]grepManyHit, 20)
		for i := range hits {
			hits[i] = grepManyHit{
				File: fmt.Sprintf("pkg/file_%02d.go", i),
				Line: i + 1,
				Text: "func demo() {}",
			}
		}
		props := map[string]any{"truncated": false}
		if err := wrappedVM.Set("hits", toJSArrayWithProps(wrappedVM, hits, props)); err != nil {
			t.Fatalf("set wrapped hits: %v", err)
		}
		if err := rawVM.Set("hits", toJSArrayWithProps(rawVM, hits, props)); err != nil {
			t.Fatalf("set raw hits: %v", err)
		}

		expr := `JSON.stringify({
			filtered: hits.filter(h => h.line % 5 === 0).map(h => h.file + ":" + h.line),
			sum: hits.reduce((acc, h) => acc + h.line, 0),
			sliced: hits.slice(2, 5).map(h => h.line),
			hasLine10: hits.some(h => h.line === 10),
			allPositive: hits.every(h => h.line > 0),
			concatted: hits.slice(0, 2).concat([{ file: "extra.go", line: 99, text: "" }]).map(h => h.line),
		})`
		assertParityString(t, wrappedVM, rawVM, "typedDynamicArray", expr)
	})
}

func BenchmarkProbe_ArrayProtoHardenedVsRaw(b *testing.B) {
	setupPlain := func(hardened bool) *goja.Runtime {
		vm := goja.New()
		if hardened {
			budget := newVMRegExpBudget()
			installBuiltinAllocLimits(vm, defaultMaxJSAllocBytes, budget)
		}
		if _, err := vm.RunString(`
			const arr = new Array(500);
			for (let i = 0; i < 500; i++) arr[i] = i;
		`); err != nil {
			b.Fatal(err)
		}
		return vm
	}

	setupGrepHits := func(hardened bool) *goja.Runtime {
		vm := goja.New()
		if hardened {
			budget := newVMRegExpBudget()
			installBuiltinAllocLimits(vm, defaultMaxJSAllocBytes, budget)
		}
		items := make([]grepManyHit, 500)
		for i := range items {
			items[i] = grepManyHit{
				File: fmt.Sprintf("pkg/mod/file_%03d.go", i),
				Line: i + 1,
				Text: "func example() error { return nil }",
			}
		}
		if err := vm.Set("hits", toJSArrayWithProps(vm, items, map[string]any{"truncated": false})); err != nil {
			b.Fatal(err)
		}
		return vm
	}

	cases := []struct {
		name      string
		setupHits bool
		code      string
	}{
		{name: "map_500", code: `arr.map(x => x * 2 + 1).length`},
		{name: "filter_500", code: `arr.filter(x => (x & 1) === 0).length`},
		{name: "forEach_500", code: `(() => { let s = 0; arr.forEach(x => { s += x; }); return s; })()`},
		{name: "reduce_500", code: `arr.reduce((a, x) => a + x, 0)`},
		{name: "slice_500", code: `arr.slice(10, 490).length`},
		{name: "grepManyHit_filter_map_500", setupHits: true, code: `hits.filter(h => (h.line & 1) === 0).map(h => h.file + ":" + h.line).length`},
	}

	for _, tc := range cases {
		prog := goja.MustCompile(tc.name+".js", tc.code, false)
		for _, mode := range []struct {
			name     string
			hardened bool
		}{
			{name: "Raw", hardened: false},
			{name: "Hardened", hardened: true},
		} {
			b.Run(tc.name+"/"+mode.name, func(b *testing.B) {
				var vm *goja.Runtime
				if tc.setupHits {
					vm = setupGrepHits(mode.hardened)
				} else {
					vm = setupPlain(mode.hardened)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if _, err := vm.RunProgram(prog); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}


func TestGojaLimits_ConcatGetterTOCTOU(t *testing.T) {
	t.Run("element getter mutating later arg length fails fast with RangeError", func(t *testing.T) {
		wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
		start := time.Now()
		_, err := wrappedVM.RunString(`(() => {
			const a = [1];
			const b = [];
			Object.defineProperty(a, 0, {
				enumerable: true,
				get() {
					b.length = 50000000;
					return 1;
				},
			});
			return a.concat(b);
		})()`)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("concat getter TOCTOU took too long: %v", elapsed)
		}
		if err == nil || !strings.Contains(err.Error(), "RangeError") {
			t.Fatalf("expected RangeError for concat getter TOCTOU, got: %v", err)
		}
	})

	t.Run("Symbol.isConcatSpreadable getter read once and cannot bypass limit", func(t *testing.T) {
		wrappedVM, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)
		v, err := wrappedVM.RunString(`(() => {
			let reads = 0;
			const a = [1, 2];
			Object.defineProperty(a, Symbol.isConcatSpreadable, {
				get() {
					reads++;
					if (reads > 1) {
						a.length = 50000000;
						return true;
					}
					return undefined;
				},
			});
			const out = a.concat([3]);
			return JSON.stringify({ reads, len: out.length });
		})()`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got, want := v.String(), `{"reads":1,"len":3}`; got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	})
}

func TestGojaLimits_PlainArrayFastPathsAndSecurity(t *testing.T) {
	tmp := t.TempDir()

	t.Run("correctness", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code: `
				function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }
				const dense = [1, 2, 3, 4];
				assert(JSON.stringify(Array.from(dense)) === "[1,2,3,4]", "Array.from dense");
				const sparse = [1, , 3];
				const fromSparse = Array.from(sparse);
				assert(fromSparse.length === 3 && fromSparse[0] === 1 && fromSparse[1] === undefined && fromSparse[2] === 3 && (1 in fromSparse), "Array.from sparse hole");
				assert(Array.from([]).length === 0, "Array.from empty");

				const s = new Set(["a", "b", "a"]);
				assert(s.size === 2 && s.has("a") && s.has("b"), "Set dense");
				const o1 = {}, o2 = {};
				const ws = new WeakSet([o1]);
				assert(ws.has(o1) && !ws.has(o2), "WeakSet");
				const m = new Map([["k1", 1], ["k2", 2]]);
				assert(m.size === 2 && m.get("k1") === 1, "Map dense");
				const wm = new WeakMap([[o1, 42]]);
				assert(wm.get(o1) === 42, "WeakMap");

				const sym = Symbol("k");
				const keyObj = { [Symbol.toPrimitive]() { return "primKey"; } };
				const obj = Object.fromEntries([["a", 1], [sym, 2], [keyObj, 3]]);
				assert(obj.a === 1 && obj[sym] === 2 && obj.primKey === 3, "Object.fromEntries");

				class MySet extends Set {}
				const ms = new MySet([1, 2]);
				assert(ms instanceof MySet && ms.size === 2, "Set subclass");

				const p1 = Promise.all([1, 2]);
				const p2 = Promise.allSettled([1]);
				const p3 = Promise.race([1]);
				const p4 = Promise.any([1]);
				assert(typeof p1.then === "function" && typeof p2.then === "function" && typeof p3.then === "function" && typeof p4.then === "function", "Promise combinators");
				return true;
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
	})

	t.Run("security_fallbacks", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 2000,
			Code: `
				function assertRangeError(fn, msg) {
					let err = null;
					try { fn(); } catch (e) { err = e; }
					if (!(err instanceof RangeError)) throw new Error("expected RangeError for " + msg + ", got: " + err);
				}
				// Self-mutating getter growing array length past maxElems during Array.from
				const grow = [1];
				Object.defineProperty(grow, 0, { get() { grow.length = 10000000; return 1; }, enumerable: true });
				assertRangeError(() => Array.from(grow), "Array.from self-growing");

				// Overridden Symbol.iterator is still honored
				const custom = [1, 2];
				Object.defineProperty(custom, Symbol.iterator, {
					value() {
						let i = 0;
						return { next() { return i++ < 2 ? { value: i * 10, done: false } : { done: true }; } };
					}
				});
				if (JSON.stringify(Array.from(custom)) !== "[10,20]") throw new Error("custom iterator ignored");

				// Proxy-wrapped array does not bypass limits
				const p = new Proxy([1, 2, 3], {});
				if (JSON.stringify(Array.from(p)) !== "[1,2,3]") throw new Error("proxy Array.from wrong");
				return true;
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}

		// Overridden Set.prototype.add pushing to source array must still hit RangeError via wrapBoundedIteratorObject.
		vm, _ := newAllocLimitedVM(t, 64*1024)
		v, err := vm.RunString(`(
			function() {
				const origAdd = Set.prototype.add;
				try {
					const src = [1];
					Set.prototype.add = function(v) { src.push(v); return origAdd.call(this, v); };
					new Set(src);
					return "no_error";
				} catch (e) {
					return e && e.name ? e.name : String(e);
				} finally {
					Set.prototype.add = origAdd;
				}
			}
		)()`);
		if err != nil || v.String() != "RangeError" {
			t.Fatalf("expected RangeError for self-growing Set.add, got v=%v err=%v", v, err)
		}
	})
}

func TestGojaLimits_ProxyTrackingAndObjectIntegrityAndReviver(t *testing.T) {
	tmp := t.TempDir()

	t.Run("object_integrity_and_defineProperties_oversized", func(t *testing.T) {
		cases := []struct {
			name string
			code string
		}{
			{"freeze_boxed_string", `Object.freeze(new String("a".repeat(2000000)))`},
			{"seal_boxed_string", `Object.seal(new String("a".repeat(2000000)))`},
			{"isFrozen_boxed_string", `Object.isFrozen(new String("a".repeat(2000000)))`},
			{"isSealed_boxed_string", `Object.isSealed(new String("a".repeat(2000000)))`},
			{"defineProperties_array", `const a = new Array(200000).fill({ value: 1 }); Object.defineProperties({}, a);`},
			{"create_array", `const a = new Array(200000).fill({ value: 1 }); Object.create(null, a);`},
			{"defineProperties_boxed_string", `Object.defineProperties({}, new String("a".repeat(300000)));`},
			{"create_boxed_string", `Object.create(null, new String("a".repeat(300000)));`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, TimeoutMs: 1000, Code: tc.code})
				if !strings.Contains(res.Error, "RangeError") {
					t.Fatalf("%s: expected RangeError, got res=%#v err=%q", tc.name, res.Result, res.Error)
				}
			})
		}
	})

	t.Run("object_integrity_primitives_and_small", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 1000,
			Code: `
				function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }
				assert(Object.freeze(42) === 42, "freeze primitive");
				assert(Object.seal("hi") === "hi", "seal primitive");
				assert(Object.isFrozen(null) === true, "isFrozen null");
				assert(Object.isSealed(undefined) === true, "isSealed undefined");
				const o = Object.create(null, { a: { value: 1, enumerable: true, writable: false, configurable: false } });
				assert(Object.getPrototypeOf(o) === null && o.a === 1, "Object.create(null, props)");
				assert(Object.isFrozen(Object.freeze({ x: 1 })) === true, "freeze small");
				assert(Object.isSealed(Object.seal({ x: 1 })) === true, "seal small");
				// Prototype-mutated TypedArray must still be rejected in O(1) via ExportType
				const ta = new Uint8Array(1200000);
				Object.setPrototypeOf(ta, Object.prototype);
				let threw = false;
				try { Object.keys(ta); } catch (e) { threw = e instanceof RangeError; }
				assert(threw, "prototype-mutated Uint8Array O(1) RangeError");
				return true;
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
	})

	t.Run("proxy_target_precheck_all_wrappers", func(t *testing.T) {
		wrappers := []struct {
			name string
			call string
		}{
			{"Object.keys", `Object.keys(p)`},
			{"Object.values", `Object.values(p)`},
			{"Object.entries", `Object.entries(p)`},
			{"Object.getOwnPropertyNames", `Object.getOwnPropertyNames(p)`},
			{"Object.getOwnPropertyDescriptors", `Object.getOwnPropertyDescriptors(p)`},
			{"Object.assign", `Object.assign({}, p)`},
			{"Object.freeze", `Object.freeze(p)`},
			{"Object.seal", `Object.seal(p)`},
			{"Object.isFrozen", `Object.isFrozen(p)`},
			{"Object.isSealed", `Object.isSealed(p)`},
			{"Object.defineProperties", `Object.defineProperties({}, p)`},
			{"Object.create", `Object.create(null, p)`},
			{"Reflect.ownKeys", `Reflect.ownKeys(p)`},
		}
		for _, tc := range wrappers {
			t.Run(tc.name, func(t *testing.T) {
				code := fmt.Sprintf(`const p = new Proxy(new Uint8Array(2000000), {}); %s;`, tc.call)
				res := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, TimeoutMs: 500, Code: code})
				if !strings.Contains(res.Error, "RangeError") {
					t.Fatalf("%s: expected RangeError, got res=%#v err=%q", tc.name, res.Result, res.Error)
				}
			})
		}

		// Nested Proxy, Proxy.revocable, boxed String, deep >64 chain, custom ownKeys trap, and Proxy() without new.
		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 1000,
			Code: `
				function assert(c, m) { if (!c) throw new Error("assert failed: " + m); }
				function assertErr(fn, name, msg) {
					let got = "";
					try { fn(); } catch (e) { got = e && e.name ? e.name : String(e); }
					assert(got === name, msg + ": expected " + name + ", got " + got);
				}
				const nested = new Proxy(new Proxy(new Uint8Array(2000000), {}), {});
				assertErr(() => Object.keys(nested), "RangeError", "nested proxy");

				const rev = Proxy.revocable(new Uint8Array(2000000), {});
				assertErr(() => Object.keys(rev.proxy), "RangeError", "revocable before revoke");
				rev.revoke();
				assertErr(() => Object.keys(rev.proxy), "TypeError", "revocable after revoke");

				const strP = new Proxy(new String("a".repeat(2000000)), {});
				assertErr(() => Object.keys(strP), "RangeError", "boxed String proxy");

				let deep = new Uint8Array(4);
				for (let i = 0; i < 66; i++) deep = new Proxy(deep, {});
				assertErr(() => Object.keys(deep), "RangeError", "deep proxy chain >64");

				const customTrapSmall = new Proxy(new Uint8Array(4), { ownKeys() { return []; } });
				assert(Object.keys(customTrapSmall).length === 0, "small custom ownKeys trap allowed");
				const customTrapLarge = new Proxy(new Uint8Array(2000000), { ownKeys() { return []; } });
				assertErr(() => Object.keys(customTrapLarge), "RangeError", "oversized custom ownKeys trap blocked");

				assertErr(() => Proxy({}, {}), "TypeError", "Proxy without new");
				return true;
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error in proxy edge cases: %s", res.Error)
		}
	})

	t.Run("json_parse_reviver_injection_blocked", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			inject string
		}{
			{"uint8array", `new Uint8Array(2000000)`},
			{"boxed_string", `new String("a".repeat(2000000))`},
			{"proxied_uint8array", `new Proxy(new Uint8Array(2000000), {})`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				code := fmt.Sprintf(`
					JSON.parse('{"a":1,"b":2}', function(k, v) {
						if (k === "a") this.b = %s;
						return v;
					});
				`, tc.inject)
				res := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, TimeoutMs: 500, Code: code})
				if !strings.Contains(res.Error, "RangeError") {
					t.Fatalf("%s: expected RangeError, got res=%#v err=%q", tc.name, res.Result, res.Error)
				}
			})
		}

		res := runCodeExec(ExecRequest{
			Cwd:       tmp,
			ReadOnly:  true,
			TimeoutMs: 1000,
			Code: `
				const out = JSON.parse('{"a":1,"b":2}', function(k, v) {
					if (k === "a") this.b = new Uint8Array(4);
					return v;
				});
				return out.b.length;
			`,
		})
		if res.Error != "" || res.Result != int64(4) {
			t.Fatalf("small reviver mutation failed: res=%#v err=%q", res.Result, res.Error)
		}
	})
}

func BenchmarkHardenedArrayFrom(b *testing.B) {
	vm := goja.New()
	budget := newVMRegExpBudget()
	budget.maxAllocBytes = defaultMaxJSAllocBytes
	installBuiltinAllocLimits(vm, defaultMaxJSAllocBytes, budget)
	prog := goja.MustCompile("bench", `const src = Array.from({ length: 1000 }, (_, i) => i); function run() { return Array.from(src).length; } run();`, false)
	if _, err := vm.RunProgram(prog); err != nil {
		b.Fatal(err)
	}
	runFn, _ := goja.AssertFunction(vm.Get("run"))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := runFn(goja.Undefined()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHardenedSetFromArray(b *testing.B) {
	vm := goja.New()
	budget := newVMRegExpBudget()
	budget.maxAllocBytes = defaultMaxJSAllocBytes
	installBuiltinAllocLimits(vm, defaultMaxJSAllocBytes, budget)
	prog := goja.MustCompile("bench", `const src = Array.from({ length: 1000 }, (_, i) => "k" + i); function run() { return new Set(src).size; } run();`, false)
	if _, err := vm.RunProgram(prog); err != nil {
		b.Fatal(err)
	}
	runFn, _ := goja.AssertFunction(vm.Get("run"))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := runFn(goja.Undefined()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHardenedObjectAssignAndKeys(b *testing.B) {
	vm := goja.New()
	budget := newVMRegExpBudget()
	budget.maxAllocBytes = defaultMaxJSAllocBytes
	installBuiltinAllocLimits(vm, defaultMaxJSAllocBytes, budget)
	prog := goja.MustCompile("bench", `
		const objs = Array.from({ length: 500 }, (_, i) => ({ a: i, b: i+1, c: i+2, d: i+3, e: i+4, f: i+5, g: i+6, h: i+7 }));
		function runAssign() { let n = 0; for (let i = 0; i < objs.length; i++) { n += Object.assign({}, objs[i]).a; } return n; }
		function runKeys() { let n = 0; for (let i = 0; i < objs.length; i++) { n += Object.keys(objs[i]).length; } return n; }
		runAssign(); runKeys();
	`, false)
	if _, err := vm.RunProgram(prog); err != nil {
		b.Fatal(err)
	}
	runAssign, _ := goja.AssertFunction(vm.Get("runAssign"))
	runKeys, _ := goja.AssertFunction(vm.Get("runKeys"))
	b.Run("assign", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := runAssign(goja.Undefined()); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("keys", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := runKeys(goja.Undefined()); err != nil {
				b.Fatal(err)
			}
		}
	})
}
