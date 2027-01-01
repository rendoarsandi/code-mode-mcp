package main

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/dop251/goja"
	"github.com/dop251/goja/parser"
)

func TestStitchBatch1Security(t *testing.T) {
	t.Run("destructuring_assign_rewritten_and_enforced", func(t *testing.T) {
		cases := []struct {
			name string
			src  string
			want string
		}{
			{"array_default_shift", `let x; ([x = (1n << 200000n)] = []);`, "__h.l("},
			{"object_keyed_default_shift", `let x; ({ a: x = (1n << 200000n) } = {});`, "__h.l("},
			{"object_short_default_shift", `let x; ({ x = (1n << 200000n) } = {});`, "__h.l("},
			{"object_computed_key_shift", `let x; ({ [(1n << 200000n)]: x } = {});`, "__h.l("},
			{"array_default_spread", `let x; ([x = ({ ...big })] = []);`, "__h.cs("},
			{"for_of_default_shift", `let x; for ([x = (1n << 200000n)] of [[]]) {}`, "__h.l("},
			{"for_of_default_spread", `let x; for ([x = ({ ...big })] of [[]]) {}`, "__h.cs("},
			{"nested_member_computed_key", `const o = {}; ([o[1n << 200000n]] = [1]);`, "__h.l("},
			{"nested_array_in_object", `let x; ({ a: [x = (1n << 200000n)] } = { a: [] });`, "__h.l("},
		}
		for _, tc := range cases {
			prog, err := parser.ParseFile(nil, "p.js", tc.src, 0)
			if err != nil {
				t.Fatalf("%s: parse: %v", tc.name, err)
			}
			rw, err := rewriteBigIntAST(tc.src, prog, "__h", maxBigIntBits(defaultMaxJSAllocBytes), false)
			if err != nil {
				t.Fatalf("%s: rewrite: %v", tc.name, err)
			}
			if !strings.Contains(rw, tc.want) {
				t.Fatalf("%s: expected %q in rewritten output, got %q", tc.name, tc.want, rw)
			}
		}

		// Runtime enforcement via full sandbox path.
		tmp := t.TempDir()
		for _, tc := range []struct {
			name string
			code string
		}{
			{"runtime_array_default_bigint", `let x; ([x = (1n << 20000000n)] = []); return x;`},
			{"runtime_obj_default_bigint", `let x; ({ a: x = (1n << 20000000n) } = {}); return x;`},
			{"runtime_computed_key_bigint", `let x; ({ [(1n << 20000000n)]: x } = {}); return x;`},
			{"runtime_for_of_default_bigint", `let x; for ([x = (1n << 20000000n)] of [[]]) {} return x;`},
			{"runtime_spread_cap_in_default", `let x; const big = new Uint8Array(2000000); ([x = ({ ...big })] = []); return x;`},
			{"runtime_for_of_spread_cap", `let x; const big = new Uint8Array(2000000); for ([x = ({ ...big })] of [[]]) {} return x;`},
		} {
			res := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, TimeoutMs: 500, Code: tc.code})
			if !strings.Contains(res.Error, "RangeError") {
				t.Fatalf("%s: expected RangeError, got res=%#v err=%q", tc.name, res.Result, res.Error)
			}
		}
	})

	t.Run("proxy_ownkeys_precheck_enforced", func(t *testing.T) {
		vm := goja.New()
		const maxB = 64 * 1024
		budget := newVMRegExpBudget()
		budget.maxAllocBytes = maxB
		ensureHardening(vm, budget, hardeningAll)

		for _, tc := range []struct {
			name string
			code string
		}{
			{"object_keys_proxied_ta", `Object.keys(new Proxy(new Uint8Array(50000), { ownKeys() { return []; } }))`},
			{"object_values_proxied_ta", `Object.values(new Proxy(new Uint8Array(50000), { ownKeys() { return []; } }))`},
			{"object_entries_proxied_ta", `Object.entries(new Proxy(new Uint8Array(50000), { ownKeys() { return []; } }))`},
			{"reflect_ownkeys_proxied_str", `Reflect.ownKeys(new Proxy(Object("a".repeat(50000)), { ownKeys() { return []; } }))`},
			{"object_assign_proxied_ta", `Object.assign({}, new Proxy(new Uint8Array(50000), { ownKeys() { return []; } }))`},
		} {
			_, err := vm.RunString(tc.code)
			if err == nil || !strings.Contains(err.Error(), "RangeError") {
				t.Fatalf("%s: expected RangeError, got %v", tc.name, err)
			}
		}

		// Small proxied TypedArray with custom ownKeys still works.
		v, err := vm.RunString(`Object.keys(new Proxy(new Uint8Array(4), { ownKeys() { return []; } })).length`)
		if err != nil || v.ToInteger() != 0 {
			t.Fatalf("small proxy ownKeys failed: v=%v err=%v", v, err)
		}
	})

	t.Run("json_stringify_prechecks_indexable_keys", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code string
		}{
			{"uint8_50000", `JSON.stringify(new Uint8Array(50000))`},
			{"proxied_boxed_string_50000", `JSON.stringify(new Proxy(Object("a".repeat(50000)), { ownKeys() { return []; } }))`},
			{"proxied_uint8_50000", `JSON.stringify(new Proxy(new Uint8Array(50000), { ownKeys() { return []; } }))`},
		} {
			vm := goja.New()
			const maxB = 64 * 1024
			budget := newVMRegExpBudget()
			budget.maxAllocBytes = maxB
			ensureHardening(vm, budget, hardeningAll)

			var m0, m1 runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&m0)
			_, err := vm.RunString(tc.code)
			runtime.ReadMemStats(&m1)
			if err == nil || !strings.Contains(err.Error(), "RangeError") {
				t.Fatalf("%s: expected RangeError, got %v", tc.name, err)
			}
			allocDelta := m1.TotalAlloc - m0.TotalAlloc
			if allocDelta > 512*1024 {
				t.Fatalf("%s: excessive allocation before RangeError: %d bytes", tc.name, allocDelta)
			}
		}
	})

	t.Run("plain_object_rejects_indexable_proxy_and_bounds_errors", func(t *testing.T) {
		vm := goja.New()
		budget := newVMRegExpBudget()
		ensureHardening(vm, budget, hardeningAll)

		for _, expr := range []string{
			`new Uint8Array(100)`,
			`new Uint8ClampedArray(100)`,
			`new Int32Array(100)`,
			`new BigInt64Array(10)`,
			`new ArrayBuffer(16)`,
			`Object("abc")`,
			`new Proxy({}, {})`,
			`new Proxy(new Uint8Array(100), { ownKeys() { return []; } })`,
			`new Map([["a", 1]])`,
			`new Set([1])`,
			`new WeakMap()`,
			`new WeakSet()`,
			`new DataView(new ArrayBuffer(8))`,
			`Promise.resolve(1)`,
			`new (class Foo {})()`,
			`Object.create({ inherited: 1 })`,
		} {
			v, err := vm.RunString(expr)
			if err != nil {
				t.Fatalf("eval %s: %v", expr, err)
			}
			if _, ok := isJSPlainObject(v); ok {
				t.Fatalf("isJSPlainObject(%s) = true, want false", expr)
			}
		}

		// Object.create(null) and plain object literal must still be accepted.
		for _, expr := range []string{`({ a: 1 })`, `Object.create(null)`} {
			v, err := vm.RunString(expr)
			if err != nil {
				t.Fatalf("eval %s: %v", expr, err)
			}
			if _, ok := isJSPlainObject(v); !ok {
				t.Fatalf("isJSPlainObject(%s) = false, want true", expr)
			}
		}

		// rejectUnknown rejects Uint8Array directly and bounds error string for huge plain object.
		vTA, _ := vm.RunString(`new Uint8Array(5000)`)
		errTA := tryGoja(vm, func() {
			(jsOpts{vTA.ToObject(vm)}).rejectUnknown(vm, "fs.list(dir, opts?)", "maxFiles")
		})
		if errTA == nil || !strings.Contains(errTA.Error(), "must be a plain object") {
			t.Fatalf("rejectUnknown(Uint8Array): got %v", errTA)
		}

		vHuge, err := vm.RunString(`const o = {}; for (let i = 0; i < 500; i++) o["k" + i] = 1; o`)
		if err != nil {
			t.Fatalf("build huge obj: %v", err)
		}
		errHuge := tryGoja(vm, func() {
			(jsOpts{vHuge.ToObject(vm)}).rejectUnknown(vm, "fs.list(dir, opts?)", "maxFiles")
		})
		if errHuge == nil || !strings.Contains(errHuge.Error(), "more)") || len(errHuge.Error()) > 1024 {
			t.Fatalf("rejectUnknown(huge): len=%d err=%v", len(errHuge.Error()), errHuge)
		}

		// netFetch rejects Uint8Array, Proxy, and >256 headers immediately.
		sb := &sandbox{ctx: context.Background()}
		policy := &netPolicy{Enabled: true, AllowHosts: []string{"example.com"}}
		vm.Set("__testFetch", func(call goja.FunctionCall) goja.Value {
			return netFetch(vm, sb, policy, true, call)
		})
		for _, tc := range []struct {
			name string
			code string
			want string
		}{
			{"ta_headers", `__testFetch("https://example.com", { headers: new Uint8Array(5000) })`, "must be a plain object"},
			{"proxy_headers", `__testFetch("https://example.com", { headers: new Proxy({}, {}) })`, "must be a plain object"},
			{"map_headers", `__testFetch("https://example.com", { headers: new Map([["X-A", "1"]]) })`, "must be a plain object"},
			{"set_headers", `__testFetch("https://example.com", { headers: new Set() })`, "must be a plain object"},
			{"weakmap_headers", `__testFetch("https://example.com", { headers: new WeakMap() })`, "must be a plain object"},
			{"weakset_headers", `__testFetch("https://example.com", { headers: new WeakSet() })`, "must be a plain object"},
			{"dataview_headers", `__testFetch("https://example.com", { headers: new DataView(new ArrayBuffer(8)) })`, "must be a plain object"},
			{"promise_headers", `__testFetch("https://example.com", { headers: Promise.resolve(1) })`, "must be a plain object"},
			{"too_many_headers", `const h = {}; for (let i = 0; i < 300; i++) h["X-" + i] = "1"; __testFetch("https://example.com", { headers: h })`, "exceeds maximum of 256 headers"},
		} {
			_, err := vm.RunString(tc.code)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: expected %q, got %v", tc.name, tc.want, err)
			}
		}
	})
}
