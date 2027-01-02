package main

import (
	"strings"
	"testing"

	"github.com/dop251/goja"
	"github.com/dop251/goja/parser"
)

func TestStitchBatch4aHardening(t *testing.T) {
	t.Run("common_bare_identifiers_no_full_escalation", func(t *testing.T) {
		for _, src := range []string{
			`const entries = [1, 2]; entries.length`,
			`const values = [1, 2]; values.length`,
			`const create = () => 1; create()`,
			`const freeze = 1, seal = 2; freeze + seal`,
			`const m = [1, 2]; m.values()`,
			`const o = { entries: 1, values: 2, freeze: true, seal: false }; o.entries`,
		} {
			prog, err := parser.ParseFile(nil, "p.js", src, 0)
			if err != nil {
				t.Fatalf("parse %q: %v", src, err)
			}
			f, bi := scanASTHardeningDetail(prog)
			if f != 0 || bi {
				t.Fatalf("%q escalated unexpectedly: flags=%d explicitBigInt=%v", src, f, bi)
			}
		}

		// Baseline-wrapped static Object.* calls stay on the fast path without hardeningAll.
		for _, src := range []string{
			`Object.entries({})`,
			`Object.values({})`,
			`Object.freeze({})`,
			`Object.create(null)`,
		} {
			prog, err := parser.ParseFile(nil, "p.js", src, 0)
			if err != nil {
				t.Fatalf("parse %q: %v", src, err)
			}
			if f := scanASTHardening(prog); f != 0 {
				t.Fatalf("%q should not escalate to hardeningAll, got %d", src, f)
			}
		}

		// Reflective/mutator Object.* and prototype/dynamic forms must STILL escalate to hardeningAll.
		for _, src := range []string{
			`Object.defineProperty({}, "a", { value: 1 })`,
			`Object.setPrototypeOf({}, null)`,
			`const o = Object; o.entries({})`,
			`({}).constructor`,
			`({}).__proto__`,
			`globalThis`,
		} {
			prog, err := parser.ParseFile(nil, "p.js", src, 0)
			if err != nil {
				t.Fatalf("parse %q: %v", src, err)
			}
			if f := scanASTHardening(prog); f != hardeningAll {
				t.Fatalf("%q should fail closed to hardeningAll (%d), got %d", src, hardeningAll, f)
			}
		}

		benchStateless := func(src string) (int64, int64) {
			prog, _ := parser.ParseFile(nil, "p.js", src, 0)
			flags, _ := scanASTHardeningDetail(prog)
			compiled, _ := goja.Compile("p.js", src, false)
			r := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					vm := goja.New()
					budget := newVMRegExpBudget()
					ensureHardening(vm, budget, flags)
					if _, err := vm.RunProgram(compiled); err != nil {
						t.Fatal(err)
					}
				}
			})
			return r.NsPerOp(), r.AllocsPerOp()
		}
		nsI, aI := benchStateless(`const items = [1, 2]; items.length`)
		nsE, aE := benchStateless(`const entries = [1, 2]; entries.length`)
		t.Logf("stateless items=%dns/%da entries=%dns/%da (%.2fx time, %.2fx allocs)",
			nsI, aI, nsE, aE, float64(nsE)/float64(max(nsI, 1)), float64(aE)/float64(max(aI, 1)))
	})

	t.Run("object_spread_rest_skip_bigint_rewriting_and_upgrade_cleanly", func(t *testing.T) {
		for _, src := range []string{
			`const a = { ...b }; a`,
			`const { x, ...rest } = obj; rest`,
			`function f({ x, ...r }) { return r; }`,
		} {
			prog, err := parser.ParseFile(nil, "p.js", src, 0)
			if err != nil {
				t.Fatalf("parse %q: %v", src, err)
			}
			f, bi := scanASTHardeningDetail(prog)
			if f&hardeningBigInt != 0 || f&hardeningObjectCopy == 0 || bi {
				t.Fatalf("%q: got flags=%d explicitBigInt=%v, want hardeningObjectCopy only", src, f, bi)
			}
		}

		// Warm loop: spread must NOT rewrite arithmetic.
		runLoop := func(src string) (int64, vmHardeningFlags) {
			vm := goja.New()
			budget := newVMRegExpBudget()
			prog, _, flags, err := parseAndCompileScriptWithBudget(src, budget)
			if err != nil {
				t.Fatal(err)
			}
			ensureHardening(vm, budget, flags)
			r := testing.Benchmark(func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					if _, err := vm.RunProgram(prog); err != nil {
						t.Fatal(err)
					}
				}
			})
			return r.NsPerOp(), flags
		}
		nsP, fP := runLoop(`(() => { let s = 0; for (let i = 0; i < 2000; i++) { s = s + i; } return s; })()`)
		nsS, fS := runLoop(`(() => { const o = { ...{ a: 1 } }; let s = o.a; for (let i = 0; i < 2000; i++) { s = s + i; } return s; })()`)
		t.Logf("warmLoop plain=%dns (flags=%d) spread=%dns (flags=%d) ratio=%.2fx",
			nsP, fP, nsS, fS, float64(nsS)/float64(max(nsP, 1)))

		// Persistent session upgrade: Turn 1 uses object spread (hardeningObjectCopy only),
		// Turn 2 uses BigInt shift — helperObj must upgrade cleanly and enforce BOTH caps!
		tmp := t.TempDir()
		r1 := runCodeExec(ExecRequest{Cwd: tmp, SessionId: "upgrade-1", ReadOnly: true, Code: `const a = { ...{ x: 1, y: 2 } }; return a.x + a.y;`})
		if r1.Error != "" || r1.Result != int64(3) {
			t.Fatalf("turn 1 failed: %+v", r1)
		}
		r2 := runCodeExec(ExecRequest{Cwd: tmp, SessionId: "upgrade-1", ReadOnly: true, Code: `return 1n << 20000000n;`})
		if !strings.Contains(r2.Error, "RangeError") {
			t.Fatalf("turn 2 expected RangeError on upgraded VM, got %+v", r2)
		}
		r3 := runCodeExec(ExecRequest{Cwd: tmp, SessionId: "upgrade-1", ReadOnly: true, TimeoutMs: 500, Code: `const big = new Uint8Array(2000000); return ({ ...big });`})
		if !strings.Contains(r3.Error, "RangeError") {
			t.Fatalf("turn 3 expected RangeError on spread cap after upgrade, got %+v", r3)
		}
	})
}
