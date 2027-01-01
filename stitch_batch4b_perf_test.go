package main

import (
	"fmt"
	"testing"

	"github.com/dop251/goja"
)

func TestStitchBatch4bSliceAndArrayPerf(t *testing.T) {
	t.Run("slice_extractors_zero_alloc_on_non_matching", func(t *testing.T) {
		badAny := make([]any, 1000)
		for i := range badAny {
			badAny[i] = map[string]any{"id": i, "name": "x"}
		}
		badAny[999] = 42

		badMaps := make([]map[string]any, 1000)
		for i := range badMaps {
			badMaps[i] = map[string]any{"id": i, "name": "x"}
		}
		badMaps[999] = map[string]any{"bad": true}

		var badAnyVal any = badAny
		var badMapsVal any = badMaps
		for _, tc := range []struct {
			name string
			fn   func() bool
		}{
			{"extractMultilineSliceItems(badAny)", func() bool { _, ok := extractMultilineSliceItems(badAnyVal); return ok }},
			{"extractShellResultSlice(badMaps)", func() bool { _, ok := extractShellResultSlice(badMapsVal); return ok }},
			{"extractJobSummarySlice(badMaps)", func() bool { _, ok := extractJobSummarySlice(badMapsVal); return ok }},
		} {
			r := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if tc.fn() {
						t.Fatalf("%s unexpectedly matched", tc.name)
					}
				}
			})
			t.Logf("%s: %d B/op, %d allocs/op", tc.name, r.AllocedBytesPerOp(), r.AllocsPerOp())
			if r.AllocsPerOp() != 0 {
				t.Fatalf("%s allocated %d times on non-matching input", tc.name, r.AllocsPerOp())
			}
		}

		// Oversized slice uses cached classifiedSlice (no double extraction).
		hits := make([]grepHit, 250)
		for i := range hits {
			hits[i] = grepHit{File: fmt.Sprintf("pkg/file_%03d.go", i), Line: i + 1, Text: "func exampleHandlerNameHere(ctx context.Context) error {"}
		}
		res := &ExecResult{Result: hits, maxOut: 1000}
		cacheTruncatedInlineResult(res, "s2", "/tmp")
		if res.classifiedSlice == nil || res.classifiedSlice.kind != classifiedSliceSearch {
			t.Fatalf("expected classifiedSliceSearch cached on ExecResult, got %+v", res.classifiedSlice)
		}
		out := formatExecResult(*res)
		if len(out) > 1000 {
			t.Fatalf("formatted oversized []grepHit exceeded budget: %dB", len(out))
		}
	})

	t.Run("array_concat_flat_flatMap_fast_paths", func(t *testing.T) {
		benchJS := func(hardened bool, expr string) (int64, int64) {
			vm := goja.New()
			if hardened {
				budget := newVMRegExpBudget()
				ensureHardening(vm, budget, 0)
			}
			_, err := vm.RunString(`const a = []; const b = []; const nested = []; for (let i = 0; i < 1000; i++) { a.push(i); b.push(i); nested.push([i]); }`)
			if err != nil {
				t.Fatal(err)
			}
			compiled, err := goja.Compile("b.js", expr, false)
			if err != nil {
				t.Fatal(err)
			}
			r := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if _, err := vm.RunProgram(compiled); err != nil {
						t.Fatal(err)
					}
				}
			})
			return r.NsPerOp(), r.AllocsPerOp()
		}
		for _, expr := range []string{`a.concat(b)`, `nested.flat()`, `a.flatMap(x => [x])`} {
			nsRaw, alRaw := benchJS(false, expr)
			nsH, alH := benchJS(true, expr)
			t.Logf("%-22s raw=%dns/%da hardened=%dns/%da (%.2fx time, %.2fx allocs)",
				expr, nsRaw, alRaw, nsH, alH, float64(nsH)/float64(max(nsRaw, 1)), float64(alH)/float64(max(alRaw, 1)))
		}
	})
}
