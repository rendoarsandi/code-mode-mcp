package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dop251/goja"
)

func waitForPoolLen(t testing.TB, p *cleanVMPool, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for p.len() < want {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for pool len >= %d (got %d)", want, p.len())
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCleanVMPoolLazyStartAndShutdownNoGoroutineLeak(t *testing.T) {
	// Ensure global pool is stopped so baseline goroutine count is stable.
	globalCleanVMPool.close()

	var created atomic.Int64
	p := newCleanVMPool(4)
	p.newVM = func() *goja.Runtime {
		created.Add(1)
		return newConfiguredVM()
	}

	// Before first acquire, no refiller goroutine or VM creation should occur.
	if p.running.Load() {
		t.Fatalf("expected pool refiller not to start before first acquire")
	}
	if got := p.len(); got != 0 {
		t.Fatalf("expected empty pool before first acquire, got %d", got)
	}
	if got := created.Load(); got != 0 {
		t.Fatalf("expected 0 VMs created before first acquire, got %d", got)
	}

	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	// First acquire lazily starts the single background refiller.
	vm1 := p.acquire()
	if vm1 == nil {
		t.Fatalf("expected non-nil VM from first acquire")
	}
	if !p.running.Load() {
		t.Fatalf("expected refiller to be running after first acquire")
	}
	waitForPoolLen(t, p, 4, 2*time.Second)

	// Shutdown stops the refiller and drains all buffered VMs.
	p.close()
	if p.running.Load() {
		t.Fatalf("expected refiller not to be running after close")
	}
	if got := p.len(); got != 0 {
		t.Fatalf("expected pool to be drained after close, got %d", got)
	}

	// Idempotent close must not panic or hang.
	p.close()

	// Verify goroutine count returns to baseline (zero leaked refiller goroutines).
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > baseGoroutines {
		if time.Now().After(deadline) {
			t.Fatalf("goroutine leak after pool.close(): before=%d after=%d", baseGoroutines, runtime.NumGoroutine())
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}

	// Subsequent acquire cleanly restarts the refiller, and close stops it again.
	vm2 := p.acquire()
	if vm2 == nil || vm2 == vm1 {
		t.Fatalf("expected fresh VM after restart")
	}
	waitForPoolLen(t, p, 4, 2*time.Second)
	p.close()
	if p.len() != 0 || p.running.Load() {
		t.Fatalf("expected clean second close: len=%d running=%v", p.len(), p.running.Load())
	}
}

func TestCleanVMPoolServesPrewarmedWithoutSyncCreate(t *testing.T) {
	p := newCleanVMPool(4)
	defer p.close()

	var blockNewVM atomic.Bool
	releaseCh := make(chan struct{})
	var createdCount atomic.Int64

	p.newVM = func() *goja.Runtime {
		if blockNewVM.Load() {
			<-releaseCh
		}
		createdCount.Add(1)
		return newConfiguredVM()
	}

	// Trigger lazy start and wait until all 4 slots are pre-warmed.
	_ = p.acquire()
	waitForPoolLen(t, p, 4, 2*time.Second)

	// Block future VM creations; acquiring the 4 pre-warmed VMs must succeed
	// immediately via non-blocking receive without running newVM synchronously.
	blockNewVM.Store(true)
	seen := make(map[*goja.Runtime]bool, 4)
	for i := 0; i < 4; i++ {
		done := make(chan *goja.Runtime, 1)
		go func() {
			done <- p.acquire()
		}()
		select {
		case vm := <-done:
			if vm == nil {
				close(releaseCh)
				t.Fatalf("acquire %d returned nil", i)
			}
			if seen[vm] {
				close(releaseCh)
				t.Fatalf("acquire %d returned duplicate VM pointer", i)
			}
			seen[vm] = true
		case <-time.After(500 * time.Millisecond):
			close(releaseCh)
			t.Fatalf("acquire %d blocked waiting for newVM instead of popping from warm pool", i)
		}
	}

	// Unblock refiller and confirm it tops the pool back up to capacity.
	blockNewVM.Store(false)
	close(releaseCh)
	waitForPoolLen(t, p, 4, 2*time.Second)
}

func TestCleanVMPoolBurstFallbackAndSingleWorker(t *testing.T) {
	t.Run("concurrent burst falls back without deadlock or duplicates", func(t *testing.T) {
		p := newCleanVMPool(4)
		defer p.close()

		// Warm pool first.
		_ = p.acquire()
		waitForPoolLen(t, p, 4, 2*time.Second)

		const workers = 24
		results := make([]*goja.Runtime, workers)
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(idx int) {
				defer wg.Done()
				results[idx] = p.acquire()
			}(i)
		}
		wg.Wait()

		seen := make(map[*goja.Runtime]bool, workers)
		for i, vm := range results {
			if vm == nil {
				t.Fatalf("worker %d got nil VM", i)
			}
			if seen[vm] {
				t.Fatalf("worker %d got duplicate VM pointer", i)
			}
			seen[vm] = true
		}
	})

	t.Run("single background refiller worker invariant", func(t *testing.T) {
		p := newCleanVMPool(4)
		defer p.close()

		var inFlight atomic.Int64
		var maxInFlight atomic.Int64
		p.newVM = func() *goja.Runtime {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(2 * time.Millisecond)
			inFlight.Add(-1)
			return newConfiguredVM()
		}

		// Hammer start() and triggerRefill() concurrently from many goroutines.
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				p.start()
				p.triggerRefill()
			}()
		}
		wg.Wait()

		waitForPoolLen(t, p, 4, 2*time.Second)
		if got := maxInFlight.Load(); got != 1 {
			t.Fatalf("expected at most 1 concurrent refiller worker, saw %d", got)
		}
	})

	t.Run("zero capacity pool falls back directly without starting worker", func(t *testing.T) {
		p := newCleanVMPool(0)
		defer p.close()

		vm := p.acquire()
		if vm == nil {
			t.Fatalf("expected non-nil VM from zero-capacity pool")
		}
		if p.running.Load() {
			t.Fatalf("expected zero-capacity pool not to start refiller")
		}
	})
}

