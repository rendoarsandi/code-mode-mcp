package main

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
)

const (
	maxWaveWorkers           = 8
	maxRetainedScratchBytes  = 256 * 1024
	maxRetainedSymbolScratch = 2048
)

var (
	scanScratchPool   sync.Pool
	symbolScratchPool sync.Pool
)

func getScanScratch() *[]byte {
	if p, ok := scanScratchPool.Get().(*[]byte); ok {
		*p = (*p)[:0]
		return p
	}
	return new([]byte)
}

func putScanScratch(p *[]byte) {
	if p == nil {
		return
	}
	b := *p
	if cap(b) == 0 || cap(b) > maxRetainedScratchBytes {
		*p = nil
		return
	}
	*p = b[:0]
	scanScratchPool.Put(p)
}

func getSymbolScratch() *[]symbolInfo {
	if p, ok := symbolScratchPool.Get().(*[]symbolInfo); ok {
		*p = (*p)[:0]
		return p
	}
	return new([]symbolInfo)
}

func putSymbolScratch(p *[]symbolInfo) {
	if p == nil {
		return
	}
	s := *p
	if cap(s) == 0 || cap(s) > maxRetainedSymbolScratch {
		if cap(s) > 0 {
			clear(s[:cap(s)])
		}
		*p = nil
		return
	}
	clear(s[:cap(s)])
	*p = s[:0]
	symbolScratchPool.Put(p)
}

type waveWork struct {
	start   int
	waveLen int
}

// runParallelWaves executes fn(workerIdx, itemIdx) across item indices [0, n).
// Small inputs (n <= 4) run sequentially with workerIdx 0. Larger inputs run
// with up to maxWaveWorkers goroutines, each passing a distinct workerIdx in
// [0, workers) so callers can reuse per-worker scratch buffers safely.
// When target <= 0, all items are scanned in a single unbounded pass; when
// target > 0, items are processed in doubling waves by persistent workers and
// scanning stops once the accumulated return values reach target or ctx is
// cancelled.
func runParallelWaves(ctx context.Context, n, target int, fn func(workerIdx, itemIdx int) int) {
	if target <= 0 {
		runParallelWavesCore(ctx, n, fn, false, nil)
		return
	}
	total := 0
	runParallelWavesCore(ctx, n, fn, true, func(_, _ int, waveCounts []int) bool {
		for _, c := range waveCounts {
			total += c
		}
		return total >= target
	})
}

// runParallelWavesUntil executes fn(workerIdx, itemIdx) across item indices
// [0, n) using the same persistent doubling-wave worker loop as
// runParallelWaves. When onWaveComplete is non-nil, it is invoked strictly on
// the coordinator goroutine after each wave [start, end) completes (and after
// each single item [i, i+1) in the n <= 4 sequential path); returning true
// stops subsequent waves immediately. When onWaveComplete is nil, all items
// are scanned in a single unbounded pass.
func runParallelWavesUntil(ctx context.Context, n int, fn func(workerIdx, itemIdx int), onWaveComplete func(start, end int) bool) {
	if onWaveComplete == nil {
		runParallelWavesCore(ctx, n, func(w, idx int) int {
			fn(w, idx)
			return 0
		}, false, nil)
		return
	}
	runParallelWavesCore(ctx, n, func(w, idx int) int {
		fn(w, idx)
		return 0
	}, false, func(start, end int, _ []int) bool {
		return onWaveComplete(start, end)
	})
}

func runParallelWavesCore(
	ctx context.Context,
	n int,
	fn func(workerIdx, itemIdx int) int,
	trackCounts bool,
	onWaveComplete func(start, end int, waveCounts []int) bool,
) {
	if n <= 0 || (ctx != nil && ctx.Err() != nil) {
		return
	}

	if n <= 4 {
		runWavesSequential(ctx, n, fn, onWaveComplete)
		return
	}

	workers := min(max(runtime.NumCPU(), 2), maxWaveWorkers, n)

	if onWaveComplete == nil {
		runWavesUnbounded(ctx, n, workers, fn)
		return
	}

	runWavesBatched(ctx, n, workers, fn, trackCounts, onWaveComplete)
}

