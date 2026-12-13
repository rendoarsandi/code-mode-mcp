package main

import (
	"context"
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
