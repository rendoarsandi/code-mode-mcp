package main

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
)

func TestRunParallelWavesZeroAndNegative(t *testing.T) {
	for _, n := range []int{0, -1, -10} {
		var called atomic.Int64
		runParallelWaves(context.Background(), n, 0, func(w, idx int) int {
			called.Add(1)
			return 1
		})
		if got := called.Load(); got != 0 {
			t.Fatalf("n=%d: expected 0 calls, got %d", n, got)
		}
	}
}

func TestRunParallelWavesSequentialCutoff(t *testing.T) {
	t.Run("full_sequential_order_and_workerIdx_zero", func(t *testing.T) {
		var order []int
		runParallelWaves(nil, 4, 0, func(w, idx int) int {
			if w != 0 {
				t.Errorf("expected workerIdx=0 for sequential path, got %d", w)
			}
			order = append(order, idx)
			return 1
		})
		want := []int{0, 1, 2, 3}
		if !slices.Equal(order, want) {
			t.Fatalf("got order %v, want %v", order, want)
		}
	})

	t.Run("early_target_cutoff", func(t *testing.T) {
		var order []int
		runParallelWaves(context.Background(), 4, 2, func(w, idx int) int {
			if w != 0 {
				t.Errorf("expected workerIdx=0 for sequential path, got %d", w)
			}
			order = append(order, idx)
			return 1
		})
		want := []int{0, 1}
		if !slices.Equal(order, want) {
			t.Fatalf("got order %v, want %v", order, want)
		}
	})

	t.Run("mid_scan_cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var order []int
		runParallelWaves(ctx, 4, 0, func(w, idx int) int {
			order = append(order, idx)
			if idx == 1 {
				cancel()
			}
			return 1
		})
		want := []int{0, 1}
		if !slices.Equal(order, want) {
			t.Fatalf("got order %v, want %v", order, want)
		}
	})
}

func TestRunParallelWavesUnboundedFullScan(t *testing.T) {
	const n = 250
	for _, target := range []int{0, -1} {
		seen := make([]atomic.Int64, n)
		runParallelWaves(context.Background(), n, target, func(w, idx int) int {
			if w < 0 || w >= maxWaveWorkers {
				t.Errorf("workerIdx out of bounds: %d", w)
			}
			if idx < 0 || idx >= n {
				t.Errorf("itemIdx out of bounds: %d", idx)
				return 0
			}
			seen[idx].Add(1)
			return 1
		})
		for i := range n {
			if got := seen[i].Load(); got != 1 {
				t.Fatalf("target=%d item %d visited %d times, want 1", target, i, got)
			}
		}
	}
}

func TestRunParallelWavesBoundedEarlyCutoff(t *testing.T) {
	const n = 300
	workers := min(max(runtime.NumCPU(), 2), maxWaveWorkers, n)
	// Target = workers + 1 forces wave 1 (size = workers) and wave 2 (size = 2*workers),
	// stopping well before n=300.
	target := workers + 1
	var visited atomic.Int64
	seen := make([]atomic.Int64, n)

	runParallelWaves(context.Background(), n, target, func(w, idx int) int {
		if w < 0 || w >= maxWaveWorkers {
			t.Errorf("workerIdx out of bounds: %d", w)
		}
		visited.Add(1)
		seen[idx].Add(1)
		return 1
	})

	wantVisited := int64(workers + 2*workers)
	if got := visited.Load(); got != wantVisited {
		t.Fatalf("expected %d visited items across first 2 waves (workers=%d), got %d", wantVisited, workers, got)
	}
	for i := range int(wantVisited) {
		if got := seen[i].Load(); got != 1 {
			t.Fatalf("item %d visited %d times, want 1", i, got)
		}
	}
	for i := int(wantVisited); i < n; i++ {
		if got := seen[i].Load(); got != 0 {
			t.Fatalf("item %d after cutoff visited %d times, want 0", i, got)
		}
	}
}

