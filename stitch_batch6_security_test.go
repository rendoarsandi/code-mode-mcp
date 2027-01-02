package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestStitchBatch6_SHQuoteMemoryCap verifies Finding #1: sh.quote and sh.$ enforce
// a strict output byte cap even when allowShell=false and dryRun=true.
func TestStitchBatch6_SHQuoteMemoryCap(t *testing.T) {
	dir := t.TempDir()

	t.Run("sh.quote_array_amplification_rejected", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:       `var s = "'".repeat(1024 * 1024); var a = []; for (var i = 0; i < 64; i++) a.push(s); sh.quote(a).length;`,
			Cwd:        dir,
			AllowShell: b6BoolPtr(false),
			DryRun:     true,
		})
		if res.Error == "" || !strings.Contains(res.Error, "exceeds maximum size") {
			t.Fatalf("expected sh.quote max size RangeError, got err=%q result=%v", res.Error, res.Result)
		}
	})

	t.Run("sh.quote_single_string_4x_expansion_rejected", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:       `sh.quote("'".repeat(1500 * 1024)).length;`,
			Cwd:        dir,
			AllowShell: b6BoolPtr(false),
			DryRun:     true,
		})
		if res.Error == "" || !strings.Contains(res.Error, "exceeds maximum size") {
			t.Fatalf("expected sh.quote 4x expansion RangeError, got err=%q result=%v", res.Error, res.Result)
		}
	})

	t.Run("sh_dollar_template_oversized_rejected", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:       "var s = \"'\".repeat(1024 * 1024); var a = [s, s, s, s]; sh.$`echo ${a}`;",
			Cwd:        dir,
			AllowShell: b6BoolPtr(true),
		})
		if res.Error == "" || !strings.Contains(res.Error, "exceeds maximum size") {
			t.Fatalf("expected sh.$ max size RangeError, got err=%q result=%v", res.Error, res.Result)
		}
	})

	t.Run("sh.quote_valid_values_preserved", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code: `({
				single: sh.quote("it's fine"),
				arr: sh.quote(["a'b", { raw: "--flag" }, ["c", null, 42]]),
				empty: sh.quote("")
			})`,
			Cwd:        dir,
			AllowShell: b6BoolPtr(false),
			DryRun:     true,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %T", res.Result)
		}
		if m["single"] != `'it'\''s fine'` {
			t.Fatalf("single = %q", m["single"])
		}
		if m["arr"] != `'a'\''b' --flag 'c' '' '42'` {
			t.Fatalf("arr = %q", m["arr"])
		}
		if m["empty"] != `''` {
			t.Fatalf("empty = %q", m["empty"])
		}
	})
}

