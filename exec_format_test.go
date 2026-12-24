package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

func seedMultiFileWorkspace(t *testing.T, count int, linesPerFile int, pathPrefix string) string {
	t.Helper()
	dir := t.TempDir()
	var content strings.Builder
	for i := 1; i <= linesPerFile; i++ {
		fmt.Fprintf(&content, "line %03d: original payload value for file content verification %03d\n", i, i)
	}
	baseText := content.String()
	for i := 1; i <= count; i++ {
		rel := fmt.Sprintf("%sfile_%02d.txt", pathPrefix, i)
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(baseText), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestUnifiedEnvelopeAssemblerOverflowProbes(t *testing.T) {
	t.Run("probe_A_15_file_dryRun_edit", func(t *testing.T) {
		dir := seedMultiFileWorkspace(t, 15, 25, "pkg/service_")
		code := `
for (let i = 1; i <= 15; i++) {
  const name = "pkg/service_file_" + String(i).padStart(2, "0") + ".txt";
  fs.edit(name, [
    { find: "line 005: original payload value for file content verification 005", replace: "line 005: updated payload value for file content verification 005" },
    { find: "line 015: original payload value for file content verification 015", replace: "line 015: updated payload value for file content verification 015" },
    { find: "line 022: original payload value for file content verification 022", replace: "line 022: updated payload value for file content verification 022" },
  ]);
}
`
		res := runCodeExec(ExecRequest{
			Code:      code,
			Cwd:       dir,
			DryRun:    true,
			SessionId: "probe-dryrun-sess",
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if len(res.EditedFiles) != 15 {
			t.Fatalf("expected 15 edited files, got %d", len(res.EditedFiles))
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("probe A exceeded %d bytes: got %d bytes", maxOutByteLimit, len(formatted))
		}
		if !utf8.ValidString(formatted) {
			t.Fatalf("probe A produced invalid UTF-8")
		}
		if !strings.Contains(formatted, "dryRun=true") {
			t.Fatalf("expected dryRun=true in metadata footer")
		}
		// Every edited file must be reported in diffs (unified or stat) OR an explicit omitted count must be shown.
		hasOmitted := strings.Contains(formatted, "omitted from diffs")
		if !hasOmitted {
			for i := 1; i <= 15; i++ {
				want := fmt.Sprintf("pkg/service_file_%02d.txt", i)
				if !strings.Contains(formatted, want) {
					t.Fatalf("expected edited file %q to be reported in diffs when no omitted count is shown", want)
				}
			}
		}
	})

	t.Run("probe_B_10_file_auto_diff_with_large_stdout", func(t *testing.T) {
		dir := seedMultiFileWorkspace(t, 10, 20, "src/mod_")
		code := `
for (let i = 1; i <= 10; i++) {
  const name = "src/mod_file_" + String(i).padStart(2, "0") + ".txt";
  fs.edit(name, "line 005: original payload value for file content verification 005", "line 005: changed value " + i);
}
print("S".repeat(9200));
`
		res := runCodeExec(ExecRequest{
			Code:      code,
			Cwd:       dir,
			DiffMode:  "auto",
			SessionId: "probe-auto-sess",
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("probe B exceeded %d bytes: got %d bytes", maxOutByteLimit, len(formatted))
		}
		if !strings.Contains(formatted, "--- diffs ---") {
			t.Fatalf("expected --- diffs --- section to remain visible alongside large stdout")
		}
		if !strings.Contains(formatted, "session=probe-auto-sess") {
			t.Fatalf("expected session metadata footer to remain visible")
		}
	})

	t.Run("probe_C_full_diff_mode_degrades_gracefully", func(t *testing.T) {
		dir := seedMultiFileWorkspace(t, 12, 40, "internal/handler_")
		code := `
for (let i = 1; i <= 12; i++) {
  const name = "internal/handler_file_" + String(i).padStart(2, "0") + ".txt";
  const cur = fs.read(name);
  fs.write(name, cur.replaceAll("original payload value", "rewritten payload value " + i));
}
`
		res := runCodeExec(ExecRequest{
			Code:     code,
			Cwd:      dir,
			DiffMode: "full",
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("probe C (full diff) exceeded %d bytes: got %d bytes", maxOutByteLimit, len(formatted))
		}
		if !strings.Contains(formatted, "--- diffs ---") {
			t.Fatalf("expected --- diffs --- section in full diff mode")
		}
		if !strings.Contains(formatted, "lines)") && !strings.Contains(formatted, "omitted from diffs") {
			t.Fatalf("expected full diff mode to degrade to stat lines or omitted count under budget")
		}
	})

	t.Run("probe_D_50_file_stat_diff_and_capped_edited_footer", func(t *testing.T) {
		dir := seedMultiFileWorkspace(t, 50, 5, "very/deeply/nested/workspace/package/subpkg/")
		code := `
for (let i = 1; i <= 50; i++) {
  const name = "very/deeply/nested/workspace/package/subpkg/file_" + String(i).padStart(2, "0") + ".txt";
  fs.edit(name, "line 001: original", "line 001: modified");
}
`
		res := runCodeExec(ExecRequest{
			Code:      code,
			Cwd:       dir,
			DiffMode:  "stat",
			SessionId: "probe-stat-50",
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if len(res.EditedFiles) != 50 {
			t.Fatalf("expected 50 edited files, got %d", len(res.EditedFiles))
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("probe D (50-file stat) exceeded %d bytes: got %d bytes", maxOutByteLimit, len(formatted))
		}
		if !strings.Contains(formatted, "omitted from diffs") {
			t.Fatalf("expected omitted files summary for 50-file stat edit")
		}
		if !strings.Contains(formatted, "more)]") && !strings.Contains(formatted, "files]") {
			t.Fatalf("expected metadata edited= list to be capped with (+N more) or file count, got tail: %q",
				formatted[max(0, len(formatted)-200):])
		}
	})

	t.Run("probe_E_9000B_stdout_plus_2000B_error", func(t *testing.T) {
		dir := t.TempDir()
		code := `
print("L".repeat(9000));
throw new Error("ERR_START_" + "E".repeat(1980) + "_ERR_END");
`
		res := runCodeExec(ExecRequest{
			Code:      code,
			Cwd:       dir,
			ReadOnly:  true,
			SessionId: "probe-err-sess",
		})
		if res.Error == "" {
			t.Fatalf("expected runtime error")
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("probe E exceeded %d bytes: got %d bytes", maxOutByteLimit, len(formatted))
		}
		if !strings.Contains(formatted, "ERR_START_") || !strings.Contains(formatted, "_ERR_END") {
			t.Fatalf("expected full 2,000-byte error message to remain visible")
		}
		if !strings.Contains(formatted, "session=probe-err-sess") {
			t.Fatalf("expected metadata footer to remain visible")
		}
		if !res.Truncated || res.OutputId == "" {
			t.Fatalf("expected stdout to be truncated and cached under outputId, got truncated=%v outputId=%q", res.Truncated, res.OutputId)
		}
	})

	t.Run("probe_F_oversized_15000B_utf8_error_cached_and_scoped", func(t *testing.T) {
		dir := t.TempDir()
		code := `throw new Error("BOOM_" + "🚀".repeat(4000) + "_TAIL");`
		res := runCodeExec(ExecRequest{
			Code:      code,
			Cwd:       dir,
			ReadOnly:  true,
			SessionId: "probe-big-err",
		})
		if res.Error == "" {
			t.Fatalf("expected runtime error")
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("probe F exceeded %d bytes: got %d bytes", maxOutByteLimit, len(formatted))
		}
		if !utf8.ValidString(formatted) {
			t.Fatalf("probe F produced invalid UTF-8")
		}
		if !strings.Contains(formatted, "[error truncated:") {
			t.Fatalf("expected error truncation notice in output")
		}
		if res.errorOutputId == "" {
			t.Fatalf("expected oversized error to be cached in globalOutputCache")
		}
		// Verify session & canonicalRoot scoping of cached error.
		if _, ok := globalOutputCache.get(res.errorOutputId, "wrong-session", res.resolvedCwd); ok {
			t.Fatalf("cached error leaked across sessionID")
		}
		if _, ok := globalOutputCache.get(res.errorOutputId, "probe-big-err", "/other/root"); ok {
			t.Fatalf("cached error leaked across canonicalRoot")
		}
		cachedErr, ok := globalOutputCache.get(res.errorOutputId, "probe-big-err", res.resolvedCwd)
		if !ok || !strings.Contains(cachedErr, "_TAIL") {
			t.Fatalf("expected full cached error to be retrievable in same session/root")
		}
	})

	t.Run("probe_G_non_truncated_stdout_10000_with_sessionId_and_inline_pretty_json", func(t *testing.T) {
		dir := t.TempDir()
		// 9,990 bytes stdout + maxOutputBytes=10000 + sessionId must not overflow 10,000 bytes.
		res := runCodeExec(ExecRequest{
			Code:       `print("N".repeat(9990));`,
			Cwd:        dir,
			ReadOnly:   true,
			MaxOutByte: 10000,
			SessionId:  "probe-exact-10k-session",
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("probe G (9990B stdout + sessionId) exceeded %d bytes: got %d bytes", maxOutByteLimit, len(formatted))
		}
		if !res.Truncated || res.OutputId == "" {
			t.Fatalf("expected 9990B stdout + sessionId at maxOutputBytes=10000 to truncate cleanly with outputId")
		}

		// Inline pretty JSON return value with sessionId still compacts before truncating and stays <= 10,000 bytes.
		prettyItems := make([]map[string]any, 0, 180)
		for i := range 180 {
			prettyItems = append(prettyItems, map[string]any{"file": "pkg/f.go", "line": i + 1, "name": "fn"})
		}
		prettyBytes, err := json.MarshalIndent(map[string]any{"items": prettyItems}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if len(prettyBytes) <= maxOutByteLimit {
			t.Fatalf("expected test fixture pretty JSON > %d bytes, got %d", maxOutByteLimit, len(prettyBytes))
		}
		inlineRes := ExecResult{
			Result:      string(prettyBytes),
			SessionId:   "probe-inline-json-session",
			EditedFiles: []string{"a.go", "b.go"},
			DurationMs:  15,
			maxOut:      maxOutByteLimit,
			resolvedCwd: dir,
		}
		cacheTruncatedInlineResult(&inlineRes, inlineRes.SessionId, dir)
		inlineFormatted := formatExecResult(inlineRes)
		if len(inlineFormatted) > maxOutByteLimit {
			t.Fatalf("probe G (inline pretty JSON) exceeded %d bytes: got %d bytes", maxOutByteLimit, len(inlineFormatted))
		}
		if strings.Contains(inlineFormatted, "\n  \"items\"") {
			t.Fatalf("expected pretty-printed JSON return value to compact before truncating")
		}
	})

	t.Run("probe_H_cached_output_pagination_intermediate_and_final_9996B_page", func(t *testing.T) {
		dir := t.TempDir()
		canonDir, err := resolveCanonicalDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		sessionID := "probe-pagination-session"
		// Build a payload whose remaining tail after an intermediate page is 9,996 bytes.
		fullPayload := strings.Repeat("A", 12000) + strings.Repeat("Z", 9996)
		outID := globalOutputCache.put(fullPayload, sessionID, canonDir)

		// 1. Intermediate page at offset 0 with maxOutputBytes=10000 and sessionId.
		inter := runCodeExec(ExecRequest{
			Cwd:          dir,
			ReadOnly:     true,
			OutputId:     outID,
			OutputOffset: 0,
			MaxOutByte:   10000,
			SessionId:    sessionID,
		})
		if inter.Error != "" {
			t.Fatalf("intermediate page error: %s", inter.Error)
		}
		interFormatted := formatExecResult(inter)
		if len(interFormatted) > maxOutByteLimit {
			t.Fatalf("probe H intermediate page exceeded %d bytes: got %d bytes", maxOutByteLimit, len(interFormatted))
		}

		// 2. Final 9,996-byte slice at offset 12000 with maxOutputBytes=10000 and sessionId.
		var reassembled strings.Builder
		offset := 12000
		pages := 0
		for {
			pages++
			if pages > 4 {
				t.Fatalf("too many pagination steps for 9,996-byte tail")
			}
			page := runCodeExec(ExecRequest{
				Cwd:          dir,
				ReadOnly:     true,
				OutputId:     outID,
				OutputOffset: offset,
				MaxOutByte:   10000,
				SessionId:    sessionID,
			})
			if page.Error != "" {
				t.Fatalf("page %d error: %s", pages, page.Error)
			}
			pf := formatExecResult(page)
			if len(pf) > maxOutByteLimit {
				t.Fatalf("probe H tail page %d exceeded %d bytes: got %d bytes", pages, maxOutByteLimit, len(pf))
			}
			reassembled.WriteString(page.Stdout)
			if !page.Truncated {
				break
			}
			if page.NextOffset <= offset {
				t.Fatalf("pagination did not advance: nextOffset=%d <= offset=%d", page.NextOffset, offset)
			}
			offset = page.NextOffset
		}
		if reassembled.String() != fullPayload[12000:] {
			t.Fatalf("reassembled tail mismatch: got %d bytes, want %d bytes", reassembled.Len(), len(fullPayload[12000:]))
		}
	})
}

func TestUnifiedEnvelopeAssemblerFinalInvariant(t *testing.T) {
	warnings := make([]string, 50)
	checks := make([]string, 50)
	jobs := make([]JobSummary, 20)
	edited := make([]string, 100)
	diffs := make([]string, 25)
	for i := range warnings {
		warnings[i] = fmt.Sprintf("pkg/file_%02d.go:%d: syntax warning %s", i, i+1, strings.Repeat("w", 80))
		checks[i] = fmt.Sprintf("go test ./pkg/p%02d (exit 1): %s", i, strings.Repeat("c", 80))
	}
	for i := range jobs {
		jobs[i] = JobSummary{ID: i + 1, Cmd: "long-running-cmd-" + strings.Repeat("j", 40), ElapsedMs: int64(i * 100)}
	}
	for i := range edited {
		edited[i] = fmt.Sprintf("internal/very/long/path/component/file_%03d.go", i)
	}
	for i := range diffs {
		diffs[i] = fmt.Sprintf("--- a/file_%02d.go\n+++ b/file_%02d.go\n@@ -1,5 +1,5 @@\n-%s\n+%s\n",
			i, i, strings.Repeat("old", 150), strings.Repeat("new", 150))
	}

	cases := []struct {
		name string
		res  ExecResult
	}{
		{
			name: "all_sections_oversized_with_utf8",
			res: ExecResult{
				Stdout:               strings.Repeat("日本語テスト", 3000),
				Result:               strings.Repeat("R", 15000),
				Diffs:                diffs,
				SyntaxWarnings:       warnings,
				FailedChecks:         checks,
				RunningJobs:          jobs,
				CompletedBeforeError: []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8", "s9", "s10"},
				RolledBack:           true,
				DryRun:               true,
				EditedFiles:          edited,
				SessionId:            strings.Repeat("sess-", 50),
				DurationMs:           123456,
				Error:                strings.Repeat("🔥error ", 2000),
				maxOut:               maxOutByteLimit,
			},
		},
		{
			name: "oversized_single_diff_and_stdout",
			res: ExecResult{
				Stdout:      strings.Repeat("X", 12000),
				Diffs:       []string{strings.Repeat("D", 15000)},
				EditedFiles: []string{"huge.go"},
				SessionId:   "s1",
				DurationMs:  9,
				maxOut:      maxOutByteLimit,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			formatted := formatExecResult(tc.res)
			if len(formatted) > maxOutByteLimit {
				t.Fatalf("final invariant violated: len=%d > %d", len(formatted), maxOutByteLimit)
			}
			if !utf8.ValidString(formatted) {
				t.Fatalf("formatted output is not valid UTF-8")
			}
			if !strings.HasSuffix(formatted, "]") {
				t.Fatalf("expected metadata footer at end of formatted output, got tail: %q", formatted[max(0, len(formatted)-80):])
			}
		})
	}
}