func TestRunParallelWavesContextCancellation(t *testing.T) {
	t.Run("pre_cancelled_unbounded", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var called atomic.Int64
		runParallelWaves(ctx, 100, 0, func(w, idx int) int {
			called.Add(1)
			return 1
		})
		if got := called.Load(); got != 0 {
			t.Fatalf("expected 0 calls on pre-cancelled unbounded scan, got %d", got)
		}
	})

	t.Run("pre_cancelled_bounded", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var called atomic.Int64
		runParallelWaves(ctx, 100, 50, func(w, idx int) int {
			called.Add(1)
			return 1
		})
		if got := called.Load(); got != 0 {
			t.Fatalf("expected 0 calls on pre-cancelled bounded scan, got %d", got)
		}
	})

	t.Run("mid_scan_cancel_unbounded", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var called atomic.Int64
		runParallelWaves(ctx, 10000, 0, func(w, idx int) int {
			if called.Add(1) == 1 {
				cancel()
			}
			return 1
		})
		if got := called.Load(); got == 0 || got >= 10000 {
			t.Fatalf("expected mid-scan cancellation to stop early, called %d/10000", got)
		}
	})

	t.Run("mid_scan_cancel_bounded", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var called atomic.Int64
		runParallelWaves(ctx, 10000, 10000, func(w, idx int) int {
			if called.Add(1) == 1 {
				cancel()
			}
			return 1
		})
		if got := called.Load(); got == 0 || got >= 10000 {
			t.Fatalf("expected mid-scan cancellation to stop early, called %d/10000", got)
		}
	})
}

func TestRunParallelWavesDisjointWorkerIdxRace(t *testing.T) {
	// Non-atomic per-worker slots: under `go test -race`, any concurrent use of
	// the same workerIdx by two goroutines will trigger the race detector.
	for _, tc := range []struct {
		name   string
		n      int
		target int
	}{
		{name: "unbounded", n: 500, target: 0},
		{name: "bounded_multi_wave", n: 500, target: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var slots [maxWaveWorkers][]byte
			var counts [maxWaveWorkers]int
			runParallelWaves(context.Background(), tc.n, tc.target, func(w, idx int) int {
				if w < 0 || w >= maxWaveWorkers {
					t.Errorf("workerIdx out of bounds: %d", w)
					return 0
				}
				buf := append(slots[w][:0], byte(idx))
				slots[w] = buf
				counts[w]++
				return 1
			})
			sum := 0
			for _, c := range counts {
				sum += c
			}
			if tc.target == 0 && sum != tc.n {
				t.Fatalf("expected %d total items, got %d", tc.n, sum)
			}
			if tc.target > 0 && sum < tc.target {
				t.Fatalf("expected at least %d items, got %d", tc.target, sum)
			}
		})
	}
}

func TestRunParallelScanZeroAndNegative(t *testing.T) {
	for _, n := range []int{0, -1, -5} {
		var called atomic.Int64
		err := runParallelScan(context.Background(), n, 0, func(idx int, scratch []byte) (int, []byte, error) {
			called.Add(1)
			return 1, scratch, nil
		})
		if err != nil {
			t.Fatalf("n=%d: unexpected error %v", n, err)
		}
		if got := called.Load(); got != 0 {
			t.Fatalf("n=%d: expected 0 calls, got %d", n, got)
		}
	}
}

func TestRunParallelScanNilContextFallback(t *testing.T) {
	var nilCtx context.Context
	const n = 32
	seen := make([]atomic.Int64, n)
	err := runParallelScan(nilCtx, n, 0, func(idx int, scratch []byte) (int, []byte, error) {
		seen[idx].Add(1)
		return 1, scratch, nil
	})
	if err != nil {
		t.Fatalf("unexpected error with nil context: %v", err)
	}
	for i := range n {
		if got := seen[i].Load(); got != 1 {
			t.Fatalf("item %d visited %d times, want 1", i, got)
		}
	}
}