// buildOverlappingEmptyDeflateZip creates a valid ZIP archive where numEntries
// central directory entries all point to one shared local file header containing
// a valid empty-block deflate stream of compressed bytes -> 0 uncompressed bytes.
func buildOverlappingEmptyDeflateZip(t *testing.T, numEntries int, emptyBlocks int) []byte {
	t.Helper()
	var payload bytes.Buffer
	emptyBlock := []byte{0x00, 0x00, 0x00, 0xff, 0xff}
	for range emptyBlocks {
		payload.Write(emptyBlock)
	}
	payload.Write([]byte{0x01, 0x00, 0x00, 0xff, 0xff})
	deflateData := payload.Bytes()

	fname := []byte("e0000.txt")
	var out bytes.Buffer
	// Local file header
	binary.Write(&out, binary.LittleEndian, uint32(0x04034b50))
	binary.Write(&out, binary.LittleEndian, uint16(20)) // version
	binary.Write(&out, binary.LittleEndian, uint16(0))  // flags
	binary.Write(&out, binary.LittleEndian, uint16(8))  // deflate
	binary.Write(&out, binary.LittleEndian, uint16(0))  // mod time
	binary.Write(&out, binary.LittleEndian, uint16(0))  // mod date
	binary.Write(&out, binary.LittleEndian, uint32(0))  // crc32 of empty
	binary.Write(&out, binary.LittleEndian, uint32(len(deflateData)))
	binary.Write(&out, binary.LittleEndian, uint32(0)) // uncompressed size
	binary.Write(&out, binary.LittleEndian, uint16(len(fname)))
	binary.Write(&out, binary.LittleEndian, uint16(0)) // extra len
	out.Write(fname)
	out.Write(deflateData)

	cdOffset := uint32(out.Len())
	var cd bytes.Buffer
	for i := range numEntries {
		en := []byte(filepath.Base(strings.ReplaceAll("e0000.txt", "0000", pad4(i))))
		binary.Write(&cd, binary.LittleEndian, uint32(0x02014b50))
		binary.Write(&cd, binary.LittleEndian, uint16(20))
		binary.Write(&cd, binary.LittleEndian, uint16(20))
		binary.Write(&cd, binary.LittleEndian, uint16(0))
		binary.Write(&cd, binary.LittleEndian, uint16(8))
		binary.Write(&cd, binary.LittleEndian, uint16(0))
		binary.Write(&cd, binary.LittleEndian, uint16(0))
		binary.Write(&cd, binary.LittleEndian, uint32(0))
		binary.Write(&cd, binary.LittleEndian, uint32(len(deflateData)))
		binary.Write(&cd, binary.LittleEndian, uint32(0))
		binary.Write(&cd, binary.LittleEndian, uint16(len(en)))
		binary.Write(&cd, binary.LittleEndian, uint16(0))
		binary.Write(&cd, binary.LittleEndian, uint16(0))
		binary.Write(&cd, binary.LittleEndian, uint16(0))
		binary.Write(&cd, binary.LittleEndian, uint16(0))
		binary.Write(&cd, binary.LittleEndian, uint32(0))
		binary.Write(&cd, binary.LittleEndian, uint32(0)) // local header offset = 0 (overlapping)
		cd.Write(en)
	}
	out.Write(cd.Bytes())
	// EOCD
	binary.Write(&out, binary.LittleEndian, uint32(0x06054b50))
	binary.Write(&out, binary.LittleEndian, uint16(0))
	binary.Write(&out, binary.LittleEndian, uint16(0))
	binary.Write(&out, binary.LittleEndian, uint16(numEntries))
	binary.Write(&out, binary.LittleEndian, uint16(numEntries))
	binary.Write(&out, binary.LittleEndian, uint32(cd.Len()))
	binary.Write(&out, binary.LittleEndian, cdOffset)
	binary.Write(&out, binary.LittleEndian, uint16(0))
	return out.Bytes()
}

func pad4(n int) string {
	b := []byte{'0', '0', '0', '0'}
	for i := 3; i >= 0 && n > 0; i-- {
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b)
}

