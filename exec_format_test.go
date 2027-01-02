package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"

	"code-mode-mcp/bench"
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
		for _, origLines := range []int{0, 1, 10, 500, 12345} {
			for _, suffix := range suffixes {
				var b strings.Builder
				outputID := "out_0123456789abcdef0123456789abcdef"
				for _, shown := range []int{origLen, origLen / 2} {
					shownLines := origLines / 2
					if shown == origLen {
						shownLines = origLines
					}
					b.Reset()
					writeResultTruncationFooter(&b, outputID, shown, origLen, shownLines, origLines, suffix)
					got := resultTruncationFooterMaxLen(outputID, origLen, origLines, suffix)
					if b.Len() > got {
						t.Fatalf("resultTruncationFooterMaxLen(%d, lines=%d, shown=%d, %q) = %d < actual %d (%q)",
							origLen, origLines, shown, suffix, got, b.Len(), b.String())
					}
					b.Reset()
					writeResultTruncationFooter(&b, "", shown, origLen, shownLines, origLines, suffix)
					gotNoID := resultTruncationFooterMaxLen("", origLen, origLines, suffix)
					if b.Len() > gotNoID {
						t.Fatalf("resultTruncationFooterMaxLen(noID, %d, lines=%d, shown=%d) = %d < actual %d (%q)",
							origLen, origLines, shown, gotNoID, b.Len(), b.String())
					}
				}
			}
		}
	}
}