func TestRunParallelScanFirstErrorCancellation(t *testing.T) {
	t.Run("sequential_first_error_stops_remaining", func(t *testing.T) {
		sentinel := errors.New("quota exceeded")
		var visited []int
		err := runParallelScan(context.Background(), 4, 0, func(idx int, scratch []byte) (int, []byte, error) {
			visited = append(visited, idx)
			if idx == 1 {
				return 0, scratch, sentinel
			}
			return 1, scratch, nil
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("got error %v, want %v", err, sentinel)
		}
		want := []int{0, 1}
		if !slices.Equal(visited, want) {
			t.Fatalf("visited = %v, want %v", visited, want)
		}
	})

	t.Run("concurrent_first_error_cancels_remaining", func(t *testing.T) {
		const n = 10000
		var called atomic.Int64
		err := runParallelScan(context.Background(), n, 0, func(idx int, scratch []byte) (int, []byte, error) {
			c := called.Add(1)
			if c >= 1 {
				return 0, scratch, fmt.Errorf("stop-%d", idx)
			}
			return 1, scratch, nil
		})
		if err == nil {
			t.Fatalf("expected non-nil stop error")
		}
		if got := called.Load(); got == 0 || got >= n {
			t.Fatalf("expected stopErr cancellation to halt early, called %d/%d", got, n)
		}
	})

	t.Run("parent_cancel_returns_nil_error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var called atomic.Int64
		err := runParallelScan(ctx, 10000, 0, func(idx int, scratch []byte) (int, []byte, error) {
			if called.Add(1) == 1 {
				cancel()
			}
			return 1, scratch, nil
		})
		if err != nil {
			t.Fatalf("expected nil error on parent context cancellation, got %v", err)
		}
		if got := called.Load(); got == 0 || got >= 10000 {
			t.Fatalf("expected parent cancellation to stop early, called %d/10000", got)
		}
	})
}