// TestStitchBatch6_ZipDecompressionReadQuota verifies Finding #2: compressed disk
// reads during ZIP decompression are charged against the 64 MiB read quota.
func TestStitchBatch6_ZipDecompressionReadQuota(t *testing.T) {
	dir := t.TempDir()
	// 400 overlapping entries x ~250 KiB compressed empty deflate = ~95.4 MiB > 64 MiB quota.
	raw := buildOverlappingEmptyDeflateZip(t, 400, 50000)
	zipPath := filepath.Join(dir, "empty_deflate_bomb.zip")
	if err := os.WriteFile(zipPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("zip.grep_enforces_quota_on_empty_deflate", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:     `zip.grep("empty_deflate_bomb.zip", "needle")`,
			Cwd:      dir,
			ReadOnly: true,
		})
		if res.Error == "" || !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("expected file read byte quota exceeded, got err=%q result=%v", res.Error, res.Result)
		}
	})

	t.Run("zip.read_enforces_quota_on_empty_deflate", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:     `for (var i = 0; i < 400; i++) { zip.read("empty_deflate_bomb.zip", "e" + String(i).padStart(4, "0") + ".txt"); }`,
			Cwd:      dir,
			ReadOnly: true,
		})
		if res.Error == "" || !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("expected file read byte quota exceeded, got err=%q result=%v", res.Error, res.Result)
		}
	})

	t.Run("zip.read_line_range_enforces_quota_on_empty_deflate", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:     `for (var i = 0; i < 400; i++) { zip.read("empty_deflate_bomb.zip", "e" + String(i).padStart(4, "0") + ".txt", 1, 5); }`,
			Cwd:      dir,
			ReadOnly: true,
		})
		if res.Error == "" || !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("expected file read byte quota exceeded, got err=%q result=%v", res.Error, res.Result)
		}
	})

	t.Run("normal_entries_not_double_charged_and_crc_verified", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.CreateHeader(&zip.FileHeader{Name: "stored.txt", Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		storedData := bytes.Repeat([]byte("A"), 4096)
		if _, err := w.Write(storedData); err != nil {
			t.Fatal(err)
		}
		w2, err := zw.CreateHeader(&zip.FileHeader{Name: "deflated.txt", Method: zip.Deflate})
		if err != nil {
			t.Fatal(err)
		}
		deflatedData := bytes.Repeat([]byte("hello world\n"), 500) // 6000 B uncompressed
		if _, err := w2.Write(deflatedData); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}

		zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
		if err != nil {
			t.Fatal(err)
		}
		ledger := newExecLedger()
		gotStored, _, exceeded, err := readZipFileLimitedCachedWithLedger(nil, -1, zr.File[0], ledger, 10000)
		if err != nil || exceeded || !bytes.Equal(gotStored, storedData) {
			t.Fatalf("stored read failed: err=%v exceeded=%v len=%d", err, exceeded, len(gotStored))
		}
		chargedStored := maxReadBytesPerExec - ledger.remainingReadBytes()
		if chargedStored != int64(len(storedData)) {
			t.Fatalf("stored charged=%d, want %d (must not double-charge)", chargedStored, len(storedData))
		}

		ledger2 := newExecLedger()
		gotDefl, _, exceeded, err := readZipFileLimitedCachedWithLedger(nil, -1, zr.File[1], ledger2, 10000)
		if err != nil || exceeded || !bytes.Equal(gotDefl, deflatedData) {
			t.Fatalf("deflated read failed: err=%v exceeded=%v len=%d", err, exceeded, len(gotDefl))
		}
		chargedDefl := maxReadBytesPerExec - ledger2.remainingReadBytes()
		if chargedDefl != int64(len(deflatedData)) {
			t.Fatalf("deflated charged=%d, want %d (must charge max(compressed, uncompressed))", chargedDefl, len(deflatedData))
		}
	})
}

// TestStitchBatch6_UnboundedTailLinesSafe verifies Finding #3: huge tailLines in
// sh.check / sh.checkAll / distillCheckOutputScoped cannot panic or OOM.
func TestStitchBatch6_UnboundedTailLinesSafe(t *testing.T) {
	dir := t.TempDir()

	t.Run("sh.check_huge_tailLines_no_oom", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code:       `({ a: sh.check("echo hi", { tailLines: 1e12 }).tail, b: sh.check("echo ok", { tail: 1e12 }).tail })`,
			Cwd:        dir,
			AllowShell: b6BoolPtr(true),
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %T", res.Result)
		}
		a, _ := m["a"].([]any)
		b, _ := m["b"].([]any)
		if len(a) != 1 || a[0] != "hi" || len(b) != 1 || b[0] != "ok" {
			t.Fatalf("unexpected tails: a=%v b=%v", a, b)
		}
	})

	t.Run("distillCheckOutputScoped_direct_huge_tailLines", func(t *testing.T) {
		got := distillCheckOutputScoped("", "", 0, "line1\nline2\n", "", false, defaultCheckFailRe, 50, 1_000_000_000_000, 3)
		if len(got.Tail) != 2 || got.Tail[0] != "line1" || got.Tail[1] != "line2" {
			t.Fatalf("unexpected tail: %v", got.Tail)
		}
	})

	t.Run("filterShellOutput_head_tail_overflow_safe", func(t *testing.T) {
		out, count := filterShellOutput("a\nb\nc\n", nil, math.MaxInt, 1)
		if count != 3 || out != "a\nb\nc\n" {
			t.Fatalf("unexpected filterShellOutput: out=%q count=%d", out, count)
		}
	})
}

