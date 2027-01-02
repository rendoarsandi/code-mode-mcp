package main

import (
	"bytes"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func measureOpAllocs(runs int, fn func()) (allocsPerOp, bytesPerOp int64) {
	if runs < 1 {
		runs = 1
	}
	fn() // warmup
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		fn()
	}
	runtime.ReadMemStats(&after)
	return int64(after.Mallocs-before.Mallocs) / int64(runs), int64(after.TotalAlloc-before.TotalAlloc) / int64(runs)
}

func TestStitchBatch2GrepAndFormat(t *testing.T) {
	t.Run("grep_alt_absent_branch_no_quadratic_rescan", func(t *testing.T) {
		var buf bytes.Buffer
		for i := 0; i < 2000; i++ {
			buf.WriteString("func example_handler_line_content_padding_abcdef()\n")
		}
		data := buf.Bytes()
		mSingle := newGrepMatcher(regexp.MustCompile(`func`))
		mAlt := newGrepMatcher(regexp.MustCompile(`NEVER_EXISTS_ZZZ|func`))
		run := func(m grepMatcher) (int64, int) {
			const iters = 20
			hits := 0
			m.scanLines(data, func(int, []byte) bool { hits++; return true })
			start := time.Now()
			for range iters {
				hits = 0
				m.scanLines(data, func(int, []byte) bool { hits++; return true })
			}
			return time.Since(start).Nanoseconds() / iters, hits
		}
		nsSingle, h1 := run(mSingle)
		nsAlt, h2 := run(mAlt)
		if h1 != 2000 || h2 != 2000 {
			t.Fatalf("hits mismatch: single=%d alt=%d", h1, h2)
		}
		ratio := float64(nsAlt) / float64(max(nsSingle, 1))
		t.Logf("grep single=%dns alt=%dns ratio=%.2fx", nsSingle, nsAlt, ratio)
		if ratio > 15 {
			t.Fatalf("alternation prefilter still too slow: single=%dns alt=%dns ratio=%.2fx", nsSingle, nsAlt, ratio)
		}

		// Correctness: branch A matches early, branch B matches later, both must be found.
		mixed := []byte("alpha line\nalpha line\nmiddle\nbeta line\nalpha end\nbeta end\n")
		mMix := newGrepMatcher(regexp.MustCompile(`alpha|beta`))
		var lines []int
		mMix.scanLines(mixed, func(lineNum int, _ []byte) bool {
			lines = append(lines, lineNum)
			return true
		})
		if fmt.Sprint(lines) != "[1 2 4 5 6]" {
			t.Fatalf("mixed alternation lines=%v, want [1 2 4 5 6]", lines)
		}
	})

	t.Run("top_level_shell_result_compact_and_budgeted", func(t *testing.T) {
		sh := map[string]any{
			"ok": true, "code": 0, "stdout": "ok\n", "stderr": "", "timedOut": false, "durationMs": 12,
		}
		jsonLen := len(marshalCompactNoEscape(sh))
		got, _, cm := renderInlineResultWithMeta(sh, 9600)
		if cm == nil || !strings.HasPrefix(got, "PASS code=0 durationMs=12\nok") {
			t.Fatalf("unexpected top-level sh.run render: cm=%v got=%q", cm, got)
		}
		if len(got) >= jsonLen {
			t.Fatalf("expected compact render (%dB) smaller than JSON (%dB)", len(got), jsonLen)
		}

		// Oversized top-level shell result compacts cleanly inside budget.
		bigSh := map[string]any{
			"ok": false, "code": 2, "stdout": strings.Repeat("out line 1234567890\n", 100),
			"stderr": strings.Repeat("err line abc\n", 40), "timedOut": false, "durationMs": 45,
		}
		res := &ExecResult{Result: bigSh, maxOut: 500}
		cacheTruncatedInlineResult(res, "s1", "/tmp")
		formatted := formatExecResult(*res)
		if len(formatted) > 500 {
			t.Fatalf("formatted oversized top-level sh.run exceeded 500B: %dB", len(formatted))
		}
		if !strings.Contains(formatted, "FAIL code=2 durationMs=45") || res.resultOutputId == "" {
			t.Fatalf("expected compact header and outputId cache: id=%q out=%q", res.resultOutputId, formatted)
		}
	})

	t.Run("nested_structured_maps_promote_when_smaller", func(t *testing.T) {
		bigHits := make([]grepHit, 8)
		for i := range bigHits {
			bigHits[i] = grepHit{File: fmt.Sprintf("pkg/service_%d.go", i), Line: 10 + i, Text: "func handleRequest(ctx context.Context) error {"}
		}
		compSearch := map[string]any{
			"search": map[string]any{"hits": bigHits, "count": len(bigHits)},
			"meta":   map[string]any{"ok": true},
		}
		jsonLen := len(marshalCompactNoEscape(compSearch))
		got, _, cm := renderInlineResultWithMeta(compSearch, 9600)
		if cm == nil || strings.HasPrefix(got, "{") {
			t.Fatalf("expected nested search map to promote, got cm=%v out=%.120q", cm, got)
		}
		if len(got) >= jsonLen {
			t.Fatalf("expected nested compact (%dB) < JSON (%dB)", len(got), jsonLen)
		}

		sh := map[string]any{"ok": true, "code": 0, "stdout": strings.Repeat("build ok line\n", 15), "stderr": "", "timedOut": false, "durationMs": 5}
		compShell := map[string]any{
			"build": map[string]any{"res": sh, "step": "test"},
		}
		shJSONLen := len(marshalCompactNoEscape(compShell))
		shGot, _, shCM := renderInlineResultWithMeta(compShell, 9600)
		if shCM == nil || strings.HasPrefix(shGot, "{") {
			t.Fatalf("expected nested shell map to promote, got cm=%v out=%.120q", shCM, shGot)
		}
		if len(shGot) >= shJSONLen {
			t.Fatalf("expected nested shell compact (%dB) < JSON (%dB)", len(shGot), shJSONLen)
		}
	})
}