func TestStatelessIsolationNeverReusesExecutedVM(t *testing.T) {
	defer globalCleanVMPool.close()

	dir := t.TempDir()
	// Warm the global pool first.
	warm := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `1 + 1`,
	})
	if warm.Error != "" || warm.Result != int64(2) {
		t.Fatalf("warmup failed: err=%q res=%#v", warm.Error, warm.Result)
	}
	waitForPoolLen(t, globalCleanVMPool, defaultCleanVMPoolSize, 2*time.Second)

	// Mutate globals and prototypes heavily in a stateless call.
	mut := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
			Object.prototype.pollutedProp = "leaked";
			Array.prototype.pollutedArr = "leaked";
			globalThis.leakedGlobal = "secret";
			ArrayBuffer = function() { return { bypassed: true }; };
			Uint8Array = function() { return { bypassed: true }; };
			"mutated";
		`,
	})
	if mut.Error != "" || mut.Result != "mutated" {
		t.Fatalf("mutation call failed: err=%q res=%#v", mut.Error, mut.Result)
	}

	// Run more stateless calls than the pool capacity so both existing pooled VMs
	// and newly refilled VMs are exercised; none may see any prior mutation and
	// all must retain alloc/RegExp guards.
	for i := 0; i < defaultCleanVMPoolSize+4; i++ {
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: i%2 == 0,
			Code: `
				var clean = ({
					objProto: typeof ({}).pollutedProp,
					arrProto: typeof ([]).pollutedArr,
					globalVar: typeof leakedGlobal
				});
				var allocBlocked = false;
				try {
					new ArrayBuffer(1e9);
				} catch (e) {
					allocBlocked = (e instanceof RangeError);
				}
				var taBlocked = false;
				try {
					new Uint8Array(1e9);
				} catch (e) {
					taBlocked = (e instanceof RangeError);
				}
				({ clean: clean, allocBlocked: allocBlocked, taBlocked: taBlocked });
			`,
		})
		if res.Error != "" {
			t.Fatalf("turn %d failed: %s", i, res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("turn %d unexpected result: %#v", i, res.Result)
		}
		clean := m["clean"].(map[string]any)
		if clean["objProto"] != "undefined" || clean["arrProto"] != "undefined" || clean["globalVar"] != "undefined" {
			t.Fatalf("turn %d observed leaked mutation: %+v", i, clean)
		}
		if m["allocBlocked"] != true || m["taBlocked"] != true {
			t.Fatalf("turn %d lost alloc guard: %+v", i, m)
		}
	}

	// Also verify ReDoS guard is active on pooled stateless VMs.
	redos := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		TimeoutMs: 50,
		Code:      `/(a+)+\1$/.test("a".repeat(30) + "!")`,
	})
	if redos.Error == "" || !strings.Contains(redos.Error, "timeout") {
		t.Fatalf("expected ReDoS timeout on pooled stateless VM, got err=%q res=%#v", redos.Error, redos.Result)
	}
}

func TestCleanVMPoolIdleMemoryBounded(t *testing.T) {
	globalCleanVMPool.close()

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	p := newCleanVMPool(defaultCleanVMPoolSize)
	defer p.close()
	_ = p.acquire()
	waitForPoolLen(t, p, defaultCleanVMPoolSize, 2*time.Second)

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	var retained int64
	if after.HeapAlloc > before.HeapAlloc {
		retained = int64(after.HeapAlloc - before.HeapAlloc)
	}
	maxBudget := int64(defaultCleanVMPoolSize) * 150 * 1024
	t.Logf("cleanVMPool(cap=%d) retained HeapAlloc delta: %d bytes (%.1f KiB/VM, budget %d bytes)",
		defaultCleanVMPoolSize, retained, float64(retained)/float64(defaultCleanVMPoolSize)/1024.0, maxBudget)
	if retained > maxBudget {
		t.Fatalf("idle pool memory %d bytes exceeds budget %d bytes (%d * 150 KiB)", retained, maxBudget, defaultCleanVMPoolSize)
	}
	runtime.KeepAlive(p)
}

func BenchmarkCat2_VMInit_StatelessVsWarm_CodeRead(b *testing.B) {
	defer globalCleanVMPool.close()

	dir := b.TempDir()
	mustWriteFile(b, filepath.Join(dir, "sample.txt"), "hello code-mode benchmark\n")

	b.Run("newConfiguredVM", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = newConfiguredVM()
		}
	})

	b.Run("stateless_code_read", func(b *testing.B) {
		// Warm up the clean VM pool before timing steady-state stateless turns.
		warm := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: true,
			Code:     `fs.read("sample.txt").length`,
		})
		if warm.Error != "" {
			b.Fatalf("warmup failed: %s", warm.Error)
		}
		waitForPoolLen(b, globalCleanVMPool, defaultCleanVMPoolSize, 2*time.Second)

		b.ReportAllocs()
		b.ResetTimer()
		var reqTotal time.Duration
		for i := 0; i < b.N; i++ {
			if i > 0 && i%defaultCleanVMPoolSize == 0 {
				// Model inter-turn LLM thinking gap so the background refiller
				// replenishes the pool off the request critical path.
				b.StopTimer()
				waitForPoolLen(b, globalCleanVMPool, defaultCleanVMPoolSize, 2*time.Second)
				b.StartTimer()
			}
			t0 := time.Now()
			res := runCodeExec(ExecRequest{
				Cwd:      dir,
				ReadOnly: true,
				Code:     `fs.read("sample.txt").length`,
			})
			reqTotal += time.Since(t0)
			if res.Error != "" {
				b.Fatalf("runCodeExec error: %s", res.Error)
			}
		}
		b.ReportMetric(float64(reqTotal.Nanoseconds())/float64(b.N), "req-ns/op")
	})

	b.Run("warm_session_code_read", func(b *testing.B) {
		sid := "bench-cat2-warm-session"
		warm := runCodeExec(ExecRequest{
			Cwd:          dir,
			ReadOnly:     true,
			SessionId:    sid,
			ResetSession: true,
			Code:         `fs.read("sample.txt").length`,
		})
		if warm.Error != "" {
			b.Fatalf("warmup failed: %s", warm.Error)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd:       dir,
				ReadOnly:  true,
				SessionId: sid,
				Code:      `fs.read("sample.txt").length`,
			})
			if res.Error != "" {
				b.Fatalf("runCodeExec error: %s", res.Error)
			}
		}
	})

	b.Run("stateless_code_read_burst", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd:      dir,
				ReadOnly: true,
				Code:     `fs.read("sample.txt").length`,
			})
			if res.Error != "" {
				b.Fatalf("runCodeExec error: %s", res.Error)
			}
		}
	})
}