func TestMultilineReturnTruncationReportsLinesAndPagesLosslessly(t *testing.T) {
	ws := t.TempDir()
	var lines strings.Builder
	for i := 1; i <= 250; i++ {
		fmt.Fprintf(&lines, "line_%03d: payload_%s\n", i, strings.Repeat("x", 32))
	}
	wantFull := lines.String()
	mustWriteFile(t, filepath.Join(ws, "big.txt"), wantFull)

	// 1. Direct multiline string return snaps to line boundary, shows byte+line counts, and pages losslessly.
	res := runCodeExec(ExecRequest{
		Cwd:        ws,
		ReadOnly:   true,
		MaxOutByte: 1600,
		SessionId:  "sess-ml-lines",
		Code:       `fs.read("big.txt")`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	formatted := formatExecResult(res)
	if len(formatted) > 1600 {
		t.Fatalf("formatted multiline return exceeded 1600 bytes: len=%d", len(formatted))
	}
	if !strings.Contains(formatted, "/250 lines (") || !strings.Contains(formatted, "[result truncated: showed ") {
		t.Fatalf("expected byte+line count truncation footer, got:\n%s", formatted)
	}
	if res.resultOutputId == "" {
		t.Fatalf("expected resultOutputId to be cached")
	}
	// Extract displayed prefix before the truncation footer line and verify lossless reconstruction.
	footerIdx := strings.Index(formatted, "[result truncated:")
	if footerIdx < 0 {
		t.Fatalf("missing truncation footer in:\n%s", formatted)
	}
	shownBody := strings.TrimPrefix(formatted[:footerIdx], "=> ")
	if !strings.HasSuffix(shownBody, "\n") {
		t.Fatalf("expected multiline return truncation to snap on newline boundary, tail=%q", shownBody[max(0, len(shownBody)-40):])
	}
	gotFull := shownBody
	offset := len(shownBody)
	for offset < len(wantFull) {
		page := runCodeExec(ExecRequest{
			Cwd:          ws,
			ReadOnly:     true,
			SessionId:    "sess-ml-lines",
			OutputId:     res.resultOutputId,
			OutputOffset: offset,
			MaxOutByte:   1600,
		})
		if page.Error != "" {
			t.Fatalf("paging at offset %d failed: %s", offset, page.Error)
		}
		gotFull += page.Stdout
		if !page.Truncated {
			break
		}
		offset = page.NextOffset
	}
	if gotFull != wantFull {
		t.Fatalf("paged multiline reconstruction mismatch: got len=%d want len=%d", len(gotFull), len(wantFull))
	}

	// 2. Compacted multiline map section includes omitted line + byte counts inside budget.
	resMap := runCodeExec(ExecRequest{
		Cwd:        ws,
		ReadOnly:   true,
		MaxOutByte: 1600,
		SessionId:  "sess-ml-lines",
		Code:       `({ a: fs.read("big.txt"), count: 250 })`,
	})
	if resMap.Error != "" {
		t.Fatalf("unexpected map error: %s", resMap.Error)
	}
	mapFmt := formatExecResult(resMap)
	if len(mapFmt) > 1600 {
		t.Fatalf("formatted map return exceeded 1600 bytes: len=%d", len(mapFmt))
	}
	if !strings.Contains(mapFmt, " lines, +") || !strings.Contains(mapFmt, " bytes)") {
		t.Fatalf("expected compacted multiline map section to report omitted lines and bytes, got:\n%s", mapFmt)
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

func TestWriteExecMetaEditedFilesDiffAwareAndBounded(t *testing.T) {
	t.Run("diffs_present_single_file", func(t *testing.T) {
		got := formatExecResult(ExecResult{
			Diffs:       []string{"a.go (+1 -1)"},
			EditedFiles: []string{"a.go"},
			DurationMs:  5,
		})
		if !strings.HasSuffix(got, "\n[5ms | edited=1 file]") {
			t.Fatalf("expected singular file count footer, got:\n%s", got)
		}
	})

	t.Run("diffs_present_14_files_emits_count", func(t *testing.T) {
		edited := make([]string, 14)
		diffs := make([]string, 14)
		for i := range 14 {
			edited[i] = fmt.Sprintf("internal/service/module_%02d/handler.go", i+1)
			diffs[i] = fmt.Sprintf("%s (+2 -2)", edited[i])
		}
		got := formatExecResult(ExecResult{
			Stdout:      "Updated 14 files",
			Diffs:       diffs,
			EditedFiles: edited,
			DurationMs:  8,
		})
		if !strings.HasSuffix(got, "\n[8ms | edited=14 files]") {
			t.Fatalf("expected count summary footer, got:\n%s", got)
		}
		if strings.Contains(got[strings.LastIndex(got, "\n"):], "handler.go") {
			t.Fatalf("did not expect repeated file paths in footer when diffs are present:\n%s", got)
		}
	})

	t.Run("diff_none_two_files_lists_paths", func(t *testing.T) {
		got := formatExecResult(ExecResult{
			EditedFiles: []string{"a.go", "b.go"},
			DurationMs:  3,
		})
		want := "[3ms | edited=a.go,b.go]"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("diff_none_exact_path_cap_no_suffix", func(t *testing.T) {
		edited := make([]string, maxEditedFooterPaths)
		for i := range maxEditedFooterPaths {
			edited[i] = fmt.Sprintf("f%d.go", i+1)
		}
		got := formatExecResult(ExecResult{
			EditedFiles: edited,
			DurationMs:  4,
		})
		want := "[4ms | edited=f1.go,f2.go,f3.go,f4.go,f5.go,f6.go,f7.go,f8.go]"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("diff_none_50_files_caps_at_8_paths", func(t *testing.T) {
		edited := make([]string, 50)
		for i := range 50 {
			edited[i] = fmt.Sprintf("f%02d.go", i+1)
		}
		got := formatExecResult(ExecResult{
			EditedFiles: edited,
			DurationMs:  6,
		})
		want := "[6ms | edited=f01.go,f02.go,f03.go,f04.go,f05.go,f06.go,f07.go,f08.go (+42 more)]"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("diff_none_byte_cap_before_path_cap", func(t *testing.T) {
		// Each path is 80 bytes: 3 paths + 2 commas = 242 <= 256; 4th path would reach 323 > 256.
		edited := make([]string, 6)
		for i := range 6 {
			edited[i] = fmt.Sprintf("pkg/%s_%02d.go", strings.Repeat("x", 70), i+1)
		}
		got := formatExecResult(ExecResult{
			EditedFiles: edited,
			DurationMs:  7,
		})
		want := fmt.Sprintf("[7ms | edited=%s,%s,%s (+3 more)]", edited[0], edited[1], edited[2])
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("diff_none_first_path_exceeds_byte_cap_falls_back_to_count", func(t *testing.T) {
		longPath := strings.Repeat("a", maxEditedFooterBytes+1)
		gotSingle := formatExecResult(ExecResult{
			EditedFiles: []string{longPath},
			DurationMs:  2,
		})
		if gotSingle != "[2ms | edited=1 file]" {
			t.Fatalf("single oversized path: got %q, want %q", gotSingle, "[2ms | edited=1 file]")
		}

		gotMulti := formatExecResult(ExecResult{
			EditedFiles: []string{longPath, "b.go", "c.go"},
			DurationMs:  2,
		})
		if gotMulti != "[2ms | edited=3 files]" {
			t.Fatalf("multi oversized path: got %q, want %q", gotMulti, "[2ms | edited=3 files]")
		}
	})

	t.Run("50_file_stat_edit_with_7500_stdout_stays_under_cap", func(t *testing.T) {
		dir := t.TempDir()
		code := `for (let i = 1; i <= 50; i++) {
  const name = "pkg/module_" + String(i).padStart(2, "0") + "/handler_service.go";
  fs.write(name, "package mod\nconst Value = " + i + "\n");
}
print("X".repeat(7500));`
		res := runCodeExec(ExecRequest{
			Code:     code,
			Cwd:      dir,
			DiffMode: "stat",
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if len(res.EditedFiles) != 50 {
			t.Fatalf("expected 50 EditedFiles, got %d", len(res.EditedFiles))
		}
		formatted := formatExecResult(res)
		if len(formatted) >= maxOutByteLimit {
			t.Fatalf("expected 50-file stat edit with 7500B stdout to stay under %d bytes, got %d bytes",
				maxOutByteLimit, len(formatted))
		}
		if !strings.Contains(formatted, "edited=50 files]") {
			t.Fatalf("expected footer to contain edited=50 files], got tail: %q", formatted[max(0, len(formatted)-200):])
		}
	})

	t.Run("truncated_stdout_with_diff_none_50_files_stays_under_cap", func(t *testing.T) {
		dir := t.TempDir()
		code := `for (let i = 1; i <= 50; i++) {
  const name = "pkg/very_long_directory_name_" + String(i).padStart(2, "0") + "/handler_service.go";
  fs.write(name, "package mod\nconst Value = " + i + "\n");
}
print("Y".repeat(20000));`
		res := runCodeExec(ExecRequest{
			Code:       code,
			Cwd:        dir,
			DiffMode:   "none",
			MaxOutByte: maxOutByteLimit,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if len(res.EditedFiles) != 50 {
			t.Fatalf("expected full 50 paths in ExecResult.EditedFiles, got %d", len(res.EditedFiles))
		}
		if !res.Truncated {
			t.Fatalf("expected stdout to be truncated")
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("expected truncated diffMode=none 50-file edit to stay <= %d bytes, got %d bytes\ntail: %q",
				maxOutByteLimit, len(formatted), formatted[max(0, len(formatted)-400):])
		}
		if !strings.Contains(formatted, " (+") || !strings.Contains(formatted, " more)]") {
			t.Fatalf("expected bounded (+N more) footer for diffMode=none 50-file edit, got tail: %q",
				formatted[max(0, len(formatted)-400):])
		}
	})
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

func TestRenderExecStdoutBudgetedReTrim(t *testing.T) {
	const outID = "out_0123456789abcdef0123456789abcdef"

	t.Run("recomputes_shown_dropped_and_nextOffset_on_retrim", func(t *testing.T) {
		res := ExecResult{
			Stdout:     strings.Repeat("a", 2000),
			Truncated:  true,
			TotalBytes: 5000,
			ShownBytes: 2000,
			OutputId:   outID,
			NextOffset: 2000,
		}
		budget := 600
		got := renderExecStdoutBudgeted(res, budget)
		if len(got) > budget {
			t.Fatalf("re-trimmed output exceeded budget %d: got %d bytes\n%s", budget, len(got), got)
		}
		idx := strings.Index(got, "\n[truncated:")
		if idx <= 0 {
			t.Fatalf("expected trimmed stdout followed by truncation notice, got:\n%s", got)
		}
		emittedStdout := got[:idx]
		notice := got[idx+1:]
		wantShown := len(emittedStdout)
		wantDropped := res.TotalBytes - wantShown
		wantPrefix := fmt.Sprintf("[truncated: showed %d/%d bytes (%d dropped) | next: code_read({ outputId: %q, outputOffset: %d",
			wantShown, res.TotalBytes, wantDropped, outID, wantShown)
		if !strings.HasPrefix(notice, wantPrefix) {
			t.Fatalf("notice mismatch:\ngot:  %q\nwant prefix: %q", notice, wantPrefix)
		}
	})

	t.Run("preserves_nonzero_outputOffset_on_retrim", func(t *testing.T) {
		res := ExecResult{
			Stdout:       strings.Repeat("b", 1500),
			Truncated:    true,
			TotalBytes:   12000,
			ShownBytes:   1500,
			OutputId:     outID,
			OutputOffset: 5000,
			NextOffset:   6500,
		}
		budget := 550
		got := renderExecStdoutBudgeted(res, budget)
		if len(got) > budget {
			t.Fatalf("re-trimmed output exceeded budget %d: got %d bytes", budget, len(got))
		}
		idx := strings.Index(got, "\n[truncated:")
		if idx <= 0 {
			t.Fatalf("expected trimmed stdout followed by truncation notice, got:\n%s", got)
		}
		wantShown := idx
		wantNext := res.OutputOffset + wantShown
		wantFragment := fmt.Sprintf("showed %d/%d bytes (%d dropped) | next: code_read({ outputId: %q, outputOffset: %d",
			wantShown, res.TotalBytes, res.TotalBytes-wantShown, outID, wantNext)
		if !strings.Contains(got, wantFragment) {
			t.Fatalf("expected notice containing %q, got:\n%s", wantFragment, got)
		}
		wantHint := fmt.Sprintf("outputOffset: %d", wantNext)
		if !strings.Contains(got, wantHint) {
			t.Fatalf("expected continuation hint containing %q, got:\n%s", wantHint, got)
		}
	})

	t.Run("two_pass_converges_when_dropped_digit_width_grows", func(t *testing.T) {
		// Original dropped = 100 (3 digits); after re-trimming to ~40 bytes, dropped = 1000+ (4 digits).
		res := ExecResult{
			Stdout:     strings.Repeat("d", 950),
			Truncated:  true,
			TotalBytes: 1050,
			ShownBytes: 950,
			OutputId:   outID,
			NextOffset: 950,
		}
		var origNotice strings.Builder
		writeExecTruncationNotice(&origNotice, res)
		// Choose a tight budget where pass 1 leaves ~50 bytes so dropped jumps from 3 to 4 digits.
		for delta := 1; delta <= 80; delta++ {
			budget := origNotice.Len() + delta
			got := renderExecStdoutBudgeted(res, budget)
			if len(got) > budget {
				t.Fatalf("delta=%d: output len %d exceeded budget %d\n%s", delta, len(got), budget, got)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("delta=%d: invalid UTF-8 output", delta)
			}
		}
	})

	t.Run("zero_stdout_bytes_fit_does_not_fallback_to_untrimmed_len", func(t *testing.T) {
		res := ExecResult{
			Stdout:     strings.Repeat("z", 1200),
			Truncated:  true,
			TotalBytes: 5000,
			ShownBytes: 1200,
			OutputId:   outID,
			NextOffset: 1200,
		}
		zeroRes := res
		zeroRes.Stdout = ""
		zeroRes.ShownBytes = 0
		zeroRes.NextOffset = 0
		var zeroNotice strings.Builder
		writeExecTruncationNotice(&zeroNotice, zeroRes)

		// Budget equals exact zero-stdout full notice length: zero stdout bytes fit.
		budget := zeroNotice.Len()
		got := renderExecStdoutBudgeted(res, budget)
		if len(got) > budget {
			t.Fatalf("output len %d exceeded budget %d", len(got), budget)
		}
		if !strings.Contains(got, "showed 0/5000 bytes (5000 dropped)") {
			t.Fatalf("expected showed 0/5000 bytes (5000 dropped), got:\n%s", got)
		}
		if !strings.Contains(got, "outputOffset: 0") {
			t.Fatalf("expected outputOffset: 0, got:\n%s", got)
		}
	})

	t.Run("tight_budget_compact_fallback_and_raw_trim", func(t *testing.T) {
		res := ExecResult{
			Stdout:       strings.Repeat("x", 1000),
			Truncated:    true,
			TotalBytes:   4000,
			ShownBytes:   1000,
			OutputId:     outID,
			OutputOffset: 100,
			NextOffset:   1100,
		}

		// Budget smaller than full notice (~125B) but large enough for stdout + compact notice.
		budgetWithStdout := 100
		gotWithStdout := renderExecStdoutBudgeted(res, budgetWithStdout)
		if len(gotWithStdout) > budgetWithStdout {
			t.Fatalf("compact output exceeded budget %d: got %d", budgetWithStdout, len(gotWithStdout))
		}
		idx := strings.Index(gotWithStdout, "\n[truncated | outputId=")
		if idx <= 0 {
			t.Fatalf("expected partial stdout + compact notice, got %q", gotWithStdout)
		}
		wantNext := res.OutputOffset + idx
		wantCompact := fmt.Sprintf("[truncated | outputId=%s nextOffset=%d]\n", outID, wantNext)
		if gotWithStdout[idx+1:] != wantCompact {
			t.Fatalf("compact notice mismatch:\ngot:  %q\nwant: %q", gotWithStdout[idx+1:], wantCompact)
		}

		// Budget only large enough for compact notice with zero stdout bytes.
		minCompact := fmt.Sprintf("[truncated | outputId=%s nextOffset=%d]\n", outID, res.OutputOffset)
		gotNoticeOnly := renderExecStdoutBudgeted(res, len(minCompact))
		if gotNoticeOnly != minCompact {
			t.Fatalf("notice-only compact fallback mismatch:\ngot:  %q\nwant: %q", gotNoticeOnly, minCompact)
		}

		// Budget smaller than even compact notice falls back to raw UTF-8 prefix trim.
		tinyBudget := 20
		gotTiny := renderExecStdoutBudgeted(res, tinyBudget)
		if len(gotTiny) > tinyBudget {
			t.Fatalf("tiny fallback exceeded budget %d: got %d", tinyBudget, len(gotTiny))
		}
		if gotTiny != strings.Repeat("x", tinyBudget-1)+"\n" {
			t.Fatalf("unexpected tiny fallback: %q", gotTiny)
		}

		// Empty stdout with truncated flag also uses compact fallback when full notice doesn't fit.
		emptyRes := res
		emptyRes.Stdout = ""
		emptyRes.ShownBytes = 0
		gotEmptyCompact := renderExecStdoutBudgeted(emptyRes, len(minCompact))
		if gotEmptyCompact != minCompact {
			t.Fatalf("empty-stdout compact fallback mismatch:\ngot:  %q\nwant: %q", gotEmptyCompact, minCompact)
		}
	})

	t.Run("head_plus_tail_retrim_clamps_nextOffset_to_head_len", func(t *testing.T) {
		head := strings.Repeat("H", 400)
		marker := "... [omitted 8000 bytes] ..."
		tail := strings.Repeat("T", 400)
		res := ExecResult{
			Stdout:     head + "\n" + marker + "\n" + tail,
			Truncated:  true,
			TotalBytes: 8800,
			ShownBytes: len(head) + len(tail),
			OutputId:   outID,
			NextOffset: len(head), // head-plus-tail sets NextOffset = len(head)
		}

		// Case 1: Re-trimmed stdout is longer than len(head) (extends into marker/tail):
		// NextOffset must stay clamped at len(head) = 400 so pagination never skips the omitted middle.
		budgetPastHead := 820
		gotPastHead := renderExecStdoutBudgeted(res, budgetPastHead)
		if len(gotPastHead) > budgetPastHead {
			t.Fatalf("past-head output exceeded budget %d: got %d", budgetPastHead, len(gotPastHead))
		}
		idx := strings.Index(gotPastHead, "\n[truncated:")
		if idx <= len(head) {
			t.Fatalf("expected emitted stdout > len(head)=%d, got %d\n%s", len(head), idx, gotPastHead)
		}
		wantPastHead := fmt.Sprintf("showed %d/%d bytes (%d dropped) | next: code_read({ outputId: %q, outputOffset: %d",
			idx, res.TotalBytes, res.TotalBytes-idx, outID, len(head))
		if !strings.Contains(gotPastHead, wantPastHead) {
			t.Fatalf("expected clamped nextOffset=%d in notice (%q), got:\n%s", len(head), wantPastHead, gotPastHead)
		}

		// Case 2: Re-trimmed stdout is shorter than len(head):
		// NextOffset must shrink to len(shown) so pagination resumes right after the shown prefix of head.
		budgetBeforeHead := 450
		gotBeforeHead := renderExecStdoutBudgeted(res, budgetBeforeHead)
		if len(gotBeforeHead) > budgetBeforeHead {
			t.Fatalf("before-head output exceeded budget %d: got %d", budgetBeforeHead, len(gotBeforeHead))
		}
		idx2 := strings.Index(gotBeforeHead, "\n[truncated:")
		if idx2 <= 0 || idx2 >= len(head) {
			t.Fatalf("expected 0 < emitted stdout < len(head)=%d, got %d\n%s", len(head), idx2, gotBeforeHead)
		}
		wantBeforeHead := fmt.Sprintf("showed %d/%d bytes (%d dropped) | next: code_read({ outputId: %q, outputOffset: %d",
			idx2, res.TotalBytes, res.TotalBytes-idx2, outID, idx2)
		if !strings.Contains(gotBeforeHead, wantBeforeHead) {
			t.Fatalf("expected shrunk nextOffset=%d in notice (%q), got:\n%s", idx2, wantBeforeHead, gotBeforeHead)
		}
	})
}

func TestFinalizeExecResultRejectedPromiseAndDiffMetaBudget(t *testing.T) {
	t.Run("rejected_promise_with_large_stdout_sizes_before_truncation", func(t *testing.T) {
		dir := t.TempDir()
		code := `
			for (let i = 0; i < 400; i++) {
				print("line-" + String(i).padStart(4, "0") + ":" + "x".repeat(40));
			}
			return Promise.reject(new Error("async failure: " + "E".repeat(400)));
		`
		res := runCodeExec(ExecRequest{
			Code:       code,
			Cwd:        dir,
			ReadOnly:   true,
			MaxOutByte: maxOutByteLimit,
		})
		if !strings.Contains(res.Error, "Promise rejected:") {
			t.Fatalf("expected rejected promise error, got %q", res.Error)
		}
		if !res.Truncated || res.OutputId == "" || res.NextOffset <= 0 {
			t.Fatalf("expected truncated stdout with outputId and nextOffset, got truncated=%v id=%q nextOffset=%d",
				res.Truncated, res.OutputId, res.NextOffset)
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("formatted output exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
		}
		// Because res.Error was finalized before stdout sizing, formatExecResult should not need to shrink
		// res.ShownBytes / res.NextOffset from what finalizeExecResult computed.
		wantNotice := fmt.Sprintf("showed %d/%d bytes (%d dropped) | next: code_read({ outputId: %q, outputOffset: %d",
			res.ShownBytes, res.TotalBytes, res.TotalBytes-res.ShownBytes, res.OutputId, res.NextOffset)
		if !strings.Contains(formatted, wantNotice) {
			t.Fatalf("expected formatted notice to match finalized offsets (%q), got tail:\n%s",
				wantNotice, formatted[max(0, len(formatted)-700):])
		}
		if !strings.Contains(formatted, "--- error ---\nPromise rejected:") {
			t.Fatalf("expected error block in formatted output, got tail:\n%s", formatted[max(0, len(formatted)-700):])
		}

		// Continuation via code_read at res.NextOffset must succeed and stay within envelope.
		nextPage := runCodeExec(ExecRequest{
			Cwd:          dir,
			ReadOnly:     true,
			OutputId:     res.OutputId,
			OutputOffset: res.NextOffset,
			MaxOutByte:   maxOutByteLimit,
		})
		if nextPage.Error != "" {
			t.Fatalf("continuation page failed: %s", nextPage.Error)
		}
		if len(formatExecResult(nextPage)) > maxOutByteLimit {
			t.Fatalf("continuation page exceeded %d bytes", maxOutByteLimit)
		}
	})

	t.Run("resolved_undefined_and_null_promises_do_not_reserve_result_omission", func(t *testing.T) {
		dir := t.TempDir()
		for _, expr := range []string{"Promise.resolve(undefined)", "Promise.resolve(null)"} {
			res := runCodeExec(ExecRequest{
				Code:       `print("A".repeat(15000)); return ` + expr + `;`,
				Cwd:        dir,
				ReadOnly:   true,
				MaxOutByte: maxOutByteLimit,
			})
			if res.Error != "" {
				t.Fatalf("%s: unexpected error: %s", expr, res.Error)
			}
			if res.Result != nil {
				t.Fatalf("%s: expected nil Result, got %#v", expr, res.Result)
			}
			formatted := formatExecResult(res)
			if len(formatted) > maxOutByteLimit {
				t.Fatalf("%s: exceeded %d bytes: got %d", expr, maxOutByteLimit, len(formatted))
			}
			if strings.Contains(formatted, "[result omitted:") {
				t.Fatalf("%s: did not expect result omitted notice", expr)
			}
		}
	})

	t.Run("diff_present_metadata_budget_uses_compact_edited_count", func(t *testing.T) {
		dir := t.TempDir()
		// Create 6 files with long paths so verbose metadata (~240B) is much larger than compact ("6 files").
		var script strings.Builder
		for i := range 6 {
			rel := fmt.Sprintf("internal/subsystem/component_long_dir_%02d/implementation_file_%02d.txt", i, i)
			abs := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(abs, []byte("before\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&script, "fs.write(%q, \"after\\n\");\n", rel)
		}
		// Print stdout that fits when compact metadata is used, verifying no over-reservation.
		script.WriteString(`print("S".repeat(9000));`)

		res := runCodeExec(ExecRequest{
			Code:       script.String(),
			Cwd:        dir,
			DiffMode:   "stat",
			MaxOutByte: maxOutByteLimit,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if len(res.EditedFiles) != 6 {
			t.Fatalf("expected 6 edited files, got %d", len(res.EditedFiles))
		}
		if len(res.Diffs) == 0 {
			t.Fatalf("expected non-empty diffs")
		}
		verboseMetaLen := execMetaLen(ExecResult{
			DurationMs:  res.DurationMs,
			SessionId:   res.SessionId,
			EditedFiles: res.EditedFiles,
		}, false)
		compactMetaLen := execMetaLen(res, true)
		if verboseMetaLen-compactMetaLen < 150 {
			t.Fatalf("expected verbose meta (%d) to exceed compact meta (%d) by at least 150 bytes", verboseMetaLen, compactMetaLen)
		}

		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("formatted output exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
		}
		if !strings.Contains(formatted, "| edited=6 files]") {
			t.Fatalf("expected compact edited=6 files footer, got tail: %q", formatted[max(0, len(formatted)-120):])
		}
		if res.Truncated {
			t.Fatalf("expected 9000B stdout + stat diffs + compact meta to fit without truncation")
		}
	})
}
func TestCompactInlineObjectPreservesAllKeysAndCachesFullJSON(t *testing.T) {
	dir := t.TempDir()
	exactHits := make([]map[string]any, 0, 70)
	for i := range 70 {
		exactHits = append(exactHits, map[string]any{
			"path":    fmt.Sprintf("internal/account/file_%02d.go", i%21),
			"row":     i*10 + 1,
			"snippet": fmt.Sprintf("func (t *DailyPerformanceTracker) Method%02d(ctx context.Context) error {", i),
			"meta":    map[string]any{"idx": i},
		})
	}
	subOnlyHits := make([]map[string]any, 0, 75)
	for i := range 75 {
		subOnlyHits = append(subOnlyHits, map[string]any{
			"path":    fmt.Sprintf("internal/account/test_%02d_test.go", i%15),
			"row":     i*12 + 5,
			"snippet": `tracker := NewDailyPerformanceTracker("Paper", dir, nil, "")`,
			"meta":    map[string]any{"idx": i},
		})
	}
	exactFiles := make([]string, 0, 21)
	for i := range 21 {
		exactFiles = append(exactFiles, fmt.Sprintf("internal/account/file_%02d.go", i))
	}
	result := map[string]any{
		"collisionHits": map[string]any{"pattern": "DailyStatsTracker", "count": 0, "hits": []any{}},
		"exactCount":    70,
		"exactFiles":    exactFiles,
		"exactHits":     exactHits,
		"lowerHits":     map[string]any{"pattern": "dailyPerformanceTracker", "count": 0, "hits": []any{}},
		"nonGo":         []any{map[string]any{"pattern": "DailyPerformanceTracker", "count": 0, "hits": []any{}}},
		"subCount":      145,
		"subOnlyHits":   subOnlyHits,
	}

	res := ExecResult{
		Result:      result,
		DurationMs:  12,
		maxOut:      defaultMaxOutByte,
		resolvedCwd: dir,
	}
	cacheTruncatedInlineResult(&res, "sess-compact-obj", dir)
	if res.resultOutputId == "" {
		t.Fatalf("expected oversized multi-key object to cache full JSON in resultOutputId")
	}
	formatted := formatExecResult(res)
	if len(formatted) > maxOutByteLimit {
		t.Fatalf("formatted output exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
	}
	if !strings.Contains(formatted, "(all 8 keys preserved)") || !strings.Contains(formatted, "outputOffset: 0") {
		t.Fatalf("expected compacted footer preserving all 8 keys and outputOffset: 0, got tail:\n%s", formatted[max(0, len(formatted)-300):])
	}

	firstLine, _, _ := strings.Cut(formatted, "\n")
	jsonBody := strings.TrimPrefix(firstLine, "=> ")
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonBody), &parsed); err != nil {
		t.Fatalf("compacted inline object must be valid JSON: %v\n%s", err, jsonBody)
	}
	for _, k := range []string{"collisionHits", "exactCount", "exactFiles", "exactHits", "lowerHits", "nonGo", "subCount", "subOnlyHits"} {
		if _, ok := parsed[k]; !ok {
			t.Fatalf("compacted JSON missing top-level key %q", k)
		}
	}
	if parsed["exactCount"] != float64(70) || parsed["subCount"] != float64(145) {
		t.Fatalf("expected scalar counts intact, got exactCount=%v subCount=%v", parsed["exactCount"], parsed["subCount"])
	}
	if gotFiles, ok := parsed["exactFiles"].([]any); !ok || len(gotFiles) != 21 {
		t.Fatalf("expected all 21 exactFiles preserved intact, got %#v", parsed["exactFiles"])
	}
	// Full raw JSON must still be retrievable from cache starting at offset 0.
	cached, ok := globalOutputCache.get(res.resultOutputId, "sess-compact-obj", dir)
	if !ok {
		t.Fatalf("expected cached raw JSON for %q", res.resultOutputId)
	}
	if want := marshalCompactNoEscape(result); cached != want {
		t.Fatalf("cached raw JSON mismatch: got len=%d want len=%d", len(cached), len(want))
	}

	// Verify huge single-line string field alongside small fields compacts as valid JSON.
	singleLineObj := map[string]any{
		"bigBlob": strings.Repeat("token_with_\"quotes\"_and_payload ", 600),
		"ok":      true,
		"count":   42,
		"summary": "all checks passed",
	}
	resSingle := ExecResult{Result: singleLineObj, DurationMs: 5, maxOut: defaultMaxOutByte, resolvedCwd: dir}
	cacheTruncatedInlineResult(&resSingle, "sess-compact-single", dir)
	fmtSingle := formatExecResult(resSingle)
	if len(fmtSingle) > maxOutByteLimit {
		t.Fatalf("compacted single-line string-field output exceeded %d bytes: got %d", maxOutByteLimit, len(fmtSingle))
	}
	lineSingle, _, _ := strings.Cut(fmtSingle, "\n")
	var parsedSingle map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(lineSingle, "=> ")), &parsedSingle); err != nil {
		t.Fatalf("compacted single-line string-field object must be valid JSON: %v", err)
	}
	if parsedSingle["ok"] != true || parsedSingle["count"] != float64(42) || parsedSingle["summary"] != "all checks passed" {
		t.Fatalf("expected sibling small fields intact, got %#v", parsedSingle)
	}
	if big, _ := parsedSingle["bigBlob"].(string); !strings.Contains(big, "... (+") {
		t.Fatalf("expected bigBlob to be trimmed with omitted byte suffix, got len=%d", len(big))
	}

	// Verify huge multiline string field alongside small fields renders unescaped plain-text sections,
	// preserves all sibling fields intact, and caches full unescaped text.
	strObj := map[string]any{
		"bigFile": strings.Repeat("line with \"quotes\" and\ttabs\n", 600),
		"ok":      true,
		"count":   42,
		"summary": "all checks passed",
	}
	resStr := ExecResult{Result: strObj, DurationMs: 5, maxOut: defaultMaxOutByte, resolvedCwd: dir}
	cacheTruncatedInlineResult(&resStr, "sess-compact-str", dir)
	fmtStr := formatExecResult(resStr)
	if len(fmtStr) > maxOutByteLimit {
		t.Fatalf("compacted multiline-field output exceeded %d bytes: got %d", maxOutByteLimit, len(fmtStr))
	}
	for _, want := range []string{"=== bigFile ===\nline with \"quotes\" and\ttabs\n", "ok: true\n", "count: 42\n", "summary: \"all checks passed\"", "... (+", "(all 4 keys preserved)"} {
		if !strings.Contains(fmtStr, want) {
			t.Fatalf("expected %q in multiline section output, got:\n%s", want, fmtStr[:min(600, len(fmtStr))])
		}
	}
	cachedML, ok := globalOutputCache.get(resStr.resultOutputId, "sess-compact-str", dir)
	if !ok || !strings.Contains(cachedML, "=== bigFile ===\n") {
		t.Fatalf("expected full unescaped multiline rendering in cache, got ok=%v len=%d", ok, len(cachedML))
	}
}

func TestFSGrepNonEnumerableHitsAndCountAlias(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.go"), []byte("package demo\nconst A = Foo\nconst B = Foo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
const g = fs.grep("Foo", "*.go");
({
  isArr: Array.isArray(g),
  len: g.length,
  count: g.count,
  sameRef: g.hits === g,
  filtered: g.hits.filter(h => h.line === 3).length,
  keys: Object.keys(g),
  json: JSON.stringify(g),
  direct: g,
});
`,
	})
	if res.Error != "" {
		t.Fatalf("fs.grep hits/count alias failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["isArr"] != true || m["len"] != int64(2) || m["count"] != int64(2) || m["sameRef"] != true || m["filtered"] != int64(1) {
		t.Fatalf("unexpected fs.grep alias properties: %#v", m)
	}
	jsonStr, _ := m["json"].(string)
	if strings.Contains(jsonStr, "hits") || strings.Contains(jsonStr, "count") {
		t.Fatalf("JSON.stringify(fs.grep(...)) must not include non-enumerable hits/count: %s", jsonStr)
	}
	// Returning fs.grep directly must also export cleanly without circularity issues.
	directRes := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: `fs.grep("Foo", "*.go")`})
	if directRes.Error != "" {
		t.Fatalf("returning fs.grep directly failed: %s", directRes.Error)
	}
	if directSlice, ok := directRes.Result.([]any); !ok || len(directSlice) != 2 {
		t.Fatalf("expected direct fs.grep return to export 2-item slice, got %#v", directRes.Result)
	}
}

func refMarshalCompactNoEscape(v any) string {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprintf("[unserializable %T]", v)
	}
	return strings.TrimRight(sb.String(), "\n")
}

type testCustomMarshaler struct {
	Tag string
}

func (c testCustomMarshaler) MarshalJSON() ([]byte, error) {
	return []byte(`{"custom":"` + c.Tag + `"}`), nil
}

func TestMarshalCompactNoEscapeDifferentialParity(t *testing.T) {
	// Build a string containing every ASCII control byte 0x00..0x1f plus 0x7f.
	var ctrlBuf strings.Builder
	for b := range 0x20 {
		ctrlBuf.WriteByte(byte(b))
	}
	ctrlBuf.WriteByte(0x7f)

	sharedLeaf := map[string]any{"v": 42, "tag": "shared"}
	sharedSlice := []any{"x", 1, true}

	type fallbackStruct struct {
		A int    `json:"a"`
		B string `json:"b"`
	}

	var nilAnySlice []any
	var nilMapSlice []map[string]any
	var nilStrSlice []string
	var nilMap map[string]any

	cases := []struct {
		name string
		val  any
	}{
		{name: "nil", val: nil},
		{name: "bool_true", val: true},
		{name: "bool_false", val: false},
		{name: "int_zero", val: 0},
		{name: "int_neg", val: -42},
		{name: "int64_max", val: int64(math.MaxInt64)},
		{name: "int64_min", val: int64(math.MinInt64)},
		{name: "uint64_max", val: uint64(math.MaxUint64)},
		{name: "int32", val: int32(-123456)},
		{name: "uint32", val: uint32(123456)},
		{name: "float64_zero", val: 0.0},
		{name: "float64_neg_zero", val: math.Copysign(0, -1)},
		{name: "float64_normal", val: 3.141592653589793},
		{name: "float64_small_e_minus_9", val: 1e-9},
		{name: "float64_small_e_minus_7", val: 1.25e-7},
		{name: "float64_boundary_e_minus_6", val: 1e-6},
		{name: "float64_large_e20", val: 1e20},
		{name: "float64_boundary_e21", val: 1e21},
		{name: "float64_large_neg", val: -9.87654321e25},
		{name: "float32_small", val: float32(1e-7)},
		{name: "float32_normal", val: float32(1.5)},
		{name: "float64_nan", val: math.NaN()},
		{name: "float64_pos_inf", val: math.Inf(1)},
		{name: "float64_neg_inf", val: math.Inf(-1)},
		{name: "float32_nan", val: float32(math.NaN())},
		{name: "string_empty", val: ""},
		{name: "string_quotes_backslashes", val: `say "hi" \ path\to\file`},
		{name: "string_control_bytes", val: ctrlBuf.String()},
		{name: "string_html_chars", val: `<script>a & b > c</script>`},
		{name: "string_line_separators", val: "before\u2028middle\u2029after"},
		{name: "string_invalid_utf8", val: "ok\xff\xfe\x80end"},
		{name: "string_multibyte_utf8", val: "héllo 🚀 日本語"},
		{name: "nil_any_slice", val: nilAnySlice},
		{name: "empty_any_slice", val: []any{}},
		{name: "nil_map_slice", val: nilMapSlice},
		{name: "empty_map_slice", val: []map[string]any{}},
		{name: "nil_str_slice", val: nilStrSlice},
		{name: "empty_str_slice", val: []string{}},
		{name: "str_slice", val: []string{"a<b", "c\nd", "\u2028"}},
		{name: "nil_map", val: nilMap},
		{name: "empty_map", val: map[string]any{}},
		{
			name: "nested_unsorted_map_and_slices",
			val: map[string]any{
				"z":      1,
				"a":      []any{nil, true, false, -0.0, "a\"b\\c\n\t<>&\u2028\u2029\xff", map[string]any{"k2": 2, "k1": 1}},
				"m":      []map[string]any{{"b": 2, "a": 1}, nil, {}},
				"shared": []any{sharedLeaf, sharedLeaf, sharedSlice, sharedSlice},
				"many": map[string]any{
					"k19": 19, "k02": 2, "k15": 15, "k01": 1, "k18": 18, "k03": 3,
					"k17": 17, "k04": 4, "k16": 16, "k05": 5, "k14": 14, "k06": 6,
					"k13": 13, "k07": 7, "k12": 12, "k08": 8, "k11": 11, "k09": 9,
					"k10": 10, "k00": 0,
				},
			},
		},
		{name: "nested_nan_in_map", val: map[string]any{"ok": 1, "bad": math.NaN()}},
		{name: "nested_inf_in_slice", val: []any{1, math.Inf(-1)}},
		{name: "fallback_struct", val: fallbackStruct{A: 7, B: "<hi>"}},
		{name: "fallback_time", val: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		{name: "fallback_custom_marshaler", val: map[string]any{"c": testCustomMarshaler{Tag: "ok"}}},
		{name: "fallback_unserializable_chan", val: make(chan int)},
		{name: "fallback_nested_chan", val: map[string]any{"ch": make(chan int)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := marshalCompactNoEscape(tc.val)
			want := refMarshalCompactNoEscape(tc.val)
			if got != want {
				t.Fatalf("parity mismatch for %s:\n got: %q\nwant: %q", tc.name, got, want)
			}
		})
	}
}

func TestMarshalCompactNoEscapeCyclesAndPointers(t *testing.T) {
	// Verify unsafe pointer extraction matches reflect.Value.Pointer() on this Go toolchain.
	m := map[string]any{"a": 1}
	gotMapPtr := *(*uintptr)(unsafe.Pointer(&m))
	if wantMapPtr := reflect.ValueOf(m).Pointer(); gotMapPtr != wantMapPtr {
		t.Fatalf("map pointer mismatch: got %#x, want %#x", gotMapPtr, wantMapPtr)
	}
	s := []any{1}
	gotSlicePtr := uintptr(unsafe.Pointer(unsafe.SliceData(s)))
	if wantSlicePtr := reflect.ValueOf(s).Pointer(); gotSlicePtr != wantSlicePtr {
		t.Fatalf("slice pointer mismatch: got %#x, want %#x", gotSlicePtr, wantSlicePtr)
	}

	// Direct map cycle.
	cm := map[string]any{}
	cm["self"] = cm
	if got := marshalCompactNoEscape(cm); got != "[unserializable map[string]interface {}]" {
		t.Fatalf("cyclic map: got %q", got)
	}

	// Direct slice cycle.
	cs := make([]any, 1)
	cs[0] = cs
	if got := marshalCompactNoEscape(cs); got != "[unserializable []interface {}]" {
		t.Fatalf("cyclic slice: got %q", got)
	}

	// Indirect map -> slice -> map cycle.
	im := map[string]any{}
	is := []any{im}
	im["list"] = is
	if got := marshalCompactNoEscape(im); got != "[unserializable map[string]interface {}]" {
		t.Fatalf("indirect map cycle: got %q", got)
	}
	if got := marshalCompactNoEscape(is); got != "[unserializable []interface {}]" {
		t.Fatalf("indirect slice cycle: got %q", got)
	}
}

func TestMarshalCompactNoEscapeBoundedAndPoolCap(t *testing.T) {
	obj := map[string]any{"a": 1, "b": "hello", "c": []any{1, 2, 3}}
	full := marshalCompactNoEscape(obj)

	if got, ok := marshalCompactNoEscapeBounded(obj, len(full)); !ok || got != full {
		t.Fatalf("exact budget: got (%q, %v), want (%q, true)", got, ok, full)
	}
	if got, ok := marshalCompactNoEscapeBounded(obj, len(full)-1); ok || got != "" {
		t.Fatalf("budget len-1: got (%q, %v), want (\"\", false)", got, ok)
	}
	if got, ok := marshalCompactNoEscapeBounded(obj, 0); ok || got != "" {
		t.Fatalf("budget 0: got (%q, %v), want (\"\", false)", got, ok)
	}
	if got, ok := marshalCompactNoEscapeBounded(math.NaN(), 100); !ok || got != "[unserializable float64]" {
		t.Fatalf("bounded unserializable: got (%q, %v)", got, ok)
	}
	if got, ok := marshalCompactNoEscapeBounded(math.NaN(), 5); ok || got != "" {
		t.Fatalf("bounded unserializable tight budget: got (%q, %v)", got, ok)
	}

	// Verify pool discards buffers larger than compactJSONPoolMaxBufCap.
	e := getCompactJSONEncoder(0)
	e.buf.Grow(compactJSONPoolMaxBufCap + 4096)
	if e.buf.Cap() <= compactJSONPoolMaxBufCap {
		t.Fatalf("expected buffer cap > %d, got %d", compactJSONPoolMaxBufCap, e.buf.Cap())
	}
	putCompactJSONEncoder(e)
	e2 := getCompactJSONEncoder(0)
	defer putCompactJSONEncoder(e2)
	if e2.buf.Cap() > compactJSONPoolMaxBufCap {
		t.Fatalf("expected oversized buffer to be discarded from pool, got cap=%d", e2.buf.Cap())
	}
}

func TestCompactJSONAnySliceFastPath(t *testing.T) {
	items := make([]any, 200)
	for i := range items {
		items[i] = map[string]any{"id": i, "name": fmt.Sprintf("item_%03d", i)}
	}
	out := compactJSONValueToBudget(items, 400, 0)
	if len(out) > 400 {
		t.Fatalf("compacted []any exceeded budget: len=%d > 400", len(out))
	}
	var parsed []any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("compacted []any must be valid JSON: %v\nout=%s", err, out)
	}
	if len(parsed) < 3 {
		t.Fatalf("expected head, marker, and tail elements, got %d items: %s", len(parsed), out)
	}
}

func estimateTestCodeTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	// Mirrors bench.EstimateTokens (BPE-like code token estimator).
	tokens := 0
	i := 0
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			start := i
			for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
				i++
			}
			run := i - start
			tokens += (run + 3) / 4
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			start := i
			for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= '0' && s[i] <= '9') || s[i] == '_') {
				i++
			}
			run := i - start
			tokens += (run + 5) / 6
			continue
		}
		i++
		tokens++
	}
	return tokens
}

func TestExecFormatMultilineCodeArraysPlainTextAndTokenSavings(t *testing.T) {
	dir := t.TempDir()
	fileA := `package demo

import "fmt"

func ComputeTotal(items []int, taxRate float64) (int, error) {
	sum := 0
	for _, v := range items {
		if v < 0 {
			return 0, fmt.Errorf("negative item: %d", v)
		}
		sum += v
	}
	return int(float64(sum) * (1.0 + taxRate)), nil
}

func FormatReceipt(label string, total int) string {
	return fmt.Sprintf("label=%q\ttotal=%d\n", label, total)
}
`
	fileB := `package demo

import "strings"

func AuditLog(action, actor string) string {
	msg := strings.TrimSpace(action) + ":" + strings.TrimSpace(actor)
	if msg == ":" {
		return "empty"
	}
	return "audit(" + msg + ")"
}

func ProcessOrder(actor string) string {
	return AuditLog("order.create", actor)
}
`
	if err := os.WriteFile(filepath.Join(dir, "calc.go"), []byte(fileA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "audit.go"), []byte(fileB), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		code       string
		wantSubstr []string
		minSavePct float64
	}{
		{
			name: "fs.readMany_direct",
			code: `fs.readMany(["calc.go", "audit.go", "missing.go"])`,
			wantSubstr: []string{
				"=== calc.go (",
				"=== audit.go (",
				"=== missing.go (exists=false",
				`return fmt.Sprintf("label=%q\ttotal=%d\n", label, total)`,
			},
			minSavePct: 11.9,
		},
		{
			name: "fs.readFn_batch_direct",
			code: `fs.readFn("calc.go", ["ComputeTotal", "FormatReceipt", "NoSuchFunc"])`,
			wantSubstr: []string{
				"=== calc.go:ComputeTotal (",
				"=== calc.go:FormatReceipt (",
				"=== calc.go:NoSuchFunc (found=false",
				"func ComputeTotal(items []int, taxRate float64)",
			},
			minSavePct: 11.9,
		},
		{
			name: "fs.grepFn_direct",
			code: `fs.grepFn("AuditLog\\(", "*.go")`,
			wantSubstr: []string{
				"=== audit.go:AuditLog (",
				"=== audit.go:ProcessOrder (",
				"hits=",
				`return AuditLog("order.create", actor)`,
			},
			minSavePct: 11.9,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: tc.code})
			if res.Error != "" {
				t.Fatalf("code_read failed: %s", res.Error)
			}
			formatted := formatExecResult(res)
			if len(formatted) > maxOutByteLimit {
				t.Fatalf("formatted output exceeded %d bytes: %d", maxOutByteLimit, len(formatted))
			}
			rendered := renderInlineResult(res.Result)
			escapedJSON := marshalCompactNoEscape(res.Result)
			if strings.HasPrefix(rendered, "[{") {
				t.Fatalf("expected plain-text section rendering, got JSON:\n%s", rendered[:min(200, len(rendered))])
			}
			for _, want := range tc.wantSubstr {
				if !strings.Contains(rendered, want) {
					t.Fatalf("expected %q in rendered output:\n%s", want, rendered)
				}
			}
			// Verify real newlines rather than JSON-escaped line breaks.
			if strings.Contains(rendered, `;\n`) || strings.Contains(rendered, `{\n`) || strings.Contains(rendered, `}\n`) {
				t.Fatalf("unexpected JSON-escaped newlines in plain-text rendering:\n%s", rendered)
			}
			jsonTok := estimateTestCodeTokens(escapedJSON)
			plainTok := estimateTestCodeTokens(rendered)
			savePct := 100.0 * float64(jsonTok-plainTok) / float64(jsonTok)
			if savePct < tc.minSavePct {
				t.Fatalf("expected >= %.1f%% token savings over escaped JSON, got %.1f%% (%d -> %d tokens)",
					tc.minSavePct, savePct, jsonTok, plainTok)
			}
		})
	}
}

func TestExecFormatTypedSlicesAndNonMultilinePreservation(t *testing.T) {
	body := strings.Repeat("\tfmt.Println(\"hello\")\n", 10)

	// Typed Go slices of structs should render as plain text.
	if out := renderInlineResult([]readManyResult{{Path: "a.go", Exists: true, StartLine: 1, EndLine: 10, Text: body}}); !strings.HasPrefix(out, "=== a.go (L1-10) ===\n") {
		t.Fatalf("expected plain-text rendering for []readManyResult, got:\n%s", out)
	}
	if out := renderInlineResult([]readFnResult{{Found: true, File: "a.go", Symbol: "Run", Receiver: "(*Svc)", StartLine: 5, EndLine: 15, Text: body}}); !strings.HasPrefix(out, "=== a.go:(*Svc).Run (L5-15) ===\n") {
		t.Fatalf("expected plain-text rendering for []readFnResult, got:\n%s", out)
	}
	if out := renderInlineResult([]grepFnEntry{{Found: true, File: "a.go", Symbol: "Run", StartLine: 5, EndLine: 15, HitLines: []int{7, 11}, Text: body}}); !strings.HasPrefix(out, "=== a.go:Run (L5-15, hits=7,11) ===\n") {
		t.Fatalf("expected plain-text rendering for []grepFnEntry, got:\n%s", out)
	}

	// Custom Go struct slice (reflection fallback).
	type customDoc struct {
		Path string `json:"path"`
		Text string `json:"text"`
		Tag  string `json:"tag"`
	}
	customOut := renderInlineResult([]customDoc{{Path: "doc.txt", Text: body, Tag: "v1"}})
	if !strings.Contains(customOut, "=== doc.txt (tag=\"v1\") ===\n") {
		t.Fatalf("expected plain-text rendering for custom struct slice, got:\n%s", customOut)
	}

	// Map slice with custom extra keys preserves extra metadata.
	mapOut := renderInlineResult([]map[string]any{{"path": "b.go", "role": "core", "text": body}})
	if !strings.Contains(mapOut, "=== b.go (role=\"core\") ===\n") {
		t.Fatalf("expected custom map metadata preserved in header, got:\n%s", mapOut)
	}

	// Generic non-multiline slices and <120B multiline slices must remain valid compact JSON.
	nonMLCases := []any{
		[]map[string]any{{"id": 1, "label": "single line hit"}},
		[]readManyResult{{Path: "tiny.go", Exists: true, Text: "a\nb\n"}},
		[]string{"a.go", "b.go", "c.go"},
		[]int{1, 2, 3, 4},
	}
	for i, val := range nonMLCases {
		got := renderInlineResult(val)
		var parsed any
		if err := json.Unmarshal([]byte(got), &parsed); err != nil {
			t.Fatalf("case %d: expected valid compact JSON for non-multiline slice, got err=%v out=%q", i, err, got)
		}
	}
}

func TestExecFormatOversizedMultilineSliceCompactionAndCaching(t *testing.T) {
	dir := t.TempDir()

	// Case 1: 4 large files -> all 4 headers preserved, bodies trimmed on newline boundaries.
	largeFiles := make([]readManyResult, 4)
	for i := range largeFiles {
		var sb strings.Builder
		for ln := 1; ln <= 180; ln++ {
			fmt.Fprintf(&sb, "func File%dLine%03d() { println(\"payload_%d_%03d\") }\n", i, ln, i, ln)
		}
		largeFiles[i] = readManyResult{
			Path:      fmt.Sprintf("pkg/file_%d.go", i),
			Exists:    true,
			StartLine: 1,
			EndLine:   180,
			Text:      sb.String(),
		}
	}
	resFew := ExecResult{Result: largeFiles, DurationMs: 8, maxOut: defaultMaxOutByte, resolvedCwd: dir}
	cacheTruncatedInlineResult(&resFew, "sess-ml-few", dir)
	if resFew.resultOutputId == "" {
		t.Fatalf("expected oversized multiline slice to cache full output in resultOutputId")
	}
	fmtFew := formatExecResult(resFew)
	if len(fmtFew) > maxOutByteLimit {
		t.Fatalf("oversized multiline slice exceeded %d bytes: got %d", maxOutByteLimit, len(fmtFew))
	}
	for i := range largeFiles {
		hdr := fmt.Sprintf("=== pkg/file_%d.go (L1-180) ===", i)
		if !strings.Contains(fmtFew, hdr) {
			t.Fatalf("expected header %q preserved in compacted output", hdr)
		}
	}
	for _, want := range []string{"... (+", "bytes)", "(all 4 items preserved)", "outputOffset: 0"} {
		if !strings.Contains(fmtFew, want) {
			t.Fatalf("expected %q in compacted multiline slice output, tail:\n%s", want, fmtFew[max(0, len(fmtFew)-300):])
		}
	}
	cachedFew, ok := globalOutputCache.get(resFew.resultOutputId, "sess-ml-few", dir)
	if !ok || cachedFew != renderInlineResult(largeFiles) {
		t.Fatalf("expected full uncompacted plain-text rendering in cache, ok=%v len=%d", ok, len(cachedFew))
	}

	// Case 2: 120 files -> leading items preserved with omitted count marker and footer.
	manyFiles := make([]readManyResult, 120)
	for i := range manyFiles {
		manyFiles[i] = readManyResult{
			Path:      fmt.Sprintf("pkg/mod_%03d.go", i),
			Exists:    true,
			StartLine: 1,
			EndLine:   10,
			Text:      strings.Repeat(fmt.Sprintf("const Item%03d = \"value_%03d\"\n", i, i), 8),
		}
	}
	resMany := ExecResult{Result: manyFiles, DurationMs: 9, maxOut: defaultMaxOutByte, resolvedCwd: dir}
	cacheTruncatedInlineResult(&resMany, "sess-ml-many", dir)
	fmtMany := formatExecResult(resMany)
	if len(fmtMany) > maxOutByteLimit {
		t.Fatalf("oversized 120-item multiline slice exceeded %d bytes: got %d", maxOutByteLimit, len(fmtMany))
	}
	for _, want := range []string{"=== pkg/mod_000.go (L1-10) ===", "... (+", "more items)", "/120 items shown)", "outputOffset: 0"} {
		if !strings.Contains(fmtMany, want) {
			t.Fatalf("expected %q in compacted 120-item output, tail:\n%s", want, fmtMany[max(0, len(fmtMany)-300):])
		}
	}
	cachedMany, ok := globalOutputCache.get(resMany.resultOutputId, "sess-ml-many", dir)
	if !ok || !strings.Contains(cachedMany, "=== pkg/mod_119.go (L1-10) ===") {
		t.Fatalf("expected full 120-item rendering in cache, ok=%v len=%d", ok, len(cachedMany))
	}
}

func TestExecFormatOversizedNonMultilineSliceCompactionAndCaching(t *testing.T) {
	dir := t.TempDir()

	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
			var out = [];
			for (var i = 0; i < 220; i++) {
				out.push({ id: i + 1, label: "item_" + i, payload: "some_long_identifier_value_" + i + "_for_json_slice_overflow", meta: { idx: i } });
			}
			out
		`,
	})
	if res.Error != "" {
		t.Fatalf("generic slice script failed: %s", res.Error)
	}
	if res.resultOutputId == "" {
		t.Fatalf("expected oversized generic slice to cache full JSON in resultOutputId")
	}
	formatted := formatExecResult(res)
	if len(formatted) > maxOutByteLimit {
		t.Fatalf("compacted generic slice output exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
	}
	if !strings.Contains(formatted, "items shown)") || !strings.Contains(formatted, "outputOffset: 0") {
		t.Fatalf("expected slice compaction footer with items shown and outputOffset: 0, tail:\n%s", formatted[max(0, len(formatted)-300):])
	}
	firstLine, _, _ := strings.Cut(formatted, "\n")
	jsonBody := strings.TrimPrefix(firstLine, "=> ")
	var parsed []any
	if err := json.Unmarshal([]byte(jsonBody), &parsed); err != nil {
		t.Fatalf("compacted top-level generic slice must be valid JSON array: %v\n%s", err, jsonBody[:min(300, len(jsonBody))])
	}
	if len(parsed) < 3 {
		t.Fatalf("expected head + omitted marker + tail items, got len=%d", len(parsed))
	}
	hasMarker := false
	for _, item := range parsed {
		if s, ok := item.(string); ok && strings.HasPrefix(s, "... (+") && strings.HasSuffix(s, " more items)") {
			hasMarker = true
			break
		}
	}
	if !hasMarker {
		t.Fatalf("expected '... (+N more items)' marker in compacted JSON slice, got: %#v", parsed)
	}
	// Head and tail items must both be present.
	firstItem, _ := parsed[0].(map[string]any)
	lastItem, _ := parsed[len(parsed)-1].(map[string]any)
	if firstItem["id"] != float64(1) || lastItem["id"] != float64(220) {
		t.Fatalf("expected head id=1 and tail id=220, got head=%v tail=%v", firstItem["id"], lastItem["id"])
	}
	// Full JSON must be cached under outputId.
	cached, ok := globalOutputCache.get(res.resultOutputId, res.SessionId, dir)
	if !ok || cached != marshalCompactNoEscape(res.Result) {
		t.Fatalf("expected full compact JSON in cache, ok=%v len=%d", ok, len(cached))
	}
}

func TestExecFormatOversizedSearchSliceCompactionAndCaching(t *testing.T) {
	dir := t.TempDir()
	var sb strings.Builder
	sb.WriteString("package demo\n")
	for i := range 260 {
		fmt.Fprintf(&sb, "const TargetMatch_%03d = \"some_long_identifier_value_%03d_for_grep_overflow\"\n", i, i)
	}
	if err := os.WriteFile(filepath.Join(dir, "many_hits.go"), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `fs.grep("TargetMatch_", "*.go", { maxHits: 260 })`,
	})
	if res.Error != "" {
		t.Fatalf("fs.grep failed: %s", res.Error)
	}
	if res.resultOutputId == "" {
		t.Fatalf("expected oversized fs.grep slice to cache full plain text in resultOutputId")
	}
	formatted := formatExecResult(res)
	if len(formatted) > maxOutByteLimit {
		t.Fatalf("compacted fs.grep output exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
	}
	for _, want := range []string{"=> many_hits.go:\n2: const TargetMatch_000", "... (+", " more items)\nmany_hits.go:\n", "261: const TargetMatch_259", "items shown)", "outputOffset: 0"} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("expected %q in compacted fs.grep plain-text output, got:\nhead:\n%s\ntail:\n%s",
				want, formatted[:min(400, len(formatted))], formatted[max(0, len(formatted)-400):])
		}
	}
	cached, ok := globalOutputCache.get(res.resultOutputId, res.SessionId, dir)
	if !ok || cached != renderInlineResult(res.Result) {
		t.Fatalf("expected full plain-text rendering in cache, ok=%v len=%d", ok, len(cached))
	}
	if !strings.HasPrefix(cached, "many_hits.go:\n2: ") || !strings.Contains(cached, "261: const TargetMatch_259") {
		t.Fatalf("expected full cached plain-text output to contain first and last hits")
	}

	// Also verify oversized fs.symbols, fs.grepMany, and fs.callers compact within budget.
	syms := make([]map[string]any, 260)
	for i := range syms {
		syms[i] = map[string]any{
			"name":      fmt.Sprintf("HandleOperation_%03d", i),
			"kind":      "func",
			"line":      i*10 + 1,
			"endLine":   i*10 + 8,
			"signature": fmt.Sprintf("func HandleOperation_%03d(ctx context.Context, req *Request) error", i),
		}
	}
	resSyms := ExecResult{Result: syms, DurationMs: 3, maxOut: defaultMaxOutByte, resolvedCwd: dir}
	cacheTruncatedInlineResult(&resSyms, "sess-syms", dir)
	fmtSyms := formatExecResult(resSyms)
	if len(fmtSyms) > maxOutByteLimit {
		t.Fatalf("compacted fs.symbols exceeded %d bytes: got %d", maxOutByteLimit, len(fmtSyms))
	}
	for _, want := range []string{"func HandleOperation_000 L1-8:", "... (+", " more items)\n", "func HandleOperation_259 L2591-2598:", "items shown)"} {
		if !strings.Contains(fmtSyms, want) {
			t.Fatalf("expected %q in compacted fs.symbols output", want)
		}
	}

	callers := make([]*callerEntry, 180)
	for i := range callers {
		callers[i] = &callerEntry{
			File:      fmt.Sprintf("pkg/svc_%03d.go", i),
			Caller:    fmt.Sprintf("RunWorker_%03d", i),
			Receiver:  "(*Service)",
			StartLine: 10,
			EndLine:   40,
			HitLines:  []int{15, 22},
			Snippets:  []string{fmt.Sprintf("s.targetCall(%03d, \"long_payload_string_for_compaction\")", i)},
		}
	}
	resCallers := ExecResult{Result: callers, DurationMs: 3, maxOut: defaultMaxOutByte, resolvedCwd: dir}
	cacheTruncatedInlineResult(&resCallers, "sess-callers", dir)
	fmtCallers := formatExecResult(resCallers)
	if len(fmtCallers) > maxOutByteLimit {
		t.Fatalf("compacted fs.callers exceeded %d bytes: got %d", maxOutByteLimit, len(fmtCallers))
	}
	for _, want := range []string{"pkg/svc_000.go:(*Service).RunWorker_000 L10-40 hits=15,22", "... (+", " more items)\n", "pkg/svc_179.go:(*Service).RunWorker_179 L10-40 hits=15,22", "items shown)"} {
		if !strings.Contains(fmtCallers, want) {
			t.Fatalf("expected %q in compacted fs.callers output", want)
		}
	}
}

func TestExecFormatOversizedSingleKeyMapCompaction(t *testing.T) {
	dir := t.TempDir()

	// Case 1: Single-key map wrapping a large generic (non-search, non-tabular) slice.
	hits := make([]map[string]any, 0, 200)
	for i := range 200 {
		hits = append(hits, map[string]any{
			"path":    fmt.Sprintf("pkg/file_%02d.go", i%20),
			"row":     i + 1,
			"snippet": fmt.Sprintf("callSite(%03d, \"payload_string_for_compaction\")", i),
			"meta":    map[string]any{"idx": i},
		})
	}
	resSliceMap := ExecResult{
		Result:      map[string]any{"hits": hits},
		DurationMs:  5,
		maxOut:      defaultMaxOutByte,
		resolvedCwd: dir,
	}
	cacheTruncatedInlineResult(&resSliceMap, "sess-1key-slice", dir)
	fmtSliceMap := formatExecResult(resSliceMap)
	if len(fmtSliceMap) > maxOutByteLimit {
		t.Fatalf("compacted single-key slice map exceeded %d bytes: got %d", maxOutByteLimit, len(fmtSliceMap))
	}
	if !strings.Contains(fmtSliceMap, "(1 key preserved)") || !strings.Contains(fmtSliceMap, "outputOffset: 0") {
		t.Fatalf("expected (1 key preserved) and outputOffset: 0, tail:\n%s", fmtSliceMap[max(0, len(fmtSliceMap)-300):])
	}
	line1, _, _ := strings.Cut(fmtSliceMap, "\n")
	var parsed map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line1, "=> ")), &parsed); err != nil {
		t.Fatalf("compacted single-key slice map must be valid JSON: %v", err)
	}
	if _, ok := parsed["hits"]; !ok {
		t.Fatalf("expected 'hits' key preserved, got %#v", parsed)
	}

	// Case 2: Single-key map wrapping a huge multiline string.
	resMLMap := ExecResult{
		Result:      map[string]any{"source": strings.Repeat("func Sample() { println(\"ok\") }\n", 500)},
		DurationMs:  4,
		maxOut:      defaultMaxOutByte,
		resolvedCwd: dir,
	}
	cacheTruncatedInlineResult(&resMLMap, "sess-1key-ml", dir)
	fmtMLMap := formatExecResult(resMLMap)
	if len(fmtMLMap) > maxOutByteLimit {
		t.Fatalf("compacted single-key multiline map exceeded %d bytes: got %d", maxOutByteLimit, len(fmtMLMap))
	}
	for _, want := range []string{"=> === source ===\n", "... (+", "bytes)", "(1 key preserved)", "outputOffset: 0"} {
		if !strings.Contains(fmtMLMap, want) {
			t.Fatalf("expected %q in compacted single-key multiline map, got:\n%s", want, fmtMLMap[:min(300, len(fmtMLMap))])
		}
	}
	cachedML, ok := globalOutputCache.get(resMLMap.resultOutputId, "sess-1key-ml", dir)
	if !ok || !strings.HasPrefix(cachedML, "=== source ===\n") {
		t.Fatalf("expected full unescaped multiline map in cache, ok=%v len=%d", ok, len(cachedML))
	}
}


func TestExecFormatMultilineSlicePreservesExtraKeysAndZeroFields(t *testing.T) {
	body := strings.Repeat("\tfmt.Println(\"line\")\n", 10)
	longNote := strings.Repeat("abcdefghij", 15) // 150 bytes (>80B)
	symMap := []any{
		map[string]any{
			"file":      "svc.go",
			"name":      "Handle",
			"line":      10,
			"endLine":   25,
			"signature": "func Handle(ctx context.Context) error",
			"notes":     longNote,
			"text":      body,
		},
	}
	rendered := renderInlineResult(symMap)
	for _, want := range []string{"=== svc.go:Handle (L10-25", "signature=\"func Handle(ctx context.Context) error\"", longNote} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("expected %q preserved without truncation in rendered output:\n%s", want, rendered)
		}
	}

	type zeroCheck struct {
		Path  string `json:"path"`
		Text  string `json:"text"`
		Count int    `json:"count"`
		Ok    bool   `json:"ok"`
		Skip  string `json:"skip,omitempty"`
	}
	zeroRendered := renderInlineResult([]zeroCheck{{Path: "z.go", Text: body, Count: 0, Ok: false}})
	for _, want := range []string{"count=0", "ok=false"} {
		if !strings.Contains(zeroRendered, want) {
			t.Fatalf("expected non-omitempty zero field %q in rendered output:\n%s", want, zeroRendered)
		}
	}
	if strings.Contains(zeroRendered, "skip=") {
		t.Fatalf("unexpected omitempty zero field in rendered output:\n%s", zeroRendered)
	}
}

func TestCompactPrettyJSONStringParityWithStdlib(t *testing.T) {
	deepValid := strings.Repeat("[", 80) + "1" + strings.Repeat("]", 80)
	deepTooDeep := strings.Repeat("[", maxJSONNestingDepth+5) + "1" + strings.Repeat("]", maxJSONNestingDepth+5)

	inputs := []string{
		// Valid pretty-printed JSON objects and arrays
		"{\n  \"a\": 1,\n  \"b\": true,\n  \"c\": false,\n  \"d\": null\n}\n",
		"[\n  0,\n  -0,\n  123,\n  -456,\n  0.5,\n  -0.125,\n  1e10,\n  1E-10,\n  1e+0,\n  0e0,\n  123.456e-7\n]",
		"{\n  \"escapes\": \"\\\"\\\\\\/\\b\\f\\n\\r\\t\\u0041\\u2028\\u2029\\uD83D\\uDE00\",\n  \"html\": \"<tag>&amp;</tag>\",\n  \"utf8\": \"héllo 世界 🚀\"\n}",
		"{\n  \"emptyObj\": {},\n  \"emptyArr\": [],\n  \"nested\": [\n    {\n      \"k\": [\n        1,\n        2\n      ]\n    }\n  ]\n}",
		"\t\r\n{\r\n\t\"k\"\t:\t\"v\"\r\n}\r\n ",
		"{\n  \"deep\": " + deepValid + "\n}",
		// Malformed JSON inputs (must be rejected identically to json.Compact)
		"{\n  \"a\": 1,\n}",
		"[\n  1,\n  2,\n]",
		"[\n  01\n]",
		"[\n  -01\n]",
		"[\n  +1\n]",
		"[\n  1.\n]",
		"[\n  1e\n]",
		"[\n  1e+\n]",
		"[\n  1E-\n]",
		"[\n  -\n]",
		"[\n  .5\n]",
		"{\n  \"a\": \"bad\x00ctrl\"\n}",
		"{\n  \"a\": \"bad\nnewline\"\n}",
		"{\n  \"a\": \"bad\ttab\"\n}",
		"{\n  \"a\": \"bad\x1fctrl\"\n}",
		"{\n  \"a\": \"\\x\"\n}",
		"{\n  \"a\": \"\\a\"\n}",
		"{\n  \"a\": \"\\u123\"\n}",
		"{\n  \"a\": \"\\u123g\"\n}",
		"{\n  \"a\": \"unterminated\n}",
		"{\n  1: 2\n}",
		"{\n  a: 1\n}",
		"{\n  \"a\" 1\n}",
		"{\n  \"a\": 1\n]",
		"[\n  1\n}",
		"{\n  \"a\": 1\n} {\n  \"b\": 2\n}",
		"[\n  1\n] trailing",
		"[\n  tru\n]",
		"[\n  fals\n]",
		"[\n  nul\n]",
		"[\n  True\n]",
		"[\n  1 2\n]",
		"{\n  \"a\": 1 \"b\": 2\n}",
		"{\n  \"a\":\n}",
		"[\n  ,1\n]",
		"{\n  \"deep\": " + deepTooDeep + "\n}",
	}

	for i, in := range inputs {
		t.Run(fmt.Sprintf("case_%02d", i), func(t *testing.T) {
			trimmed := strings.TrimSpace(in)
			var stdBuf bytes.Buffer
			stdErr := json.Compact(&stdBuf, []byte(trimmed))

			gotBuf, gotOK := appendCompactJSON(nil, trimmed)
			if (stdErr == nil) != gotOK {
				t.Fatalf("appendCompactJSON validity mismatch for %q: got ok=%v, stdlib err=%v", in, gotOK, stdErr)
			}
			if gotOK && string(gotBuf) != stdBuf.String() {
				t.Fatalf("appendCompactJSON output mismatch for %q:\ngot:  %q\nwant: %q", in, string(gotBuf), stdBuf.String())
			}

			gotStr, okStr := compactPrettyJSONString(in)
			wantCompact := stdErr == nil && stdBuf.Len() < len(in) && strings.IndexByte(trimmed, '\n') >= 0
			if okStr != wantCompact {
				t.Fatalf("compactPrettyJSONString ok mismatch for %q: got=%v, want=%v", in, okStr, wantCompact)
			}
			if wantCompact {
				if gotStr != stdBuf.String() {
					t.Fatalf("compactPrettyJSONString output mismatch for %q:\ngot:  %q\nwant: %q", in, gotStr, stdBuf.String())
				}
			} else if gotStr != in {
				t.Fatalf("compactPrettyJSONString must return original string on false")
			}
		})
	}

	// Verify pooled scanner buffer reuse does not alias or mutate previously returned strings.
	firstIn := "{\n  \"alpha\": \"aaaaaaaaaa\",\n  \"beta\": 12345\n}\n"
	secondIn := "{\n  \"omega\": \"zzzzzzzzzz\",\n  \"gamma\": 99999\n}\n"
	firstOut, ok1 := compactPrettyJSONString(firstIn)
	if !ok1 || firstOut != `{"alpha":"aaaaaaaaaa","beta":12345}` {
		t.Fatalf("unexpected firstOut: (%q, %v)", firstOut, ok1)
	}
	secondOut, ok2 := compactPrettyJSONString(secondIn)
	if !ok2 || secondOut != `{"omega":"zzzzzzzzzz","gamma":99999}` {
		t.Fatalf("unexpected secondOut: (%q, %v)", secondOut, ok2)
	}
	if firstOut != `{"alpha":"aaaaaaaaaa","beta":12345}` {
		t.Fatalf("firstOut was mutated by subsequent pooled compaction: %q", firstOut)
	}
}

func FuzzCompactPrettyJSONString(f *testing.F) {
	seeds := []string{
		"{\n  \"a\": 1,\n  \"b\": [true, false, null, -0.25e+2]\n}",
		"[\n  \"hello\\nworld\",\n  \"\\u0041\\u2028\"\n]",
		"{\n  \"bad\": 01\n}",
		"{\n  \"a\": 1,\n}",
		"[\n  1, 2\n] extra",
		"{\n  \"k\": \"unclosed\n}",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		var stdBuf bytes.Buffer
		stdErr := json.Compact(&stdBuf, []byte(input))
		gotBuf, gotOK := appendCompactJSON(nil, input)
		if (stdErr == nil) != gotOK {
			t.Fatalf("validity mismatch for %q: got ok=%v, stdlib err=%v", input, gotOK, stdErr)
		}
		if gotOK && string(gotBuf) != stdBuf.String() {
			t.Fatalf("output mismatch for %q: got %q, want %q", input, string(gotBuf), stdBuf.String())
		}
	})
}

func TestCompactInlineObjectForBudgetWithSpansParity(t *testing.T) {
	cases := []struct {
		name   string
		obj    map[string]any
		budget int
	}{
		{
			name:   "bench_64kb_object",
			obj:    buildBenchObject(64 * 1024),
			budget: 8800,
		},
		{
			name: "multi_oversized_rollover",
			obj: map[string]any{
				"small":   42,
				"flag":    true,
				"bigA":    strings.Repeat("a", 5000),
				"bigB":    strings.Repeat("b", 4000),
				"bigList": buildBenchObject(16 * 1024)["items"],
				"esc\"k":  "value <tag>&\u2028",
			},
			budget: 1200,
		},
		{
			name: "many_keys_over_stack_threshold",
			obj: func() map[string]any {
				m := make(map[string]any, 24)
				for i := range 24 {
					k := fmt.Sprintf("key_%02d", i)
					if i%7 == 0 {
						m[k] = strings.Repeat("x", 1200)
					} else {
						m[k] = i
					}
				}
				return m
			}(),
			budget: 900,
		},
		{
			name: "tight_budget_rejects",
			obj: map[string]any{
				"long_key_name_one": strings.Repeat("a", 200),
				"long_key_name_two": strings.Repeat("b", 200),
			},
			budget: 40,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rendered, spans := marshalCompactMapWithSpans(tc.obj, tc.budget)
			wantOut, wantOK := compactInlineObjectForBudget(tc.obj, tc.budget)
			gotOut, gotOK := compactInlineObjectForBudgetWithSpans(tc.obj, tc.budget, rendered, spans)
			if gotOK != wantOK || gotOut != wantOut {
				t.Fatalf("parity mismatch:\ngot:  (%q, %v)\nwant: (%q, %v)", gotOut, gotOK, wantOut, wantOK)
			}
			if gotOK && len(gotOut) > 0 && len(rendered) > 0 {
				if unsafe.StringData(gotOut) == unsafe.StringData(rendered) {
					t.Fatalf("compacted output must not alias rendered backing array")
				}
			}
		})
	}
}

func TestExecFormatSearchSlicesPlainTextAndSavings(t *testing.T) {
	// 1. Typed Go slices for grep, grepMany, callers (includeText=false), findSymbol (includeText=false), and symbols.
	grepTyped := []grepHit{
		{File: "a.go", Line: 10, Text: "fmt.Println(x)"},
		{File: "a.go", Line: 25, Text: "fmt.Println(y)"},
		{File: "b.go", Line: 4, Text: "fmt.Println(z)"},
	}
	wantGrep := "a.go:\n10: fmt.Println(x)\n25: fmt.Println(y)\nb.go:\n4: fmt.Println(z)"
	if got := renderInlineResult(grepTyped); got != wantGrep {
		t.Fatalf("[]grepHit mismatch:\ngot:\n%s\nwant:\n%s", got, wantGrep)
	}

	grepManyTyped := []grepManyResult{
		{
			Pattern:           "Println",
			Name:              "logs",
			Count:             2,
			Truncated:         true,
			SkippedLargeFiles: 3,
			Hits: []grepManyHit{
				{File: "a.go", Line: 10, Text: "fmt.Println(x)"},
				{File: "a.go", Line: 25, Text: "fmt.Println(y)"},
			},
		},
		{
			Pattern: "Missing",
			Count:   0,
			Hits:    []grepManyHit{},
		},
	}
	wantGrepMany := "=== logs (Println) (2 hits, truncated, skippedLargeFiles=3) ===\na.go:\n10: fmt.Println(x)\n25: fmt.Println(y)\n=== Missing (0 hits) ==="
	if got := renderInlineResult(grepManyTyped); got != wantGrepMany {
		t.Fatalf("[]grepManyResult mismatch:\ngot:\n%s\nwant:\n%s", got, wantGrepMany)
	}

	callersTyped := []*callerEntry{
		{
			File:      "svc.go",
			Caller:    "Run",
			Receiver:  "(*Svc)",
			StartLine: 10,
			EndLine:   30,
			HitLines:  []int{14, 22},
			Snippets:  []string{"doWork(a)", "doWork(b)"},
		},
	}
	wantCallers := "svc.go:(*Svc).Run L10-30 hits=14,22\n  doWork(a)\n  doWork(b)"
	if got := renderInlineResult(callersTyped); got != wantCallers {
		t.Fatalf("[]*callerEntry mismatch:\ngot:\n%s\nwant:\n%s", got, wantCallers)
	}

	findSymTyped := []symHit{
		{
			File:      "svc.go",
			Name:      "Run",
			Kind:      "method",
			Receiver:  "(*Svc)",
			Signature: "func (s *Svc) Run() error",
			Line:      10,
			EndLine:   30,
		},
	}
	wantFindSym := "svc.go:L10-30 method (*Svc).Run: func (s *Svc) Run() error"
	if got := renderInlineResult(findSymTyped); got != wantFindSym {
		t.Fatalf("[]symHit mismatch:\ngot:\n%s\nwant:\n%s", got, wantFindSym)
	}

	// 2. End-to-end JS execution (direct return and .slice()) + byte-size reduction targets against this repo.
	repoDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	// fs.symbols("exec_format.go") must drop to <= 1700 bytes.
	resSyms := runCodeExec(ExecRequest{ReadOnly: true, Cwd: repoDir, Code: `fs.symbols("exec_format.go")`})
	if resSyms.Error != "" {
		t.Fatalf("fs.symbols failed: %s", resSyms.Error)
	}
	symsPlain := renderInlineResult(resSyms.Result)
	symsJSON := marshalCompactNoEscape(resSyms.Result)
	if symsSavings := float64(len(symsJSON)-len(symsPlain)) / float64(len(symsJSON)); symsSavings < 0.40 {
		t.Fatalf("fs.symbols(\"exec_format.go\") expected >= 40%% byte savings, got %.1f%% (plain=%d, json=%d)", symsSavings*100, len(symsPlain), len(symsJSON))
	}
	if !strings.Contains(symsPlain, "func renderInlineResult ") {
		t.Fatalf("expected renderInlineResult symbol in plain output:\n%s", symsPlain[:min(400, len(symsPlain))])
	}
	// Sliced fs.symbols (exported as []any of map[string]any) must also render as plain text.
	resSymsSlice := runCodeExec(ExecRequest{ReadOnly: true, Cwd: repoDir, Code: `fs.symbols("exec_format.go").slice(0, 5)`})
	if resSymsSlice.Error != "" {
		t.Fatalf("fs.symbols.slice failed: %s", resSymsSlice.Error)
	}
	if slicedOut := renderInlineResult(resSymsSlice.Result); strings.HasPrefix(slicedOut, "[") {
		t.Fatalf("expected sliced fs.symbols to render as plain text, got:\n%s", slicedOut)
	}

	// fs.grep file-grouped output cuts response bytes by >= 40% on multi-hit files.
	resGrep := runCodeExec(ExecRequest{ReadOnly: true, Cwd: repoDir, Code: `fs.grep("strings\\.Builder", "exec_format*.go", { maxHits: 50 })`})
	if resGrep.Error != "" {
		t.Fatalf("fs.grep failed: %s", resGrep.Error)
	}
	grepPlain := renderInlineResult(resGrep.Result)
	grepJSON := marshalCompactNoEscape(resGrep.Result)
	grepSavings := float64(len(grepJSON)-len(grepPlain)) / float64(len(grepJSON))
	if grepSavings < 0.40 {
		t.Fatalf("expected fs.grep >= 40%% byte savings, got %.1f%% (plain=%d, json=%d)", grepSavings*100, len(grepPlain), len(grepJSON))
	}

	// fs.grepMany cuts response bytes by >= 25%.
	resGrepMany := runCodeExec(ExecRequest{ReadOnly: true, Cwd: repoDir, Code: `fs.grepMany(["strings\\.Builder", "marshalCompactNoEscape"], "exec_format*.go", { maxHits: 20 })`})
	if resGrepMany.Error != "" {
		t.Fatalf("fs.grepMany failed: %s", resGrepMany.Error)
	}
	gmPlain := renderInlineResult(resGrepMany.Result)
	gmJSON := marshalCompactNoEscape(resGrepMany.Result)
	gmSavings := float64(len(gmJSON)-len(gmPlain)) / float64(len(gmJSON))
	if gmSavings < 0.25 {
		t.Fatalf("expected fs.grepMany >= 25%% byte savings, got %.1f%% (plain=%d, json=%d)", gmSavings*100, len(gmPlain), len(gmJSON))
	}

	// fs.callers (includeText: false) cuts response bytes by >= 25%.
	resCallers := runCodeExec(ExecRequest{ReadOnly: true, Cwd: repoDir, Code: `fs.callers("marshalCompactNoEscape", "exec_format*.go")`})
	if resCallers.Error != "" {
		t.Fatalf("fs.callers failed: %s", resCallers.Error)
	}
	callersPlain := renderInlineResult(resCallers.Result)
	callersJSON := marshalCompactNoEscape(resCallers.Result)
	callersSavings := float64(len(callersJSON)-len(callersPlain)) / float64(len(callersJSON))
	if callersSavings < 0.25 {
		t.Fatalf("expected fs.callers >= 25%% byte savings, got %.1f%% (plain=%d, json=%d)", callersSavings*100, len(callersPlain), len(callersJSON))
	}

	// fs.callers with includeText: true still routes through multiline slice renderer.
	resCallersText := runCodeExec(ExecRequest{ReadOnly: true, Cwd: repoDir, Code: `fs.callers("renderInlineResultWithSpans", "exec_format.go", { includeText: true })`})
	if resCallersText.Error != "" {
		t.Fatalf("fs.callers includeText failed: %s", resCallersText.Error)
	}
	if out := renderInlineResult(resCallersText.Result); !strings.HasPrefix(out, "=== exec_format.go:") {
		t.Fatalf("expected fs.callers includeText:true to route through renderMultilineSliceFull, got:\n%s", out[:min(200, len(out))])
	}

	// fs.findSymbol (includeText: false) cuts response bytes by >= 25%.
	resFindSym := runCodeExec(ExecRequest{ReadOnly: true, Cwd: repoDir, Code: `fs.findSymbol("renderInlineResult", "exec_format*.go")`})
	if resFindSym.Error != "" {
		t.Fatalf("fs.findSymbol failed: %s", resFindSym.Error)
	}
	fsPlain := renderInlineResult(resFindSym.Result)
	fsJSON := marshalCompactNoEscape(resFindSym.Result)
	fsSavings := float64(len(fsJSON)-len(fsPlain)) / float64(len(fsJSON))
	if fsSavings < 0.25 {
		t.Fatalf("expected fs.findSymbol >= 25%% byte savings, got %.1f%% (plain=%d, json=%d)", fsSavings*100, len(fsPlain), len(fsJSON))
	}

	// fs.findSymbol with includeText: true still routes through multiline slice renderer.
	resFindSymText := runCodeExec(ExecRequest{ReadOnly: true, Cwd: repoDir, Code: `fs.findSymbol("renderInlineResult", "exec_format.go", { includeText: true })`})
	if resFindSymText.Error != "" {
		t.Fatalf("fs.findSymbol includeText failed: %s", resFindSymText.Error)
	}
	if out := renderInlineResult(resFindSymText.Result); !strings.HasPrefix(out, "=== exec_format.go:renderInlineResult ") {
		t.Fatalf("expected fs.findSymbol includeText:true to route through renderMultilineSliceFull, got:\n%s", out[:min(200, len(out))])
	}
}

func TestExecFormatSearchSliceLosslessJSONFallback(t *testing.T) {
	cases := []struct {
		name string
		val  any
	}{
		{
			name: "grep_extra_key",
			val:  []map[string]any{{"file": "a.go", "line": 10, "text": "hit", "custom": "keep-me"}},
		},
		{
			name: "symbol_extra_key",
			val:  []map[string]any{{"name": "Foo", "kind": "func", "line": 1, "endLine": 5, "exported": true}},
		},
		{
			name: "grepMany_extra_key",
			val:  []map[string]any{{"pattern": "foo", "count": 0, "hits": []any{}, "tag": "extra"}},
		},
		{
			name: "caller_extra_key",
			val:  []map[string]any{{"file": "a.go", "caller": "Run", "startLine": 1, "endLine": 5, "hitLines": []int{2}, "snippets": []string{"x()"}, "score": 99}},
		},
		{
			name: "findSymbol_extra_key",
			val:  []map[string]any{{"file": "a.go", "name": "Foo", "kind": "func", "line": 1, "endLine": 5, "note": "extra"}},
		},
		{
			name: "non_integer_line_float",
			val:  []map[string]any{{"file": "a.go", "line": 10.5, "text": "hit"}},
		},
		{
			name: "caller_short_nonempty_text",
			val:  []*callerEntry{{File: "a.go", Caller: "Run", StartLine: 1, EndLine: 2, HitLines: []int{1}, Snippets: []string{"x()"}, Text: "short text"}},
		},
		{
			name: "findSymbol_short_nonempty_text",
			val:  []symHit{{File: "a.go", Name: "Foo", Kind: "func", Line: 1, EndLine: 2, Text: "func Foo() {}"}},
		},
		{
			name: "heterogeneous_slice",
			val:  []any{grepHit{File: "a.go", Line: 1, Text: "ok"}, map[string]any{"other": 1}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderInlineResult(tc.val)
			want := marshalCompactNoEscape(tc.val)
			if got != want {
				t.Fatalf("expected lossless JSON fallback:\ngot:  %s\nwant: %s", got, want)
			}
		})
	}
}


func TestExecFormatReviewRegressions(t *testing.T) {
	// 1. decimalLen must handle math.MinInt without infinite recursion.
	if got := decimalLen(math.MinInt); got != len(strconv.Itoa(math.MinInt)) {
		t.Fatalf("decimalLen(math.MinInt) = %d, want %d", got, len(strconv.Itoa(math.MinInt)))
	}

	// 2. extractExactIntFromAny must reject overflowing float64/int64 values safely (incl. arm64 1<<63).
	for _, bad := range []any{float64(1 << 63), float64(math.MinInt64), math.NaN(), math.Inf(1), float64(1<<53)} {
		if n, ok := extractExactIntFromAny(bad); ok {
			t.Fatalf("extractExactIntFromAny(%v) = (%d, true), want false", bad, n)
		}
	}

	// 3. writeSearchSymName must preserve receiver when name merely contains it as a substring.
	var symBuf strings.Builder
	writeSearchSymName(&symBuf, "S", "Save")
	if symBuf.String() != "S.Save" {
		t.Fatalf("writeSearchSymName(S, Save) = %q, want S.Save", symBuf.String())
	}
	symBuf.Reset()
	writeSearchSymName(&symBuf, "DB", "DB.Open")
	if symBuf.String() != "DB.Open" {
		t.Fatalf("writeSearchSymName(DB, DB.Open) = %q, want DB.Open", symBuf.String())
	}

	// 4. Newlines in non-text fields and null hits must fall back to lossless JSON.
	fallbackCases := []any{
		[]grepHit{{File: "a\nb.go", Line: 1, Text: "ok"}},
		[]symHit{{File: "a.go", Name: "Foo", Kind: "func", Line: 1, EndLine: 2, Signature: "func Foo()\nbar"}},
		[]map[string]any{{"pattern": "x", "count": 0, "hits": nil}},
	}
	for i, tc := range fallbackCases {
		if got, want := renderInlineResult(tc), marshalCompactNoEscape(tc); got != want {
			t.Fatalf("case %d: expected JSON fallback:\ngot:  %s\nwant: %s", i, got, want)
		}
	}

	// 5. renderInlineResultForBudgetWithSpans must route search slices through plain-text renderer.
	gh := []grepHit{{File: "a.go", Line: 1, Text: "hello"}, {File: "a.go", Line: 2, Text: "world"}}
	if got, _ := renderInlineResultForBudgetWithSpans(gh, 4096); got != "a.go:\n1: hello\n2: world" {
		t.Fatalf("renderInlineResultForBudgetWithSpans bypassed plain-text grep renderer: %q", got)
	}

	// 6. Truncated single item footer must report truncated, not preserved.
	var fb strings.Builder
	writeCompactedSliceFooter(&fb, "out_1", 100, 500, 1, 1, true, ")")
	if !strings.Contains(fb.String(), "1 item, truncated)") {
		t.Fatalf("expected truncated footer, got %q", fb.String())
	}

	// 7. compactPrettyJSONString on malformed multiline JSON must keep pooled buffer non-nil.
	if out, ok := compactPrettyJSONString("{\n  not valid json\n}"); ok || out != "{\n  not valid json\n}" {
		t.Fatalf("expected malformed multiline JSON to be rejected, got (%q, %v)", out, ok)
	}
	if p := compactJSONScannerBufPool.Get().(*[]byte); p == nil {
		t.Fatalf("pooled scanner pointer must not be nil")
	} else {
		putCompactJSONScannerBuf(p)
	}

	// 8. writeSearchLineRange preserves (0, 10) and negative lines; writeGrepManyItem preserves negative skippedLargeFiles.
	var rb strings.Builder
	writeSearchLineRange(&rb, 0, 10)
	if rb.String() != "L0-10" {
		t.Fatalf("writeSearchLineRange(0, 10) = %q, want L0-10", rb.String())
	}
	var gm strings.Builder
	writeGrepManyItem(&gm, grepManyResult{Pattern: "p", Count: 0, SkippedLargeFiles: -1})
	if !strings.Contains(gm.String(), "skippedLargeFiles=-1") {
		t.Fatalf("expected negative skippedLargeFiles preserved, got %q", gm.String())
	}
}


func TestExecFormatZipSlicesPlainTextAndSavings(t *testing.T) {
	// 1. Typed slices, pointer slices, []map[string]any, and []any for zipEntryInfo and zipGrepHit.
	entriesTyped := []zipEntryInfo{
		{Name: "pkg/", Size: 0, CompressedSize: 0, IsDir: true},
		{Name: "weird-dir/", Size: 128, CompressedSize: 64, IsDir: true},
		{Name: "pkg/main.go", Size: 1024, CompressedSize: 512, IsDir: false},
		{Name: "pkg/huge.bin", Size: math.MaxUint64, CompressedSize: 4096, IsDir: false},
	}
	wantEntries := strings.Join([]string{
		"pkg/ [dir]",
		"weird-dir/ [dir] 128B (64B compressed)",
		"pkg/main.go 1024B (512B compressed)",
		"pkg/huge.bin 18446744073709551615B (4096B compressed)",
	}, "\n")
	if got := renderInlineResult(entriesTyped); got != wantEntries {
		t.Fatalf("[]zipEntryInfo mismatch:\ngot:\n%s\nwant:\n%s", got, wantEntries)
	}
	entriesPtr := []*zipEntryInfo{&entriesTyped[0], &entriesTyped[1], &entriesTyped[2], &entriesTyped[3]}
	if got := renderInlineResult(entriesPtr); got != wantEntries {
		t.Fatalf("[]*zipEntryInfo mismatch:\ngot:\n%s\nwant:\n%s", got, wantEntries)
	}
	entriesMaps := []map[string]any{
		{"name": "pkg/", "size": float64(0), "compressedSize": int64(0), "isDir": true},
		{"name": "weird-dir/", "size": uint64(128), "compressedSize": uint32(64), "isDir": true},
		{"name": "pkg/main.go", "size": 1024, "compressedSize": float64(512), "isDir": false},
		{"name": "pkg/huge.bin", "size": uint64(math.MaxUint64), "compressedSize": uint(4096), "isDir": false},
	}
	if got := renderInlineResult(entriesMaps); got != wantEntries {
		t.Fatalf("[]map[string]any zipEntryInfo mismatch:\ngot:\n%s\nwant:\n%s", got, wantEntries)
	}
	entriesAny := []any{entriesTyped[0], &entriesTyped[1], entriesMaps[2], entriesTyped[3]}
	if got := renderInlineResult(entriesAny); got != wantEntries {
		t.Fatalf("[]any zipEntryInfo mismatch:\ngot:\n%s\nwant:\n%s", got, wantEntries)
	}
	if got, _ := renderInlineResultForBudgetWithSpans(entriesTyped, 4096); got != wantEntries {
		t.Fatalf("renderInlineResultForBudgetWithSpans([]zipEntryInfo) mismatch:\ngot:\n%s\nwant:\n%s", got, wantEntries)
	}

	zipGrepTyped := []zipGrepHit{
		{Entry: "pkg/a.go", Line: 10, Text: "fmt.Println(x)"},
		{Entry: "pkg/a.go", Line: 25, Text: "fmt.Println(y)"},
		{Entry: "pkg/b.go", Line: 4, Text: "fmt.Println(z)"},
	}
	wantZipGrep := "pkg/a.go:\n10: fmt.Println(x)\n25: fmt.Println(y)\npkg/b.go:\n4: fmt.Println(z)"
	if got := renderInlineResult(zipGrepTyped); got != wantZipGrep {
		t.Fatalf("[]zipGrepHit mismatch:\ngot:\n%s\nwant:\n%s", got, wantZipGrep)
	}
	zipGrepPtr := []*zipGrepHit{&zipGrepTyped[0], &zipGrepTyped[1], &zipGrepTyped[2]}
	if got := renderInlineResult(zipGrepPtr); got != wantZipGrep {
		t.Fatalf("[]*zipGrepHit mismatch:\ngot:\n%s\nwant:\n%s", got, wantZipGrep)
	}
	zipGrepMaps := []map[string]any{
		{"entry": "pkg/a.go", "line": float64(10), "text": "fmt.Println(x)"},
		{"entry": "pkg/a.go", "line": int64(25), "text": "fmt.Println(y)"},
		{"entry": "pkg/b.go", "line": 4, "text": "fmt.Println(z)"},
	}
	if got := renderInlineResult(zipGrepMaps); got != wantZipGrep {
		t.Fatalf("[]map[string]any zipGrepHit mismatch:\ngot:\n%s\nwant:\n%s", got, wantZipGrep)
	}
	zipGrepAny := []any{zipGrepTyped[0], &zipGrepTyped[1], zipGrepMaps[2]}
	if got := renderInlineResult(zipGrepAny); got != wantZipGrep {
		t.Fatalf("[]any zipGrepHit mismatch:\ngot:\n%s\nwant:\n%s", got, wantZipGrep)
	}
	if got, _ := renderInlineResultForBudgetWithSpans(zipGrepTyped, 4096); got != wantZipGrep {
		t.Fatalf("renderInlineResultForBudgetWithSpans([]zipGrepHit) mismatch:\ngot:\n%s\nwant:\n%s", got, wantZipGrep)
	}

	// 2. End-to-end JS execution on a generated ZIP archive: direct return, .slice(),
	//    in-VM JS properties, byte savings, and oversized compaction with outputId caching.
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "sample.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	for i := range 5 {
		if _, err := zw.Create(fmt.Sprintf("pkg/mod%02d/", i)); err != nil {
			t.Fatal(err)
		}
		for j := range 10 {
			w, err := zw.Create(fmt.Sprintf("pkg/mod%02d/file%02d.go", i, j))
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf("package mod%02d\n\nfunc Handle%02d() {\n\ttargetToken(%d, %d)\n\ttargetToken(%d, %d)\n}\n", i, j, i, j, i+1, j+1)
			if _, err := w.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zf.Close(); err != nil {
		t.Fatal(err)
	}

	// Direct zip.list return
	resList := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: `zip.list("sample.zip")`})
	if resList.Error != "" {
		t.Fatalf("zip.list failed: %s", resList.Error)
	}
	listPlain := renderInlineResult(resList.Result)
	listJSON := marshalCompactNoEscape(resList.Result)
	if strings.HasPrefix(listPlain, "[") {
		t.Fatalf("expected zip.list to render as plain text, got:\n%s", listPlain[:min(200, len(listPlain))])
	}
	if !strings.Contains(listPlain, "pkg/mod00/ [dir]") || !strings.Contains(listPlain, "pkg/mod00/file00.go ") {
		t.Fatalf("unexpected zip.list plain output:\n%s", listPlain[:min(300, len(listPlain))])
	}
	listSavings := float64(len(listJSON)-len(listPlain)) / float64(len(listJSON))
	if listSavings < 0.40 {
		t.Fatalf("expected zip.list >= 40%% byte savings, got %.1f%% (plain=%d, json=%d)", listSavings*100, len(listPlain), len(listJSON))
	}

	// Sliced zip.list return
	resListSlice := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: `zip.list("sample.zip").slice(0, 5)`})
	if resListSlice.Error != "" {
		t.Fatalf("zip.list.slice failed: %s", resListSlice.Error)
	}
	if slicedOut := renderInlineResult(resListSlice.Result); strings.HasPrefix(slicedOut, "[") {
		t.Fatalf("expected sliced zip.list to render as plain text, got:\n%s", slicedOut)
	}

	// Direct zip.grep return
	resGrep := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: `zip.grep("sample.zip", "targetToken")`})
	if resGrep.Error != "" {
		t.Fatalf("zip.grep failed: %s", resGrep.Error)
	}
	grepPlain := renderInlineResult(resGrep.Result)
	grepJSON := marshalCompactNoEscape(resGrep.Result)
	if strings.HasPrefix(grepPlain, "[") {
		t.Fatalf("expected zip.grep to render as plain text, got:\n%s", grepPlain[:min(200, len(grepPlain))])
	}
	if !strings.Contains(grepPlain, "pkg/mod00/file00.go:\n4: targetToken(0, 0)\n5: targetToken(1, 1)") {
		t.Fatalf("unexpected zip.grep plain output:\n%s", grepPlain[:min(300, len(grepPlain))])
	}
	grepSavings := float64(len(grepJSON)-len(grepPlain)) / float64(len(grepJSON))
	if grepSavings < 0.30 {
		t.Fatalf("expected zip.grep >= 30%% byte savings, got %.1f%% (plain=%d, json=%d)", grepSavings*100, len(grepPlain), len(grepJSON))
	}

	// Sliced zip.grep return
	resGrepSlice := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: `zip.grep("sample.zip", "targetToken").slice(0, 6)`})
	if resGrepSlice.Error != "" {
		t.Fatalf("zip.grep.slice failed: %s", resGrepSlice.Error)
	}
	if slicedOut := renderInlineResult(resGrepSlice.Result); strings.HasPrefix(slicedOut, "[") {
		t.Fatalf("expected sliced zip.grep to render as plain text, got:\n%s", slicedOut)
	}

	// Verify in-VM JS return shapes and non-enumerable metadata properties are unchanged.
	resProps := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
			const list = zip.list("sample.zip", { maxEntries: 10 });
			const hits = zip.grep("sample.zip", "targetToken", { maxHits: 10 });
			return {
				listIsArray: Array.isArray(list),
				listLen: list.length,
				listTruncated: list.truncated,
				listTotalEntries: list.totalEntries,
				firstEntryKeys: Object.keys(list[0]).sort().join(","),
				hitsIsArray: Array.isArray(hits),
				hitsLen: hits.length,
				hitsCount: hits.count,
				hitsSelfAlias: hits.hits === hits,
				hitsTruncated: hits.truncated,
				firstHitKeys: Object.keys(hits[0]).sort().join(","),
			};
		`,
	})
	if resProps.Error != "" {
		t.Fatalf("JS property check failed: %s", resProps.Error)
	}
	m, ok := resProps.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resProps.Result)
	}
	if m["listIsArray"] != true || m["listTruncated"] != true || m["firstEntryKeys"] != "compressedSize,isDir,name,size" {
		t.Fatalf("unexpected zip.list JS metadata: %+v", m)
	}
	if m["hitsIsArray"] != true || m["hitsSelfAlias"] != true || m["hitsTruncated"] != true || m["firstHitKeys"] != "entry,line,text" {
		t.Fatalf("unexpected zip.grep JS metadata: %+v", m)
	}

	// Oversized compaction with outputId caching for both zip.list and zip.grep.
	for _, tc := range []struct {
		name      string
		res       ExecResult
		wantFull  string
		wantToken string
	}{
		{name: "zip.list", res: resList, wantFull: listPlain, wantToken: "pkg/mod00/ [dir]"},
		{name: "zip.grep", res: resGrep, wantFull: grepPlain, wantToken: "pkg/mod00/file00.go:"},
	} {
		t.Run("compact_"+tc.name, func(t *testing.T) {
			r := tc.res
			r.maxOut = 600
			cacheTruncatedInlineResult(&r, "sess_zip_compact", dir)
			if r.resultOutputId == "" {
				t.Fatalf("expected resultOutputId to be cached for oversized %s", tc.name)
			}
			cached, ok := globalOutputCache.get(r.resultOutputId, "sess_zip_compact", dir)
			if !ok {
				t.Fatalf("expected cached output for %s", r.resultOutputId)
			}
			if cached != tc.wantFull {
				t.Fatalf("cached output mismatch for %s: len=%d want=%d", tc.name, len(cached), len(tc.wantFull))
			}
			out := renderExecInlineResultBudgeted(r, 0, 0, 600)
			if len(out) > 600 {
				t.Fatalf("expected compacted %s output <= 600 bytes, got %d:\n%s", tc.name, len(out), out)
			}
			if !strings.Contains(out, tc.wantToken) {
				t.Fatalf("expected %q in compacted %s output:\n%s", tc.wantToken, tc.name, out)
			}
			if !strings.Contains(out, "... (+") || !strings.Contains(out, " more items)") {
				t.Fatalf("expected plain-text item omission marker in compacted %s output:\n%s", tc.name, out)
			}
			if !strings.Contains(out, "code_read({ outputId: ") {
				t.Fatalf("expected outputId continuation footer in compacted %s output:\n%s", tc.name, out)
			}
		})
	}
}

func TestExecFormatZipSliceLosslessJSONFallback(t *testing.T) {
	// Direct boundary checks on extractExactUint64FromAny.
	for _, good := range []struct {
		in   any
		want uint64
	}{
		{0, 0},
		{uint64(math.MaxUint64), math.MaxUint64},
		{float64(0), 0},
		{float64(maxExactFloat64Int), maxExactFloat64Int},
		{float32(42), 42},
		{int64(999), 999},
	} {
		got, ok := extractExactUint64FromAny(good.in)
		if !ok || got != good.want {
			t.Fatalf("extractExactUint64FromAny(%T(%v)) = (%d, %v), want (%d, true)", good.in, good.in, got, ok, good.want)
		}
	}
	for _, bad := range []any{
		-1,
		int64(-5),
		int32(-1),
		float64(-1),
		float64(12.5),
		float64(1 << 53),
		float64(1 << 63),
		math.NaN(),
		math.Inf(1),
		math.Inf(-1),
		float32(-1),
		float32(1.5),
		"100",
		nil,
	} {
		if got, ok := extractExactUint64FromAny(bad); ok {
			t.Fatalf("extractExactUint64FromAny(%T(%v)) = (%d, true), want false", bad, bad, got)
		}
	}

	cases := []struct {
		name string
		val  any
	}{
		{name: "empty_zipEntryInfo", val: []zipEntryInfo{}},
		{name: "empty_zipEntryInfo_ptr", val: []*zipEntryInfo{}},
		{name: "empty_zipGrepHit", val: []zipGrepHit{}},
		{name: "empty_zipGrepHit_ptr", val: []*zipGrepHit{}},
		{name: "nil_zipEntryInfo_ptr", val: []*zipEntryInfo{nil}},
		{name: "nil_zipGrepHit_ptr", val: []*zipGrepHit{nil}},
		{name: "nil_zipEntryInfo_in_any", val: []any{(*zipEntryInfo)(nil)}},
		{name: "nil_zipGrepHit_in_any", val: []any{(*zipGrepHit)(nil)}},
		{
			name: "zipEntry_extra_key",
			val:  []map[string]any{{"name": "a.go", "size": 10, "compressedSize": 5, "isDir": false, "extra": true}},
		},
		{
			name: "zipEntry_missing_key",
			val:  []map[string]any{{"name": "a.go", "size": 10, "compressedSize": 5}},
		},
		{
			name: "zipEntry_negative_size",
			val:  []map[string]any{{"name": "a.go", "size": -1, "compressedSize": 5, "isDir": false}},
		},
		{
			name: "zipEntry_non_integer_size",
			val:  []map[string]any{{"name": "a.go", "size": 10.5, "compressedSize": 5, "isDir": false}},
		},
		{
			name: "zipEntry_float64_above_maxExact",
			val:  []map[string]any{{"name": "a.go", "size": float64(1 << 53), "compressedSize": 5, "isDir": false}},
		},
		{
			name: "zipEntry_newline_in_name",
			val:  []zipEntryInfo{{Name: "a\nb.go", Size: 10, CompressedSize: 5, IsDir: false}},
		},
		{
			name: "zipEntry_cr_in_name",
			val:  []zipEntryInfo{{Name: "a\rb.go", Size: 10, CompressedSize: 5, IsDir: false}},
		},
		{
			name: "zipGrep_extra_key",
			val:  []map[string]any{{"entry": "a.go", "line": 1, "text": "hit", "extra": 1}},
		},
		{
			name: "zipGrep_missing_key",
			val:  []map[string]any{{"entry": "a.go", "text": "hit"}},
		},
		{
			name: "zipGrep_non_integer_line",
			val:  []map[string]any{{"entry": "a.go", "line": 1.5, "text": "hit"}},
		},
		{
			name: "zipGrep_newline_in_entry",
			val:  []zipGrepHit{{Entry: "a\nb.go", Line: 1, Text: "hit"}},
		},
		{
			name: "zipGrep_cr_in_entry",
			val:  []zipGrepHit{{Entry: "a\rb.go", Line: 1, Text: "hit"}},
		},
		{
			name: "zipGrep_newline_in_text",
			val:  []zipGrepHit{{Entry: "a.go", Line: 1, Text: "line1\nline2"}},
		},
		{
			name: "zipGrep_cr_in_text",
			val:  []zipGrepHit{{Entry: "a.go", Line: 1, Text: "line1\rline2"}},
		},
		{
			name: "heterogeneous_grep_and_zipGrep_any",
			val:  []any{grepHit{File: "a.go", Line: 1, Text: "x"}, zipGrepHit{Entry: "b.go", Line: 2, Text: "y"}},
		},
		{
			name: "heterogeneous_zipGrep_and_grep_any",
			val:  []any{zipGrepHit{Entry: "b.go", Line: 2, Text: "y"}, grepHit{File: "a.go", Line: 1, Text: "x"}},
		},
		{
			name: "heterogeneous_zipGrep_and_grep_maps",
			val:  []map[string]any{{"entry": "a.go", "line": 1, "text": "x"}, {"file": "b.go", "line": 2, "text": "y"}},
		},
		{
			name: "heterogeneous_zipEntry_and_other",
			val:  []any{zipEntryInfo{Name: "a.go", Size: 1, CompressedSize: 1, IsDir: false}, map[string]any{"other": 1}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderInlineResult(tc.val)
			want := marshalCompactNoEscape(tc.val)
			if got != want {
				t.Fatalf("expected lossless JSON fallback:\ngot:  %s\nwant: %s", got, want)
			}
		})
	}
}

func TestExecFormatMultilineMapNestedSlicesPlainTextAndTokenSavings(t *testing.T) {
	repoDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name           string
		code           string
		wantHeaders    []string
		minByteSavings float64
	}{
		{
			name: "syms_and_hits",
			code: `({ syms: fs.symbols("exec_format.go"), hits: fs.grep("strings\\.Builder", "exec_format*.go", { maxHits: 30 }) })`,
			wantHeaders: []string{
				"=== hits ===\n",
				"=== syms ===\n",
			},
			minByteSavings: 0.24,
		},
		{
			name: "readLines_hits_syms",
			code: `({ readLines: fs.readLines("exec_format.go", 795, 835), hits: fs.grep("extractSearchSlice", "exec_format*.go", { maxHits: 20 }), syms: fs.symbols("exec_format.go").slice(0, 12) })`,
			wantHeaders: []string{
				"=== hits ===\n",
				"=== readLines ===\n",
				"=== syms ===\n",
			},
			minByteSavings: 0.24,
		},
		{
			name: "defs_callers_hits",
			code: `({ defs: fs.findSymbol("renderInlineResult", "exec_format*.go"), callers: fs.callers("marshalCompactNoEscape", "exec_format*.go"), hits: fs.grep("compactClassifiedMultilineMapForBudget", "exec_format*.go") })`,
			wantHeaders: []string{
				"=== callers ===\n",
				"=== defs ===\n",
				"=== hits ===\n",
			},
			minByteSavings: 0.24,
		},
		{
			name: "readMany_and_symbols",
			code: `({ readMany: fs.readMany(["exec_format.go", "sandbox_output.go"], { startLine: 1, endLine: 25 }), symbols: fs.symbols("exec_format.go").slice(0, 15) })`,
			wantHeaders: []string{
				"=== readMany ===\n",
				"=== symbols ===\n",
			},
			minByteSavings: 0.24,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: repoDir, Code: tc.code})
			if res.Error != "" {
				t.Fatalf("code_read failed: %s", res.Error)
			}
			plain := renderInlineResult(res.Result)
			plainSpans, spans := renderInlineResultWithSpans(res.Result, defaultMaxOutByte)
			if plain != plainSpans {
				t.Fatalf("renderInlineResult and renderInlineResultWithSpans diverged")
			}
			if spans != nil {
				t.Fatalf("expected nil JSON spans for plain-text multiline map, got %d spans", len(spans))
			}
			for _, hdr := range tc.wantHeaders {
				if !strings.Contains(plain, hdr) {
					t.Fatalf("expected section header %q in plain output:\n%s", hdr, plain[:min(400, len(plain))])
				}
			}
			rawJSON := marshalCompactNoEscape(res.Result)
			savings := float64(len(rawJSON)-len(plain)) / float64(len(rawJSON))
			t.Logf("%s: plain=%dB json=%dB savings=%.1f%%", tc.name, len(plain), len(rawJSON), savings*100)
			if savings < tc.minByteSavings {
				t.Fatalf("%s: expected >= %.0f%% byte savings, got %.1f%% (plain=%d, json=%d)",
					tc.name, tc.minByteSavings*100, savings*100, len(plain), len(rawJSON))
			}
		})
	}

	// Mixed map with scalars, short strings, unrecognized objects, and nested slices.
	mixed := map[string]any{
		"count": 42,
		"note":  "short note",
		"meta":  map[string]any{"ok": true, "mode": "fast"},
		"hits": []grepHit{
			{File: "a.go", Line: 10, Text: "func Alpha(ctx context.Context) error {"},
			{File: "a.go", Line: 20, Text: "func Beta(ctx context.Context) error {"},
			{File: "b.go", Line: 30, Text: "func Gamma(ctx context.Context) error {"},
		},
	}
	mixedOut := renderInlineResult(mixed)
	for _, want := range []string{
		"count: 42",
		`meta: {"mode":"fast","ok":true}`,
		`note: "short note"`,
		"=== hits ===\na.go:\n10: func Alpha(ctx context.Context) error {\n20: func Beta(ctx context.Context) error {\nb.go:\n30: func Gamma(ctx context.Context) error {",
	} {
		if !strings.Contains(mixedOut, want) {
			t.Fatalf("expected %q in mixed map output:\n%s", want, mixedOut)
		}
	}

	// Oversized JSON batched map {symsA, symsB, hits} fits untruncated within defaultMaxOutByte in plain text.
	resFit := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      repoDir,
		Code:     `({ symsA: fs.symbols("exec_format.go"), symsB: fs.symbols("exec_format_compact.go").slice(0, 45), hits: fs.grep("strings\\.Builder", "exec_format*.go", { maxHits: 35 }) })`,
	})
	if resFit.Error != "" {
		t.Fatalf("oversized-json fit query failed: %s", resFit.Error)
	}
	rawJSONFit := marshalCompactNoEscape(resFit.Result)
	plainFit := renderInlineResult(resFit.Result)
	if len(rawJSONFit) <= defaultMaxOutByte {
		t.Fatalf("expected raw JSON > %dB to validate untruncated plain-text fit, got %dB", defaultMaxOutByte, len(rawJSONFit))
	}
	if len(plainFit) >= defaultMaxOutByte-100 {
		t.Fatalf("expected plain-text fit < %dB, got %dB", defaultMaxOutByte-100, len(plainFit))
	}
	resFit.maxOut = defaultMaxOutByte
	resFit.resolvedCwd = repoDir
	cacheTruncatedInlineResult(&resFit, "sess-fit-plain", repoDir)
	if resFit.resultOutputId != "" {
		t.Fatalf("expected plain-text batched map (%dB vs %dB JSON) to fit untruncated without caching, got outputId=%q",
			len(plainFit), len(rawJSONFit), resFit.resultOutputId)
	}
	formattedFit := formatExecResult(resFit)
	if len(formattedFit) > defaultMaxOutByte {
		t.Fatalf("expected untruncated formatted output <= %dB, got %dB", defaultMaxOutByte, len(formattedFit))
	}
	if strings.Contains(formattedFit, "[result truncated:") {
		t.Fatalf("unexpected truncation footer for fitting plain-text map:\n%s", formattedFit[max(0, len(formattedFit)-200):])
	}
}

func TestExecFormatMultilineMapNestedSlicesGuardrailsAndFallbacks(t *testing.T) {
	makeLargeHits := func(extraKey string, lineVal any) []map[string]any {
		// Use 2 rows (>120B total) so fixtures exceed multilineMapMinSectionBytes
		// while remaining non-tabular (<3 rows) for raw JSON fallback checks.
		out := make([]map[string]any, 0, 2)
		for i := range 2 {
			m := map[string]any{
				"file": "pkg/handler.go",
				"line": lineVal,
				"text": fmt.Sprintf("res := handleRequestWithExtendedPayloadContext(ctx, req_%02d, opts)", i),
			}
			if extraKey != "" {
				m[extraKey] = "preserve-me"
			}
			out = append(out, m)
		}
		return out
	}

	cases := []struct {
		name string
		val  map[string]any
	}{
		{
			name: "tiny_search_slice_below_threshold",
			val: map[string]any{
				"hits": []grepHit{{File: "a.go", Line: 1, Text: "x := 1"}},
			},
		},
		{
			name: "extra_unknown_key_in_nested_slice",
			val: map[string]any{
				"hits": makeLargeHits("custom", 10),
			},
		},
		{
			name: "non_integer_line_float_in_nested_slice",
			val: map[string]any{
				"hits": makeLargeHits("", 10.5),
			},
		},
		{
			name: "embedded_newline_in_search_metadata",
			val: map[string]any{
				"syms": []map[string]any{
					{"name": "Foo\nBar", "kind": "func", "line": 1, "endLine": 5, "signature": "func Foo() error"},
					{"name": "Baz", "kind": "func", "line": 6, "endLine": 12, "signature": "func Baz(ctx context.Context) error"},
					{"name": "Qux", "kind": "func", "line": 13, "endLine": 20, "signature": "func Qux(ctx context.Context) error"},
				},
			},
		},
		{
			name: "deeply_nested_map_out_of_scope",
			val: map[string]any{
				"outer": map[string]any{
					"group": map[string]any{
						"hits": makeLargeHits("", 10),
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if shouldRenderMultilineMap(tc.val) {
				t.Fatalf("expected %s to stay compact JSON, but shouldRenderMultilineMap returned true", tc.name)
			}
			got := renderInlineResult(tc.val)
			want := marshalCompactNoEscape(tc.val)
			if got != want {
				t.Fatalf("%s: expected compact JSON fallback:\ngot:  %s\nwant: %s", tc.name, got, want)
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(got), &parsed); err != nil {
				t.Fatalf("%s: fallback must be valid JSON: %v", tc.name, err)
			}
		})
	}
}

func TestExecFormatMultilineMapNestedSlicesOversizedCompactionAndCaching(t *testing.T) {
	dir := t.TempDir()

	hits := make([]grepHit, 0, 120)
	for i := range 120 {
		hits = append(hits, grepHit{
			File: fmt.Sprintf("internal/service/worker_%02d.go", i%10),
			Line: i*7 + 3,
			Text: fmt.Sprintf("if err := s.processItem(ctx, item_%03d); err != nil { return err }", i),
		})
	}
	syms := make([]map[string]any, 0, 100)
	for i := range 100 {
		syms = append(syms, map[string]any{
			"name":      fmt.Sprintf("HandleEvent%03d", i),
			"kind":      "method",
			"receiver":  "(*Processor)",
			"line":      i*20 + 1,
			"endLine":   i*20 + 18,
			"signature": fmt.Sprintf("func (p *Processor) HandleEvent%03d(ctx context.Context, ev Event) error", i),
		})
	}
	readMany := make([]readManyResult, 0, 12)
	for i := range 12 {
		readMany = append(readMany, readManyResult{
			Path: fmt.Sprintf("pkg/mod_%02d.go", i),
			Text: strings.Repeat(fmt.Sprintf("\t// module %02d implementation detail line\n", i), 15),
		})
	}
	notes := strings.Repeat("note line explaining architecture decision\n", 40)

	result := map[string]any{
		"count":    7,
		"hits":     hits,
		"notes":    notes,
		"readMany": readMany,
		"syms":     syms,
	}

	renderCalls := 0
	prevHook := renderInlineResultHook
	renderInlineResultHook = func() { renderCalls++ }
	defer func() { renderInlineResultHook = prevHook }()

	res := ExecResult{
		Result:      result,
		DurationMs:  9,
		maxOut:      defaultMaxOutByte,
		resolvedCwd: dir,
	}
	cacheTruncatedInlineResult(&res, "sess-nested-compact", dir)
	if res.resultOutputId == "" {
		t.Fatalf("expected oversized nested slice map to cache full plain-text output in resultOutputId")
	}
	if res.classifiedMap == nil {
		t.Fatalf("expected res.classifiedMap to be populated during caching for single-pass compaction")
	}
	formatted := formatExecResult(res)
	if renderCalls != 1 {
		t.Fatalf("expected single render pass across cache+format, got %d calls", renderCalls)
	}
	if len(formatted) > maxOutByteLimit {
		t.Fatalf("formatted output exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
	}
	for _, want := range []string{
		"count: 7",
		"=== hits ===\n",
		"=== notes ===\n",
		"=== readMany ===\n",
		"=== syms ===\n",
		"... (+",
		"(all 5 keys preserved)",
		"outputOffset: 0",
	} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("expected %q in compacted nested slice map output:\n%s", want, formatted)
		}
	}

	cached, ok := globalOutputCache.get(res.resultOutputId, "sess-nested-compact", dir)
	if !ok {
		t.Fatalf("expected cached full plain-text output for %q", res.resultOutputId)
	}
	if want := renderInlineResult(result); cached != want {
		t.Fatalf("cached full plain-text output mismatch: got len=%d want len=%d", len(cached), len(want))
	}
}

func TestExecFormatMultilineMapNestedZipSlicesPromotion(t *testing.T) {
	entries := make([]zipEntryInfo, 0, 10)
	for i := range 10 {
		entries = append(entries, zipEntryInfo{Name: fmt.Sprintf("pkg/file_%02d.go", i), Size: 2048, CompressedSize: 512, IsDir: false})
	}
	hits := []zipGrepHit{
		{Entry: "pkg/file_00.go", Line: 12, Text: "func HandleRequest() error {"},
		{Entry: "pkg/file_01.go", Line: 44, Text: "return HandleRequest()"},
	}
	m := map[string]any{"entries": entries, "hits": hits}
	got := renderInlineResult(m)
	if !strings.Contains(got, "=== entries ===\n") || !strings.Contains(got, "=== hits ===\n") {
		t.Fatalf("expected nested zip.list/zip.grep map to promote to plain-text sections, got: %s", got)
	}
	if !strings.Contains(got, "pkg/file_00.go 2048B (512B compressed)") || !strings.Contains(got, "12: func HandleRequest() error {") {
		t.Fatalf("unexpected rendered nested zip content: %s", got)
	}
}

func TestExecFormatEditFileArraysCompactRendering(t *testing.T) {
	dir := t.TempDir()
	for i := range 80 {
		sub := filepath.Join(dir, fmt.Sprintf("pkg/mod_%02d", i/10))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		path := filepath.Join(sub, fmt.Sprintf("handler_%02d.go", i))
		content := fmt.Sprintf("package mod\n\nfunc Handle%02d() {\n\tLegacySymbolName()\n\tLegacySymbolName()\n}\n", i)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	t.Run("80_file_dry_run_saves_over_40_percent_and_preserves_diffs", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:   `const files = fs.glob("pkg/**/*.go").sort(); return fs.replaceAll(files, "LegacySymbolName", "ModernSymbolName");`,
			Cwd:    dir,
			DryRun: true,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		jsonPayload := marshalCompactNoEscape(res.Result)
		compactPayload := renderInlineResult(res.Result)

		byteReduction := float64(len(jsonPayload)-len(compactPayload)) / float64(len(jsonPayload))
		if byteReduction < 0.40 {
			t.Fatalf("expected >=40%% byte reduction on 80-file result payload, got %.1f%% (json=%d compact=%d)",
				byteReduction*100, len(jsonPayload), len(compactPayload))
		}
		// Rough token estimate (~len/4 or word/punct split) must also drop >=40%.
		estTokens := func(s string) int {
			// Count transitions between alnum and non-alnum / whitespace as a lightweight BPE proxy.
			tokens := 0
			inWord := false
			for i := 0; i < len(s); i++ {
				c := s[i]
				isWord := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
				if isWord {
					if !inWord {
						tokens++
						inWord = true
					}
				} else {
					inWord = false
					if c != ' ' && c != '\n' && c != '\t' {
						tokens++
					}
				}
			}
			return tokens
		}
		jsonToks := estTokens(jsonPayload)
		compactToks := estTokens(compactPayload)
		tokReduction := float64(jsonToks-compactToks) / float64(jsonToks)
		if tokReduction < 0.40 {
			t.Fatalf("expected >=40%% estimated token reduction on 80-file result payload, got %.1f%% (json=%d compact=%d)",
				tokReduction*100, jsonToks, compactToks)
		}

		for _, want := range []string{
			"changed: true",
			"dryRun: true",
			"filesChanged: 80",
			"filesScanned: 80",
			"ok: true",
			"totalOccurrences: 160",
			"=== files ===\n",
			"pkg/mod_00/handler_00.go (2)",
			"pkg/mod_07/handler_79.go (2)",
		} {
			if !strings.Contains(compactPayload, want) {
				t.Fatalf("expected %q in compact payload:\n%s", want, compactPayload)
			}
		}
		if strings.Contains(compactPayload, `{"file":`) {
			t.Fatalf("expected compact plain-text lines instead of JSON objects:\n%s", compactPayload)
		}

		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("expected formatted output <= %d bytes, got %d", maxOutByteLimit, len(formatted))
		}
		if !strings.Contains(formatted, "--- diffs ---") {
			t.Fatalf("expected dryRun compact diffs section to remain intact:\n%s", formatted)
		}
		if !strings.Contains(formatted, "=== files ===\n") {
			t.Fatalf("expected === files === section in formatted output:\n%s", formatted)
		}
	})

	t.Run("direct_return_r_files_and_js_property_access", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code: `
				const files = fs.glob("pkg/mod_00/*.go").sort();
				const r = fs.replaceAll(files, "LegacySymbolName", "ModernSymbolName");
				if (r.files.length !== 10) throw new Error("expected 10 files");
				if (r.files[0].file !== "pkg/mod_00/handler_00.go") throw new Error("unexpected file: " + r.files[0].file);
				if (r.files[0].occurrences !== 2) throw new Error("unexpected occurrences: " + r.files[0].occurrences);
				return r.files;
			`,
			Cwd:    dir,
			DryRun: true,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		rendered := renderInlineResult(res.Result)
		if strings.Contains(rendered, `{"file":`) {
			t.Fatalf("expected direct r.files return to render compact lines, got JSON: %s", rendered)
		}
		if !strings.Contains(rendered, "pkg/mod_00/handler_00.go (2)\npkg/mod_00/handler_01.go (2)") {
			t.Fatalf("unexpected direct r.files compact output:\n%s", rendered)
		}
	})

	t.Run("soft_errors_render_compact_lines", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code: `
				const files = fs.glob("pkg/mod_00/*.go").sort();
				files.push("pkg/missing_01.go", "pkg/missing_02.go");
				const r = fs.replaceAll(files, "LegacySymbolName", "ModernSymbolName", { optional: false, soft: true });
				if (r.ok !== false) throw new Error("expected ok=false");
				if (!Array.isArray(r.errors) || r.errors.length !== 2) throw new Error("expected 2 soft errors");
				if (r.errors[0].file !== "pkg/missing_01.go" || r.errors[0].occurrences !== 0 || !r.errors[0].error.includes("file not found")) {
					throw new Error("unexpected soft error object: " + JSON.stringify(r.errors[0]));
				}
				return r;
			`,
			Cwd:    dir,
			DryRun: true,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		rendered := renderInlineResult(res.Result)
		for _, want := range []string{
			"ok: false",
			"=== errors ===\n",
			"pkg/missing_01.go (0): fs.replaceAll: file not found: pkg/missing_01.go",
			"pkg/missing_02.go (0): fs.replaceAll: file not found: pkg/missing_02.go",
			"=== files ===\n",
			"pkg/mod_00/handler_00.go (2)",
		} {
			if !strings.Contains(rendered, want) {
				t.Fatalf("expected %q in soft-error rendered output:\n%s", want, rendered)
			}
		}
	})

	t.Run("small_result_stays_compact_json", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:   `return fs.replaceAll(["pkg/mod_00/handler_00.go", "pkg/mod_00/handler_01.go"], "LegacySymbolName", "ModernSymbolName");`,
			Cwd:    dir,
			DryRun: true,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %T", res.Result)
		}
		if shouldRenderMultilineMap(m) {
			t.Fatalf("expected small 2-file replaceAll map (<%d section bytes) to stay compact JSON", multilineMapMinSectionBytes)
		}
		rendered := renderInlineResult(res.Result)
		if rendered != marshalCompactNoEscape(res.Result) {
			t.Fatalf("expected compact JSON for small map, got:\n%s", rendered)
		}
	})

	t.Run("fallback_to_json_on_extra_keys_or_newlines", func(t *testing.T) {
		cases := []struct {
			name string
			val  any
		}{
			{
				name: "extra_key_in_slice",
				val: []map[string]any{
					{"file": "pkg/a.go", "occurrences": 2, "extra": "keep"},
				},
			},
			{
				name: "non_int_occurrences",
				val: []map[string]any{
					{"file": "pkg/a.go", "occurrences": 1.5},
				},
			},
			{
				name: "non_string_error",
				val: []map[string]any{
					{"file": "pkg/a.go", "occurrences": 0, "error": 42},
				},
			},
			{
				name: "newline_in_file",
				val: []map[string]any{
					{"file": "pkg/a\nb.go", "occurrences": 2},
				},
			},
			{
				name: "carriage_return_in_file",
				val: []map[string]any{
					{"file": "pkg/a\rb.go", "occurrences": 2},
				},
			},
			{
				name: "newline_in_error",
				val: []map[string]any{
					{"file": "pkg/a.go", "occurrences": 0, "error": "line1\nline2"},
				},
			},
			{
				name: "carriage_return_in_error",
				val: []map[string]any{
					{"file": "pkg/a.go", "occurrences": 0, "error": "line1\rline2"},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := renderInlineResult(tc.val)
				want := marshalCompactNoEscape(tc.val)
				if got != want {
					t.Fatalf("%s: expected compact JSON fallback:\ngot:  %s\nwant: %s", tc.name, got, want)
				}
			})
		}
	})

	t.Run("oversized_400_files_budgeted_head_plus_tail_truncation", func(t *testing.T) {
		files := make([]map[string]any, 400)
		for i := range 400 {
			files[i] = map[string]any{
				"file":        fmt.Sprintf("internal/services/module_%02d/handler_%03d.go", i/20, i),
				"occurrences": (i % 5) + 1,
			}
		}
		result := map[string]any{
			"ok":               true,
			"changed":          true,
			"dryRun":           true,
			"filesScanned":     400,
			"filesChanged":     400,
			"totalOccurrences": 1200,
			"files":            files,
		}
		res := ExecResult{
			Result:      result,
			DurationMs:  12,
			maxOut:      defaultMaxOutByte,
			resolvedCwd: dir,
		}
		cacheTruncatedInlineResult(&res, "sess-edit-400", dir)
		if res.resultOutputId == "" {
			t.Fatalf("expected oversized 400-file result to populate resultOutputId")
		}
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("expected formatted output <= %d bytes, got %d", maxOutByteLimit, len(formatted))
		}
		for _, want := range []string{
			"ok: true",
			"changed: true",
			"dryRun: true",
			"filesScanned: 400",
			"filesChanged: 400",
			"totalOccurrences: 1200",
			"=== files ===\n",
			"internal/services/module_00/handler_000.go (1)",
			"... (+",
			" more items)",
			"internal/services/module_19/handler_399.go (5)",
			"outputOffset: 0",
		} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("expected %q in budgeted 400-file output:\n%s", want, formatted)
			}
		}
		cached, ok := globalOutputCache.get(res.resultOutputId, "sess-edit-400", dir)
		if !ok {
			t.Fatalf("expected cached full output for %q", res.resultOutputId)
		}
		if want := renderInlineResult(result); cached != want {
			t.Fatalf("cached full output mismatch: got len=%d want len=%d", len(cached), len(want))
		}
	})
}

func TestExecFormatCheckResultPlainTextAndDeduplication(t *testing.T) {
	t.Run("full_tail_overlap_omits_tail_section", func(t *testing.T) {
		m := map[string]any{
			"ok":         false,
			"code":       1,
			"timedOut":   false,
			"totalLines": 10,
			"matchCount": 3,
			"matches":    []any{"--- FAIL: TestAlpha (0.01s)", "    alpha_test.go:12: got 1, want 2", "FAIL\tpkg/alpha\t0.02s"},
			"tail":       []any{"--- FAIL: TestAlpha (0.01s)", "    alpha_test.go:12: got 1, want 2", "FAIL\tpkg/alpha\t0.02s"},
			"durationMs": int64(45),
			"outputId":   "out_deadbeef",
			"bytes":      512,
			"cmd":        "go test ./...",
		}
		got := renderInlineResult(m)
		gotSpans, spans := renderInlineResultWithSpans(m, defaultMaxOutByte)
		if got != gotSpans || spans != nil {
			t.Fatalf("renderInlineResult and renderInlineResultWithSpans diverged or returned spans=%v", spans)
		}
		wantHeader := "ok=false code=1 timedOut=false totalLines=10 matchCount=3 durationMs=45 outputId=out_deadbeef bytes=512 cmd=go test ./..."
		if !strings.HasPrefix(got, wantHeader+"\n") {
			t.Fatalf("unexpected header:\ngot:\n%s\nwant prefix: %s", got, wantHeader)
		}
		if !strings.Contains(got, "=== matches ===\n--- FAIL: TestAlpha (0.01s)\n    alpha_test.go:12: got 1, want 2\nFAIL\tpkg/alpha\t0.02s") {
			t.Fatalf("missing unescaped matches block:\n%s", got)
		}
		if strings.Contains(got, "=== tail ===") {
			t.Fatalf("expected === tail === to be omitted when all tail lines are in matches:\n%s", got)
		}
		if !strings.Contains(got, "(tail: all 3 in matches)") {
			t.Fatalf("expected inline tail deduplication note:\n%s", got)
		}
	})

	t.Run("occurrence_aware_partial_deduplication", func(t *testing.T) {
		m := map[string]any{
			"ok":         false,
			"code":       1,
			"timedOut":   false,
			"totalLines": 8,
			"matchCount": 2,
			"matches":    []string{"ERR: disk full", "FAIL: write"},
			"tail":       []string{"ERR: disk full", "ERR: disk full", "cleanup done"},
			"durationMs": 12,
		}
		got := renderInlineResult(m)
		if !strings.Contains(got, "=== tail ===\n(1 in matches omitted)\nERR: disk full\ncleanup done") {
			t.Fatalf("expected occurrence-aware deduplication to keep second ERR line:\n%s", got)
		}
	})

	t.Run("no_overlap_no_note", func(t *testing.T) {
		m := map[string]any{
			"ok":         false,
			"code":       2,
			"timedOut":   false,
			"totalLines": 5,
			"matchCount": 1,
			"matches":    []string{"ERROR: boom"},
			"tail":       []string{"summary: 1 failed"},
			"durationMs": 9,
		}
		got := renderInlineResult(m)
		if !strings.Contains(got, "=== tail ===\nsummary: 1 failed") {
			t.Fatalf("expected plain tail section without omitted note:\n%s", got)
		}
		if strings.Contains(got, "in matches") {
			t.Fatalf("unexpected dedupe note when tail has no overlap:\n%s", got)
		}
	})

	t.Run("passing_empty_matches_and_tail", func(t *testing.T) {
		m := map[string]any{
			"ok":         true,
			"code":       0,
			"timedOut":   false,
			"totalLines": 0,
			"matchCount": 0,
			"matches":    []string{},
			"tail":       []string{},
			"durationMs": 3,
		}
		got := renderInlineResult(m)
		want := "ok=true code=0 timedOut=false totalLines=0 matchCount=0 durationMs=3"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestExecFormatCheckAllPlainTextRendering(t *testing.T) {
	passChk := map[string]any{
		"ok":         true,
		"code":       0,
		"timedOut":   false,
		"totalLines": 4,
		"matchCount": 0,
		"matches":    []any{},
		"tail":       []any{"ok  pkg/a 0.05s"},
		"durationMs": int64(50),
		"cmd":        "go vet ./...",
	}
	failChk := map[string]any{
		"ok":         false,
		"code":       1,
		"timedOut":   false,
		"totalLines": 12,
		"matchCount": 2,
		"matches":    []any{"--- FAIL: TestX (0.01s)", "FAIL\tpkg/x\t0.02s"},
		"tail":       []any{"--- FAIL: TestX (0.01s)", "FAIL\tpkg/x\t0.02s", "exit status 1"},
		"durationMs": int64(120),
		"outputId":   "out_cafebabe",
		"bytes":      340,
		"cmd":        "go test ./...",
	}
	ca := map[string]any{
		"ok":          false,
		"total":       2,
		"passedCount": 1,
		"failedCount": 1,
		"results":     []any{passChk, failChk},
	}

	got := renderInlineResult(ca)
	if !strings.HasPrefix(got, "ok=false passedCount=1 failedCount=1 total=2\n") {
		t.Fatalf("unexpected checkAll summary header:\n%s", got)
	}
	if !strings.Contains(got, "[1] PASS code=0 totalLines=4 durationMs=50 cmd=go vet ./...\n") {
		t.Fatalf("expected single summary line for passing check:\n%s", got)
	}
	if strings.Contains(got, "ok  pkg/a 0.05s") {
		t.Fatalf("expected passing check tail to be omitted in checkAll summary:\n%s", got)
	}
	if !strings.Contains(got, "[2] FAIL ok=false code=1 timedOut=false totalLines=12 matchCount=2 durationMs=120 outputId=out_cafebabe bytes=340 cmd=go test ./...\n") {
		t.Fatalf("expected failing check header block:\n%s", got)
	}
	if !strings.Contains(got, "=== matches ===\n--- FAIL: TestX (0.01s)\nFAIL\tpkg/x\t0.02s\n=== tail ===\n(2 in matches omitted)\nexit status 1") {
		t.Fatalf("expected deduplicated matches and tail for failing check:\n%s", got)
	}

	// Empty checkAll([])
	emptyCA := map[string]any{
		"ok":          true,
		"total":       0,
		"passedCount": 0,
		"failedCount": 0,
		"results":     []any{},
	}
	if gotEmpty := renderInlineResult(emptyCA); gotEmpty != "ok=true passedCount=0 failedCount=0 total=0" {
		t.Fatalf("unexpected empty checkAll rendering: %q", gotEmpty)
	}
}

func TestExecFormatCheckNestedMapPromotion(t *testing.T) {
	nested := map[string]any{
		"step": "verify",
		"check": map[string]any{
			"ok":         false,
			"code":       1,
			"timedOut":   false,
			"totalLines": 2,
			"matchCount": 1,
			"matches":    []string{"FAIL: quick"},
			"tail":       []string{"FAIL: quick"},
			"durationMs": 5,
		},
		"all": map[string]any{
			"ok":          true,
			"total":       1,
			"passedCount": 1,
			"failedCount": 0,
			"results": []map[string]any{
				{
					"ok":         true,
					"code":       0,
					"timedOut":   false,
					"totalLines": 1,
					"matchCount": 0,
					"matches":    []string{},
					"tail":       []string{"ok"},
					"durationMs": 4,
					"cmd":        "true",
				},
			},
		},
	}

	got := renderInlineResult(nested)
	for _, want := range []string{
		"=== all ===\nok=true passedCount=1 failedCount=0 total=1\n[1] PASS code=0 totalLines=1 durationMs=4 cmd=true",
		"=== check ===\nok=false code=1 timedOut=false totalLines=2 matchCount=1 durationMs=5\n=== matches ===\nFAIL: quick\n(tail: all 1 in matches)",
		`step: "verify"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in nested map output:\n%s", want, got)
		}
	}
}

func TestExecFormatCheckLosslessJSONFallback(t *testing.T) {
	validCheck := func() map[string]any {
		return map[string]any{
			"ok":         false,
			"code":       1,
			"timedOut":   false,
			"totalLines": 2,
			"matchCount": 1,
			"matches":    []string{"FAIL: a"},
			"tail":       []string{"FAIL: a"},
			"durationMs": 10,
		}
	}

	with := func(mutate func(m map[string]any)) map[string]any {
		m := validCheck()
		mutate(m)
		return m
	}

	cases := []struct {
		name string
		val  any
	}{
		{name: "extra_key", val: with(func(m map[string]any) { m["extra"] = 1 })},
		{name: "missing_durationMs", val: with(func(m map[string]any) { delete(m, "durationMs") })},
		{name: "missing_tail", val: with(func(m map[string]any) { delete(m, "tail") })},
		{name: "wrong_ok_type", val: with(func(m map[string]any) { m["ok"] = "false" })},
		{name: "non_int_code", val: with(func(m map[string]any) { m["code"] = 1.5 })},
		{name: "negative_totalLines", val: with(func(m map[string]any) { m["totalLines"] = -1 })},
		{name: "negative_matchCount", val: with(func(m map[string]any) { m["matchCount"] = -1 })},
		{name: "negative_durationMs", val: with(func(m map[string]any) { m["durationMs"] = -5 })},
		{name: "matches_nil", val: with(func(m map[string]any) { m["matches"] = nil })},
		{name: "matches_non_string_elem", val: with(func(m map[string]any) { m["matches"] = []any{"FAIL", 42} })},
		{name: "matches_embedded_newline", val: with(func(m map[string]any) { m["matches"] = []string{"line1\nline2"} })},
		{name: "tail_embedded_cr", val: with(func(m map[string]any) { m["tail"] = []string{"line1\rline2"} })},
		{name: "cmd_embedded_newline", val: with(func(m map[string]any) { m["cmd"] = "echo a\necho b" })},
		{name: "outputId_without_bytes", val: with(func(m map[string]any) { m["outputId"] = "out_123" })},
		{name: "bytes_without_outputId", val: with(func(m map[string]any) { m["bytes"] = 100 })},
		{name: "empty_outputId", val: with(func(m map[string]any) { m["outputId"] = ""; m["bytes"] = 10 })},
		{name: "outputId_newline", val: with(func(m map[string]any) { m["outputId"] = "out_\n1"; m["bytes"] = 10 })},
		{
			name: "detached_check_result",
			val: map[string]any{
				"ok":         false,
				"detached":   true,
				"running":    true,
				"jobId":      1,
				"code":       0,
				"timedOut":   false,
				"totalLines": 0,
				"matchCount": 0,
				"matches":    []any{},
				"tail":       []any{},
			},
		},
		{
			name: "checkAll_extra_key",
			val: map[string]any{
				"ok":          true,
				"total":       0,
				"passedCount": 0,
				"failedCount": 0,
				"results":     []any{},
				"extra":       true,
			},
		},
		{
			name: "checkAll_count_mismatch",
			val: map[string]any{
				"ok":          false,
				"total":       2,
				"passedCount": 0,
				"failedCount": 1,
				"results":     []any{validCheck()},
			},
		},
		{
			name: "checkAll_ok_inconsistent",
			val: map[string]any{
				"ok":          true,
				"total":       1,
				"passedCount": 0,
				"failedCount": 1,
				"results":     []any{validCheck()},
			},
		},
		{
			name: "checkAll_non_check_element",
			val: map[string]any{
				"ok":          true,
				"total":       1,
				"passedCount": 1,
				"failedCount": 0,
				"results":     []any{map[string]any{"foo": "bar"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderInlineResult(tc.val)
			want := marshalCompactNoEscape(tc.val)
			if got != want {
				t.Fatalf("expected lossless JSON fallback:\ngot:  %s\nwant: %s", got, want)
			}
		})
	}
}

func TestExecFormatCheckAndCheckAllBudgetCompactionAndCaching(t *testing.T) {
	dir := t.TempDir()

	bigMatches := make([]string, 200)
	for i := range bigMatches {
		bigMatches[i] = fmt.Sprintf("pkg/service/handler_test.go:%d: FAIL assertion mismatch expected=%q actual=%q", i+1, "alpha-value-β", "gamma-value-δ")
	}
	bigTail := make([]string, 50)
	for i := range bigTail {
		bigTail[i] = fmt.Sprintf("tail line %03d: extra context detail for package verification", i+1)
	}

	bigCheck := map[string]any{
		"ok":         false,
		"code":       1,
		"timedOut":   false,
		"totalLines": 500,
		"matchCount": len(bigMatches),
		"matches":    bigMatches,
		"tail":       bigTail,
		"durationMs": 321,
		"outputId":   "out_cmdfull",
		"bytes":      25000,
		"cmd":        "go test ./...",
	}

	t.Run("oversized_top_level_check", func(t *testing.T) {
		res := ExecResult{
			Result:      bigCheck,
			SessionId:   "sess-chk-compact",
			resolvedCwd: dir,
			maxOut:      defaultMaxOutByte,
		}
		cacheTruncatedInlineResult(&res, "sess-chk-compact", dir)
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("formatted output exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
		}
		if !utf8.ValidString(formatted) {
			t.Fatalf("formatted output is not valid UTF-8")
		}
		if res.resultOutputId == "" {
			t.Fatalf("expected oversized check result to be cached under resultOutputId")
		}
		for _, want := range []string{
			"ok=false code=1 timedOut=false totalLines=500 matchCount=200 durationMs=321 outputId=out_cmdfull bytes=25000 cmd=go test ./...",
			"=== matches ===\n",
			"=== tail ===\n",
			"... (+",
			res.resultOutputId,
		} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("expected %q in compacted check output:\n%s", want, formatted[:min(600, len(formatted))])
			}
		}
		cached, ok := globalOutputCache.get(res.resultOutputId, "sess-chk-compact", dir)
		if !ok {
			t.Fatalf("expected cached full output for %q", res.resultOutputId)
		}
		if want := renderInlineResult(bigCheck); cached != want {
			t.Fatalf("cached full output mismatch: got len=%d want len=%d", len(cached), len(want))
		}
	})

	t.Run("oversized_top_level_checkAll", func(t *testing.T) {
		passItem := map[string]any{
			"ok":         true,
			"code":       0,
			"timedOut":   false,
			"totalLines": 12,
			"matchCount": 0,
			"matches":    []string{},
			"tail":       []string{"ok"},
			"durationMs": 40,
			"cmd":        "go vet ./...",
		}
		bigCheckAll := map[string]any{
			"ok":          false,
			"total":       2,
			"passedCount": 1,
			"failedCount": 1,
			"results":     []any{passItem, bigCheck},
		}
		res := ExecResult{
			Result:      bigCheckAll,
			SessionId:   "sess-chkall-compact",
			resolvedCwd: dir,
			maxOut:      defaultMaxOutByte,
		}
		cacheTruncatedInlineResult(&res, "sess-chkall-compact", dir)
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("formatted checkAll exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
		}
		if !utf8.ValidString(formatted) {
			t.Fatalf("formatted checkAll is not valid UTF-8")
		}
		if res.resultOutputId == "" {
			t.Fatalf("expected oversized checkAll result to be cached under resultOutputId")
		}
		for _, want := range []string{
			"ok=false passedCount=1 failedCount=1 total=2\n",
			"[1] PASS code=0 totalLines=12 durationMs=40 cmd=go vet ./...\n",
			"[2] FAIL ok=false code=1 timedOut=false",
			"... (+",
			res.resultOutputId,
		} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("expected %q in compacted checkAll output:\n%s", want, formatted[:min(600, len(formatted))])
			}
		}
		cached, ok := globalOutputCache.get(res.resultOutputId, "sess-chkall-compact", dir)
		if !ok || cached != renderInlineResult(bigCheckAll) {
			t.Fatalf("cached full checkAll output missing or mismatched")
		}
	})

	t.Run("oversized_nested_map_with_check", func(t *testing.T) {
		nested := map[string]any{
			"edited": 3,
			"check":  bigCheck,
		}
		res := ExecResult{
			Result:      nested,
			SessionId:   "sess-nested-chk",
			resolvedCwd: dir,
			maxOut:      defaultMaxOutByte,
		}
		cacheTruncatedInlineResult(&res, "sess-nested-chk", dir)
		formatted := formatExecResult(res)
		if len(formatted) > maxOutByteLimit {
			t.Fatalf("formatted nested check exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
		}
		if !utf8.ValidString(formatted) {
			t.Fatalf("formatted nested check is not valid UTF-8")
		}
		for _, want := range []string{
			"=== check ===\n",
			"edited: 3",
			"(all 2 keys preserved)",
			res.resultOutputId,
		} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("expected %q in compacted nested check output:\n%s", want, formatted[:min(600, len(formatted))])
			}
		}
	})
}