func runWavesSequential(
	ctx context.Context,
	n int,
	fn func(workerIdx, itemIdx int) int,
	onWaveComplete func(start, end int, waveCounts []int) bool,
) {
	var single [1]int
	for i := range n {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		single[0] = fn(0, i)
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if onWaveComplete != nil && onWaveComplete(i, i+1, single[:]) {
			break
		}
	}
}

func runWavesUnbounded(
	ctx context.Context,
	n, workers int,
	fn func(workerIdx, itemIdx int) int,
) {
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(w int) {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= n || (ctx != nil && ctx.Err() != nil) {
					return
				}
				fn(w, i)
			}
		}(w)
	}
	wg.Wait()
}

func runWavesBatched(
	ctx context.Context,
	n, workers int,
	fn func(workerIdx, itemIdx int) int,
	trackCounts bool,
	onWaveComplete func(start, end int, waveCounts []int) bool,
) {
	waveSize := workers
	maxWaveSize := min(workers*32, n)
	var counts []int
	if trackCounts {
		counts = make([]int, maxWaveSize)
	}

	var next atomic.Int64
	var waveDone sync.WaitGroup
	var workerWg sync.WaitGroup
	workCh := make(chan waveWork, workers)

	workerWg.Add(workers)
	for w := range workers {
		go func(w int) {
			defer workerWg.Done()
			for wave := range workCh {
				func() {
					defer waveDone.Done()
					for {
						offset := int(next.Add(1) - 1)
						if offset >= wave.waveLen || (ctx != nil && ctx.Err() != nil) {
							return
						}
						c := fn(w, wave.start+offset)
						if counts != nil {
							counts[offset] = c
						}
					}
				}()
			}
		}(w)
	}
	defer func() {
		close(workCh)
		workerWg.Wait()
	}()

	for start := 0; start < n && (ctx == nil || ctx.Err() == nil); {
		end := min(start+waveSize, n)
		waveLen := end - start
		if waveLen <= 0 {
			break
		}
		if counts != nil {
			clear(counts[:waveLen])
		}
		next.Store(0)

		waveWorkers := min(workers, waveLen)
		waveDone.Add(waveWorkers)
		wave := waveWork{start: start, waveLen: waveLen}
		for range waveWorkers {
			workCh <- wave
		}
		waveDone.Wait()

		if ctx != nil && ctx.Err() != nil {
			break
		}
		var waveCounts []int
		if counts != nil {
			waveCounts = counts[:waveLen]
		}
		if onWaveComplete(start, end, waveCounts) {
			break
		}

		start = end
		if waveSize < maxWaveSize {
			waveSize = min(waveSize*2, maxWaveSize)
		}
	}
}

// runParallelScan wraps runParallelWaves with the shared scan harness used by
// parallel file and archive search engines:
//   - computes the early-stop target (maxCount + 1 when maxCount > 0),
//   - derives a cancellable scan context with a context.Background() fallback,
//   - records the first non-nil stopErr via sync.Once and cancels remaining work,
//   - pools per-worker scratch buffers up to maxRetainedScratchBytes.
//
// Parent context cancellation stops scanning early without returning an error;
// only a non-nil stopErr returned by fn is returned to the caller.
func runParallelScan(ctx context.Context, n, maxCount int, fn func(idx int, scratch []byte) (count int, nextScratch []byte, stopErr error)) error {
	target := 0
	if maxCount > 0 {
		target = maxCount + 1
	}
	return runParallelScanCore(ctx, n, target, fn, nil)
}

// runParallelScanUntil wraps runParallelWavesUntil with the shared scan harness:
//   - derives a cancellable scan context with a context.Background() fallback,
//   - records the first non-nil stopErr via sync.Once and cancels remaining work,
//   - pools per-worker scratch buffers up to maxRetainedScratchBytes,
//   - invokes onWaveComplete(start, end) on the coordinator goroutine after each
//     wave (or each item when n <= 4) and stops early when it returns true.
//
// Parent context cancellation stops scanning early without returning an error;
// only a non-nil stopErr returned by fn is returned to the caller.
func runParallelScanUntil(
	ctx context.Context,
	n int,
	fn func(idx int, scratch []byte) (nextScratch []byte, stopErr error),
	onWaveComplete func(start, end int) bool,
) error {
	return runParallelScanCore(ctx, n, 0, func(idx int, scratch []byte) (int, []byte, error) {
		nextScratch, stopErr := fn(idx, scratch)
		return 0, nextScratch, stopErr
	}, onWaveComplete)
}

