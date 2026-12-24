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

func TestOutputCacheCapsAndClonesOversizedPayloads(t *testing.T) {
	cache := newOutputCache(4)

	t.Run("ascii_capped_and_detached_with_isolation", func(t *testing.T) {
		payload := strings.Repeat("A", maxCacheBytes) + strings.Repeat("B", 64*1024)
		id := cache.put(payload, "sess-1", "/ws/one")

		got, ok := cache.get(id, "sess-1", "/ws/one")
		if !ok {
			t.Fatalf("expected cached entry %q to be found", id)
		}
		if len(got) != maxCacheBytes {
			t.Fatalf("cached length = %d, want %d", len(got), maxCacheBytes)
		}
		if got != payload[:maxCacheBytes] {
			t.Fatalf("cached prefix mismatch")
		}
		if unsafe.StringData(got) == unsafe.StringData(payload) {
			t.Fatalf("expected cached string to be cloned and detached from oversized backing array")
		}

		// Preserve (sessionID, canonicalRoot) isolation.
		if _, ok := cache.get(id, "sess-other", "/ws/one"); ok {
			t.Fatalf("expected different sessionID not to access cached entry")
		}
		if _, ok := cache.get(id, "sess-1", "/ws/other"); ok {
			t.Fatalf("expected different canonicalRoot not to access cached entry")
		}
	})

	t.Run("multibyte_utf8_boundary_preserved", func(t *testing.T) {
		// Place a 4-byte rune straddling maxCacheBytes.
		payload := strings.Repeat("x", maxCacheBytes-1) + "🚀" + strings.Repeat("y", 4096)
		id := cache.put(payload, "sess-utf8", "/ws/utf8")

		got, ok := cache.get(id, "sess-utf8", "/ws/utf8")
		if !ok {
			t.Fatalf("expected cached entry %q to be found", id)
		}
		if len(got) != maxCacheBytes-1 {
			t.Fatalf("cached length = %d, want %d", len(got), maxCacheBytes-1)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("expected cached string to be valid UTF-8")
		}
		if unsafe.StringData(got) == unsafe.StringData(payload) {
			t.Fatalf("expected UTF-8 trimmed cached string to be detached from oversized backing array")
		}
	})
}

