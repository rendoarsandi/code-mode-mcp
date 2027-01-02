package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dop251/goja"
)

func TestTypedArrayProtoDeadlineCancellation_ReadAndExec(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	cases := []struct {
		name string
		code string
	}{
		{
			name: "control_while_true",
			code: `while (true) {}`,
		},
		{
			name: "vectorA_sort_8MiB_unsorted",
			code: `const a = new Uint8Array(8 * 1024 * 1024); for (let i = 0; i < 256; i++) a[i] = 255 - i; for (let n = 256; n < a.length; n *= 2) a.copyWithin(n, 0, n); a.sort();`,
		},
		{
			name: "vectorB_filter_Boolean_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.fill(1); a.filter(Boolean);`,
		},
		{
			name: "toSorted_8MiB_unsorted",
			code: `const a = new Uint8Array(8 * 1024 * 1024); for (let i = 0; i < 256; i++) a[i] = 255 - i; for (let n = 256; n < a.length; n *= 2) a.copyWithin(n, 0, n); a.toSorted();`,
		},
		{
			name: "sort_custom_comparator_8MiB",
			code: `const a = new Uint8Array(8 * 1024 * 1024); for (let i = 0; i < 256; i++) a[i] = 255 - i; for (let n = 256; n < a.length; n *= 2) a.copyWithin(n, 0, n); a.sort((x, y) => x - y);`,
		},
		{
			name: "forEach_Boolean_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.forEach(Boolean);`,
		},
		{
			name: "map_Number_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.map(Number);`,
		},
		{
			name: "find_Boolean_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.find(Boolean);`,
		},
		{
			name: "findIndex_Boolean_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.findIndex(Boolean);`,
		},
		{
			name: "findLast_Boolean_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.findLast(Boolean);`,
		},
		{
			name: "findLastIndex_Boolean_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.findLastIndex(Boolean);`,
		},
		{
			name: "every_Boolean_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.fill(1); a.every(Boolean);`,
		},
		{
			name: "some_Boolean_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.some(Boolean);`,
		},
		{
			name: "reduce_Number_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.reduce(Number);`,
		},
		{
			name: "reduceRight_Number_16MiB",
			code: `const a = new Uint8Array(16 * 1024 * 1024); a.reduceRight(Number);`,
		},
	}

	for _, mode := range []struct {
		name     string
		readOnly bool
	}{
		{name: "code_read", readOnly: true},
		{name: "code_exec", readOnly: false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					start := time.Now()
					res := runCodeExec(ExecRequest{
						Cwd:       tmp,
						ReadOnly:  mode.readOnly,
						TimeoutMs: 150,
						Code:      tc.code,
					})
					elapsed := time.Since(start)
					if res.Error == "" {
						t.Fatalf("expected timeout error for %s (%s), got result=%#v in %v", tc.name, mode.name, res.Result, elapsed)
					}
					if !strings.Contains(res.Error, "timeout") {
						t.Fatalf("expected timeout error for %s (%s), got: %s (elapsed=%v)", tc.name, mode.name, res.Error, elapsed)
					}
					// Allow generous headroom under -race while still guaranteeing we never block for seconds.
					if elapsed > 2*time.Second {
						t.Fatalf("%s (%s) blocked for %v despite 150ms timeout", tc.name, mode.name, elapsed)
					}
				})
			}
		})
	}
}

