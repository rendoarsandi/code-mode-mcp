package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"
)

func TestMaxOutputBytesReservesFooterBudget(t *testing.T) {
	dir := t.TempDir()

	for _, maxOut := range []int{9600, 10000, 12000} {
		for _, withReturn := range []bool{false, true} {
			name := fmt.Sprintf("maxOut=%d/withReturn=%v", maxOut, withReturn)
			t.Run(name, func(t *testing.T) {
				code := `print("A".repeat(20000));`
				if withReturn {
					code = `print("A".repeat(20000)); return { ok: true };`
				}
				res := runCodeExec(ExecRequest{
					Code:       code,
					Cwd:        dir,
					ReadOnly:   true,
					MaxOutByte: maxOut,
				})
				if res.Error != "" {
					t.Fatalf("unexpected error: %s", res.Error)
				}
				if !res.Truncated {
					t.Fatalf("expected stdout to be truncated for 20000 bytes with maxOutputBytes=%d", maxOut)
				}
				if res.OutputId == "" {
					t.Fatalf("expected outputId to be populated for truncated output")
				}
				formatted := formatExecResult(res)
				if len(formatted) > maxOutByteLimit {
					t.Fatalf("expected formatted MCP output <= %d bytes for maxOutputBytes=%d (withReturn=%v), got %d bytes\ntail: %q",
						maxOutByteLimit, maxOut, withReturn, len(formatted), formatted[max(0, len(formatted)-450):])
				}
				hasClampNote := strings.Contains(formatted, "maxOutputBytes capped at 10000")
				if maxOut > maxOutByteLimit && !hasClampNote {
					t.Fatalf("expected clamp note when maxOutputBytes=%d > %d", maxOut, maxOutByteLimit)
				}
				if maxOut <= maxOutByteLimit && hasClampNote {
					t.Fatalf("did not expect clamp note when maxOutputBytes=%d <= %d", maxOut, maxOutByteLimit)
				}

				// Paginated continuation chunk via outputId must also stay <= 10,000 bytes.
				pageRes := runCodeExec(ExecRequest{
					Cwd:          dir,
					ReadOnly:     true,
					OutputId:     res.OutputId,
					OutputOffset: res.NextOffset,
					MaxOutByte:   maxOut,
				})
				if pageRes.Error != "" {
					t.Fatalf("unexpected continuation error: %s", pageRes.Error)
				}
				pageFormatted := formatExecResult(pageRes)
				if len(pageFormatted) > maxOutByteLimit {
					t.Fatalf("expected paginated MCP output <= %d bytes for maxOutputBytes=%d, got %d bytes",
						maxOutByteLimit, maxOut, len(pageFormatted))
				}
			})
		}
	}

	t.Run("explicit_10000_allows_9800_untruncated", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:       `print("C".repeat(9800));`,
			Cwd:        dir,
			ReadOnly:   true,
			MaxOutByte: 10000,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if res.Truncated {
			t.Fatalf("expected 9800 bytes with explicit maxOutputBytes=10000 not to be truncated")
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("expected formatted output <= %d bytes, got %d", maxOutByteLimit, len(formatted))
		}
	})

	t.Run("normal_under_default_cap_unchanged", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:     `print("B".repeat(9500));`,
			Cwd:      dir,
			ReadOnly: true,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if res.Truncated {
			t.Fatalf("expected 9500 bytes under defaultMaxOutByte (9600) not to be truncated")
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("expected formatted output <= %d bytes, got %d", maxOutByteLimit, len(formatted))
		}
	})
}