func TestRunParallelScanMaxCountEarlyStopping(t *testing.T) {
	t.Run("sequential_stops_at_maxCount_plus_one", func(t *testing.T) {
		var order []int
		err := runParallelScan(context.Background(), 4, 2, func(idx int, scratch []byte) (int, []byte, error) {
			order = append(order, idx)
			return 1, scratch, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []int{0, 1, 2}
		if !slices.Equal(order, want) {
			t.Fatalf("order = %v, want %v (maxCount+1=3)", order, want)
		}
	})

	t.Run("multi_wave_stops_at_maxCount_plus_one", func(t *testing.T) {
		const n = 300
		workers := min(max(runtime.NumCPU(), 2), maxWaveWorkers, n)
		// maxCount = workers => target = workers + 1, requiring wave 1 (workers)
		// and wave 2 (2*workers), then stopping before n.
		var visited atomic.Int64
		err := runParallelScan(context.Background(), n, workers, func(idx int, scratch []byte) (int, []byte, error) {
			visited.Add(1)
			return 1, scratch, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantVisited := int64(workers + 2*workers)
		if got := visited.Load(); got != wantVisited {
			t.Fatalf("visited = %d, want %d across first 2 waves (workers=%d)", got, wantVisited, workers)
		}
	})
}

func TestRunParallelScanScratchRetentionAndEviction(t *testing.T) {
	t.Run("sequential_retain_boundary_and_evict", func(t *testing.T) {
		smallBuf := make([]byte, 0, 1024)
		boundaryBuf := make([]byte, 0, maxRetainedScratchBytes)
		oversizedBuf := make([]byte, 0, maxRetainedScratchBytes+1)

		err := runParallelScan(context.Background(), 4, 0, func(idx int, scratch []byte) (int, []byte, error) {
			switch idx {
			case 0:
				if len(scratch) != 0 || cap(scratch) > maxRetainedScratchBytes {
					t.Errorf("idx 0: expected empty scratch with cap <= %d, got len=%d cap=%d", maxRetainedScratchBytes, len(scratch), cap(scratch))
				}
				// Return count=0 (like a binary skip or non-fatal read error) with smallBuf;
				// smallBuf must still be retained for the next item.
				return 0, smallBuf, nil
			case 1:
				if cap(scratch) != cap(smallBuf) || &scratch[:cap(scratch)][0] != &smallBuf[:cap(smallBuf)][0] {
					t.Errorf("idx 1: expected retained smallBuf (cap=%d), got cap=%d", cap(smallBuf), cap(scratch))
				}
				return 1, boundaryBuf, nil
			case 2:
				if cap(scratch) != cap(boundaryBuf) || &scratch[:cap(scratch)][0] != &boundaryBuf[:cap(boundaryBuf)][0] {
					t.Errorf("idx 2: expected retained boundaryBuf (cap=%d), got cap=%d", cap(boundaryBuf), cap(scratch))
				}
				return 1, oversizedBuf, nil
			case 3:
				if scratch != nil {
					t.Errorf("idx 3: expected oversized scratch to be evicted (nil), got cap=%d", cap(scratch))
				}
				return 1, scratch, nil
			}
			return 0, scratch, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("parallel_evicts_oversized_and_is_race_free", func(t *testing.T) {
		const n = 200
		err := runParallelScan(context.Background(), n, 0, func(idx int, scratch []byte) (int, []byte, error) {
			if cap(scratch) > maxRetainedScratchBytes {
				t.Errorf("idx %d: received oversized scratch cap=%d > %d", idx, cap(scratch), maxRetainedScratchBytes)
			}
			if idx%10 == 0 {
				return 0, make([]byte, 0, maxRetainedScratchBytes+1), nil
			}
			buf := append(scratch[:0], byte(idx))
			return 1, buf, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("pooled_scratch_isolation_across_concurrent_scans", func(t *testing.T) {
		// Seed the pool with buffers of size 4096, then run two concurrent
		// runParallelScan calls and verify each worker gets an isolated buffer
		// reset to len 0 with cap <= maxRetainedScratchBytes.
		err := runParallelScan(context.Background(), 64, 0, func(idx int, scratch []byte) (int, []byte, error) {
			if cap(scratch) < 4096 {
				scratch = make([]byte, 0, 4096)
			}
			scratch = append(scratch[:0], byte(idx), byte(idx>>8))
			return 1, scratch, nil
		})
		if err != nil {
			t.Fatalf("seed scan failed: %v", err)
		}

		const concurrentScans = 4
		errCh := make(chan error, concurrentScans)
		for s := range concurrentScans {
			go func(scanID int) {
				marker := byte(0xA0 + scanID)
				errCh <- runParallelScan(context.Background(), 128, 0, func(idx int, scratch []byte) (int, []byte, error) {
					if len(scratch) != 0 {
						return 0, scratch, fmt.Errorf("scan %d idx %d: expected len(scratch)==0, got %d", scanID, idx, len(scratch))
					}
					if cap(scratch) > maxRetainedScratchBytes {
						return 0, scratch, fmt.Errorf("scan %d idx %d: oversized pooled scratch cap=%d", scanID, idx, cap(scratch))
					}
					if cap(scratch) < 256 {
						scratch = make([]byte, 0, 256)
					}
					buf := scratch[:256]
					for i := range buf {
						buf[i] = marker
					}
					for i := range buf {
						if buf[i] != marker {
							return 0, buf, fmt.Errorf("scan %d idx %d: scratch buffer clobbered at %d", scanID, idx, i)
						}
					}
					return 1, buf, nil
				})
			}(s)
		}
		for range concurrentScans {
			if err := <-errCh; err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestRunParallelWavesPersistentWorkersCancelAndTrailingWave(t *testing.T) {
	t.Run("mid_wave_cancel_joins_all_workers_before_return", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var afterReturn atomic.Bool
		var called atomic.Int64

		runParallelWaves(ctx, 500, 400, func(w, idx int) int {
			if afterReturn.Load() {
				t.Errorf("worker %d executed idx %d after runParallelWaves returned", w, idx)
			}
			if called.Add(1) == 12 {
				cancel()
			}
			return 1
		})
		afterReturn.Store(true)
		if got := called.Load(); got < 12 || got >= 500 {
			t.Fatalf("expected early cancellation between 12 and 500, got %d", got)
		}
	})

	t.Run("partial_trailing_wave_visits_every_item_once", func(t *testing.T) {
		// Choose n so the final wave has waveLen < workers.
		workers := min(max(runtime.NumCPU(), 2), maxWaveWorkers)
		n := workers + 1 // wave 1: workers, wave 2: 1 (< workers)
		seen := make([]atomic.Int64, n)
		runParallelWaves(context.Background(), n, n+10, func(w, idx int) int {
			if w < 0 || w >= workers {
				t.Errorf("workerIdx out of bounds: %d (workers=%d)", w, workers)
			}
			seen[idx].Add(1)
			return 1
		})
		for i := range n {
			if got := seen[i].Load(); got != 1 {
				t.Fatalf("item %d visited %d times, want 1", i, got)
			}
		}
	})
}
