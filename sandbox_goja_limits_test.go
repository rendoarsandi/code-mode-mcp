package main

import (
	"context"
	"math"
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