func TestCacheTruncatedInlineResultMemoizesRenderAndHint(t *testing.T) {
	dir := t.TempDir()

	// Build a pretty JSON string > defaultMaxOutByte that fits once compacted.
	compactableItems := make([]map[string]any, 0, 130)
	for i := range 130 {
		compactableItems = append(compactableItems, map[string]any{"file": "pkg/file.go", "caller": "fn", "hitLine": i + 1})
	}
	compactablePretty, err := json.MarshalIndent(map[string]any{"items": compactableItems}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name           string
		result         any
		expectTrunc    bool
		expectMaxCanon int
	}{
		{
			name:           "small_object",
			result:         map[string]any{"status": "ok", "count": 3},
			expectTrunc:    false,
			expectMaxCanon: 0,
		},
		{
			name:           "pretty_json_fits_after_compact",
			result:         string(compactablePretty),
			expectTrunc:    false,
			expectMaxCanon: 0,
		},
		{
			name:           "large_64kb_object",
			result:         buildBenchObject(64 * 1024),
			expectTrunc:    true,
			expectMaxCanon: 1,
		},
		{
			name:           "large_64kb_pretty_json",
			result:         buildBenchPrettyJSON(64 * 1024),
			expectTrunc:    true,
			expectMaxCanon: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			renderCalls := 0
			prevRenderHook := renderInlineResultHook
			renderInlineResultHook = func() { renderCalls++ }
			t.Cleanup(func() { renderInlineResultHook = prevRenderHook })

			canonCalls := 0
			prevCanonHook := resolveCanonicalDirHook
			resolveCanonicalDirHook = func(string) { canonCalls++ }
			t.Cleanup(func() { resolveCanonicalDirHook = prevCanonHook })

			memoRes := ExecResult{
				Result:      tc.result,
				DurationMs:  7,
				maxOut:      defaultMaxOutByte,
				resolvedCwd: dir,
			}
			cacheTruncatedInlineResult(&memoRes, "test-sess", dir)
			if !memoRes.hasRenderedResult {
				t.Fatalf("expected cacheTruncatedInlineResult to memoize rendered result")
			}
			if tc.expectTrunc && memoRes.resultOutputId == "" {
				t.Fatalf("expected truncated result to populate resultOutputId")
			}
			if !tc.expectTrunc && memoRes.resultOutputId != "" {
				t.Fatalf("expected non-truncated result not to populate resultOutputId, got %q", memoRes.resultOutputId)
			}

			gotMemo := formatExecResult(memoRes)
			if renderCalls != 1 {
				t.Fatalf("expected exactly 1 render call across cacheTruncatedInlineResult + formatExecResult, got %d", renderCalls)
			}
			if canonCalls > tc.expectMaxCanon {
				t.Fatalf("expected at most %d resolveCanonicalDir calls, got %d", tc.expectMaxCanon, canonCalls)
			}

			// Direct formatExecResult call (without memoized string) must produce byte-for-byte identical output.
			directRes := ExecResult{
				Result:         tc.result,
				DurationMs:     7,
				maxOut:         defaultMaxOutByte,
				resolvedCwd:    dir,
				resultOutputId: memoRes.resultOutputId,
			}
			renderCalls = 0
			gotDirect := formatExecResult(directRes)
			if renderCalls != 1 {
				t.Fatalf("expected direct formatExecResult fallback to invoke render once, got %d", renderCalls)
			}
			if gotMemo != gotDirect {
				t.Fatalf("memoized formatExecResult output differs from direct call:\nmemo len=%d, direct len=%d", len(gotMemo), len(gotDirect))
			}
		})
	}
}

func TestResultTruncationFooterMaxLenMatchesActual(t *testing.T) {
	suffixes := []string{
		" })",
		`, sessionId: "s1" })`,
		`, sessionId: "s1", cwd: "/tmp/some/workspace" })`,
	}
	for _, origLen := range []int{10, 999, 10000, 65536, 123456} {
		for _, suffix := range suffixes {
			var b strings.Builder
			outputID := "out_0123456789abcdef0123456789abcdef"
			for _, shown := range []int{origLen, origLen / 2} {
				b.Reset()
				writeResultTruncationFooter(&b, outputID, shown, origLen, suffix)
				got := resultTruncationFooterMaxLen(outputID, origLen, suffix)
				if b.Len() > got {
					t.Fatalf("resultTruncationFooterMaxLen(%d, shown=%d, %q) = %d < actual %d (%q)",
						origLen, shown, suffix, got, b.Len(), b.String())
				}
			}
		}
	}
}