func TestExecFormatCheckAndCheckAllEndToEndJSCompatAndTokenSavings(t *testing.T) {
	dir := t.TempDir()

	// 1. Verify JS object contract (enumerable keys, array types, non-enumerable streams) is unchanged.
	compatRes := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			const r = sh.check("printf 'ok line\\nFAIL: alpha mismatch\\nFAIL: beta mismatch\\n'; exit 1");
			({
				keys: Object.keys(r).sort(),
				ok: r.ok,
				code: r.code,
				matchesIsArr: Array.isArray(r.matches),
				tailIsArr: Array.isArray(r.tail),
				matchLen: r.matches.length,
				tailLen: r.tail.length,
				hasStdout: typeof r.stdout === "string" && r.stdout.indexOf("FAIL: alpha") >= 0,
				hasOut: typeof r.out === "string" && r.out.indexOf("FAIL: beta") >= 0,
				stdoutEnum: Object.prototype.propertyIsEnumerable.call(r, "stdout"),
				outEnum: Object.prototype.propertyIsEnumerable.call(r, "out"),
			});
		`,
	})
	if compatRes.Error != "" {
		t.Fatalf("JS compat script failed: %s", compatRes.Error)
	}
	cm := compatRes.Result.(map[string]any)
	if cm["ok"] != false || cm["code"] != int64(1) || cm["matchesIsArr"] != true || cm["tailIsArr"] != true ||
		cm["hasStdout"] != true || cm["hasOut"] != true || cm["stdoutEnum"] != false || cm["outEnum"] != false {
		t.Fatalf("unexpected JS compat result: %#v", cm)
	}

	// 2. Reference failing go test sh.check fixture (~3KB JSON, 14/14 tail lines in matches): >= 50% estimated token reduction.
	failLines := []string{
		"\torder_test.go:42: FAIL: subtotal mismatch: got {\"subtotal\":\"12500\",\"currency\":\"USD\"}, want {\"subtotal\":\"1250\",\"currency\":\"USD\"}",
		"--- FAIL: TestOrderTotalCalculation (0.01s)",
		"\tinvoice_test.go:88: ERROR: tax basis points rounding failed: got {\"tax\":\"199\",\"region\":\"US-CA\"}, want {\"tax\":\"200\",\"region\":\"US-CA\"}",
		"--- FAIL: TestInvoiceTaxRounding (0.01s)",
		"\trefund_test.go:114: FAIL: duplicate refund key \"ref_001\" accepted twice: payload={\"id\":\"ref_001\",\"status\":\"settled\"}",
		"--- FAIL: TestRefundIdempotency (0.02s)",
		"\tledger_test.go:203: ERROR: unbalanced journal entry: debit=\"500\", credit=\"495\", account=\"ar_100\", ref=\"jrn_88\"",
		"--- FAIL: TestLedgerBalanceCheck (0.01s)",
		"\twebhook_test.go:57: FAIL: signature header \"X-Sig-256\" mismatch: got \"sha256=abcdef01\", want \"sha256=98765432\"",
		"--- FAIL: TestWebhookSignature (0.01s)",
		"\tpayout_test.go:91: ERROR: negative payout amount \"-42\" rejected late: merchant=\"m_77\", batch=\"p_12\"",
		"--- FAIL: TestPayoutValidation (0.01s)",
		"FAIL",
		"FAIL\texample.com/billing/internal/orders\t0.064s",
	}
	mustWriteFile(t, filepath.Join(dir, "fail.log"), strings.Join(failLines, "\n")+"\n")
	failCmd := "cat fail.log; exit 1"

	resCheck := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: fmt.Sprintf(`sh.check(%q)`, failCmd),
	})
	if resCheck.Error != "" {
		t.Fatalf("sh.check failed: %s", resCheck.Error)
	}
	plainCheck := renderInlineResult(resCheck.Result)
	jsonCheck := marshalCompactNoEscape(resCheck.Result)
	plainCheckTok := bench.EstimateTokens(plainCheck)
	jsonCheckTok := bench.EstimateTokens(jsonCheck)
	checkSavings := float64(jsonCheckTok-plainCheckTok) / float64(jsonCheckTok)
	t.Logf("sh.check failing fixture: plain=%dB (%d tok) vs json=%dB (%d tok), savings=%.1f%%",
		len(plainCheck), plainCheckTok, len(jsonCheck), jsonCheckTok, checkSavings*100)
	if checkSavings < 0.50 {
		t.Fatalf("expected >= 50%% token savings on failing sh.check, got %.1f%% (plain=%d tok, json=%d tok)\nplain:\n%s",
			checkSavings*100, plainCheckTok, jsonCheckTok, plainCheck)
	}

	// 3. Reference 3-check mixed pass/fail sh.checkAll fixture: >= 40% estimated token reduction.
	resCheckAll := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: fmt.Sprintf(`sh.checkAll([
			"printf 'vet ok: 0 issues\\nchecked 24 packages\\n'",
			"printf 'build ok: bin/server\\n'",
			%q
		])`, failCmd),
	})
	if resCheckAll.Error != "" {
		t.Fatalf("sh.checkAll failed: %s", resCheckAll.Error)
	}
	plainAll := renderInlineResult(resCheckAll.Result)
	jsonAll := marshalCompactNoEscape(resCheckAll.Result)
	plainAllTok := bench.EstimateTokens(plainAll)
	jsonAllTok := bench.EstimateTokens(jsonAll)
	allSavings := float64(jsonAllTok-plainAllTok) / float64(jsonAllTok)
	t.Logf("sh.checkAll 3-check fixture: plain=%dB (%d tok) vs json=%dB (%d tok), savings=%.1f%%",
		len(plainAll), plainAllTok, len(jsonAll), jsonAllTok, allSavings*100)
	if allSavings < 0.40 {
		t.Fatalf("expected >= 40%% token savings on 3-check sh.checkAll, got %.1f%% (plain=%d tok, json=%d tok)\nplain:\n%s",
			allSavings*100, plainAllTok, jsonAllTok, plainAll)
	}
}

func TestExecFormatDeduplicateEditDiffsAndCompactArrays(t *testing.T) {
	seedServiceFiles := func(t *testing.T, dir string, n int) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
			t.Fatalf("mkdir pkg: %v", err)
		}
		for i := 1; i <= n; i++ {
			rel := fmt.Sprintf("pkg/service_%d.go", i)
			content := fmt.Sprintf(
				"package pkg\n\nfunc Handle%d() string {\n\tconst mode = \"legacy\"\n\treturn mode\n}\n",
				i,
			)
			mustWriteFile(t, filepath.Join(dir, rel), content)
		}
	}

	t.Run("single_edit_and_editLines_across_diff_modes", func(t *testing.T) {
		modes := []struct {
			name     string
			diffMode string
			dryRun   bool
			wantDiff bool
		}{
			{name: "stat", diffMode: "stat", dryRun: false, wantDiff: true},
			{name: "compact", diffMode: "compact", dryRun: false, wantDiff: true},
			{name: "auto", diffMode: "auto", dryRun: false, wantDiff: true},
			{name: "full", diffMode: "full", dryRun: false, wantDiff: true},
			{name: "dryRun", diffMode: "", dryRun: true, wantDiff: true},
			{name: "none", diffMode: "none", dryRun: false, wantDiff: false},
		}
		for _, tc := range modes {
			t.Run(tc.name+"_fs_edit", func(t *testing.T) {
				dir := t.TempDir()
				seedServiceFiles(t, dir, 1)
				res := runCodeExec(ExecRequest{
					Cwd:      dir,
					DiffMode: tc.diffMode,
					DryRun:   tc.dryRun,
					Code:     `return fs.edit("pkg/service_1.go", "\"legacy\"", "\"modern\"");`,
				})
				if res.Error != "" {
					t.Fatalf("unexpected error: %s", res.Error)
				}
				// res.Result in memory must NOT be mutated (still carries "diff" when diffMode != "none").
				m, ok := res.Result.(map[string]any)
				if !ok {
					t.Fatalf("expected map[string]any result, got %T", res.Result)
				}
				_, hasInMemDiff := m["diff"]
				if hasInMemDiff != tc.wantDiff {
					t.Fatalf("in-memory res.Result[diff] presence=%v, want %v", hasInMemDiff, tc.wantDiff)
				}

				formatted := formatExecResult(res)
				if len(formatted) > maxOutByteLimit {
					t.Fatalf("formatted exceeded %d bytes: %d", maxOutByteLimit, len(formatted))
				}
				if strings.Contains(formatted, `"diff":`) {
					t.Fatalf("expected inline diff to be deduplicated, got:\n%s", formatted)
				}
				if tc.wantDiff {
					if !strings.Contains(formatted, "--- diffs ---\n") {
						t.Fatalf("expected --- diffs --- section, got:\n%s", formatted)
					}
					if strings.Count(formatted, "pkg/service_1.go") < 2 {
						t.Fatalf("expected file path in inline metadata and diffs, got:\n%s", formatted)
					}
				} else if strings.Contains(formatted, "--- diffs ---") {
					t.Fatalf("unexpected --- diffs --- in diffMode=none:\n%s", formatted)
				}
				if tc.dryRun {
					// Verify single dryRun response matches ~351B / ~149 tokens target.
					if len(formatted) > 420 {
						t.Fatalf("expected single dryRun fs.edit <= 420 bytes, got %d bytes:\n%s", len(formatted), formatted)
					}
					if strings.Count(formatted, "--- a/pkg/service_1.go") != 1 {
						t.Fatalf("expected unified diff exactly once, got:\n%s", formatted)
					}
				}
			})

			t.Run(tc.name+"_fs_editLines", func(t *testing.T) {
				dir := t.TempDir()
				seedServiceFiles(t, dir, 1)
				res := runCodeExec(ExecRequest{
					Cwd:      dir,
					DiffMode: tc.diffMode,
					DryRun:   tc.dryRun,
					Code:     `return fs.editLines("pkg/service_1.go", 4, 4, "\tconst mode = \"modern\"");`,
				})
				if res.Error != "" {
					t.Fatalf("unexpected error: %s", res.Error)
				}
				formatted := formatExecResult(res)
				if strings.Contains(formatted, `"diff":`) {
					t.Fatalf("expected inline diff to be deduplicated for editLines, got:\n%s", formatted)
				}
				if tc.wantDiff && !strings.Contains(formatted, "--- diffs ---\n") {
					t.Fatalf("expected --- diffs --- section for editLines, got:\n%s", formatted)
				}
			})
		}
	})

	t.Run("four_file_batch_edit_stat_and_dryRun_token_savings", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			diffMode string
			dryRun   bool
		}{
			{name: "stat", diffMode: "stat", dryRun: false},
			{name: "dryRun", diffMode: "", dryRun: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				seedServiceFiles(t, dir, 4)
				res := runCodeExec(ExecRequest{
					Cwd:      dir,
					DiffMode: tc.diffMode,
					DryRun:   tc.dryRun,
					Code: `
						const files = ["pkg/service_1.go", "pkg/service_2.go", "pkg/service_3.go", "pkg/service_4.go"];
						return files.map(f => fs.edit(f, "\"legacy\"", "\"modern\""));
					`,
				})
				if res.Error != "" {
					t.Fatalf("unexpected error: %s", res.Error)
				}
				formatted := formatExecResult(res)
				if strings.Contains(formatted, `"diff":`) || strings.Contains(formatted, `\"`) || strings.Contains(formatted, `\n`) {
					t.Fatalf("expected compact plain-text batch summary with no escaped JSON or inline diff, got:\n%s", formatted)
				}
				for i := 1; i <= 4; i++ {
					wantLine := fmt.Sprintf("pkg/service_%d.go (1)", i)
					if tc.dryRun {
						wantLine = fmt.Sprintf("pkg/service_%d.go (1, dryRun)", i)
					}
					if !strings.Contains(formatted, wantLine) {
						t.Fatalf("expected compact line %q in output:\n%s", wantLine, formatted)
					}
				}
				if !strings.Contains(formatted, "--- diffs ---\n") {
					t.Fatalf("expected --- diffs --- block, got:\n%s", formatted)
				}

				// Compare against legacy uncompacted JSON + duplicate diffs baseline.
				legacyBaseline := "=> " + marshalCompactNoEscape(res.Result) + "\n" + renderExecDiffsBudgeted(res.Diffs, maxOutByteLimit) + formatExecMeta(res)
				gotTok := bench.EstimateTokens(formatted)
				baseTok := bench.EstimateTokens(legacyBaseline)
				savings := float64(baseTok-gotTok) / float64(baseTok)
				t.Logf("4-file batch %s: got=%dB (%d tok) vs legacy=%dB (%d tok), savings=%.1f%%",
					tc.name, len(formatted), gotTok, len(legacyBaseline), baseTok, savings*100)
				if savings < 0.50 {
					t.Fatalf("expected >= 50%% token savings on 4-file batch %s, got %.1f%% (got=%d tok, legacy=%d tok)\nformatted:\n%s",
						tc.name, savings*100, gotTok, baseTok, formatted)
				}
			})
		}
	})

	t.Run("mixed_batch_changed_unchanged_soft_failed", func(t *testing.T) {
		dir := t.TempDir()
		seedServiceFiles(t, dir, 3)
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			DiffMode: "stat",
			Code: `
				return [
					fs.edit("pkg/service_1.go", "\"legacy\"", "\"modern\""),
					fs.edit("pkg/service_2.go", "\"legacy\"", "\"legacy\""),
					fs.edit("pkg/service_3.go", "nonexistent_token", "x", { soft: true }),
				];
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		formatted := formatExecResult(res)
		for _, want := range []string{
			"pkg/service_1.go (1)",
			"pkg/service_2.go (0, unchanged)",
			"pkg/service_3.go (0, error):",
			"--- diffs ---\npkg/service_1.go (+1/-1 lines)",
		} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("expected %q in formatted output:\n%s", want, formatted)
			}
		}

		// Mixed batch for fs.editLines (changed + unchanged + soft-failed).
		resLines := runCodeExec(ExecRequest{
			Cwd:      dir,
			DiffMode: "stat",
			Code: `
				return [
					fs.editLines("pkg/service_2.go", 4, 4, "\tconst mode = \"modern\""),
					fs.editLines("pkg/service_3.go", 4, 4, "\tconst mode = \"legacy\""),
					fs.editLines("pkg/service_3.go", 99, 100, "x", { soft: true }),
				];
			`,
		})
		if resLines.Error != "" {
			t.Fatalf("unexpected error: %s", resLines.Error)
		}
		formattedLines := formatExecResult(resLines)
		for _, want := range []string{
			"pkg/service_2.go (lines 4-4)",
			"pkg/service_3.go (unchanged)",
			"pkg/service_3.go (error): fs.editLines: invalid line range",
			"--- diffs ---\npkg/service_2.go (+1/-1 lines)",
		} {
			if !strings.Contains(formattedLines, want) {
				t.Fatalf("expected %q in editLines formatted output:\n%s", want, formattedLines)
			}
		}
	})

	t.Run("js_direct_diff_and_stringify_preserved", func(t *testing.T) {
		dir := t.TempDir()
		seedServiceFiles(t, dir, 1)
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			DiffMode: "compact",
			Code: `
				const r = fs.edit("pkg/service_1.go", "\"legacy\"", "\"modern\"");
				const parsed = JSON.parse(JSON.stringify(r));
				return {
					hasDiff: typeof r.diff === "string" && r.diff.includes("+	const mode = \"modern\""),
					hasParsedDiff: typeof parsed.diff === "string" && parsed.diff.includes("--- a/pkg/service_1.go"),
					directDiff: r.diff,
				};
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		if m["hasDiff"] != true || m["hasParsedDiff"] != true {
			t.Fatalf("expected JS r.diff and JSON.stringify(r) to preserve diff, got: %#v", m)
		}
		formatted := formatExecResult(res)
		// Arbitrary user map key "directDiff" must NOT be stripped.
		if !strings.Contains(formatted, "=== directDiff ===") {
			t.Fatalf("expected arbitrary user map with directDiff to remain intact:\n%s", formatted)
		}

		// Returning r.diff directly returns the diff string.
		resStr := runCodeExec(ExecRequest{
			Cwd:    dir,
			DryRun: true,
			Code:   `const r = fs.edit("pkg/service_1.go", "\"modern\"", "\"v2\""); return r.diff;`,
		})
		if resStr.Error != "" {
			t.Fatalf("unexpected error: %s", resStr.Error)
		}
		if s, ok := resStr.Result.(string); !ok || !strings.Contains(s, "--- a/pkg/service_1.go") {
			t.Fatalf("expected direct r.diff string, got %#v", resStr.Result)
		}
	})

	t.Run("repeated_edits_same_file_single_consolidated_diff", func(t *testing.T) {
		dir := t.TempDir()
		mustWriteFile(t, filepath.Join(dir, "repeat.txt"), "line1\nline2\nline3\n")
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			DiffMode: "full",
			Code: `
				const e1 = fs.edit("repeat.txt", "line1", "LINE1");
				const e2 = fs.edit("repeat.txt", "line3", "LINE3");
				return [e1, e2];
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		formatted := formatExecResult(res)
		if !strings.Contains(formatted, "=> repeat.txt (1)\nrepeat.txt (1)\n--- diffs ---\n") {
			t.Fatalf("expected two per-call summary lines followed by one consolidated net diff:\n%s", formatted)
		}
		if strings.Count(formatted, "--- a/repeat.txt") != 1 {
			t.Fatalf("expected exactly one consolidated diff header, got:\n%s", formatted)
		}
	})

	t.Run("omitted_diff_files_and_arbitrary_user_maps_keep_diff", func(t *testing.T) {
		// When res.Diffs truncates trailing files (omitting pkg/b.go), pkg/b.go must retain its inline diff.
		origA := map[string]any{
			"ok": true, "changed": true, "file": "pkg/a.go", "dryRun": false,
			"occurrences": int64(1), "diff": "pkg/a.go (+1/-1 lines)",
		}
		origB := map[string]any{
			"ok": true, "changed": true, "file": "pkg/b.go", "dryRun": false,
			"occurrences": int64(1), "diff": "pkg/b.go (+2/-1 lines)",
		}
		userMap := map[string]any{
			"file": "pkg/a.go",
			"diff": "custom user diff payload",
		}
		res := ExecResult{
			EditedFiles: []string{"pkg/a.go", "pkg/b.go"},
			Diffs: []string{
				"pkg/a.go (+1/-1 lines)",
				"... (+1 more edited files omitted from diffs)",
			},
			Result: map[string]any{
				"a":    origA,
				"b":    origB,
				"user": userMap,
			},
		}
		formatted := formatExecResult(res)
		// origA was covered by res.Diffs -> its inline diff is stripped.
		if strings.Contains(formatted, `"a":{"changed":true,"diff":`) {
			t.Fatalf("expected covered file a to have inline diff stripped:\n%s", formatted)
		}
		// origB was omitted from res.Diffs -> its inline diff MUST be kept.
		if !strings.Contains(formatted, "pkg/b.go (+2/-1 lines)") {
			t.Fatalf("expected omitted file b to retain inline diff:\n%s", formatted)
		}
		// Arbitrary user map without edit-result shape MUST keep its diff field.
		if !strings.Contains(formatted, "custom user diff payload") {
			t.Fatalf("expected arbitrary user map diff to remain untouched:\n%s", formatted)
		}
		// Caller-owned maps must not be mutated.
		if origA["diff"] != "pkg/a.go (+1/-1 lines)" {
			t.Fatalf("caller-owned origA map was mutated: %#v", origA)
		}
	})

	t.Run("partial_edits_only_subset_returned", func(t *testing.T) {
		dir := t.TempDir()
		seedServiceFiles(t, dir, 3)
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			DiffMode: "stat",
			Code: `
				fs.edit("pkg/service_1.go", "\"legacy\"", "\"modern\"");
				const r2 = fs.edit("pkg/service_2.go", "\"legacy\"", "\"modern\"");
				fs.edit("pkg/service_3.go", "\"legacy\"", "\"modern\"");
				return r2;
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		formatted := formatExecResult(res)
		if strings.Contains(formatted, `"diff":`) {
			t.Fatalf("expected returned r2 inline diff to be stripped:\n%s", formatted)
		}
		for i := 1; i <= 3; i++ {
			want := fmt.Sprintf("pkg/service_%d.go (+1/-1 lines)", i)
			if !strings.Contains(formatted, want) {
				t.Fatalf("expected all 3 diffs under --- diffs ---, missing %q:\n%s", want, formatted)
			}
		}
	})
}




