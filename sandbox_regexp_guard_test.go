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