func TestTypedArrayProtoPreExpiredDeadlineAbortsAllWrappedMethods(t *testing.T) {
	methods := []struct {
		name string
		expr string
	}{
		{name: "sort_default", expr: `ta.sort()`},
		{name: "sort_custom", expr: `ta.sort((x, y) => x - y)`},
		{name: "toSorted_default", expr: `ta.toSorted()`},
		{name: "forEach", expr: `ta.forEach(Boolean)`},
		{name: "map", expr: `ta.map(Number)`},
		{name: "filter", expr: `ta.filter(Boolean)`},
		{name: "find", expr: `ta.find(Boolean)`},
		{name: "findIndex", expr: `ta.findIndex(Boolean)`},
		{name: "findLast", expr: `ta.findLast(Boolean)`},
		{name: "findLastIndex", expr: `ta.findLastIndex(Boolean)`},
		{name: "every", expr: `ta.every(Boolean)`},
		{name: "some", expr: `ta.some(Boolean)`},
		{name: "reduce", expr: `ta.reduce(Number)`},
		{name: "reduceRight", expr: `ta.reduceRight(Number)`},
		{name: "indexOf", expr: `ta.indexOf(255)`},
		{name: "lastIndexOf", expr: `ta.lastIndexOf(255)`},
		{name: "includes", expr: `ta.includes(255)`},
		{name: "fill", expr: `ta.fill(7)`},
		{name: "reverse", expr: `ta.reverse()`},
		{name: "toReversed", expr: `ta.toReversed()`},
		{name: "copyWithin", expr: `ta.copyWithin(1, 0, 8192)`},
		{name: "set_typedarray", expr: `ta.set(src)`},
		{name: "set_arraylike", expr: `ta.set({ length: 8192 })`},
		{name: "slice", expr: `ta.slice()`},
		{name: "with", expr: `ta.with(0, 1)`},
	}

	for _, tc := range methods {
		t.Run(tc.name, func(t *testing.T) {
			vm := goja.New()
			budget := newVMRegExpBudget()
			budget.maxAllocBytes = defaultMaxJSAllocBytes
			installBuiltinAllocLimits(vm, defaultMaxJSAllocBytes, budget)

			if _, err := vm.RunString(`const ta = new Uint8Array(8192); const src = new Uint8Array(8192);`); err != nil {
				t.Fatalf("setup failed: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			budget.set(ctx, "execution timeout")
			defer budget.clear()
			// Wait briefly for the expired atomic flag to be observed.
			deadline := time.Now().Add(time.Second)
			for !budget.expired.Load() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}

			_, err := vm.RunString(tc.expr)
			if err == nil {
				t.Fatalf("expected timeout error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "timeout") {
				t.Fatalf("expected timeout error for %s, got: %v", tc.name, err)
			}
		})
	}
}

func TestTypedArrayProtoAllocLimitsEnforced(t *testing.T) {
	const limit int64 = 1024

	// Pre-create a 2048-byte Uint8Array BEFORE installing the 1024-byte limit to test
	// toSorted, toReversed, with, slice, map, filter directly against maxBytes,
	// plus test Symbol.species widening (Uint8Array -> Float64Array) on a legal 256-byte input.
	t.Run("oversized_receiver_allocating_methods", func(t *testing.T) {
		cases := []struct {
			name        string
			expr        string
			wantBuiltin string
		}{
			{name: "toSorted", expr: `big.toSorted()`, wantBuiltin: "TypedArray.prototype.toSorted"},
			{name: "toReversed", expr: `big.toReversed()`, wantBuiltin: "TypedArray.prototype.toReversed"},
			{name: "with", expr: `big.with(0, 1)`, wantBuiltin: "TypedArray.prototype.with"},
			{name: "slice", expr: `big.slice()`, wantBuiltin: "TypedArray.prototype.slice"},
			{name: "map", expr: `big.map(x => x)`, wantBuiltin: "TypedArray.prototype.map"},
			{name: "filter", expr: `big.filter(() => true)`, wantBuiltin: "TypedArray.prototype.filter"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				vm := goja.New()
				if _, err := vm.RunString(`const big = new Uint8Array(2048);`); err != nil {
					t.Fatalf("setup failed: %v", err)
				}
				budget := newVMRegExpBudget()
				budget.maxAllocBytes = limit
				installBuiltinAllocLimits(vm, limit, budget)

				_, err := vm.RunString(tc.expr)
				if err == nil {
					t.Fatalf("expected RangeError for %s, got nil", tc.name)
				}
				if !strings.Contains(err.Error(), "RangeError") || !strings.Contains(err.Error(), tc.wantBuiltin) {
					t.Fatalf("expected RangeError mentioning %s, got: %v", tc.wantBuiltin, err)
				}
			})
		}
	})

	t.Run("species_widening_enforces_maxBytes", func(t *testing.T) {
		vm, _ := newAllocLimitedVM(t, limit)
		// 256 bytes of Uint8Array is legal (<= 1024), but widening via Float64Array species requires 256*8 = 2048 > 1024.
		setup := `
			const a = new Uint8Array(256);
			a.fill(1);
			Object.defineProperty(a, "constructor", { value: { [Symbol.species]: Float64Array } });
		`
		if _, err := vm.RunString(setup); err != nil {
			t.Fatalf("setup failed: %v", err)
		}
		for _, tc := range []struct {
			name        string
			expr        string
			wantBuiltin string
		}{
			{name: "slice_species", expr: `a.slice()`, wantBuiltin: "TypedArray.prototype.slice"},
			{name: "map_species", expr: `a.map(x => x)`, wantBuiltin: "TypedArray.prototype.map"},
			{name: "filter_species", expr: `a.filter(Boolean)`, wantBuiltin: "TypedArray.prototype.filter"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := vm.RunString(tc.expr)
				if err == nil {
					t.Fatalf("expected RangeError for %s, got nil", tc.name)
				}
				if !strings.Contains(err.Error(), "RangeError") || !strings.Contains(err.Error(), tc.wantBuiltin) {
					t.Fatalf("expected RangeError mentioning %s, got: %v", tc.wantBuiltin, err)
				}
			})
		}
	})
}