func TestExecFormatShellParallelPlainTextRendering(t *testing.T) {
	items := []any{
		map[string]any{
			"ok":         true,
			"code":       0,
			"stdout":     "line 1: \"alpha\"\nline 2: \"beta\"\n",
			"stderr":     "",
			"timedOut":   false,
			"durationMs": int64(12),
		},
		map[string]any{
			"ok":         false,
			"code":       1,
			"stdout":     "partial output\n",
			"stderr":     "err: failed to open \"config.json\"\n",
			"timedOut":   false,
			"durationMs": int64(25),
		},
		map[string]any{
			"ok":         false,
			"code":       -1,
			"stdout":     "",
			"stderr":     "",
			"timedOut":   true,
			"durationMs": int64(5000),
		},
	}

	got := renderInlineResult(items)
	gotSpans, spans := renderInlineResultWithSpans(items, defaultMaxOutByte)
	if got != gotSpans || spans != nil {
		t.Fatalf("renderInlineResult and renderInlineResultWithSpans diverged or returned spans=%v", spans)
	}

	want := strings.Join([]string{
		"[1] PASS code=0 durationMs=12",
		`line 1: "alpha"`,
		`line 2: "beta"`,
		"[2] FAIL code=1 durationMs=25",
		"partial output",
		"[stderr]",
		`err: failed to open "config.json"`,
		"[3] FAIL code=-1 timedOut=true durationMs=5000",
	}, "\n")
	if got != want {
		t.Fatalf("unexpected sh.parallel rendering:\ngot:\n%s\n\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "timedOut=false") {
		t.Fatalf("expected default timedOut=false to be omitted:\n%s", got)
	}

	// Empty sh.parallel([]) must still render as JSON [].
	if gotEmpty := renderInlineResult([]any{}); gotEmpty != "[]" {
		t.Fatalf("empty []any rendered as %q, want %q", gotEmpty, "[]")
	}
	if gotEmptyMap := renderInlineResult([]map[string]any{}); gotEmptyMap != "[]" {
		t.Fatalf("empty []map[string]any rendered as %q, want %q", gotEmptyMap, "[]")
	}
}

func TestExecFormatJobsPlainTextRendering(t *testing.T) {
	j1 := JobSummary{
		ID:        1,
		Cmd:       "go test ./...",
		Running:   true,
		Code:      0,
		ElapsedMs: 120,
		Bytes:     4096,
		Tail:      "=== RUN TestAlpha\n--- PASS: TestAlpha (0.01s)\n",
	}
	j2 := JobSummary{
		ID:        2,
		Cmd:       "echo done",
		Running:   false,
		Code:      0,
		ElapsedMs: 15,
		Bytes:     5,
		Tail:      "",
	}
	j3 := JobSummary{
		ID:        3,
		Cmd:       "go build ./bad",
		Running:   false,
		Code:      1,
		ElapsedMs: 88,
		Bytes:     256,
		Tail:      "bad.go:10: undefined: foo\n",
	}

	want := strings.Join([]string{
		"[#1] running elapsedMs=120 bytes=4096 cmd=go test ./...",
		"=== RUN TestAlpha",
		"--- PASS: TestAlpha (0.01s)",
		"[#2] exit=0 elapsedMs=15 bytes=5 cmd=echo done",
		"[#3] exit=1 elapsedMs=88 bytes=256 cmd=go build ./bad",
		"bad.go:10: undefined: foo",
	}, "\n")

	variants := []struct {
		name string
		val  any
	}{
		{name: "typed_slice", val: []JobSummary{j1, j2, j3}},
		{name: "ptr_slice", val: []*JobSummary{&j1, &j2, &j3}},
		{name: "map_slice", val: []map[string]any{j1.ToJSON(), j2.ToJSON(), j3.ToJSON()}},
		{name: "any_mixed", val: []any{j1, &j2, j3.ToJSON()}},
	}
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			got := renderInlineResult(tc.val)
			gotSpans, spans := renderInlineResultWithSpans(tc.val, defaultMaxOutByte)
			if got != gotSpans || spans != nil {
				t.Fatalf("renderInlineResult and renderInlineResultWithSpans diverged or returned spans=%v", spans)
			}
			if got != want {
				t.Fatalf("unexpected sh.jobs rendering:\ngot:\n%s\n\nwant:\n%s", got, want)
			}
		})
	}

	// Empty sh.jobs() must still render as JSON [].
	if gotEmpty := renderInlineResult([]JobSummary{}); gotEmpty != "[]" {
		t.Fatalf("empty []JobSummary rendered as %q, want %q", gotEmpty, "[]")
	}
}

