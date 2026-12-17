package main

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
)

const (
	maxWaveWorkers          = 8
	maxRetainedScratchBytes = 256 * 1024
)

// runParallelWaves executes fn(workerIdx, itemIdx) across item indices [0, n).
// Small inputs (n <= 4) run sequentially with workerIdx 0. Larger inputs run
// with up to maxWaveWorkers goroutines, each passing a distinct workerIdx in
// [0, workers) so callers can reuse per-worker scratch buffers safely.
// When target <= 0, all items are scanned in a single unbounded pass; when
// target > 0, items are processed in doubling waves and scanning stops once
// the accumulated return values reach target or ctx is cancelled.
func runParallelWaves(ctx context.Context, n, target int, fn func(workerIdx, itemIdx int) int) {
	if n <= 0 || (ctx != nil && ctx.Err() != nil) {
		return
	}

	if n <= 4 {
		total := 0
		for i := range n {
			if ctx != nil && ctx.Err() != nil {
				break
			}
			total += fn(0, i)
			if target > 0 && total >= target {
				break
			}
		}
		return
	}

	workers := min(max(runtime.NumCPU(), 2), maxWaveWorkers, n)

	if target <= 0 {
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
		return
	}

	waveSize := workers
	maxWaveSize := min(workers*32, n)
	counts := make([]int, maxWaveSize)
	total := 0

	for start := 0; start < n && (ctx == nil || ctx.Err() == nil); {
		end := min(start+waveSize, n)
		waveLen := end - start
		clear(counts[:waveLen])

		waveWorkers := min(workers, waveLen)

		var next atomic.Int64
		var wg sync.WaitGroup
		wg.Add(waveWorkers)
		for w := range waveWorkers {
			go func(w int) {
				defer wg.Done()
				for {
					offset := int(next.Add(1) - 1)
					if offset >= waveLen || (ctx != nil && ctx.Err() != nil) {
						return
					}
					counts[offset] = fn(w, start+offset)
				}
			}(w)
		}
		wg.Wait()

		for j := range waveLen {
			total += counts[j]
		}
		if total >= target {
			break
		}

		start = end
		if waveSize < maxWaveSize {
			waveSize *= 2
			if waveSize > maxWaveSize {
				waveSize = maxWaveSize
			}
		}
	}
}

// runParallelScan wraps runParallelWaves with the shared scan harness used by
// parallel file and archive search engines:
//   - computes the early-stop target (maxCount + 1 when maxCount > 0),
//   - derives a cancellable scan context with a context.Background() fallback,
//   - records the first non-nil stopErr via sync.Once and cancels remaining work,
//   - manages per-worker scratch buffers up to maxRetainedScratchBytes.
//
// Parent context cancellation stops scanning early without returning an error;
// only a non-nil stopErr returned by fn is returned to the caller.
func runParallelScan(ctx context.Context, n, maxCount int, fn func(idx int, scratch []byte) (count int, nextScratch []byte, stopErr error)) error {
	if n <= 0 {
		return nil
	}
	target := 0
	if maxCount > 0 {
		target = maxCount + 1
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

	var scratches [maxWaveWorkers][]byte
	runParallelWaves(scanCtx, n, target, func(w, idx int) int {
		if scanCtx.Err() != nil {
			return 0
		}
		count, nextScratch, err := fn(idx, scratches[w])
		if cap(nextScratch) <= maxRetainedScratchBytes {
			scratches[w] = nextScratch
		} else {
			scratches[w] = nil
		}
		if err != nil {
			recordStopErr(err)
			return 0
		}
		return count
	})
	return stopErr
}