func TestTypedArrayProtoNonTypedArrayReceiversThrowTypeError(t *testing.T) {
	vm, _ := newAllocLimitedVM(t, defaultMaxJSAllocBytes)

	methods := []struct {
		name string
		args string
	}{
		{"sort", ""},
		{"toSorted", ""},
		{"forEach", "() => {}"},
		{"map", "x => x"},
		{"filter", "() => true"},
		{"find", "() => true"},
		{"findIndex", "() => true"},
		{"findLast", "() => true"},
		{"findLastIndex", "() => true"},
		{"every", "() => true"},
		{"some", "() => true"},
		{"reduce", "(a, b) => a + b, 0"},
		{"reduceRight", "(a, b) => a + b, 0"},
		{"indexOf", "1"},
		{"lastIndexOf", "1"},
		{"includes", "1"},
		{"fill", "1"},
		{"reverse", ""},
		{"toReversed", ""},
		{"copyWithin", "0, 0, 1"},
		{"set", "[1]"},
		{"slice", "0, 1"},
		{"with", "0, 1"},
	}

	receivers := []string{
		"null",
		"undefined",
		"42",
		"'abc'",
		"({ length: 2, 0: 1, 1: 2 })",
		"[1, 2, 3]",
	}

	for _, m := range methods {
		for _, recv := range receivers {
			expr := fmt.Sprintf(`Uint8Array.prototype.%s.call(%s%s)`, m.name, recv, func() string {
				if m.args == "" {
					return ""
				}
				return ", " + m.args
			}())
			_, err := vm.RunString(expr)
			if err == nil {
				t.Fatalf("expected TypeError for %s, got nil", expr)
			}
			if !strings.Contains(err.Error(), "TypeError") {
				t.Fatalf("expected TypeError for %s, got: %v", expr, err)
			}
		}
	}
}