func TestExecFormatShellAndJobsNestedMapPromotion(t *testing.T) {
	nested := map[string]any{
		"step": "verify",
		"parallel": []any{
			map[string]any{
				"ok":         true,
				"code":       0,
				"stdout":     "vet ok\n",
				"stderr":     "",
				"timedOut":   false,
				"durationMs": 10,
			},
		},
		"jobs": []JobSummary{
			{
				ID:        7,
				Cmd:       "tail -f app.log",
				Running:   true,
				Code:      0,
				ElapsedMs: 500,
				Bytes:     128,
				Tail:      "ready on :8080\n",
			},
		},
	}

	got := renderInlineResult(nested)
	for _, want := range []string{
		"=== jobs ===\n[#7] running elapsedMs=500 bytes=128 cmd=tail -f app.log\nready on :8080",
		"=== parallel ===\n[1] PASS code=0 durationMs=10\nvet ok",
		`step: "verify"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in nested map output:\n%s", want, got)
		}
	}

	// Map with only empty slices should not promote.
	emptyNested := map[string]any{
		"parallel": []any{},
		"jobs":     []JobSummary{},
	}
	if gotEmpty := renderInlineResult(emptyNested); gotEmpty != `{"jobs":[],"parallel":[]}` {
		t.Fatalf("expected empty nested slices to remain JSON, got %q", gotEmpty)
	}
}

func TestExecFormatShellAndJobsLosslessJSONFallback(t *testing.T) {
	validShell := func() map[string]any {
		return map[string]any{
			"ok":         true,
			"code":       0,
			"stdout":     "ok\n",
			"stderr":     "",
			"timedOut":   false,
			"durationMs": 5,
		}
	}
	withShell := func(mutate func(m map[string]any)) []any {
		m := validShell()
		mutate(m)
		return []any{m}
	}

	validJob := func() map[string]any {
		return map[string]any{
			"id":        1,
			"cmd":       "echo hi",
			"running":   false,
			"code":      0,
			"elapsedMs": 10,
			"bytes":     3,
			"tail":      "hi\n",
		}
	}
	withJob := func(mutate func(m map[string]any)) []any {
		m := validJob()
		mutate(m)
		return []any{m}
	}

	cases := []struct {
		name string
		val  any
	}{
		{name: "shell_extra_key", val: withShell(func(m map[string]any) { m["extra"] = 1 })},
		{name: "shell_missing_stderr", val: withShell(func(m map[string]any) { delete(m, "stderr") })},
		{name: "shell_wrong_ok_type", val: withShell(func(m map[string]any) { m["ok"] = "true" })},
		{name: "shell_inconsistent_ok_code", val: withShell(func(m map[string]any) { m["code"] = 1 })},
		{name: "shell_inconsistent_ok_timeout", val: withShell(func(m map[string]any) { m["timedOut"] = true })},
		{name: "shell_negative_duration", val: withShell(func(m map[string]any) { m["durationMs"] = -1 })},
		{name: "shell_non_int_code", val: withShell(func(m map[string]any) { m["code"] = 0.5 })},
		{name: "job_extra_key", val: withJob(func(m map[string]any) { m["extra"] = "x" })},
		{name: "job_missing_cmd", val: withJob(func(m map[string]any) { delete(m, "cmd") })},
		{name: "job_cmd_newline", val: withJob(func(m map[string]any) { m["cmd"] = "echo a\necho b" })},
		{name: "job_cmd_cr", val: withJob(func(m map[string]any) { m["cmd"] = "echo a\recho b" })},
		{name: "job_struct_cmd_newline", val: []JobSummary{{ID: 1, Cmd: "a\nb", Running: false, Code: 0, ElapsedMs: 1, Bytes: 1}}},
		{name: "job_struct_cmd_cr", val: []JobSummary{{ID: 1, Cmd: "a\rb", Running: false, Code: 0, ElapsedMs: 1, Bytes: 1}}},
		{name: "job_running_nonzero_code", val: withJob(func(m map[string]any) { m["running"] = true; m["code"] = 1 })},
		{name: "job_negative_elapsed", val: withJob(func(m map[string]any) { m["elapsedMs"] = -5 })},
		{name: "job_negative_bytes", val: withJob(func(m map[string]any) { m["bytes"] = -1 })},
		{name: "job_wrong_tail_type", val: withJob(func(m map[string]any) { m["tail"] = 123 })},
		{name: "job_nil_ptr", val: []*JobSummary{nil}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderInlineResult(tc.val)
			want := marshalCompactNoEscape(tc.val)
			if got != want {
				t.Fatalf("expected lossless JSON fallback:\ngot:  %s\nwant: %s", got, want)
			}
		})
	}
}

func TestExecFormatShellAndJobsBudgetCompactionAndCaching(t *testing.T) {
	t.Run("shell_parallel_compacted_with_stderr_preserved", func(t *testing.T) {
		var bigOut strings.Builder
		for i := range 40 {
			fmt.Fprintf(&bigOut, "stdout-line-%02d: payload-data-for-parallel-command\n", i)
		}
		items := []any{
			map[string]any{
				"ok":         true,
				"code":       0,
				"stdout":     "quick-ok\n",
				"stderr":     "",
				"timedOut":   false,
				"durationMs": 4,
			},
			map[string]any{
				"ok":         false,
				"code":       1,
				"stdout":     bigOut.String(),
				"stderr":     "fatal: assertion failed\n",
				"timedOut":   false,
				"durationMs": 30,
			},
		}
		res := ExecResult{Result: items, maxOut: 520}
		cacheTruncatedInlineResult(&res, "sess-sh", "/tmp/ws")
		if res.resultOutputId == "" {
			t.Fatal("expected oversized sh.parallel result to be cached with resultOutputId")
		}
		formatted := formatExecResult(res)
		if len(formatted) > 520 {
			t.Fatalf("formatted length %d exceeded maxOut 520:\n%s", len(formatted), formatted)
		}
		for _, want := range []string{
			"[1] PASS code=0 durationMs=4\nquick-ok",
			"[2] FAIL code=1 durationMs=30",
			"[stderr]\nfatal: assertion failed",
			"2 items, truncated)",
			res.resultOutputId,
		} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("expected %q in compacted sh.parallel output:\n%s", want, formatted)
			}
		}
	})

	t.Run("jobs_compacted_with_slice_footer_and_outputId", func(t *testing.T) {
		var bigTail strings.Builder
		for i := range 40 {
			fmt.Fprintf(&bigTail, "job-log-%02d: streaming-output-from-background-task\n", i)
		}
		jobs := []JobSummary{
			{ID: 1, Cmd: "echo short", Running: false, Code: 0, ElapsedMs: 5, Bytes: 6, Tail: "short\n"},
			{ID: 2, Cmd: "go test ./...", Running: true, Code: 0, ElapsedMs: 900, Bytes: 4096, Tail: bigTail.String()},
		}
		res := ExecResult{Result: jobs, maxOut: 480}
		cacheTruncatedInlineResult(&res, "sess-jobs", "/tmp/ws")
		if res.resultOutputId == "" {
			t.Fatal("expected oversized sh.jobs result to be cached with resultOutputId")
		}
		formatted := formatExecResult(res)
		if len(formatted) > 480 {
			t.Fatalf("formatted length %d exceeded maxOut 480:\n%s", len(formatted), formatted)
		}
		for _, want := range []string{
			"[#1] exit=0 elapsedMs=5 bytes=6 cmd=echo short\nshort",
			"[#2] running elapsedMs=900 bytes=4096 cmd=go test ./...",
			"2 items, truncated)",
			res.resultOutputId,
		} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("expected %q in compacted sh.jobs output:\n%s", want, formatted)
			}
		}
	})

	t.Run("nested_map_compacted_preserves_all_keys", func(t *testing.T) {
		var bigOut strings.Builder
		for i := range 30 {
			fmt.Fprintf(&bigOut, "nested-line-%02d: xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n", i)
		}
		nested := map[string]any{
			"meta": "ok",
			"parallel": []any{
				map[string]any{
					"ok":         true,
					"code":       0,
					"stdout":     bigOut.String(),
					"stderr":     "",
					"timedOut":   false,
					"durationMs": 11,
				},
			},
			"jobs": []JobSummary{
				{ID: 4, Cmd: "worker", Running: true, Code: 0, ElapsedMs: 250, Bytes: 2048, Tail: bigOut.String()},
			},
		}
		res := ExecResult{Result: nested, maxOut: 620}
		cacheTruncatedInlineResult(&res, "sess-nested", "/tmp/ws")
		formatted := formatExecResult(res)
		if len(formatted) > 620 {
			t.Fatalf("formatted length %d exceeded maxOut 620:\n%s", len(formatted), formatted)
		}
		for _, want := range []string{"=== jobs ===", "=== parallel ===", `meta: "ok"`, "all 3 keys preserved"} {
			if !strings.Contains(formatted, want) {
				t.Fatalf("expected %q in compacted nested output:\n%s", want, formatted)
			}
		}
	})
}

func TestExecFormatShellParallelAndJobsEndToEnd(t *testing.T) {
	dir := t.TempDir()
	allowShell := true

	// 1. sh.parallel with 4 commands: verify plain-text rendering and token reduction vs JSON.
	parRes := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code: `sh.parallel([
			"printf 'pkg/a: \"ok\"\\nline 2\\n'",
			"printf 'pkg/b: \"ok\"\\nline 2\\n'",
			"printf 'pkg/c: \"partial\"\\n'; printf 'err: \"boom\"\\n' >&2; exit 1",
			"printf 'pkg/d: \"ok\"\\n'"
		])`,
	})
	if parRes.Error != "" {
		t.Fatalf("sh.parallel failed: %s", parRes.Error)
	}
	plainPar := renderInlineResult(parRes.Result)
	jsonPar := marshalCompactNoEscape(parRes.Result)
	plainParTok := bench.EstimateTokens(plainPar)
	jsonParTok := bench.EstimateTokens(jsonPar)
	parSavings := float64(jsonParTok-plainParTok) / float64(jsonParTok)
	t.Logf("sh.parallel 4-cmd fixture: plain=%dB (%d tok) vs json=%dB (%d tok), savings=%.1f%%",
		len(plainPar), plainParTok, len(jsonPar), jsonParTok, parSavings*100)
	if parSavings < 0.20 {
		t.Fatalf("expected >= 20%% token savings on sh.parallel, got %.1f%%\nplain:\n%s\njson:\n%s",
			parSavings*100, plainPar, jsonPar)
	}
	for _, want := range []string{
		"[1] PASS code=0",
		`pkg/a: "ok"`,
		"[3] FAIL code=1",
		"[stderr]\n" + `err: "boom"`,
	} {
		if !strings.Contains(plainPar, want) {
			t.Fatalf("expected %q in sh.parallel output:\n%s", want, plainPar)
		}
	}

	// 2. Empty sh.parallel([]) renders as [].
	emptyPar := runCodeExec(ExecRequest{Cwd: dir, AllowShell: &allowShell, Code: `sh.parallel([])`})
	if emptyPar.Error != "" {
		t.Fatalf("empty sh.parallel failed: %s", emptyPar.Error)
	}
	if got := renderInlineResult(emptyPar.Result); got != "[]" {
		t.Fatalf("empty sh.parallel([]) rendered as %q, want %q", got, "[]")
	}

	// 3. sh.jobs() unmutated ([]JobSummary) and JS-filtered ([]any) both render as compact plain text.
	sessID := "fmt-jobs-e2e"
	spawnRes := runCodeExec(ExecRequest{
		Cwd:        dir,
		SessionId:  sessID,
		AllowShell: &allowShell,
		Code: `
			const j1 = sh.spawn("printf 'alpha \"1\"\\nalpha \"2\"\\n'");
			const j2 = sh.spawn("printf 'beta \"1\"\\n'; exit 2");
			sh.wait(j1.jobId, 2000);
			sh.wait(j2.jobId, 2000);
			sh.jobs();
		`,
	})
	if spawnRes.Error != "" {
		t.Fatalf("sh.jobs() script failed: %s", spawnRes.Error)
	}
	if jobsSlice, ok := spawnRes.Result.([]any); !ok || len(jobsSlice) < 2 {
		t.Fatalf("expected sh.jobs() to return >=2 job entries, got %T (%#v)", spawnRes.Result, spawnRes.Result)
	}
	plainJobs := renderInlineResult(spawnRes.Result)
	jsonJobs := marshalCompactNoEscape(spawnRes.Result)
	plainJobsTok := bench.EstimateTokens(plainJobs)
	jsonJobsTok := bench.EstimateTokens(jsonJobs)
	jobsSavings := float64(jsonJobsTok-plainJobsTok) / float64(jsonJobsTok)
	t.Logf("sh.jobs 2-job fixture: plain=%dB (%d tok) vs json=%dB (%d tok), savings=%.1f%%",
		len(plainJobs), plainJobsTok, len(jsonJobs), jsonJobsTok, jobsSavings*100)
	if jobsSavings < 0.15 {
		t.Fatalf("expected >= 15%% token savings on sh.jobs, got %.1f%%\nplain:\n%s\njson:\n%s",
			jobsSavings*100, plainJobs, jsonJobs)
	}
	if !strings.Contains(plainJobs, "exit=0") || !strings.Contains(plainJobs, "exit=2") || !strings.Contains(plainJobs, `alpha "1"`) {
		t.Fatalf("unexpected sh.jobs plain-text output:\n%s", plainJobs)
	}

	filteredRes := runCodeExec(ExecRequest{
		Cwd:        dir,
		SessionId:  sessID,
		AllowShell: &allowShell,
		Code:       `sh.jobs().filter(j => j.code === 2)`,
	})
	if filteredRes.Error != "" {
		t.Fatalf("filtered sh.jobs() failed: %s", filteredRes.Error)
	}
	plainFiltered := renderInlineResult(filteredRes.Result)
	if !strings.Contains(plainFiltered, "exit=2") || strings.Contains(plainFiltered, "exit=0") {
		t.Fatalf("unexpected filtered sh.jobs() output:\n%s", plainFiltered)
	}
}



func TestExecFormatTabularSliceTSVCompactionAndTokenSavings(t *testing.T) {
	dir := t.TempDir()

	// Scenario 4a: 25-row fs.stat summary array from code_read.
	for i := range 25 {
		name := fmt.Sprintf("file_%02d.go", i)
		content := fmt.Sprintf("package demo\n// file %d\nfunc F%02d() int { return %d }\n", i, i, i)
		mustWriteFile(t, filepath.Join(dir, name), content)
	}
	resStat := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
			fs.glob("*.go").sort().map(function(p) {
				var st = fs.stat(p);
				return { path: p, size: st.size, lines: st.lines, isDir: st.isDir, exists: st.exists };
			})
		`,
	})
	if resStat.Error != "" {
		t.Fatalf("fs.stat summary script failed: %s", resStat.Error)
	}
	tsvStat := renderInlineResult(resStat.Result)
	jsonStat := marshalCompactNoEscape(resStat.Result)
	linesStat := strings.Split(tsvStat, "\n")
	if len(linesStat) != 26 {
		t.Fatalf("expected 1 header + 25 rows = 26 lines, got %d:\n%s", len(linesStat), tsvStat)
	}
	if linesStat[0] != "exists\tisDir\tlines\tpath\tsize" {
		t.Fatalf("expected alphabetically sorted TSV header, got %q", linesStat[0])
	}
	if !strings.HasPrefix(linesStat[1], "true\tfalse\t4\tfile_00.go\t") {
		t.Fatalf("unexpected first TSV row: %q", linesStat[1])
	}
	tsvStatTok := bench.EstimateTokens(tsvStat)
	jsonStatTok := bench.EstimateTokens(jsonStat)
	statSavings := float64(jsonStatTok-tsvStatTok) / float64(jsonStatTok)
	t.Logf("25-row fs.stat TSV: %dB (%d tok) vs JSON: %dB (%d tok), token savings=%.1f%%",
		len(tsvStat), tsvStatTok, len(jsonStat), jsonStatTok, statSavings*100)
	if statSavings < 0.55 {
		t.Fatalf("expected >= 55%% token savings on 25-row fs.stat table, got %.1f%%", statSavings*100)
	}

	// Scenario 4b: 15-row {file, lines, symbols, todoCount} audit array from code_exec.
	resAudit := runCodeExec(ExecRequest{
		ReadOnly: false,
		Cwd:      dir,
		Code: `
			var rows = [];
			for (var i = 0; i < 15; i++) {
				rows.push({
					file: "pkg/module_" + (i < 10 ? "0" : "") + i + ".go",
					lines: 120 + i * 17,
					symbols: 5 + (i % 7),
					todoCount: i % 3 === 0 ? null : i % 4
				});
			}
			rows
		`,
	})
	if resAudit.Error != "" {
		t.Fatalf("audit summary script failed: %s", resAudit.Error)
	}
	tsvAudit := renderInlineResult(resAudit.Result)
	jsonAudit := marshalCompactNoEscape(resAudit.Result)
	linesAudit := strings.Split(tsvAudit, "\n")
	if len(linesAudit) != 16 {
		t.Fatalf("expected 1 header + 15 rows = 16 lines, got %d:\n%s", len(linesAudit), tsvAudit)
	}
	if linesAudit[0] != "file\tlines\tsymbols\ttodoCount" {
		t.Fatalf("expected sorted TSV header, got %q", linesAudit[0])
	}
	if linesAudit[1] != "pkg/module_00.go\t120\t5\tnull" {
		t.Fatalf("expected nil rendered as null in TSV row, got %q", linesAudit[1])
	}
	if linesAudit[2] != "pkg/module_01.go\t137\t6\t1" {
		t.Fatalf("unexpected second audit TSV row: %q", linesAudit[2])
	}
	tsvAuditTok := bench.EstimateTokens(tsvAudit)
	jsonAuditTok := bench.EstimateTokens(jsonAudit)
	auditSavings := float64(jsonAuditTok-tsvAuditTok) / float64(jsonAuditTok)
	t.Logf("15-row audit TSV: %dB (%d tok) vs JSON: %dB (%d tok), token savings=%.1f%%",
		len(tsvAudit), tsvAuditTok, len(jsonAudit), jsonAuditTok, auditSavings*100)
	if auditSavings < 0.55 {
		t.Fatalf("expected >= 55%% token savings on 15-row audit table, got %.1f%%", auditSavings*100)
	}
}