func TestCacheTruncatedInlineResultCapsCacheAndPreservesOrigLen(t *testing.T) {
	dir := t.TempDir()
	origPayload := strings.Repeat("R", maxCacheBytes-1) + "🚀" + strings.Repeat("Z", 32*1024)
	origLen := len(origPayload)

	res := ExecResult{
		Result:      origPayload,
		DurationMs:  5,
		maxOut:      defaultMaxOutByte,
		resolvedCwd: dir,
	}
	cacheTruncatedInlineResult(&res, "sess-inline-cap", dir)
	if res.resultOutputId == "" {
		t.Fatalf("expected oversized inline result to populate resultOutputId")
	}

	formatted := formatExecResult(res)
	wantLenNote := fmt.Sprintf("/%d bytes", origLen)
	if !strings.Contains(formatted, wantLenNote) {
		t.Fatalf("expected formatted inline truncation notice to report original length %q, got tail: %q",
			wantLenNote, formatted[max(0, len(formatted)-300):])
	}

	cached, ok := globalOutputCache.get(res.resultOutputId, "sess-inline-cap", dir)
	if !ok {
		t.Fatalf("expected resultOutputId %q in globalOutputCache", res.resultOutputId)
	}
	if len(cached) != maxCacheBytes-1 {
		t.Fatalf("cached length = %d, want %d", len(cached), maxCacheBytes-1)
	}
	if !utf8.ValidString(cached) {
		t.Fatalf("expected cached inline result to be valid UTF-8")
	}
	if unsafe.StringData(cached) == unsafe.StringData(res.renderedResult) {
		t.Fatalf("expected cached inline result to be detached from renderedResult backing array")
	}

	// serveCachedOutput should paginate the bounded cached prefix cleanly.
	cfg := execConfig{
		sessionID: "sess-inline-cap",
		maxOut:    defaultMaxOutByte,
	}
	page := serveCachedOutput(ExecRequest{
		OutputId:     res.resultOutputId,
		OutputOffset: len(cached) - 100,
	}, cfg, dir, time.Now())
	if page.Error != "" {
		t.Fatalf("unexpected serveCachedOutput error: %s", page.Error)
	}
	if page.TotalBytes != len(cached) {
		t.Fatalf("serveCachedOutput TotalBytes = %d, want %d", page.TotalBytes, len(cached))
	}
	if page.Truncated {
		t.Fatalf("expected final slice of cached output not to be truncated")
	}
	if len(page.Stdout) != 100 {
		t.Fatalf("expected 100 bytes in final slice, got %d", len(page.Stdout))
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

func TestCompactPrettyJSONString(t *testing.T) {
	cases := []struct {
		name        string
		input       string
		wantCompact bool
		wantOut     string
	}{
		{
			name:        "empty",
			input:       "",
			wantCompact: false,
		},
		{
			name:        "single_char",
			input:       "{",
			wantCompact: false,
		},
		{
			name:        "non_json_multiline",
			input:       "line 1\nline 2\nline 3\n",
			wantCompact: false,
		},
		{
			name:        "single_line_json_object",
			input:       `{"a": 1, "b": 2}`,
			wantCompact: false,
		},
		{
			name:        "single_line_json_array",
			input:       `[1, 2, 3]`,
			wantCompact: false,
		},
		{
			name:        "pretty_object_with_trailing_newline",
			input:       "{\n  \"a\": 1,\n  \"b\": \"hello\"\n}\n",
			wantCompact: true,
			wantOut:     `{"a":1,"b":"hello"}`,
		},
		{
			name:        "pretty_array_with_surrounding_space",
			input:       "  [\n  1,\n  2,\n  3\n]  \n",
			wantCompact: true,
			wantOut:     `[1,2,3]`,
		},
		{
			name:        "malformed_braces",
			input:       "{\n  not valid json\n}\n",
			wantCompact: false,
		},
		{
			name:        "malformed_brackets",
			input:       "[\n  1, 2, ,\n]\n",
			wantCompact: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := compactPrettyJSONString(tc.input)
			if ok != tc.wantCompact {
				t.Fatalf("compactPrettyJSONString() ok = %v, want %v (got=%q)", ok, tc.wantCompact, got)
			}
			if tc.wantCompact {
				if got != tc.wantOut {
					t.Fatalf("compactPrettyJSONString() = %q, want %q", got, tc.wantOut)
				}
			} else if got != tc.input {
				t.Fatalf("expected original string on false return, got %q", got)
			}
		})
	}
}

func TestBoundedBufferRenderCompactsPrettyJSON(t *testing.T) {
	dir := t.TempDir()

	t.Run("print_and_console_log_11kb_pretty_json_fits_inline", func(t *testing.T) {
		for _, fn := range []string{"print", "console.log"} {
			t.Run(fn, func(t *testing.T) {
				code := fmt.Sprintf(`
					const items = [];
					for (let i = 0; i < 100; i++) {
						items.push({ id: i, file: "internal/pkg/service_" + i + ".go", status: "ok", count: i * 2 });
					}
					const payload = JSON.stringify({ total: items.length, items }, null, 2);
					%s(payload);
				`, fn)
				res := runCodeExec(ExecRequest{
					Code:     code,
					Cwd:      dir,
					ReadOnly: true,
				})
				if res.Error != "" {
					t.Fatalf("unexpected error: %s", res.Error)
				}
				if res.Truncated {
					t.Fatalf("expected ~11KB pretty JSON (~7.6KB compact) to return untruncated, got totalBytes=%d shownBytes=%d",
						res.TotalBytes, res.ShownBytes)
				}
				if res.OutputId != "" {
					t.Fatalf("expected empty OutputId when untruncated, got %q", res.OutputId)
				}
				if res.NextOffset != 0 {
					t.Fatalf("expected NextOffset=0 when untruncated, got %d", res.NextOffset)
				}
				if res.TotalBytes != len(res.Stdout) || res.ShownBytes != len(res.Stdout) {
					t.Fatalf("expected TotalBytes (%d) and ShownBytes (%d) to equal len(Stdout) (%d)",
						res.TotalBytes, res.ShownBytes, len(res.Stdout))
				}
				formatted := formatExecResult(res)
				if len(formatted) > maxOutByteLimit {
					t.Fatalf("expected formatted response <= %d bytes, got %d", maxOutByteLimit, len(formatted))
				}
				var decoded struct {
					Total int              `json:"total"`
					Items []map[string]any `json:"items"`
				}
				if err := json.Unmarshal([]byte(res.Stdout), &decoded); err != nil {
					t.Fatalf("expected valid compacted JSON stdout, unmarshal err: %v", err)
				}
				if decoded.Total != 100 || len(decoded.Items) != 100 {
					t.Fatalf("expected 100 items preserved losslessly, got total=%d len=%d", decoded.Total, len(decoded.Items))
				}
			})
		}
	})

	t.Run("large_pretty_json_compacts_before_truncation_and_cache", func(t *testing.T) {
		code := `
			const items = [];
			for (let i = 0; i < 250; i++) {
				items.push({ id: i, file: "internal/pkg/service_" + i + ".go", status: "ok", detail: "value_" + i });
			}
			print(JSON.stringify({ total: items.length, items }, null, 2));
		`
		res := runCodeExec(ExecRequest{
			Code:      code,
			Cwd:       dir,
			ReadOnly:  true,
			SessionId: "sess-large-pretty",
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if !res.Truncated {
			t.Fatalf("expected >20KB pretty JSON that exceeds limit after compaction to truncate")
		}
		if res.OutputId == "" {
			t.Fatalf("expected OutputId to be populated for truncated compacted JSON")
		}
		if !strings.Contains(res.Stdout, "bytes omitted") {
			t.Fatalf("expected head-and-tail truncation marker in stdout")
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("expected formatted response <= %d bytes, got %d", maxOutByteLimit, len(formatted))
		}

		canonDir, err := resolveCanonicalDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		cached, ok := globalOutputCache.get(res.OutputId, "sess-large-pretty", canonDir)
		if !ok {
			t.Fatalf("expected OutputId %q to be cached", res.OutputId)
		}
		if strings.Contains(cached, "\n") {
			t.Fatalf("expected cached fullText to be compacted single-line JSON")
		}
		if res.TotalBytes != len(cached) {
			t.Fatalf("expected TotalBytes (%d) to match compacted cached length (%d)", res.TotalBytes, len(cached))
		}
		var decoded struct {
			Total int              `json:"total"`
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal([]byte(cached), &decoded); err != nil {
			t.Fatalf("expected cached fullText to be valid JSON: %v", err)
		}
		if decoded.Total != 250 || len(decoded.Items) != 250 {
			t.Fatalf("expected 250 items in cached compacted JSON, got total=%d len=%d", decoded.Total, len(decoded.Items))
		}

		// Continuation page via outputId should also stay within limit.
		page := runCodeExec(ExecRequest{
			Cwd:          dir,
			ReadOnly:     true,
			SessionId:    "sess-large-pretty",
			OutputId:     res.OutputId,
			OutputOffset: res.NextOffset,
		})
		if page.Error != "" {
			t.Fatalf("unexpected continuation error: %s", page.Error)
		}
		if len(formatExecResult(page)) > maxOutByteLimit {
			t.Fatalf("expected continuation response <= %d bytes", maxOutByteLimit)
		}
	})

	t.Run("under_limit_pretty_json_preserves_formatting", func(t *testing.T) {
		code := `
			const obj = { greeting: "hello", items: [1, 2, 3], nested: { a: true, b: false } };
			print(JSON.stringify(obj, null, 2));
		`
		res := runCodeExec(ExecRequest{
			Code:     code,
			Cwd:      dir,
			ReadOnly: true,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if res.Truncated {
			t.Fatalf("expected small pretty JSON not to truncate")
		}
		if !strings.Contains(res.Stdout, "\n  \"greeting\": \"hello\"") {
			t.Fatalf("expected original indentation and newlines to be preserved, got:\n%s", res.Stdout)
		}
	})

	t.Run("malformed_json_falls_back_to_standard_truncation", func(t *testing.T) {
		for _, pair := range [][2]string{{"{", "}"}, {"[", "]"}} {
			name := pair[0] + pair[1]
			t.Run(name, func(t *testing.T) {
				code := fmt.Sprintf(`print(%q + "\n" + "  invalid: payload,\n".repeat(700) + %q);`, pair[0], pair[1])
				res := runCodeExec(ExecRequest{
					Code:     code,
					Cwd:      dir,
					ReadOnly: true,
				})
				if res.Error != "" {
					t.Fatalf("unexpected error: %s", res.Error)
				}
				if !res.Truncated {
					t.Fatalf("expected oversized malformed JSON to truncate")
				}
				if res.OutputId == "" {
					t.Fatalf("expected OutputId for truncated malformed JSON")
				}
				if !strings.Contains(res.Stdout, "  invalid: payload,") {
					t.Fatalf("expected original malformed content in truncated output")
				}
			})
		}
	})

	t.Run("full_overflow_skips_compaction", func(t *testing.T) {
		buf := &boundedBuffer{limit: defaultMaxOutByte}
		// Build > 512 KB pretty JSON array.
		buf.WriteString("[\n")
		entry := "  {\"k\": \"0123456789abcdef0123456789abcdef\"},\n"
		for buf.TotalBytes() <= maxCacheBytes {
			buf.WriteString(entry)
		}
		buf.WriteString("  {\"last\": true}\n]\n")
		if !buf.fullOverflow {
			t.Fatalf("expected fullOverflow to be true")
		}
		origTotal := buf.TotalBytes()
		stdout, truncated, totalBytes, _, _, _ := buf.Render()
		if !truncated {
			t.Fatalf("expected fullOverflow buffer to truncate")
		}
		if totalBytes != origTotal {
			t.Fatalf("expected fullOverflow Render to preserve raw totalBytes %d, got %d", origTotal, totalBytes)
		}
		if !strings.Contains(stdout, "\n  {\"k\":") {
			t.Fatalf("expected fullOverflow buffer to skip JSON compaction")
		}
	})

	t.Run("small_budget_head_only_compacts_before_truncation", func(t *testing.T) {
		prettySmall := "{\n  \"a\": \"1111111111\",\n  \"b\": \"2222222222\",\n  \"c\": \"3333333333\",\n  \"d\": \"4444444444\",\n  \"e\": \"5555555555\"\n}\n"
		// Compacted is ~91 bytes, pretty is ~125 bytes.
		bufFit := &boundedBuffer{limit: 100}
		bufFit.WriteString(prettySmall)
		stdout, truncated, totalBytes, shownBytes, nextOffset, fullText := bufFit.Render()
		if truncated {
			t.Fatalf("expected small-budget pretty JSON that fits after compaction not to truncate")
		}
		if strings.Contains(stdout, "\n") {
			t.Fatalf("expected compacted output, got %q", stdout)
		}
		if totalBytes != len(stdout) || shownBytes != len(stdout) || nextOffset != 0 || fullText != "" {
			t.Fatalf("unexpected metadata: total=%d shown=%d next=%d fullTextLen=%d", totalBytes, shownBytes, nextOffset, len(fullText))
		}

		// Still overflows 50-byte budget after compaction -> head-only truncation on compacted string.
		bufOverflow := &boundedBuffer{limit: 50}
		bufOverflow.WriteString(prettySmall)
		stdout, truncated, totalBytes, shownBytes, nextOffset, fullText = bufOverflow.Render()
		if !truncated {
			t.Fatalf("expected small-budget pretty JSON still exceeding 50 bytes to truncate")
		}
		if strings.Contains(stdout, "\n") || strings.Contains(fullText, "\n") {
			t.Fatalf("expected compacted stdout and fullText, got stdout=%q fullText=%q", stdout, fullText)
		}
		if totalBytes != len(fullText) || shownBytes != len(stdout) || nextOffset != len(stdout) {
			t.Fatalf("unexpected metadata: total=%d shown=%d next=%d", totalBytes, shownBytes, nextOffset)
		}
	})
}

