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
			allocs := testing.AllocsPerRun(20, func() {
				if tc.fn() {
					t.Fatalf("%s unexpectedly matched", tc.name)
				}
			})
			if allocs != 0 {
				t.Fatalf("%s allocated %.1f times on non-matching input", tc.name, allocs)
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
		for _, expr := range []string{`a.concat(b).length`, `nested.flat().length`, `a.flatMap(x => [x]).length`} {
			vm := goja.New()
			ensureHardening(vm, newVMRegExpBudget(), 0)
			if _, err := vm.RunString(`const a = []; const b = []; const nested = []; for (let i = 0; i < 1000; i++) { a.push(i); b.push(i); nested.push([i]); }`); err != nil {
				t.Fatal(err)
			}
			v, err := vm.RunString(expr)
			if err != nil || v.ToInteger() < 1000 {
				t.Fatalf("%s failed: v=%v err=%v", expr, v, err)
			}
		}
	})
}