func TestExecFormatTabularSliceNestedMultilineMap(t *testing.T) {
	dir := t.TempDir()

	// Eligible nested flat-object array >= 120 bytes promotes to === <key> === TSV section.
	rows := make([]map[string]any, 0, 8)
	for i := range 8 {
		rows = append(rows, map[string]any{
			"file":  fmt.Sprintf("pkg/handler_%02d.go", i),
			"lines": 100 + i*10,
			"ok":    i%2 == 0,
		})
	}
	val := map[string]any{
		"total": len(rows),
		"files": rows,
	}
	if !shouldRenderMultilineMap(val) {
		t.Fatalf("expected map with >=120B nested tabular slice to promote via classifyMultilineMap")
	}
	got := renderInlineResult(val)
	wantPrefix := "=== files ===\nfile\tlines\tok\npkg/handler_00.go\t100\ttrue\n"
	if !strings.HasPrefix(got, wantPrefix) {
		t.Fatalf("expected promoted TSV section prefix %q, got:\n%s", wantPrefix, got)
	}
	if !strings.HasSuffix(got, "\ntotal: 8") {
		t.Fatalf("expected sibling scalar key preserved, got:\n%s", got)
	}

	// Small nested tabular slice < 120 bytes stays compact JSON.
	tinyMap := map[string]any{
		"total": 3,
		"rows": []map[string]any{
			{"a": 1, "b": "x"},
			{"a": 2, "b": "y"},
			{"a": 3, "b": "z"},
		},
	}
	if shouldRenderMultilineMap(tinyMap) {
		t.Fatalf("expected <120B nested tabular slice to stay compact JSON")
	}
	if gotTiny := renderInlineResult(tinyMap); gotTiny != marshalCompactNoEscape(tinyMap) {
		t.Fatalf("expected compact JSON for tiny nested table:\ngot:  %s\nwant: %s", gotTiny, marshalCompactNoEscape(tinyMap))
	}

	// Oversized nested tabular slice inside a map compacts with preserved header and caches full TSV.
	bigRows := make([]map[string]any, 0, 220)
	for i := range 220 {
		bigRows = append(bigRows, map[string]any{
			"file":    fmt.Sprintf("internal/pkg/service_worker_%03d.go", i),
			"lines":   200 + i,
			"symbols": 10 + (i % 9),
			"status":  "checked_ok_long_payload_value",
		})
	}
	res := ExecResult{
		Result: map[string]any{
			"summary": "audit complete",
			"table":   bigRows,
		},
		DurationMs:  5,
		maxOut:      defaultMaxOutByte,
		resolvedCwd: dir,
	}
	cacheTruncatedInlineResult(&res, "sess-nested-tsv", dir)
	if res.resultOutputId == "" {
		t.Fatalf("expected oversized nested TSV map to cache full output")
	}
	formatted := formatExecResult(res)
	if len(formatted) > maxOutByteLimit {
		t.Fatalf("oversized nested TSV map exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
	}
	for _, want := range []string{
		"summary: \"audit complete\"",
		"=== table ===\nfile\tlines\tstatus\tsymbols\n",
		"internal/pkg/service_worker_000.go\t200\tchecked_ok_long_payload_value\t10",
		"... (+",
		" more items)\n",
		"internal/pkg/service_worker_219.go\t419\tchecked_ok_long_payload_value\t13",
		"(all 2 keys preserved)",
	} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("expected %q in compacted nested TSV map, got:\n%s", want, formatted[:min(400, len(formatted))])
		}
	}
	cached, ok := globalOutputCache.get(res.resultOutputId, "sess-nested-tsv", dir)
	if !ok || !strings.Contains(cached, "internal/pkg/service_worker_110.go\t310\t") {
		t.Fatalf("expected full uncompacted TSV map in cache, ok=%v len=%d", ok, len(cached))
	}
}