// TestStitchBatch6_SharedJSDAGNormalization verifies Finding #4: shared JS DAGs
// cannot stall normalizeExportedFast or console formatting past timeoutMs.
func TestStitchBatch6_SharedJSDAGNormalization(t *testing.T) {
	dir := t.TempDir()

	t.Run("return_11_level_4way_dag_fast", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Code:      `var n = { a: 1 }; for (var i = 0; i < 11; i++) n = { a: n, b: n, c: n, d: n }; n;`,
			Cwd:       dir,
			ReadOnly:  true,
			TimeoutMs: 100,
		})
		elapsed := time.Since(start)
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("DAG normalization stalled: elapsed=%v (want < 500ms)", elapsed)
		}
	})

	t.Run("console_log_11_level_4way_dag_fast", func(t *testing.T) {
		start := time.Now()
		res := runCodeExec(ExecRequest{
			Code:      `var n = { a: 1 }; for (var i = 0; i < 11; i++) n = { a: n, b: n, c: n, d: n }; console.log(n); "ok";`,
			Cwd:       dir,
			ReadOnly:  true,
			TimeoutMs: 100,
		})
		elapsed := time.Since(start)
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("console.log(DAG) stalled: elapsed=%v (want < 500ms)", elapsed)
		}
	})
}

// TestStitchBatch6_ArraySortSearchTimeout verifies Finding #5: Array.prototype.sort,
// toSorted, indexOf, lastIndexOf, and includes honor execution timeouts even on
// arrays of <=4096 or >4096 multi-megabyte strings.
func TestStitchBatch6_ArraySortSearchTimeout(t *testing.T) {
	dir := t.TempDir()

	cases := []struct {
		name string
		code string
	}{
		{
			name: "sort_4096_long_strings",
			code: `var base = "a".repeat(4000000); var s1 = base + "1", s2 = base + "2"; var arr = new Array(4096); for (var i = 0; i < 4096; i++) arr[i] = (i & 1) ? s1 : s2; arr.sort().length;`,
		},
		{
			name: "sort_4097_long_strings",
			code: `var base = "a".repeat(4000000); var s1 = base + "1", s2 = base + "2"; var arr = new Array(4097); for (var i = 0; i < 4097; i++) arr[i] = (i & 1) ? s1 : s2; arr.sort().length;`,
		},
		{
			name: "toSorted_4096_long_strings",
			code: `var base = "a".repeat(4000000); var s1 = base + "1", s2 = base + "2"; var arr = new Array(4096); for (var i = 0; i < 4096; i++) arr[i] = (i & 1) ? s1 : s2; arr.toSorted().length;`,
		},
		{
			name: "indexOf_4096_long_strings",
			code: `var base = "a".repeat(4000000); var s1 = base + "1", needle = base + "2"; var arr = new Array(4096); for (var i = 0; i < 4096; i++) arr[i] = s1; arr.indexOf(needle);`,
		},
		{
			name: "lastIndexOf_4096_long_strings",
			code: `var base = "a".repeat(4000000); var s1 = base + "1", needle = base + "2"; var arr = new Array(4096); for (var i = 0; i < 4096; i++) arr[i] = s1; arr.lastIndexOf(needle);`,
		},
		{
			name: "includes_4096_long_strings",
			code: `var base = "a".repeat(4000000); var s1 = base + "1", needle = base + "2"; var arr = new Array(4096); for (var i = 0; i < 4096; i++) arr[i] = s1; arr.includes(needle);`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			res := runCodeExec(ExecRequest{
				Code:      tc.code,
				Cwd:       dir,
				ReadOnly:  true,
				TimeoutMs: 100,
			})
			elapsed := time.Since(start)
			if res.Error == "" || !strings.Contains(res.Error, "execution timeout exceeded") {
				t.Fatalf("expected execution timeout exceeded, got err=%q result=%v (elapsed=%v)", res.Error, res.Result, elapsed)
			}
			if elapsed > 600*time.Millisecond {
				t.Fatalf("timeout enforcement too slow: elapsed=%v (want <= 600ms on 100ms timeout)", elapsed)
			}
		})
	}

	t.Run("utf16_sort_correctness_with_multibyte_boundary", func(t *testing.T) {
		// Place a 4-byte UTF-8 rune right across the 64 KiB chunk boundary and verify UTF-16 order.
		res := runCodeExec(ExecRequest{
			Code: `var p = "a".repeat(65534) + "\u{1F600}";
var a = p + "\u{10000}"; // UTF-16: 0xD800 0xDC00
var b = p + "\uFF00";    // UTF-16: 0xFF00 (greater than 0xD800 in UTF-16, less in Unicode codepoint)
var sorted = [b, a].sort();
({ firstIsSurrogate: sorted[0] === a, secondIsBMP: sorted[1] === b, idx: [b, a].indexOf(a), inc: [b, a].includes(a) });`,
			Cwd:      dir,
			ReadOnly: true,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		if m["firstIsSurrogate"] != true || m["secondIsBMP"] != true || m["idx"] != int64(1) || m["inc"] != true {
			t.Fatalf("unexpected UTF-16 sort/search result: %v", m)
		}
	})
}

// TestStitchBatch6_ConsoleLoggingMemoryCap verifies Finding #6: print/log/console.*
// stream arguments directly into bounded buffers without allocating full joined copies.
func TestStitchBatch6_ConsoleLoggingMemoryCap(t *testing.T) {
	dir := t.TempDir()

	t.Run("print_apply_100MiB_bounded_alloc", func(t *testing.T) {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		res := runCodeExec(ExecRequest{
			Code:     `var s = "x".repeat(1024 * 1024); var args = []; for (var i = 0; i < 100; i++) args.push(s); print.apply(null, args); console.debug.apply(console, args); ({ used: out.used(), bufLen: console.buffer().length });`,
			Cwd:      dir,
			ReadOnly: true,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}

		runtime.ReadMemStats(&after)
		allocDelta := after.TotalAlloc - before.TotalAlloc
		// Previously allocated > 200 MiB (two 100 MiB joined copies for print + 100 MiB for debug).
		if allocDelta > 32<<20 {
			t.Fatalf("console logging allocated too much memory: %d MiB (want <= 32 MiB)", allocDelta/(1024*1024))
		}
		m := res.Result.(map[string]any)
		wantUsed := int64(100*1024*1024 + 99 + 1)
		if m["used"] != wantUsed {
			t.Fatalf("out.used() = %v, want %d", m["used"], wantUsed)
		}
		if bufLen, _ := m["bufLen"].(int64); bufLen <= 0 || bufLen > defaultScratchMaxBytes {
			t.Fatalf("unexpected scratch buffer length: %v", bufLen)
		}
	})

	t.Run("scratch_multiline_parity", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Code: `print("line1\nline2", "line3\nline4\n\n");
console.debug("d1", "d2\nd3");
console.tail(10);`,
			Cwd:      dir,
			ReadOnly: true,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		got, _ := res.Result.(string)
		want := "line1\nline2 line3\nline4\nd1 d2\nd3"
		if got != want {
			t.Fatalf("tail = %q, want %q", got, want)
		}
	})
}

func b6BoolPtr(v bool) *bool { return &v }