func TestTypedArrayProtoSpecComplianceAllElevenTypes(t *testing.T) {
	tmp := t.TempDir()
	script := `
		function assert(cond, msg) {
			if (!cond) throw new Error("assertion failed: " + msg);
		}
		function eqArr(a, b) {
			if (a.length !== b.length) return false;
			for (let i = 0; i < a.length; i++) {
				if (!Object.is(a[i], b[i])) return false;
			}
			return true;
		}

		// 1. Numeric sort order (not lexicographic!) for integer TypedArrays.
		const numericCtors = [
			Int8Array, Uint8Array, Uint8ClampedArray,
			Int16Array, Uint16Array, Int32Array, Uint32Array,
			Float32Array, Float64Array,
		];
		for (const C of numericCtors) {
			const a = new C([10, 2, 1, 20, 3]);
			const sorted = a.toSorted();
			assert(sorted instanceof C, C.name + " toSorted instanceof");
			assert(eqArr(Array.from(sorted), [1, 2, 3, 10, 20]), C.name + " toSorted numeric order");
			assert(eqArr(Array.from(a), [10, 2, 1, 20, 3]), C.name + " toSorted does not mutate");

			const ret = a.sort();
			assert(ret === a, C.name + " sort returns this");
			assert(eqArr(Array.from(a), [1, 2, 3, 10, 20]), C.name + " sort numeric order");

			a.sort((x, y) => y - x);
			assert(eqArr(Array.from(a), [20, 10, 3, 2, 1]), C.name + " sort custom desc");

			const rev = a.toReversed();
			assert(rev instanceof C && eqArr(Array.from(rev), [1, 2, 3, 10, 20]), C.name + " toReversed");
			a.reverse();
			assert(eqArr(Array.from(a), [1, 2, 3, 10, 20]), C.name + " reverse");

			const w = a.with(-1, 99);
			assert(w instanceof C && w[4] === 99 && a[4] === 20, C.name + " with negative index");

			const flt = a.filter(x => x >= 3);
			assert(flt instanceof C && eqArr(Array.from(flt), [3, 10, 20]), C.name + " filter");

			const mp = a.map(x => x + 1);
			assert(mp instanceof C && eqArr(Array.from(mp), [2, 3, 4, 11, 21]), C.name + " map");

			const sl = a.slice(1, 4);
			assert(sl instanceof C && eqArr(Array.from(sl), [2, 3, 10]), C.name + " slice");

			assert(a.indexOf(10) === 3 && a.indexOf(99) === -1 && a.indexOf("10") === -1, C.name + " indexOf");
			assert(a.lastIndexOf(10) === 3 && a.lastIndexOf(10, 2) === -1, C.name + " lastIndexOf");
			assert(a.includes(3) === true && a.includes(99) === false && a.includes("3") === false, C.name + " includes");
			assert(a.find(x => x > 2) === 3 && a.findIndex(x => x > 2) === 2, C.name + " find/findIndex");
			assert(a.findLast(x => x < 15) === 10 && a.findLastIndex(x => x < 15) === 3, C.name + " findLast/findLastIndex");
			assert(a.every(x => x > 0) === true && a.every(x => x > 1) === false, C.name + " every");
			assert(a.some(x => x === 10) === true && a.some(x => x === 42) === false, C.name + " some");
			assert(a.reduce((acc, x) => acc + x, 0) === 36, C.name + " reduce");
			assert(a.reduceRight((acc, x) => acc - x) === 4, C.name + " reduceRight");

			let sum = 0;
			a.forEach(x => { sum += x; });
			assert(sum === 36, C.name + " forEach");
		}

		// 2. Float64Array & Float32Array: -0 < +0 < finite < Infinity < NaN ordering & includes(NaN).
		for (const FC of [Float32Array, Float64Array]) {
			const f = new FC([NaN, 0, -0, -Infinity, Infinity, -1.5, 2.5, NaN]);
			f.sort();
			assert(f[0] === -Infinity && f[1] === -1.5, FC.name + " float sort neg");
			assert(Object.is(f[2], -0) && Object.is(f[3], +0), FC.name + " float sort -0 before +0");
			assert(f[4] === 2.5 && f[5] === Infinity, FC.name + " float sort pos");
			assert(Number.isNaN(f[6]) && Number.isNaN(f[7]), FC.name + " float sort NaNs last");
			assert(f.includes(NaN) === true, FC.name + " includes(NaN)");
			assert(f.indexOf(NaN) === -1 && f.lastIndexOf(NaN) === -1, FC.name + " indexOf/lastIndexOf(NaN)");
			assert(f.includes(-0) === true && f.indexOf(-0) === 2, FC.name + " -0 equals +0");
		}

		// 3. BigInt64Array & BigUint64Array sorting, scanning, callbacks, and bulk ops.
		for (const BC of [BigInt64Array, BigUint64Array]) {
			const b = new BC([10n, 2n, 1n, 20n, 3n]);
			const bs = b.toSorted();
			assert(bs instanceof BC && eqArr(Array.from(bs), [1n, 2n, 3n, 10n, 20n]), BC.name + " toSorted");
			b.sort();
			assert(eqArr(Array.from(b), [1n, 2n, 3n, 10n, 20n]), BC.name + " sort");
			assert(b.indexOf(10n) === 3 && b.indexOf(10) === -1, BC.name + " indexOf BigInt vs Number");
			assert(b.includes(20n) === true && b.includes(20) === false, BC.name + " includes BigInt vs Number");
			const bf = b.filter(x => x > 2n);
			assert(bf instanceof BC && eqArr(Array.from(bf), [3n, 10n, 20n]), BC.name + " filter");
			const bm = b.map(x => x * 2n);
			assert(bm instanceof BC && eqArr(Array.from(bm), [2n, 4n, 6n, 20n, 40n]), BC.name + " map");
			const bw = b.with(1, 99n);
			assert(bw instanceof BC && bw[1] === 99n && b[1] === 2n, BC.name + " with");
			const br = b.toReversed();
			assert(br instanceof BC && eqArr(Array.from(br), [20n, 10n, 3n, 2n, 1n]), BC.name + " toReversed");
			assert(b.reduce((acc, x) => acc + x, 0n) === 36n, BC.name + " reduce");
		}
		const negBig = new BigInt64Array([5n, -10n, 0n, -1n, 100n]);
		negBig.sort();
		assert(eqArr(Array.from(negBig), [-10n, -1n, 0n, 5n, 100n]), "BigInt64Array signed sort");

		// 4. Subarray (offset > 0) handling for mutating, copying, and sorting methods.
		const full = new Int32Array([100, 30, 10, 20, 200]);
		const sub = full.subarray(1, 4); // [30, 10, 20]
		assert(eqArr(Array.from(sub.toSorted()), [10, 20, 30]), "subarray toSorted");
		assert(eqArr(Array.from(sub.toReversed()), [20, 10, 30]), "subarray toReversed");
		assert(eqArr(Array.from(sub.with(1, 99)), [30, 99, 20]), "subarray with");
		assert(eqArr(Array.from(sub.slice(1)), [10, 20]), "subarray slice");
		assert(eqArr(Array.from(sub.filter(x => x >= 20)), [30, 20]), "subarray filter");
		sub.sort();
		assert(eqArr(Array.from(full), [100, 10, 20, 30, 200]), "subarray sort preserves outer elements");

		// 5. copyWithin and set (overlapping same-buffer same-type, cross-type, array-like).
		const cw = new Uint8Array([1, 2, 3, 4, 5, 6]);
		cw.copyWithin(2, 0, 4);
		assert(eqArr(Array.from(cw), [1, 2, 1, 2, 3, 4]), "copyWithin overlapping forward");
		cw.copyWithin(0, 2, 6);
		assert(eqArr(Array.from(cw), [1, 2, 3, 4, 3, 4]), "copyWithin overlapping backward");

		const sharedBuf = new ArrayBuffer(16);
		const viewA = new Uint8Array(sharedBuf, 0, 6);
		viewA.set([10, 20, 30, 40, 50, 60]);
		const viewB = new Uint8Array(sharedBuf, 2, 6);
		viewB.set(viewA);
		assert(eqArr(Array.from(viewB), [10, 20, 30, 40, 50, 60]), "set overlapping same-buffer same-type");

		const crossSrc = new Int32Array([1, 2, 3]);
		const crossDst = new Uint8Array(5);
		crossDst.set(crossSrc, 1);
		assert(eqArr(Array.from(crossDst), [0, 1, 2, 3, 0]), "set cross-type TypedArray");

		// 6. Uint8ClampedArray fill clamping and single valueOf invocation.
		let valueOfCalls = 0;
		const clamped = new Uint8ClampedArray(5);
		clamped.fill({ valueOf() { valueOfCalls++; return 300; } }, 1, 4);
		assert(valueOfCalls === 1, "fill calls valueOf once");
		assert(eqArr(Array.from(clamped), [0, 255, 255, 255, 0]), "Uint8ClampedArray fill clamps to 255");

		// 7. Symbol.species on slice, map, filter.
		const sp = new Uint8Array([1, 2, 3, 4]);
		Object.defineProperty(sp, "constructor", { value: { [Symbol.species]: Uint16Array } });
		const spSlice = sp.slice(1, 3);
		assert(spSlice instanceof Uint16Array && eqArr(Array.from(spSlice), [2, 3]), "slice Symbol.species");
		const spFilter = sp.filter(x => x % 2 === 0);
		assert(spFilter instanceof Uint16Array && eqArr(Array.from(spFilter), [2, 4]), "filter Symbol.species");
		const spMap = sp.map(x => x * 100);
		assert(spMap instanceof Uint16Array && eqArr(Array.from(spMap), [100, 200, 300, 400]), "map Symbol.species");

		return "ok";
	`

	for _, mode := range []struct {
		name     string
		readOnly bool
	}{
		{name: "code_read", readOnly: true},
		{name: "code_exec", readOnly: false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:       tmp,
				ReadOnly:  mode.readOnly,
				TimeoutMs: 5000,
				Code:      script,
			})
			if res.Error != "" {
				t.Fatalf("spec compliance checks failed (%s): %s", mode.name, res.Error)
			}
			if res.Result != "ok" {
				t.Fatalf("unexpected result (%s): %#v", mode.name, res.Result)
			}
		})
	}
}