func TestExecFormatTabularSliceEdgeCaseFallbacks(t *testing.T) {
	makeWideRow := func(cols, idx int) map[string]any {
		m := make(map[string]any, cols)
		for c := range cols {
			m[fmt.Sprintf("c%02d", c)] = idx + c
		}
		return m
	}
	wide17 := []map[string]any{makeWideRow(17, 0), makeWideRow(17, 1), makeWideRow(17, 2)}

	cases := []struct {
		name string
		val  any
	}{
		{
			name: "fewer_than_3_rows_1",
			val:  []map[string]any{{"a": 1, "b": "x"}},
		},
		{
			name: "fewer_than_3_rows_2",
			val:  []map[string]any{{"a": 1, "b": "x"}, {"a": 2, "b": "y"}},
		},
		{
			name: "single_column",
			val:  []map[string]any{{"a": 1}, {"a": 2}, {"a": 3}},
		},
		{
			name: "more_than_16_columns",
			val:  wide17,
		},
		{
			name: "disjoint_keys",
			val: []map[string]any{
				{"a": 1, "b": "x"},
				{"c": 2, "d": "y"},
				{"e": 3, "f": "z"},
			},
		},
		{
			name: "low_density_below_50pct",
			val: []map[string]any{
				{"a": 1, "b": 2},
				{"a": 3, "c": 4},
				{"a": 5, "d": 6},
				{"a": 7, "e": 8},
			},
		},
		{
			name: "empty_row",
			val: []map[string]any{
				{"a": 1, "b": "x"},
				{},
				{"a": 3, "b": "z"},
			},
		},
		{
			name: "omitted_and_empty_string_collision",
			val: []map[string]any{
				{"a": 1, "b": ""},
				{"a": 2},
				{"a": 3, "b": "z"},
			},
		},
		{
			name: "union_more_than_16_columns",
			val: []map[string]any{
				makeWideRow(10, 0),
				makeWideRow(17, 1),
				makeWideRow(10, 2),
			},
		},
		{
			name: "nested_object_value",
			val: []map[string]any{
				{"a": 1, "meta": map[string]any{"k": "v"}},
				{"a": 2, "meta": map[string]any{"k": "v2"}},
				{"a": 3, "meta": map[string]any{"k": "v3"}},
			},
		},
		{
			name: "nested_slice_value",
			val: []map[string]any{
				{"a": 1, "tags": [][]string{{"x"}}},
				{"a": 2, "tags": [][]string{{"y"}}},
				{"a": 3, "tags": [][]string{{"z"}}},
			},
		},
		{
			name: "embedded_tab_in_value",
			val: []map[string]any{
				{"a": 1, "b": "ok"},
				{"a": 2, "b": "has\ttab"},
				{"a": 3, "b": "ok"},
			},
		},
		{
			name: "embedded_lf_in_value",
			val: []map[string]any{
				{"a": 1, "b": "ok"},
				{"a": 2, "b": "has\nnewline"},
				{"a": 3, "b": "ok"},
			},
		},
		{
			name: "embedded_cr_in_value",
			val: []map[string]any{
				{"a": 1, "b": "ok"},
				{"a": 2, "b": "has\rcarriage"},
				{"a": 3, "b": "ok"},
			},
		},
		{
			name: "embedded_tab_in_key",
			val: []map[string]any{
				{"a\tb": 1, "c": "x"},
				{"a\tb": 2, "c": "y"},
				{"a\tb": 3, "c": "z"},
			},
		},
		{
			name: "embedded_newline_in_key",
			val: []map[string]any{
				{"a\nb": 1, "c": "x"},
				{"a\nb": 2, "c": "y"},
				{"a\nb": 3, "c": "z"},
			},
		},
		{
			name: "nil_map_element",
			val: []map[string]any{
				{"a": 1, "b": "x"},
				nil,
				{"a": 3, "b": "z"},
			},
		},
		{
			name: "heterogeneous_any_slice",
			val: []any{
				map[string]any{"a": 1, "b": "x"},
				"not_a_map",
				map[string]any{"a": 3, "b": "z"},
			},
		},
		{
			name: "nan_float_value",
			val: []map[string]any{
				{"a": 1, "b": math.NaN()},
				{"a": 2, "b": 1.5},
				{"a": 3, "b": 2.5},
			},
		},
		{
			name: "inf_float_value",
			val: []map[string]any{
				{"a": 1, "b": math.Inf(1)},
				{"a": 2, "b": 1.5},
				{"a": 3, "b": 2.5},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := extractTabularSlice(tc.val); ok {
				t.Fatalf("%s: expected extractTabularSlice to reject fixture", tc.name)
			}
			got := renderInlineResult(tc.val)
			want := marshalCompactNoEscape(tc.val)
			if got != want {
				t.Fatalf("%s: expected exact JSON fallback:\ngot:  %s\nwant: %s", tc.name, got, want)
			}
		})
	}

	// Built-in search slice shapes (e.g. grep hits as []map[string]any) must retain priority over TSV.
	grepMaps := []map[string]any{
		{"file": "a.go", "line": 1, "text": "alpha()"},
		{"file": "a.go", "line": 2, "text": "beta()"},
		{"file": "b.go", "line": 5, "text": "gamma()"},
	}
	gotGrep := renderInlineResult(grepMaps)
	if !strings.HasPrefix(gotGrep, "a.go:\n1: alpha()\n2: beta()\nb.go:\n5: gamma()") {
		t.Fatalf("expected built-in grep renderer to take priority over TSV, got:\n%s", gotGrep)
	}
}