// runParallelScanWithSymbols extends runParallelScan with a worker-local
// pooled []symbolInfo scratch slice (capped at maxRetainedSymbolScratch and
// cleared via clear() before reuse/return so stale string headers never retain
// old file buffers).
func runParallelScanWithSymbols(
	ctx context.Context,
	n, maxCount int,
	fn func(idx int, scratch []byte, symScratch []symbolInfo) (count int, nextScratch []byte, nextSymScratch []symbolInfo, stopErr error),
) error {
	target := 0
	if maxCount > 0 {
		target = maxCount + 1
	}
	return runParallelScanWithScratch(ctx, n, target, true, fn, nil)
}

func runParallelScanCore(
	ctx context.Context,
	n int,
	target int,
	fn func(idx int, scratch []byte) (count int, nextScratch []byte, stopErr error),
	onWaveComplete func(start, end int) bool,
) error {
	return runParallelScanWithScratch(ctx, n, target, false, func(idx int, scratch []byte, _ []symbolInfo) (int, []byte, []symbolInfo, error) {
		count, nextScratch, err := fn(idx, scratch)
		return count, nextScratch, nil, err
	}, onWaveComplete)
}

func runParallelScanWithScratch(
	ctx context.Context,
	n int,
	target int,
	useSymbols bool,
	fn func(idx int, scratch []byte, symScratch []symbolInfo) (count int, nextScratch []byte, nextSymScratch []symbolInfo, stopErr error),
	onWaveComplete func(start, end int) bool,
) error {
	if n <= 0 {
		return nil
	}

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	scanCtx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	var stopOnce sync.Once
	var stopErr error
	recordStopErr := func(err error) {
		stopOnce.Do(func() {
			stopErr = err
			cancel()
		})
	}

	var scratches [maxWaveWorkers]*[]byte
	var symScratches [maxWaveWorkers]*[]symbolInfo
	defer func() {
		for i := range scratches {
			if scratches[i] != nil {
				putScanScratch(scratches[i])
				scratches[i] = nil
			}
		}
		if useSymbols {
			for i := range symScratches {
				if symScratches[i] != nil {
					putSymbolScratch(symScratches[i])
					symScratches[i] = nil
				}
			}
		}
	}()

	runItem := func(w, idx int) int {
		if scanCtx.Err() != nil {
			return 0
		}
		sp := scratches[w]
		if sp == nil {
			sp = getScanScratch()
			scratches[w] = sp
		}
		var symIn []symbolInfo
		var symPtr *[]symbolInfo
		if useSymbols {
			symPtr = symScratches[w]
			if symPtr == nil {
				symPtr = getSymbolScratch()
				symScratches[w] = symPtr
			}
			symIn = (*symPtr)[:0]
		}
		count, nextScratch, nextSymScratch, err := fn(idx, (*sp)[:0], symIn)
		if cap(nextScratch) <= maxRetainedScratchBytes {
			*sp = nextScratch[:0]
		} else {
			*sp = nil
		}
		if useSymbols {
			if cap(nextSymScratch) > 0 {
				clear(nextSymScratch)
				if cap(nextSymScratch) <= maxRetainedSymbolScratch {
					*symPtr = nextSymScratch[:0]
				} else {
					*symPtr = nil
				}
			} else if len(*symPtr) > 0 {
				clear(*symPtr)
				*symPtr = (*symPtr)[:0]
			}
		}
		if err != nil {
			recordStopErr(err)
			return 0
		}
		return count
	}

	if onWaveComplete != nil {
		runParallelWavesUntil(scanCtx, n, func(w, idx int) {
			runItem(w, idx)
		}, onWaveComplete)
	} else {
		runParallelWaves(scanCtx, n, target, runItem)
	}
	return stopErr
}