func TestOutputCacheCapsAndClonesOversizedPayload(t *testing.T) {
	cache := newOutputCache(4)

	// Place a 4-byte UTF-8 rune straddling maxCacheBytes (starts at maxCacheBytes-2).
	prefix := strings.Repeat("a", maxCacheBytes-2)
	payload := prefix + "😀" + strings.Repeat("z", 4096)

	id := cache.put(payload, "sess-a", "/ws/a")
	got, ok := cache.get(id, "sess-a", "/ws/a")
	if !ok {
		t.Fatalf("expected cache hit for matching session and workspace")
	}
	if len(got) > maxCacheBytes {
		t.Fatalf("cached entry length = %d, want <= %d", len(got), maxCacheBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("cached entry is not valid UTF-8")
	}
	if got != prefix {
		t.Fatalf("cached entry length = %d, want exact UTF-8-safe prefix of length %d", len(got), len(prefix))
	}
	if unsafe.StringData(got) == unsafe.StringData(payload) {
		t.Fatalf("expected cached entry to be cloned off the oversized backing array")
	}

	// Verify (sessionID, canonicalRoot) isolation remains intact.
	if _, ok := cache.get(id, "sess-b", "/ws/a"); ok {
		t.Fatalf("expected cache miss for different sessionID")
	}
	if _, ok := cache.get(id, "sess-a", "/ws/b"); ok {
		t.Fatalf("expected cache miss for different canonicalRoot")
	}
}

func TestCacheTruncatedInlineResultCapsGlobalCacheAndPreservesOriginalLen(t *testing.T) {
	dir := t.TempDir()
	prefix := strings.Repeat("x", maxCacheBytes-1)
	oversized := prefix + "🚀" + strings.Repeat("y", 8192)

	res := ExecResult{
		Result:      oversized,
		DurationMs:  3,
		maxOut:      defaultMaxOutByte,
		resolvedCwd: dir,
	}
	cacheTruncatedInlineResult(&res, "oversize-inline-sess", dir)
	if res.resultOutputId == "" {
		t.Fatalf("expected resultOutputId to be populated for oversized inline result")
	}

	formatted := formatExecResult(res)
	wantOrigLen := fmt.Sprintf("/%d bytes", len(oversized))
	if !strings.Contains(formatted, wantOrigLen) {
		t.Fatalf("expected formatted inline truncation notice to report original length %q, got tail: %q",
			wantOrigLen, formatted[max(0, len(formatted)-300):])
	}

	cached, ok := globalOutputCache.get(res.resultOutputId, "oversize-inline-sess", dir)
	if !ok {
		t.Fatalf("expected oversized inline result to be stored in globalOutputCache")
	}
	if len(cached) > maxCacheBytes {
		t.Fatalf("cached inline result length = %d, want <= %d", len(cached), maxCacheBytes)
	}
	if !utf8.ValidString(cached) {
		t.Fatalf("cached inline result is not valid UTF-8")
	}
	if cached != prefix {
		t.Fatalf("cached inline result len = %d, want %d", len(cached), len(prefix))
	}
	if unsafe.StringData(cached) == unsafe.StringData(oversized) {
		t.Fatalf("expected cached inline result to detach from original oversized backing array")
	}

	served := serveCachedOutput(
		ExecRequest{OutputId: res.resultOutputId, OutputOffset: 0},
		execConfig{sessionID: "oversize-inline-sess", maxOut: 1024},
		dir,
		time.Now(),
	)
	if served.Error != "" {
		t.Fatalf("unexpected serveCachedOutput error: %s", served.Error)
	}
	if served.TotalBytes != len(cached) {
		t.Fatalf("serveCachedOutput TotalBytes = %d, want bounded cached length %d", served.TotalBytes, len(cached))
	}
	if !served.Truncated || served.ShownBytes == 0 {
		t.Fatalf("expected paginated chunk from bounded cached output, got truncated=%v shown=%d", served.Truncated, served.ShownBytes)
	}
}

func buildBenchObject(approxBytes int) map[string]any {
	items := make([]map[string]any, 0, approxBytes/80)
	for i := 0; i*85 < approxBytes; i++ {
		items = append(items, map[string]any{
			"file":    fmt.Sprintf("internal/pkg/service_%03d.go", i%50),
			"caller":  fmt.Sprintf("HandleRequest%03d", i),
			"hitLine": i + 1,
			"kind":    "func",
		})
	}
	return map[string]any{
		"count": len(items),
		"items": items,
	}
}

func buildBenchPrettyJSON(approxBytes int) string {
	obj := buildBenchObject(approxBytes / 2)
	b, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		panic(err)
	}
	for len(b) < approxBytes {
		items := obj["items"].([]map[string]any)
		obj["items"] = append(items, items...)
		obj["count"] = len(obj["items"].([]map[string]any))
		b, err = json.MarshalIndent(obj, "", "  ")
		if err != nil {
			panic(err)
		}
	}
	return string(b)
}

var benchFormattedSink string

func BenchmarkExecFormatPipeline(b *testing.B) {
	dir := b.TempDir()
	obj8KB := buildBenchObject(8 * 1024)
	obj64KB := buildBenchObject(64 * 1024)
	pretty64KB := buildBenchPrettyJSON(64 * 1024)

	cases := []struct {
		name   string
		result any
		maxOut int
	}{
		{name: "Object8KB", result: obj8KB, maxOut: defaultMaxOutByte},
		{name: "Object64KB", result: obj64KB, maxOut: defaultMaxOutByte},
		{name: "PrettyJSON64KB", result: pretty64KB, maxOut: defaultMaxOutByte},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				res := ExecResult{
					Result:      tc.result,
					DurationMs:  5,
					maxOut:      tc.maxOut,
					resolvedCwd: dir,
				}
				cacheTruncatedInlineResult(&res, "bench-sess", dir)
				benchFormattedSink = formatExecResult(res)
				if !strings.Contains(benchFormattedSink, "=> ") {
					b.Fatalf("expected rendered result prefix")
				}
			}
		})
	}
}