func TestExecFormatOversizedTabularSliceCompactionAndCaching(t *testing.T) {
	dir := t.TempDir()

	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
			var rows = [];
			for (var i = 0; i < 240; i++) {
				rows.push({
					id: i + 1,
					path: "internal/service/module_" + i + "/handler_worker.go",
					lines: 100 + i * 3,
					status: "verified_clean_payload_row_" + i
				});
			}
			rows
		`,
	})
	if res.Error != "" {
		t.Fatalf("oversized tabular script failed: %s", res.Error)
	}
	if res.resultOutputId == "" {
		t.Fatalf("expected oversized TSV table to cache full output in resultOutputId")
	}
	formatted := formatExecResult(res)
	if len(formatted) > maxOutByteLimit {
		t.Fatalf("compacted TSV table exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
	}
	for _, want := range []string{
		"=> id\tlines\tpath\tstatus\n",
		"1\t100\tinternal/service/module_0/handler_worker.go\tverified_clean_payload_row_0\n",
		"\n... (+",
		" more items)\n",
		"240\t817\tinternal/service/module_239/handler_worker.go\tverified_clean_payload_row_239\n",
		"/240 items shown)",
		"outputOffset: 0",
	} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("expected %q in compacted TSV output:\nhead:\n%s\ntail:\n%s",
				want, formatted[:min(300, len(formatted))], formatted[max(0, len(formatted)-300):])
		}
	}
	cached, ok := globalOutputCache.get(res.resultOutputId, res.SessionId, dir)
	if !ok {
		t.Fatalf("expected full TSV table cached under %q", res.resultOutputId)
	}
	if cached != renderInlineResult(res.Result) {
		t.Fatalf("cached output does not match full uncompacted TSV rendering (cached=%dB, full=%dB)",
			len(cached), len(renderInlineResult(res.Result)))
	}
	if !strings.HasPrefix(cached, "id\tlines\tpath\tstatus\n") || !strings.Contains(cached, "\n120\t457\t") {
		t.Fatalf("expected full uncompacted TSV rows in cache")
	}
}

func TestExecFormatStringSliceGroupedPaths(t *testing.T) {
	paths := []string{
		"go.mod",
		"services/billing/internal/handlers/create_invoice.go",
		"services/billing/internal/handlers/get_invoice.go",
		"services/billing/internal/handlers/void_invoice.go",
		"services/billing/internal/store/invoice_repo.go",
		"services/billing/internal/store/ledger_repo.go",
		"services/billing/internal/store/migrations/",
	}
	want := strings.Join([]string{
		"go.mod",
		"services/billing/internal/handlers/:",
		"  create_invoice.go",
		"  get_invoice.go",
		"  void_invoice.go",
		"services/billing/internal/store/:",
		"  invoice_repo.go",
		"  ledger_repo.go",
		"  migrations/",
	}, "\n")

	if got := renderInlineResult(paths); got != want {
		t.Fatalf("[]string grouped paths mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	// Homogeneous []any from JS array operations must render identically.
	anyPaths := make([]any, len(paths))
	for i, p := range paths {
		anyPaths[i] = p
	}
	if got := renderInlineResult(anyPaths); got != want {
		t.Fatalf("[]any grouped paths mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	// Unsorted/interleaved paths must preserve exact caller order:
	// non-contiguous repeats fall back to flat lines when grouping cannot save bytes.
	unsorted := []string{
		"services/alpha/internal/first.go",
		"services/beta/internal/one.go",
		"services/alpha/internal/second.go",
		"services/beta/internal/two.go",
		"services/alpha/internal/third.go",
	}
	if got := renderInlineResult(unsorted); got != strings.Join(unsorted, "\n") {
		t.Fatalf("expected interleaved paths to preserve order as flat lines, got:\n%s", got)
	}

	// Contiguous runs within an otherwise unsorted slice still group without reordering.
	contiguousRuns := []string{
		"services/beta/internal/one.go",
		"services/beta/internal/two.go",
		"services/beta/internal/three.go",
		"services/alpha/internal/first.go",
		"services/alpha/internal/second.go",
		"services/beta/internal/four.go",
	}
	wantContiguous := strings.Join([]string{
		"services/beta/internal/:",
		"  one.go",
		"  two.go",
		"  three.go",
		"services/alpha/internal/:",
		"  first.go",
		"  second.go",
		"services/beta/internal/:",
		"  four.go",
	}, "\n")
	if got := renderInlineResult(contiguousRuns); got != wantContiguous {
		t.Fatalf("contiguous run grouped paths mismatch:\ngot:\n%s\nwant:\n%s", got, wantContiguous)
	}

	// Verify fs.glob and fs.list keep returning arrays with .truncated intact.
	dir := t.TempDir()
	for _, rel := range []string{
		"services/payments/internal/charge.go",
		"services/payments/internal/refund.go",
		"services/payments/internal/webhook.go",
		"services/payments/internal/ledger.go",
	} {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		mustWriteFile(t, full, "package internal\n")
	}
	resProps := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			const g = fs.glob("**/*.go");
			const l = fs.list(".", { recursive: true });
			({
				gIsArr: Array.isArray(g),
				gHasTrunc: "truncated" in g,
				gTrunc: g.truncated,
				lIsArr: Array.isArray(l),
				lHasTrunc: "truncated" in l,
				lTrunc: l.truncated,
			});
		`,
	})
	if resProps.Error != "" {
		t.Fatalf("JS array prop check failed: %s", resProps.Error)
	}
	pm := resProps.Result.(map[string]any)
	if pm["gIsArr"] != true || pm["gHasTrunc"] != true || pm["gTrunc"] != false ||
		pm["lIsArr"] != true || pm["lHasTrunc"] != true || pm["lTrunc"] != false {
		t.Fatalf("unexpected fs.glob/fs.list array props: %#v", pm)
	}
}

func TestExecFormatStringSliceFlatFallbackAndGuards(t *testing.T) {
	// 1. Small slices (< 120B) remain valid compact JSON.
	smallCases := []any{
		[]string{"a.go", "b.go", "c.go"},
		[]any{"pkg/a.go", "pkg/b.go"},
		[]string{"line1\nline2\n", "short\n"},
	}
	for i, tc := range smallCases {
		got := renderInlineResult(tc)
		var parsed any
		if err := json.Unmarshal([]byte(got), &parsed); err != nil {
			t.Fatalf("small case %d: expected compact JSON, got err=%v out=%q", i, err, got)
		}
	}

	// 2. Flat root-level file list (>= 120B) renders as newline-delimited lines.
	flatFiles := make([]string, 12)
	for i := range flatFiles {
		flatFiles[i] = fmt.Sprintf("handler_module_%02d.go", i)
	}
	wantFlat := strings.Join(flatFiles, "\n")
	if got := renderInlineResult(flatFiles); got != wantFlat {
		t.Fatalf("flat root-level files mismatch:\ngot:\n%s\nwant:\n%s", got, wantFlat)
	}

	// 3. URL slices containing "://" must not group by slash; fall back to flat lines.
	urls := []string{
		"https://api.example.com/v1/accounts/list",
		"https://api.example.com/v1/accounts/get",
		"https://api.example.com/v1/accounts/create",
		"https://api.example.com/v1/accounts/delete",
	}
	if got := renderInlineResult(urls); got != strings.Join(urls, "\n") {
		t.Fatalf("expected URL slice to render as flat lines, got:\n%s", got)
	}

	// 3b. Spaced-slash labels and numeric date strings must not group as directories.
	spacedLabels := []string{
		"feature flag: read / write enabled for staging",
		"feature flag: read / write disabled for sandbox",
		"feature flag: read / write pending for production",
	}
	if got := renderInlineResult(spacedLabels); got != strings.Join(spacedLabels, "\n") {
		t.Fatalf("expected spaced-slash slice to render as flat lines, got:\n%s", got)
	}
	dates := []string{
		"2026/01/01", "2026/01/02", "2026/01/03", "2026/01/04",
		"2026/01/05", "2026/01/06", "2026/01/07", "2026/01/08",
		"2026/01/09", "2026/01/10", "2026/01/11", "2026/01/12",
		"2026/01/13",
	}
	if got := renderInlineResult(dates); got != strings.Join(dates, "\n") {
		t.Fatalf("expected date slice to render as flat lines, got:\n%s", got)
	}

	// 4. Unique directories where grouping does not save bytes fall back to flat lines.
	uniqueDirs := []string{
		"pkg_alpha/main.go",
		"pkg_beta/main.go",
		"pkg_gamma/main.go",
		"pkg_delta/main.go",
		"pkg_epsilon/main.go",
		"pkg_zeta/main.go",
		"pkg_eta/main.go",
		"pkg_theta/main.go",
	}
	if got := renderInlineResult(uniqueDirs); got != strings.Join(uniqueDirs, "\n") {
		t.Fatalf("expected non-saving unique dirs to render as flat lines, got:\n%s", got)
	}

	// 5. Control characters in single-line slices fall back to valid compact JSON.
	ctrlCases := [][]string{
		{"services/billing/a_very_long_path_01.go\r", "services/billing/a_very_long_path_02.go", "services/billing/a_very_long_path_03.go", "services/billing/a_very_long_path_04.go"},
		{"services/billing/a_very_long_path_01.go\tcol", "services/billing/a_very_long_path_02.go", "services/billing/a_very_long_path_03.go", "services/billing/a_very_long_path_04.go"},
		{"services/billing/a_very_long_path_01.go\x00", "services/billing/a_very_long_path_02.go", "services/billing/a_very_long_path_03.go", "services/billing/a_very_long_path_04.go"},
	}
	for i, tc := range ctrlCases {
		got := renderInlineResult(tc)
		var parsed []string
		if err := json.Unmarshal([]byte(got), &parsed); err != nil {
			t.Fatalf("control-char case %d: expected compact JSON fallback, got err=%v out=%q", i, err, got)
		}
		if len(parsed) != len(tc) {
			t.Fatalf("control-char case %d: round-trip length mismatch got=%d want=%d", i, len(parsed), len(tc))
		}
	}

	// 6. Non-homogeneous []any falls back to compact JSON.
	mixed := []any{strings.Repeat("a", 80), 42, strings.Repeat("b", 80)}
	if got := renderInlineResult(mixed); !strings.HasPrefix(got, "[") {
		t.Fatalf("expected mixed []any to stay compact JSON, got: %q", got)
	}
}

func TestExecFormatStringSliceMultilineBlocks(t *testing.T) {
	s0 := "package billing\n\nfunc Total(a, b int) int {\n\treturn a + b\n}\n\n"
	s1 := "package billing\n\nfunc Label() string {\n\treturn \"invoice_summary\"\n}\n"
	s2 := ""
	want := strings.Join([]string{
		"=== [0] ===",
		"package billing",
		"",
		"func Total(a, b int) int {",
		"\treturn a + b",
		"}",
		"=== [1] ===",
		"package billing",
		"",
		"func Label() string {",
		"\treturn \"invoice_summary\"",
		"}",
		"=== [2] ===",
	}, "\n")

	if got := renderInlineResult([]string{s0, s1, s2}); got != want {
		t.Fatalf("[]string multiline blocks mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if got := renderInlineResult([]any{s0, s1, s2}); got != want {
		t.Fatalf("[]any multiline blocks mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(renderInlineResult([]string{s0, s1}), `\"`) {
		t.Fatalf("multiline block rendering should not JSON-escape quotes")
	}
}

func TestExecFormatStringSliceNestedInMap(t *testing.T) {
	paths := []string{
		"services/billing/internal/handlers/a.go",
		"services/billing/internal/handlers/b.go",
		"services/billing/internal/handlers/c.go",
		"services/billing/internal/handlers/d.go",
		"services/billing/internal/handlers/e.go",
	}

	// 1. Non-multiline map with a path slice must NOT auto-promote (stays valid JSON).
	nonPromoted := map[string]any{
		"count": len(paths),
		"files": paths,
	}
	gotJSON := renderInlineResult(nonPromoted)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(gotJSON), &parsed); err != nil {
		t.Fatalf("expected non-multiline map with path slice to stay valid JSON, got err=%v out=%q", err, gotJSON)
	}

	// 2. Promoted multiline map renders nested path slice as === files === grouped section.
	promotedWithPaths := map[string]any{
		"files":  paths,
		"readme": strings.Repeat("line of documentation text\n", 8),
	}
	gotPromoted := renderInlineResult(promotedWithPaths)
	if !strings.Contains(gotPromoted, "=== files ===\nservices/billing/internal/handlers/:\n  a.go\n  b.go\n") {
		t.Fatalf("expected nested grouped path section in promoted map, got:\n%s", gotPromoted)
	}
	if !strings.Contains(gotPromoted, "=== readme ===\n") {
		t.Fatalf("expected readme section in promoted map, got:\n%s", gotPromoted)
	}

	// 3. Map with a multiline string slice (>=120B) auto-promotes.
	promotedByMLSlice := map[string]any{
		"count": 2,
		"snippets": []any{
			strings.Repeat("func alpha() { return }\n", 4),
			strings.Repeat("func beta() { return }\n", 4),
		},
	}
	gotMLMap := renderInlineResult(promotedByMLSlice)
	if !strings.Contains(gotMLMap, "count: 2\n=== snippets ===\n=== [0] ===\nfunc alpha()") {
		t.Fatalf("expected auto-promoted multiline string slice section, got:\n%s", gotMLMap)
	}

	// 4. Oversized promoted map with huge grouped path slice compacts within budget and caches full output.
	dir := t.TempDir()
	bigPaths := make([]string, 0, 600)
	for d := range 20 {
		for f := range 30 {
			bigPaths = append(bigPaths, fmt.Sprintf("services/pkg_%02d/internal/subpkg/component_%02d.go", d, f))
		}
	}
	bigMap := map[string]any{
		"files":  bigPaths,
		"readme": strings.Repeat("overview line for billing service\n", 10),
	}
	res := ExecResult{Result: bigMap, DurationMs: 5, maxOut: defaultMaxOutByte, resolvedCwd: dir}
	cacheTruncatedInlineResult(&res, "sess-map-strslice", dir)
	if res.resultOutputId == "" {
		t.Fatalf("expected oversized map with string slice to cache full output")
	}
	formatted := formatExecResult(res)
	if len(formatted) > maxOutByteLimit {
		t.Fatalf("oversized map with string slice exceeded %d bytes: got %d", maxOutByteLimit, len(formatted))
	}
	if !strings.Contains(formatted, "=== files ===") || !strings.Contains(formatted, "=== readme ===") {
		t.Fatalf("expected both sections preserved in compacted map, got:\n%s", formatted)
	}
	if !strings.Contains(formatted, "... (+") || !strings.Contains(formatted, "more items)") {
		t.Fatalf("expected omitted items marker inside compacted files section, got:\n%s", formatted)
	}
	cached, ok := globalOutputCache.get(res.resultOutputId, "sess-map-strslice", dir)
	if !ok {
		t.Fatalf("expected cached output for %q", res.resultOutputId)
	}
	if want := renderInlineResult(bigMap); cached != want {
		t.Fatalf("cached map output mismatch: got len=%d want len=%d", len(cached), len(want))
	}
}

func TestExecFormatStringSliceOversizedBudgetCompactionAndCache(t *testing.T) {
	dir := t.TempDir()

	// Case 1: Oversized directory-grouped path slice.
	bigPaths := make([]string, 0, 750)
	for d := range 25 {
		for f := range 30 {
			bigPaths = append(bigPaths, fmt.Sprintf("services/domain_%02d/internal/handlers/handler_%02d_impl.go", d, f))
		}
	}
	resPaths := ExecResult{Result: bigPaths, DurationMs: 4, maxOut: defaultMaxOutByte, resolvedCwd: dir}
	cacheTruncatedInlineResult(&resPaths, "sess-strslice-paths", dir)
	if resPaths.resultOutputId == "" {
		t.Fatalf("expected oversized grouped path slice to set resultOutputId")
	}
	fmtPaths := formatExecResult(resPaths)
	if len(fmtPaths) > maxOutByteLimit {
		t.Fatalf("compacted grouped paths exceeded %d bytes: got %d", maxOutByteLimit, len(fmtPaths))
	}
	if !strings.Contains(fmtPaths, "services/domain_00/internal/handlers/:\n  handler_00_impl.go") {
		t.Fatalf("expected head directory header preserved, got head:\n%s", fmtPaths[:min(len(fmtPaths), 300)])
	}
	if !strings.Contains(fmtPaths, "services/domain_24/internal/handlers/:\n") || !strings.Contains(fmtPaths, "  handler_29_impl.go") {
		t.Fatalf("expected tail directory header and last item preserved, got tail:\n%s", fmtPaths[max(0, len(fmtPaths)-400):])
	}
	if !strings.Contains(fmtPaths, "... (+") || !strings.Contains(fmtPaths, "more items)") {
		t.Fatalf("expected omitted items marker in compacted grouped paths")
	}
	if !strings.Contains(fmtPaths, "outputOffset: 0") {
		t.Fatalf("expected outputOffset: 0 continuation hint, got tail:\n%s", fmtPaths[max(0, len(fmtPaths)-300):])
	}
	cachedPaths, ok := globalOutputCache.get(resPaths.resultOutputId, "sess-strslice-paths", dir)
	if !ok {
		t.Fatalf("expected cached grouped paths output")
	}
	if want := renderInlineResult(bigPaths); cachedPaths != want {
		t.Fatalf("cached grouped paths mismatch: got len=%d want len=%d", len(cachedPaths), len(want))
	}

	// Case 2: Oversized flat single-line slice.
	bigFlat := make([]string, 500)
	for i := range bigFlat {
		bigFlat[i] = fmt.Sprintf("root_level_generated_module_file_%04d.go", i)
	}
	resFlat := ExecResult{Result: bigFlat, DurationMs: 4, maxOut: defaultMaxOutByte, resolvedCwd: dir}
	cacheTruncatedInlineResult(&resFlat, "sess-strslice-flat", dir)
	fmtFlat := formatExecResult(resFlat)
	if len(fmtFlat) > maxOutByteLimit {
		t.Fatalf("compacted flat slice exceeded %d bytes: got %d", maxOutByteLimit, len(fmtFlat))
	}
	if !strings.Contains(fmtFlat, "root_level_generated_module_file_0000.go") ||
		!strings.Contains(fmtFlat, "root_level_generated_module_file_0499.go") ||
		!strings.Contains(fmtFlat, "... (+") {
		t.Fatalf("expected head, tail, and omitted marker in compacted flat slice")
	}
	cachedFlat, ok := globalOutputCache.get(resFlat.resultOutputId, "sess-strslice-flat", dir)
	if !ok || cachedFlat != renderInlineResult(bigFlat) {
		t.Fatalf("cached flat slice output mismatch")
	}

	// Case 3: Oversized multiline string slice.
	bigML := make([]string, 4)
	for i := range bigML {
		var sb strings.Builder
		for ln := 1; ln <= 140; ln++ {
			fmt.Fprintf(&sb, "func Snippet%dLine%03d() { println(\"payload_%d_%03d\") }\n", i, ln, i, ln)
		}
		bigML[i] = sb.String()
	}
	resML := ExecResult{Result: bigML, DurationMs: 4, maxOut: defaultMaxOutByte, resolvedCwd: dir}
	cacheTruncatedInlineResult(&resML, "sess-strslice-ml", dir)
	fmtML := formatExecResult(resML)
	if len(fmtML) > maxOutByteLimit {
		t.Fatalf("compacted multiline string slice exceeded %d bytes: got %d", maxOutByteLimit, len(fmtML))
	}
	for i := range bigML {
		hdr := fmt.Sprintf("=== [%d] ===", i)
		if !strings.Contains(fmtML, hdr) {
			t.Fatalf("expected header %q preserved in compacted multiline string slice", hdr)
		}
	}
	cachedML, ok := globalOutputCache.get(resML.resultOutputId, "sess-strslice-ml", dir)
	if !ok || cachedML != renderInlineResult(bigML) {
		t.Fatalf("cached multiline string slice output mismatch")
	}
}

func TestExecFormatStringSliceTokenSavingsBenchmarks(t *testing.T) {
	// 1. Nested monorepo fs.glob("**/*.go"): >= 55% token savings vs compact JSON.
	nestedDir := t.TempDir()
	pkgs := []string{
		"services/billing/internal/handlers",
		"services/billing/internal/repository",
		"services/billing/internal/validators",
		"services/orders/internal/handlers",
		"services/orders/internal/repository",
		"services/payments/internal/gateways",
		"services/payments/internal/webhooks",
		"services/shipping/internal/carriers",
	}
	for _, pkg := range pkgs {
		if err := os.MkdirAll(filepath.Join(nestedDir, pkg), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", pkg, err)
		}
		for i := range 16 {
			rel := fmt.Sprintf("%s/file_%02d.go", pkg, i)
			mustWriteFile(t, filepath.Join(nestedDir, rel), "package pkg\n")
		}
	}
	resNested := runCodeExec(ExecRequest{Cwd: nestedDir, Code: `fs.glob("**/*.go")`})
	if resNested.Error != "" {
		t.Fatalf("nested fs.glob failed: %s", resNested.Error)
	}
	nestedPlain := renderInlineResult(resNested.Result)
	nestedJSON := marshalCompactNoEscape(resNested.Result)
	nestedPlainTok := bench.EstimateTokens(nestedPlain)
	nestedJSONTok := bench.EstimateTokens(nestedJSON)
	nestedSavings := float64(nestedJSONTok-nestedPlainTok) / float64(nestedJSONTok)
	t.Logf("nested monorepo fs.glob: plain=%dB (%d tok) vs json=%dB (%d tok), savings=%.1f%%",
		len(nestedPlain), nestedPlainTok, len(nestedJSON), nestedJSONTok, nestedSavings*100)
	if nestedSavings < 0.55 {
		t.Fatalf("expected >= 55%% token savings on nested monorepo glob, got %.1f%%", nestedSavings*100)
	}

	// 2. Flat repository fs.glob("**/*.go"): >= 10% token savings vs compact JSON.
	flatDir := t.TempDir()
	for i := range 120 {
		rel := fmt.Sprintf("module_%03d_service.go", i)
		mustWriteFile(t, filepath.Join(flatDir, rel), "package main\n")
	}
	resFlat := runCodeExec(ExecRequest{Cwd: flatDir, Code: `fs.glob("**/*.go")`})
	if resFlat.Error != "" {
		t.Fatalf("flat fs.glob failed: %s", resFlat.Error)
	}
	flatPlain := renderInlineResult(resFlat.Result)
	flatJSON := marshalCompactNoEscape(resFlat.Result)
	flatPlainTok := bench.EstimateTokens(flatPlain)
	flatJSONTok := bench.EstimateTokens(flatJSON)
	flatSavings := float64(flatJSONTok-flatPlainTok) / float64(flatJSONTok)
	t.Logf("flat repo fs.glob: plain=%dB (%d tok) vs json=%dB (%d tok), savings=%.1f%%",
		len(flatPlain), flatPlainTok, len(flatJSON), flatJSONTok, flatSavings*100)
	if flatSavings < 0.10 {
		t.Fatalf("expected >= 10%% token savings on flat repo glob, got %.1f%%", flatSavings*100)
	}

	// 3. Mapped fs.read multiline string array: >= 18% token savings vs compact JSON.
	mlDir := t.TempDir()
	for i := range 3 {
		rel := fmt.Sprintf("snippet_%d.go", i)
		content := fmt.Sprintf(`package demo

type Config%d struct {
	Host    string `+"`json:\"host\"`"+`
	Port    int    `+"`json:\"port\"`"+`
	Enabled bool   `+"`json:\"enabled\"`"+`
	Mode    string `+"`json:\"mode\"`"+`
	Region  string `+"`json:\"region\"`"+`
}

func Handle%d(name string, tags []string) string {
	if name == "" {
		return "default_%d"
	}
	if len(tags) == 0 {
		return "empty_%d"
	}
	for _, t := range tags {
		if t == "admin" {
			return "admin_ok"
		}
		if t == "guest" {
			return "guest_ok"
		}
	}
	return "ok"
}
`, i, i, i, i)
		mustWriteFile(t, filepath.Join(mlDir, rel), content)
	}
	resML := runCodeExec(ExecRequest{Cwd: mlDir, Code: `fs.glob("*.go").map(f => fs.read(f))`})
	if resML.Error != "" {
		t.Fatalf("mapped fs.read failed: %s", resML.Error)
	}
	mlPlain := renderInlineResult(resML.Result)
	mlJSON := marshalCompactNoEscape(resML.Result)
	mlPlainTok := bench.EstimateTokens(mlPlain)
	mlJSONTok := bench.EstimateTokens(mlJSON)
	mlSavings := float64(mlJSONTok-mlPlainTok) / float64(mlJSONTok)
	t.Logf("mapped fs.read multiline array: plain=%dB (%d tok) vs json=%dB (%d tok), savings=%.1f%%",
		len(mlPlain), mlPlainTok, len(mlJSON), mlJSONTok, mlSavings*100)
	if mlSavings < 0.18 {
		t.Fatalf("expected >= 18%% token savings on mapped multiline array, got %.1f%%", mlSavings*100)
	}
}



func TestExecFormatSparseUnionTSVCompaction(t *testing.T) {
	t.Run("mixed_fs_stat_batch", func(t *testing.T) {
		rows := []map[string]any{
			{"path": "a.go", "exists": true, "isDir": false, "size": 1200, "lines": 40},
			{"path": "b.go", "exists": true, "isDir": false, "size": 800, "lines": 25},
			{"path": "dir/", "exists": true, "isDir": true, "size": 4096},
			{"path": "missing.go", "exists": false},
		}
		got := renderInlineResult(rows)
		wantHeader := "exists\tisDir\tlines\tpath\tsize\n"
		if !strings.HasPrefix(got, wantHeader) {
			t.Fatalf("expected sparse TSV header %q, got:\n%s", wantHeader, got)
		}
		if !strings.Contains(got, "true\tfalse\t40\ta.go\t1200\n") ||
			!strings.Contains(got, "true\ttrue\t\tdir/\t4096\n") ||
			!strings.Contains(got, "false\t\t\tmissing.go\t") {
			t.Fatalf("unexpected mixed fs.stat TSV rows:\n%s", got)
		}
		if len(got) >= len(marshalCompactNoEscape(rows)) {
			t.Fatalf("expected TSV (%d) shorter than JSON (%d)", len(got), len(marshalCompactNoEscape(rows)))
		}
	})

	t.Run("optional_flag_and_explicit_null_vs_omitted", func(t *testing.T) {
		rows := []map[string]any{
			{"file": "a.go", "lines": 100, "note": nil},
			{"file": "b.go", "lines": 200},
			{"file": "c.go", "lines": 500, "large": true},
			{"file": "d.go", "lines": 150},
		}
		got := renderInlineResult(rows)
		wantHeader := "file\tlarge\tlines\tnote\n"
		if !strings.HasPrefix(got, wantHeader) {
			t.Fatalf("expected sparse TSV header %q, got:\n%s", wantHeader, got)
		}
		if !strings.Contains(got, "a.go\t\t100\tnull\n") ||
			!strings.Contains(got, "b.go\t\t200\t\n") ||
			!strings.Contains(got, "c.go\ttrue\t500\t\n") {
			t.Fatalf("expected explicit null rendered as null and omitted as empty:\n%s", got)
		}
	})

	t.Run("mismatched_and_different_key_count_compact", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rows []map[string]any
			hdr  string
		}{
			{
				name: "mismatched_keys",
				rows: []map[string]any{
					{"a": 1, "b": "x"},
					{"a": 2, "c": "y"},
					{"a": 3, "b": "z"},
				},
				hdr: "a\tb\tc\n",
			},
			{
				name: "different_key_count",
				rows: []map[string]any{
					{"a": 1, "b": "x"},
					{"a": 2, "b": "y", "c": true},
					{"a": 3, "b": "z"},
				},
				hdr: "a\tb\tc\n",
			},
		} {
			got := renderInlineResult(tc.rows)
			if !strings.HasPrefix(got, tc.hdr) {
				t.Fatalf("%s: expected TSV header %q, got:\n%s", tc.name, tc.hdr, got)
			}
		}
	})

	t.Run("nested_sparse_tsv_in_map_and_budget_truncation", func(t *testing.T) {
		rows := make([]map[string]any, 40)
		for i := range rows {
			m := map[string]any{
				"file":  fmt.Sprintf("pkg/file_%02d.go", i),
				"lines": 100 + i,
			}
			if i%5 == 0 {
				m["large"] = true
			}
			rows[i] = m
		}
		ts, ok := extractTabularSlice(rows)
		if !ok {
			t.Fatalf("expected sparse rows to extract as tabularSlice")
		}
		compacted, shown, truncated, cok := compactTabularSliceForBudget(ts, 400)
		if !cok || truncated || shown >= len(rows) || !strings.Contains(compacted, "... (+") || !strings.HasPrefix(compacted, "file\tlarge\tlines\n") {
			t.Fatalf("unexpected compaction result: ok=%v shown=%d trunc=%v\n%s", cok, shown, truncated, compacted)
		}
		m := map[string]any{"summary": "ok", "files": rows}
		got := renderInlineResult(m)
		if !strings.Contains(got, "=== files ===\nfile\tlarge\tlines\n") {
			t.Fatalf("expected nested sparse TSV section in map, got:\n%s", got)
		}
	})
}
