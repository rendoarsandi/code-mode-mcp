package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"code-mode-mcp/internal/safepath"
)

func referenceZipReadLineSlice(text string, startLine, endLine int, hasEnd bool) string {
	lines := strings.Split(text, "\n")
	if startLine < 1 {
		startLine = 1
	}
	if !hasEnd || endLine > len(lines) {
		endLine = len(lines)
	}
	if startLine > endLine {
		return ""
	}
	return strings.Join(lines[startLine-1:endLine], "\n")
}

func findZipEntry(zr *zip.Reader, entry string) *zip.File {
	for _, f := range zr.File {
		if f.Name == entry {
			return f
		}
	}
	norm := normalizeZipEntryName(entry)
	for _, f := range zr.File {
		if normalizeZipEntryName(f.Name) == norm {
			return f
		}
	}
	return nil
}

func makeZipBytes(tb testing.TB, entries []zipTestEntry) []byte {
	tb.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		if e.isDir {
			name := e.name
			if !strings.HasSuffix(name, "/") {
				name += "/"
			}
			if _, err := zw.Create(name); err != nil {
				tb.Fatalf("create dir %s: %v", name, err)
			}
			continue
		}
		w, err := zw.Create(e.name)
		if err != nil {
			tb.Fatalf("create entry %s: %v", e.name, err)
		}
		if _, err := w.Write(e.data); err != nil {
			tb.Fatalf("write entry %s: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		tb.Fatalf("close zip writer: %v", err)
	}
	return buf.Bytes()
}

func TestZipReadLineRangeParityWithStringsSplit(t *testing.T) {
	longLine160K := strings.Repeat("L", 160*1024)
	exactBuf32K := strings.Repeat("B", readRangeBufSize)

	fixtures := []struct {
		name    string
		content string
	}{
		{name: "empty.txt", content: ""},
		{name: "single_nl.txt", content: "\n"},
		{name: "two_nl.txt", content: "\n\n"},
		{name: "single_no_nl.txt", content: "hello"},
		{name: "single_with_nl.txt", content: "hello\n"},
		{name: "lf_no_trailing.txt", content: "a\nb\nc"},
		{name: "lf_with_trailing.txt", content: "a\nb\nc\n"},
		{name: "crlf_with_trailing.txt", content: "alpha\r\nbeta\r\ngamma\r\n"},
		{name: "crlf_no_trailing.txt", content: "alpha\r\nbeta\r\ngamma\r"},
		{name: "mixed_cr_lf.txt", content: "a\rb\n\r\nc\r"},
		{name: "long_collected.txt", content: "head\n" + longLine160K + "\ntail\n"},
		{name: "long_skipped.txt", content: longLine160K + "\nsecond\nthird"},
		{name: "long_no_trailing.txt", content: "pre\n" + longLine160K},
		{name: "exact_32k_no_nl.txt", content: exactBuf32K},
		{name: "exact_32k_with_nl.txt", content: exactBuf32K + "\n"},
	}

	ws := t.TempDir()
	zipPath := filepath.Join(ws, "parity.zip")
	entries := make([]zipTestEntry, 0, len(fixtures))
	for _, fx := range fixtures {
		entries = append(entries, zipTestEntry{name: fx.name, data: []byte(fx.content)})
	}
	writeTestZip(t, zipPath, entries)

	type rangeCase struct {
		name      string
		start     int
		end       int
		hasEnd    bool
		jsArgs    string
		wantJSErr bool
	}
	ranges := []rangeCase{
		{name: "first_line", start: 1, end: 1, hasEnd: true, jsArgs: ", 1, 1"},
		{name: "lines_1_2", start: 1, end: 2, hasEnd: true, jsArgs: ", 1, 2"},
		{name: "lines_2_3", start: 2, end: 3, hasEnd: true, jsArgs: ", 2, 3"},
		{name: "lines_2_4", start: 2, end: 4, hasEnd: true, jsArgs: ", 2, 4"},
		{name: "from_2_eof", start: 2, hasEnd: false, jsArgs: ", 2"},
		{name: "from_2_null_eof", start: 2, hasEnd: false, jsArgs: ", 2, null"},
		{name: "end_zero_empty", start: 2, end: 0, hasEnd: true, jsArgs: ", 2, 0", wantJSErr: true},
		{name: "end_neg_empty", start: 2, end: -5, hasEnd: true, jsArgs: ", 2, -5", wantJSErr: true},
		{name: "start_neg_clamped", start: -5, end: 2, hasEnd: true, jsArgs: ", -5, 2", wantJSErr: true},
		{name: "start_zero_clamped", start: 0, end: 100, hasEnd: true, jsArgs: ", 0, 100", wantJSErr: true},
		{name: "past_eof", start: 10, end: 20, hasEnd: true, jsArgs: ", 10, 20"},
		{name: "inverted_3_2", start: 3, end: 2, hasEnd: true, jsArgs: ", 3, 2", wantJSErr: true},
		{name: "opts_obj", start: 1, end: 2, hasEnd: true, jsArgs: ", { startLine: 1, endLine: 2, encoding: 'utf-8' }"},
		{name: "opts_end_zero", start: 2, end: 0, hasEnd: true, jsArgs: ", { startLine: 2, endLine: 0 }", wantJSErr: true},
		{name: "opts_inverted", start: 4, end: 2, hasEnd: true, jsArgs: ", { startLine: 4, endLine: 2 }", wantJSErr: true},
	}

	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			for _, rc := range ranges {
				res := runCodeExec(ExecRequest{
					Cwd:      ws,
					ReadOnly: true,
					Code:     fmt.Sprintf(`zip.read("parity.zip", %q%s)`, fx.name, rc.jsArgs),
				})
				if rc.wantJSErr {
					if !strings.Contains(res.Error, "TypeError") {
						t.Fatalf("%s/%s expected TypeError, got err=%q result=%v", fx.name, rc.name, res.Error, res.Result)
					}
					continue
				}
				if res.Error != "" {
					t.Fatalf("%s/%s unexpected error: %s", fx.name, rc.name, res.Error)
				}
				want := referenceZipReadLineSlice(fx.content, rc.start, rc.end, rc.hasEnd)
				got, _ := res.Result.(string)
				if got != want {
					t.Fatalf("%s/%s: got len=%d %q, want len=%d %q",
						fx.name, rc.name, len(got), previewShort(got), len(want), previewShort(want))
				}
			}
		})
	}

	// Verify base64 and hex encodings read full entries when no line bounds are passed,
	// and throw TypeError when line bounds are combined with binary encodings.
	t.Run("binary_encodings_full_entry", func(t *testing.T) {
		raw := "alpha\r\nbeta\r\ngamma\r\n"
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code: `({
				b64: zip.read("parity.zip", "crlf_with_trailing.txt", { encoding: "base64" }),
				hex: zip.read("parity.zip", "crlf_with_trailing.txt", { encoding: "hex" }),
				full: zip.read("parity.zip", "crlf_with_trailing.txt"),
			})`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		if m["b64"] != base64.StdEncoding.EncodeToString([]byte(raw)) {
			t.Fatalf("base64 mismatch: got %v", m["b64"])
		}
		if m["hex"] != hex.EncodeToString([]byte(raw)) {
			t.Fatalf("hex mismatch: got %v", m["hex"])
		}
		if m["full"] != raw {
			t.Fatalf("full mismatch: got %q, want %q", m["full"], raw)
		}

		rejectCases := []struct {
			name string
			code string
			enc  string
		}{
			{"base64_startLine_endLine", `zip.read("parity.zip", "crlf_with_trailing.txt", { startLine: 1, endLine: 1, encoding: "base64" })`, "base64"},
			{"hex_startLine_endLine", `zip.read("parity.zip", "crlf_with_trailing.txt", { startLine: 1, endLine: 1, encoding: "hex" })`, "hex"},
			{"base64_start_alias", `zip.read("parity.zip", "crlf_with_trailing.txt", { start: 1, encoding: "base64" })`, "base64"},
			{"hex_end_alias", `zip.read("parity.zip", "crlf_with_trailing.txt", { end: 2, encoding: "hex" })`, "hex"},
		}
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				r := runCodeExec(ExecRequest{
					Cwd:      ws,
					ReadOnly: true,
					Code:     tc.code,
				})
				if !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, tc.enc) {
					t.Fatalf("%s expected TypeError mentioning %q, got: %q", tc.code, tc.enc, r.Error)
				}
			})
		}
	})
}

func make3MiBLinesZip(tb testing.TB, dir, name string) (string, string) {
	tb.Helper()
	const targetBytes = 3 * 1024 * 1024
	var buf bytes.Buffer
	buf.Grow(targetBytes + 128)
	var first50 []string
	lineIdx := 1
	for buf.Len() < targetBytes {
		line := fmt.Sprintf("line %06d: the quick brown fox jumps over the lazy dog 0123456789abcdef0123456789abcdef", lineIdx)
		if lineIdx <= 50 {
			first50 = append(first50, line)
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
		lineIdx++
	}
	zipPath := filepath.Join(dir, name)
	writeTestZip(tb, zipPath, []zipTestEntry{
		{name: "large.log", data: buf.Bytes()},
	})
	return zipPath, strings.Join(first50, "\n")
}

func TestZipReadLineRangeQuotaAndLoop(t *testing.T) {
	ws := t.TempDir()
	zipPath, wantFirst50 := make3MiBLinesZip(t, ws, "big.zip")

	// 1. Direct ledger measurement: lines 1..50 of a 3 MiB entry must charge < 128 KiB.
	zr, f, _, _, _, err := openZipReader(zipPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	ledger := newExecLedger()
	got, _, exceeded, err := readZipLineRange(zr.File[0], context.Background(), ledger, defaultZipMaxReadBytes, 1, 50, true)
	if err != nil || exceeded {
		t.Fatalf("readZipLineRange failed: exceeded=%v err=%v", exceeded, err)
	}
	if got != wantFirst50 {
		t.Fatalf("first 50 lines mismatch: got len=%d, want len=%d", len(got), len(wantFirst50))
	}
	if ledger.fileReadBytes <= 0 || ledger.fileReadBytes >= 128*1024 {
		t.Fatalf("expected ledger.fileReadBytes in (0, 128 KiB), got %d", ledger.fileReadBytes)
	}

	// 2. Repeated 30x in a single invocation (90 MiB uncompressed total > 64 MiB quota if unstreamed).
	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `
			var last = "";
			for (var i = 0; i < 30; i++) {
				last = zip.read("big.zip", "large.log", 1, 50);
			}
			last;
		`,
	})
	if res.Error != "" {
		t.Fatalf("expected 30x line-sliced zip.read loop to succeed under quota, got: %s", res.Error)
	}
	if got, _ := res.Result.(string); got != wantFirst50 {
		t.Fatalf("loop result mismatch: got len=%d, want len=%d", len(got), len(wantFirst50))
	}
}

func makeForgedSizeZip(tb testing.TB, path string, entries []zipTestEntry, forgedSize uint32) {
	tb.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:   e.name,
			Method: zip.Deflate,
		})
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := w.Write(e.data); err != nil {
			tb.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		tb.Fatal(err)
	}

	raw := buf.Bytes()
	cdSig := []byte{0x50, 0x4b, 0x01, 0x02}
	patched := 0
	for off := 0; off+28 <= len(raw); {
		idx := bytes.Index(raw[off:], cdSig)
		if idx < 0 {
			break
		}
		pos := off + idx
		binary.LittleEndian.PutUint32(raw[pos+24:pos+28], forgedSize)
		patched++
		off = pos + 4
	}
	if patched != len(entries) {
		tb.Fatalf("expected to patch %d headers, patched %d", len(entries), patched)
	}
	mustWriteBytes(tb, path, raw)
}

func TestZipReadForgedHeaderLineSliceAndFull(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "forged_slice.zip")

	// 4 MiB + 1024 bytes of single-line 'a's, and 4 MiB + 1024 bytes of multi-line text.
	singleLine := bytes.Repeat([]byte("a"), defaultZipMaxReadBytes+1024)
	multiLine := bytes.Repeat([]byte("0123456789abcde\n"), (defaultZipMaxReadBytes+1024)/16)

	makeForgedSizeZip(t, zipPath, []zipTestEntry{
		{name: "single.txt", data: singleLine},
		{name: "multi.txt", data: multiLine},
	}, uint32(defaultZipMaxReadBytes))

	t.Run("line_slice_exceeds_maxBytes_direct", func(t *testing.T) {
		// Verify zipMaxBytesReader enforces maxBytes and charges ledger on streaming line reads.
		normalZip := filepath.Join(ws, "normal_big.zip")
		writeTestZip(t, normalZip, []zipTestEntry{
			{name: "single.txt", data: bytes.Repeat([]byte("a"), 200*1024)},
			{name: "multi.txt", data: bytes.Repeat([]byte("0123456789abcde\n"), 12800)},
		})
		zr, f, _, _, _, err := openZipReader(normalZip, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		for _, idx := range []int{0, 1} {
			ledger := newExecLedger()
			_, _, exceeded, err := readZipLineRange(zr.File[idx], context.Background(), ledger, 64*1024, 1, 100000, true)
			if err != nil || !exceeded {
				t.Fatalf("entry %d: expected exceeded=true err=nil, got exceeded=%v err=%v", idx, exceeded, err)
			}
			if ledger.fileReadBytes != 64*1024+1 {
				t.Fatalf("entry %d: expected ledger.fileReadBytes=%d, got %d", idx, 64*1024+1, ledger.fileReadBytes)
			}
		}
	})

	t.Run("forged_header_errors_on_line_slice_and_full", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code string
		}{
			{"single_line_1_1", `zip.read("forged_slice.zip", "single.txt", 1, 1)`},
			{"multi_line_to_eof", `zip.read("forged_slice.zip", "multi.txt", 1)`},
			{"full_read", `zip.read("forged_slice.zip", "single.txt")`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:      ws,
					ReadOnly: true,
					Code:     tc.code,
				})
				if res.Error == "" {
					t.Fatalf("%s: expected error on forged entry, got result=%v", tc.name, res.Result)
				}
			})
		}
	})

	t.Run("repeated_line_slice_charges_quota", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code: `
				for (var i = 0; i < 20; i++) {
					try {
						zip.read("forged_slice.zip", "single.txt", 1, 1);
					} catch (e) {
						if (String(e).indexOf("file read byte quota exceeded") !== -1) {
							throw e;
						}
					}
				}
			`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("expected file read byte quota exceeded on forged line-sliced zip.read, got: %+v", res)
		}
	})
}

func TestZipCacheLazyIndexFirstMatchOrder(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "dup.zip")

	// Write duplicate entries and prefixed entries manually.
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, e := range []zipTestEntry{
		{name: "./dir/dup.txt", data: []byte("first_dot_slash")},
		{name: "dir/dup.txt", data: []byte("exact_match")},
		{name: "dir/dup.txt", data: []byte("second_exact")},
		{name: "/abs/file.txt", data: []byte("leading_slash")},
	} {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	cache := newZipArchiveCache(4)
	defer cache.closeAll()

	za, err := cache.get(zipPath, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if za.indexed {
		t.Fatalf("expected index to be built lazily, but indexed=true immediately after get")
	}

	queries := []string{
		"dir/dup.txt",
		"./dir/dup.txt",
		"/dir/dup.txt",
		"abs/file.txt",
		"/abs/file.txt",
		"missing.txt",
	}
	for _, q := range queries {
		got := za.findEntry(q)
		want := findZipEntry(za.reader, q)
		if got != want {
			t.Fatalf("findEntry(%q) = %v, want %v (same *zip.File pointer)", q, got, want)
		}
	}
	if !za.indexed {
		t.Fatalf("expected indexed=true after findEntry")
	}
}

func TestZipCacheLRUEvictionClosesHandles(t *testing.T) {
	ws := t.TempDir()
	paths := make([]string, 12)
	for i := range paths {
		p := filepath.Join(ws, fmt.Sprintf("arch_%02d.zip", i))
		writeTestZip(t, p, []zipTestEntry{
			{name: "id.txt", data: fmt.Appendf(nil, "archive-%02d\n", i)},
		})
		paths[i] = p
	}

	// 1. Direct LRU eviction test: verify evicted *os.File is closed and cap is respected.
	cache := newZipArchiveCache(3)
	a0, err := cache.get(paths[0], false, nil)
	if err != nil {
		t.Fatal(err)
	}
	f0 := a0.file

	a1, err := cache.get(paths[1], false, nil)
	if err != nil {
		t.Fatal(err)
	}
	f1 := a1.file

	if _, err := cache.get(paths[2], false, nil); err != nil {
		t.Fatal(err)
	}
	// Promote paths[0] to MRU so paths[1] becomes LRU.
	if got, err := cache.get(paths[0], false, nil); err != nil || got != a0 {
		t.Fatalf("expected cache hit for paths[0], got %v err=%v", got, err)
	}

	// Opening paths[3] should evict paths[1] (LRU) and close f1, keeping f0 open.
	if _, err := cache.get(paths[3], false, nil); err != nil {
		t.Fatal(err)
	}
	if len(cache.entries) != 3 {
		t.Fatalf("expected 3 cached entries, got %d", len(cache.entries))
	}
	if _, err := f1.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected evicted handle f1 to be closed, got err=%v", err)
	}
	if _, err := f0.Stat(); err != nil {
		t.Fatalf("expected promoted handle f0 to remain open, got err=%v", err)
	}

	cache.closeAll()
	if _, err := f0.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected f0 to be closed after closeAll, got err=%v", err)
	}

	// 2. End-to-end runCodeExec opening 12 archives (> maxCachedZipArchives=8) and re-reading.
	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `
			var out = [];
			for (var i = 0; i < 12; i++) {
				var name = "arch_" + (i < 10 ? "0" + i : "" + i) + ".zip";
				out.push(zip.read(name, "id.txt", 1, 1));
			}
			out.push(zip.read("arch_00.zip", "id.txt", 1, 1));
			out.join(",");
		`,
	})
	if res.Error != "" {
		t.Fatalf("multi-archive runCodeExec failed: %s", res.Error)
	}
	want := "archive-00,archive-01,archive-02,archive-03,archive-04,archive-05,archive-06,archive-07,archive-08,archive-09,archive-10,archive-11,archive-00"
	if got, _ := res.Result.(string); got != want {
		t.Fatalf("multi-archive result mismatch: got %q, want %q", got, want)
	}
}

func TestZipCacheMutationInvalidationInCodeExec(t *testing.T) {
	t.Run("sh_run_replaces_zip", func(t *testing.T) {
		ws := t.TempDir()
		writeTestZip(t, filepath.Join(ws, "live.zip"), []zipTestEntry{
			{name: "ver.txt", data: []byte("version-1\n")},
		})
		writeTestZip(t, filepath.Join(ws, "replacement.zip"), []zipTestEntry{
			{name: "ver.txt", data: []byte("version-2\n")},
		})

		allowShell := true
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowShell,
			Code: `
				var before = zip.read("live.zip", "ver.txt", 1, 1);
				sh.run("cp replacement.zip live.zip");
				var after = zip.read("live.zip", "ver.txt", 1, 1);
				before + "->" + after;
			`,
		})
		if res.Error != "" {
			t.Fatalf("sh.run replacement failed: %s", res.Error)
		}
		if got, _ := res.Result.(string); got != "version-1->version-2" {
			t.Fatalf("expected version-1->version-2, got %q", got)
		}
	})

	t.Run("fs_write_commit_and_revert", func(t *testing.T) {
		ws := t.TempDir()
		v1 := makeZipBytes(t, []zipTestEntry{{name: "ver.txt", data: []byte("v1\n")}})
		v2 := makeZipBytes(t, []zipTestEntry{{name: "ver.txt", data: []byte("v2\n")}})
		mustWriteBytes(t, filepath.Join(ws, "mut.zip"), v1)

		// Use sandbox directly to test write + commit + revert invalidation cleanly with binary zip bytes.
		realRoot, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		sb := &sandbox{
			root:            ws,
			realRoot:        realRoot,
			atomic:          true,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			committedData:   make(map[string][]byte),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
			ctx:             context.Background(),
			ledger:          newExecLedger(),
		}
		defer sb.closeZipCache()

		absZip := filepath.Join(realRoot, "mut.zip")
		readVer := func() string {
			za, err := sb.getZipArchive(absZip)
			if err != nil {
				t.Fatalf("getZipArchive: %v", err)
			}
			text, _, _, err := readZipLineRange(za.findEntry("ver.txt"), sb.ctx, sb.ledger, defaultZipMaxReadBytes, 1, 1, true)
			if err != nil {
				t.Fatalf("readZipLineRange: %v", err)
			}
			return text
		}

		if got := readVer(); got != "v1" {
			t.Fatalf("initial read: got %q, want v1", got)
		}
		if err := sb.stageWrite(absZip, "mut.zip", v2); err != nil {
			t.Fatalf("stageWrite: %v", err)
		}
		if err := sb.commitStaged(); err != nil {
			t.Fatalf("commitStaged: %v", err)
		}
		if got := readVer(); got != "v2" {
			t.Fatalf("after commitStaged: got %q, want v2", got)
		}
		if _, err := sb.revertAll(); err != nil {
			t.Fatalf("revertAll: %v", err)
		}
		if got := readVer(); got != "v1" {
			t.Fatalf("after revertAll: got %q, want v1", got)
		}
	})

	t.Run("vmSession_does_not_share_cache_across_turns", func(t *testing.T) {
		ws := t.TempDir()
		zipPath := filepath.Join(ws, "session.zip")
		writeTestZip(t, zipPath, []zipTestEntry{
			{name: "ver.txt", data: []byte("turn-1\n")},
		})

		sessID := "zip-cache-session-test"
		res1 := runCodeExec(ExecRequest{
			Cwd:       ws,
			ReadOnly:  true,
			SessionId: sessID,
			Code:      `zip.read("session.zip", "ver.txt", 1, 1)`,
		})
		if res1.Error != "" || res1.Result != "turn-1" {
			t.Fatalf("turn 1: got result=%v err=%q, want turn-1", res1.Result, res1.Error)
		}

		// Replace archive externally between turns (same size!).
		writeTestZip(t, zipPath, []zipTestEntry{
			{name: "ver.txt", data: []byte("turn-2\n")},
		})

		res2 := runCodeExec(ExecRequest{
			Cwd:       ws,
			ReadOnly:  true,
			SessionId: sessID,
			Code:      `zip.read("session.zip", "ver.txt", 1, 1)`,
		})
		if res2.Error != "" || res2.Result != "turn-2" {
			t.Fatalf("turn 2: got result=%v err=%q, want turn-2", res2.Result, res2.Error)
		}
	})
}

func makeBenchZip2000Entries(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	zipPath := filepath.Join(dir, "many2000.zip")
	entries := make([]zipTestEntry, 2000)
	for i := range entries {
		entries[i] = zipTestEntry{
			name: fmt.Sprintf("pkg/sub_%02d/entry_%04d.txt", i%20, i),
			data: fmt.Appendf(nil, "header %04d\nbody line for entry %04d\ntrailer\n", i, i),
		}
	}
	writeTestZip(tb, zipPath, entries)
	return dir
}

func BenchmarkZipRead_10Reads_2000Entries(b *testing.B) {
	dir := makeBenchZip2000Entries(b)
	zipPath := filepath.Join(dir, "many2000.zip")
	entryNames := make([]string, 10)
	for i := range entryNames {
		idx := i * 199
		entryNames[i] = fmt.Sprintf("pkg/sub_%02d/entry_%04d.txt", idx%20, idx)
	}

	b.Run("uncached_baseline", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for _, name := range entryNames {
				zr, f, _, _, _, err := openZipReader(zipPath, nil)
				if err != nil {
					b.Fatal(err)
				}
				target := findZipEntry(zr, name)
				if target == nil {
					_ = f.Close()
					b.Fatalf("missing entry %s", name)
				}
				data, _, exceeded, err := readZipFileLimited(target, defaultZipMaxReadBytes)
				_ = f.Close()
				if err != nil || exceeded || len(data) == 0 {
					b.Fatalf("read failed: len=%d exceeded=%v err=%v", len(data), exceeded, err)
				}
			}
		}
	})

	b.Run("cached_sandbox", func(b *testing.B) {
		code := `
			var total = 0;
			for (var i = 0; i < 10; i++) {
				var idx = i * 199;
				var sub = (idx % 20);
				var subStr = sub < 10 ? "0" + sub : "" + sub;
				var idxStr = ("0000" + idx).slice(-4);
				var s = zip.read("many2000.zip", "pkg/sub_" + subStr + "/entry_" + idxStr + ".txt");
				total += s.length;
			}
			total;
		`
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd:      dir,
				ReadOnly: true,
				Code:     code,
			})
			if res.Error != "" {
				b.Fatalf("benchmark failed: %s", res.Error)
			}
		}
	})
}

func BenchmarkZipRead_LineRange_1to50_3MiB(b *testing.B) {
	dir := b.TempDir()
	zipPath, _ := make3MiBLinesZip(b, dir, "big.zip")
	zr, f, _, _, _, err := openZipReader(zipPath, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	target := zr.File[0]

	b.Run("full_decompress_split_baseline", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ledger := newExecLedger()
			data, bytesRead, exceeded, err := readZipFileLimited(target, defaultZipMaxReadBytes)
			if err != nil || exceeded {
				b.Fatalf("readZipFileLimited failed: exceeded=%v err=%v", exceeded, err)
			}
			if err := ledger.recordReadBytes(bytesRead); err != nil {
				b.Fatal(err)
			}
			lines := strings.Split(string(data), "\n")
			_ = strings.Join(lines[:50], "\n")
		}
	})

	b.Run("streaming_line_range", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ledger := newExecLedger()
			text, lineCount, exceeded, err := readZipLineRange(target, context.Background(), ledger, defaultZipMaxReadBytes, 1, 50, true)
			if err != nil || exceeded || lineCount != 50 {
				b.Fatalf("readZipLineRange failed: len=%d exceeded=%v err=%v", lineCount, exceeded, err)
			}
			_ = text
		}
	})
}

func TestZipReadNullUndefinedAndZeroOptions(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "opts.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "notes.txt", data: []byte("line1\nline2\nline3")},
	})

	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `({
			nullOpts: zip.read("opts.zip", "notes.txt", {
				startLine: null,
				endLine: undefined,
				maxBytes: null,
				encoding: undefined
			}),
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["nullOpts"] != "line1\nline2\nline3" {
		t.Fatalf("nullOpts mismatch: got %q", m["nullOpts"])
	}

	for _, code := range []string{
		`zip.read("opts.zip", "notes.txt", { startLine: 0, endLine: 2 })`,
		`zip.read("opts.zip", "notes.txt", { endLine: 0 })`,
	} {
		errRes := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: code})
		if !strings.Contains(errRes.Error, "TypeError") {
			t.Fatalf("%s: expected TypeError, got err=%q result=%v", code, errRes.Error, errRes.Result)
		}
	}
}

func TestZipSessionCacheReuseAndSameSizeInvalidation(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "persist.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "pkg/ver.txt", data: []byte("turn-1\n")},
	})

	sessID := "zip-session-reuse-" + t.Name()
	t.Cleanup(func() {
		globalSessionPool.acquire(sessID, true, true)
	})

	// Turn 1 opens and caches the archive on the vmSession.
	res1 := runCodeExec(ExecRequest{
		Cwd:       ws,
		ReadOnly:  true,
		SessionId: sessID,
		Code:      `zip.read("persist.zip", "pkg/ver.txt", 1, 1)`,
	})
	if res1.Error != "" || res1.Result != "turn-1" {
		t.Fatalf("turn 1: got result=%v err=%q, want turn-1", res1.Result, res1.Error)
	}

	sess := globalSessionPool.acquire(sessID, true, false)
	sess.mu.Lock()
	if sess.zipCache == nil || len(sess.zipCache.entries) != 1 {
		sess.mu.Unlock()
		t.Fatalf("expected 1 cached zip archive on vmSession after turn 1, got %v", sess.zipCache)
	}
	entry1 := sess.zipCache.entries[0]
	file1 := entry1.file
	sess.mu.Unlock()

	// Turn 2 on unchanged archive must reuse the exact same *cachedZipArchive and *os.File without reopening.
	res2 := runCodeExec(ExecRequest{
		Cwd:       ws,
		ReadOnly:  true,
		SessionId: sessID,
		Code:      `zip.read("persist.zip", "pkg/ver.txt", 1, 1)`,
	})
	if res2.Error != "" || res2.Result != "turn-1" {
		t.Fatalf("turn 2: got result=%v err=%q, want turn-1", res2.Result, res2.Error)
	}

	sess.mu.Lock()
	if sess.zipCache == nil || len(sess.zipCache.entries) != 1 {
		sess.mu.Unlock()
		t.Fatalf("expected 1 cached zip archive after turn 2")
	}
	entry2 := sess.zipCache.entries[0]
	sess.mu.Unlock()
	if entry2 != entry1 || entry2.file != file1 {
		t.Fatalf("expected unchanged archive to be reused across turns without reopening (entry1=%p entry2=%p)", entry1, entry2)
	}
	if _, err := file1.Stat(); err != nil {
		t.Fatalf("expected reused file handle to remain open, got err=%v", err)
	}

	// Overwrite archive in place via os.Create with the exact same byte size.
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "pkg/ver.txt", data: []byte("turn-2\n")},
	})

	// Turn 3 must detect the modified Central Directory CRC-32, close file1, reopen, and return turn-2.
	res3 := runCodeExec(ExecRequest{
		Cwd:       ws,
		ReadOnly:  true,
		SessionId: sessID,
		Code:      `zip.read("persist.zip", "pkg/ver.txt", 1, 1)`,
	})
	if res3.Error != "" || res3.Result != "turn-2" {
		t.Fatalf("turn 3: got result=%v err=%q, want turn-2", res3.Result, res3.Error)
	}

	if _, err := file1.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected invalidated handle file1 to be closed, got err=%v", err)
	}
	sess.mu.Lock()
	entry3 := sess.zipCache.entries[0]
	sess.mu.Unlock()
	if entry3 == entry1 {
		t.Fatalf("expected new *cachedZipArchive after same-size in-place overwrite")
	}
}

func TestSessionPoolZipCacheCleanupOnResetAndEviction(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "cleanup.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "a.txt", data: []byte("hello\n")},
	})

	attachCachedZip := func(s *vmSession) *os.File {
		t.Helper()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.zipCache = newZipArchiveCache(maxCachedZipArchives)
		za, err := s.zipCache.get(zipPath, false, nil)
		if err != nil {
			t.Fatalf("zipCache.get: %v", err)
		}
		return za.file
	}

	t.Run("reset_closes_handles", func(t *testing.T) {
		pool := newSessionPool(4, time.Minute)
		defer pool.closeAll()

		s := pool.acquire("s-reset", true, false)
		f := attachCachedZip(s)

		pool.acquire("s-reset", true, true)
		if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("expected cached handle to be closed on session reset, got err=%v", err)
		}
	})

	t.Run("idle_ttl_eviction_closes_handles", func(t *testing.T) {
		pool := newSessionPool(4, 50*time.Millisecond)
		defer pool.closeAll()

		sIdle := pool.acquire("s-idle", true, false)
		fIdle := attachCachedZip(sIdle)

		// Age sIdle past idleTTL.
		sIdle.mu.Lock()
		sIdle.lastUsed = time.Now().Add(-time.Second)
		sIdle.mu.Unlock()

		// Acquiring another session triggers idle TTL eviction.
		pool.acquire("s-active", true, false)
		if _, err := fIdle.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("expected cached handle to be closed on idle TTL eviction, got err=%v", err)
		}
	})

	t.Run("lru_eviction_closes_handles", func(t *testing.T) {
		pool := newSessionPool(2, time.Hour)
		defer pool.closeAll()

		s1 := pool.acquire("s-1", true, false)
		f1 := attachCachedZip(s1)
		s1.mu.Lock()
		s1.lastUsed = time.Now().Add(-2 * time.Minute)
		s1.mu.Unlock()

		s2 := pool.acquire("s-2", true, false)
		f2 := attachCachedZip(s2)
		s2.mu.Lock()
		s2.lastUsed = time.Now().Add(-1 * time.Minute)
		s2.mu.Unlock()

		// Acquiring s-3 at capacity=2 must evict s-1 (LRU) and close f1 while keeping f2 open.
		pool.acquire("s-3", true, false)
		if _, err := f1.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("expected LRU-evicted handle f1 to be closed, got err=%v", err)
		}
		if _, err := f2.Stat(); err != nil {
			t.Fatalf("expected newer handle f2 to remain open, got err=%v", err)
		}

		// closeAll closes all remaining handles.
		pool.closeAll()
		if _, err := f2.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("expected handle f2 to be closed after closeAll, got err=%v", err)
		}
	})
}

func TestZipCacheLazySingleMapIndex(t *testing.T) {
	ws := t.TempDir()

	t.Run("normalized_archive_keeps_norm_nil", func(t *testing.T) {
		zipPath := filepath.Join(ws, "norm.zip")
		writeTestZip(t, zipPath, []zipTestEntry{
			{name: "pkg/a.txt", data: []byte("a")},
			{name: "pkg/b.txt", data: []byte("b")},
			{name: "root.txt", data: []byte("root")},
		})

		cache := newZipArchiveCache(4)
		defer cache.closeAll()

		za, err := cache.get(zipPath, false, nil)
		if err != nil {
			t.Fatal(err)
		}

		queries := []string{
			"pkg/a.txt",
			"./pkg/a.txt",
			"/pkg/b.txt",
			"root.txt",
			"./root.txt",
			"missing.txt",
			"./missing.txt",
		}
		for _, q := range queries {
			got := za.findEntry(q)
			want := findZipEntry(za.reader, q)
			if got != want {
				t.Fatalf("findEntry(%q) = %v, want %v", q, got, want)
			}
		}
		if !za.indexed {
			t.Fatalf("expected indexed=true after findEntry")
		}
		if za.hasNonNorm {
			t.Fatalf("expected hasNonNorm=false for normalized archive")
		}
		if za.norm != nil {
			t.Fatalf("expected c.norm to remain nil for normalized archive, got len=%d", len(za.norm))
		}
	})

	t.Run("non_normalized_archive_matches_findZipEntry", func(t *testing.T) {
		zipPath := filepath.Join(ws, "nonnorm.zip")
		f, err := os.Create(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		for _, e := range []zipTestEntry{
			{name: "./dir/file.txt", data: []byte("dot-slash")},
			{name: "/leading/slash.txt", data: []byte("leading-slash")},
			{name: "normal/ok.txt", data: []byte("normal")},
		} {
			w, err := zw.Create(e.name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(e.data); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}

		cache := newZipArchiveCache(4)
		defer cache.closeAll()

		za, err := cache.get(zipPath, false, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Exact hit should not even build c.norm yet.
		if got, want := za.findEntry("normal/ok.txt"), findZipEntry(za.reader, "normal/ok.txt"); got != want {
			t.Fatalf("exact hit mismatch: got %v want %v", got, want)
		}
		if !za.hasNonNorm {
			t.Fatalf("expected hasNonNorm=true for non-normalized archive")
		}
		if za.norm != nil {
			t.Fatalf("expected c.norm to stay nil until first exact miss")
		}

		// Exact miss triggers lazy c.norm build and matches findZipEntry on every query.
		queries := []string{
			"dir/file.txt",
			"./dir/file.txt",
			"/dir/file.txt",
			"leading/slash.txt",
			"/leading/slash.txt",
			"./normal/ok.txt",
			"missing.txt",
		}
		for _, q := range queries {
			got := za.findEntry(q)
			want := findZipEntry(za.reader, q)
			if got != want {
				t.Fatalf("findEntry(%q) = %v, want %v", q, got, want)
			}
		}
		if za.norm == nil {
			t.Fatalf("expected c.norm to be populated after exact miss on non-normalized archive")
		}
	})
}

func BenchmarkZipRead_MultiTurn_Session_2000Entries(b *testing.B) {
	dir := makeBenchZip2000Entries(b)
	code := `zip.read("many2000.zip", "pkg/sub_19/entry_1999.txt")`

	b.Run("stateless_turn", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd:      dir,
				ReadOnly: true,
				Code:     code,
			})
			if res.Error != "" {
				b.Fatalf("stateless turn failed: %s", res.Error)
			}
		}
	})

	b.Run("warm_vmSession_turn", func(b *testing.B) {
		sessID := "bench-zip-multiturn-2000"
		b.Cleanup(func() {
			globalSessionPool.acquire(sessID, true, true)
		})
		// Warm turn 1 (opens archive + builds exact index).
		warm := runCodeExec(ExecRequest{
			Cwd:       dir,
			ReadOnly:  true,
			SessionId: sessID,
			Code:      code,
		})
		if warm.Error != "" {
			b.Fatalf("warm turn failed: %s", warm.Error)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd:       dir,
				ReadOnly:  true,
				SessionId: sessID,
				Code:      code,
			})
			if res.Error != "" {
				b.Fatalf("warm session turn failed: %s", res.Error)
			}
		}
	})
}

func TestZipOpenRejectsOversizedCentralDirectoryBeforeAllocation(t *testing.T) {
	ws := t.TempDir()
	// ~9.6 MiB central directory (160 empty entries * 60,000-byte comments), exceeding 8 MiB cap.
	bigCDZip := filepath.Join(ws, "large_cd.zip")
	makeCommentedZip(t, bigCDZip, 160, 60_000)

	// Direct openZipReader check: reject before allocation and without consuming ledger budget.
	ledger := newExecLedger()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, _, _, _, err := openZipReader(bigCDZip, ledger)
	runtime.ReadMemStats(&after)

	if err == nil || !strings.Contains(err.Error(), "zip central directory size") {
		t.Fatalf("expected central directory size limit error, got: %v", err)
	}
	if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 2<<20 {
		t.Fatalf("expected pre-allocation rejection (<1MiB alloc), got %d bytes", allocDelta)
	}
	if rem := ledger.remainingReadBytes(); rem != maxReadBytesPerExec-1024 {
		t.Fatalf("pre-check rejection should charge only the 1024B EOCD probe, remaining=%d want=%d", rem, maxReadBytesPerExec-1024)
	}

	// End-to-end code_read checks across zip.list, zip.read, and zip.grep.
	for _, code := range []string{
		`zip.list("large_cd.zip", { maxEntries: 1 })`,
		`zip.read("large_cd.zip", "e_00000.txt")`,
		`zip.grep("large_cd.zip", "hello")`,
	} {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     code,
		})
		if res.Error == "" || !strings.Contains(res.Error, "zip central directory size") {
			t.Fatalf("%s: expected central directory size limit error, got err=%q result=%v", code, res.Error, res.Result)
		}
	}

	// Spoofed small EOCD entry count (1) with oversized central directory must still be rejected by cdSize cap.
	spoofPath := filepath.Join(ws, "spoof_entries.zip")
	raw, err := os.ReadFile(bigCDZip)
	if err != nil {
		t.Fatal(err)
	}
	eocdOff := len(raw) - 22
	binary.LittleEndian.PutUint16(raw[eocdOff+8:eocdOff+10], 1)
	binary.LittleEndian.PutUint16(raw[eocdOff+10:eocdOff+12], 1)
	mustWriteBytes(t, spoofPath, raw)
	if _, _, _, _, _, err := openZipReader(spoofPath, newExecLedger()); err == nil || !strings.Contains(err.Error(), "zip central directory size") {
		t.Fatalf("expected oversized CD with spoofed entry count=1 to be rejected, got: %v", err)
	}
}

func TestZipOpenRejectsExcessiveEntryCountBeforeAllocation(t *testing.T) {
	ws := t.TempDir()

	// 1. Real valid ZIP archive with 50,001 empty entries (~2.8 MiB CD, under 8 MiB cdSize cap, over 50,000 entry cap).
	manyPath := filepath.Join(ws, "many_entries.zip")
	f, err := os.Create(manyPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for i := 0; i < maxZipCentralDirEntries+1; i++ {
		if _, err := zw.CreateHeader(&zip.FileHeader{
			Name:   fmt.Sprintf("f%05d", i),
			Method: zip.Store,
		}); err != nil {
			_ = zw.Close()
			_ = f.Close()
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	ledger := newExecLedger()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, _, _, _, err = openZipReader(manyPath, ledger)
	runtime.ReadMemStats(&after)

	if err == nil || !strings.Contains(err.Error(), "zip central directory entry count") {
		t.Fatalf("expected central directory entry count limit error, got: %v", err)
	}
	if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 2<<20 {
		t.Fatalf("expected pre-allocation rejection (<1MiB alloc), got %d bytes", allocDelta)
	}
	if rem := ledger.remainingReadBytes(); rem != maxReadBytesPerExec-1024 {
		t.Fatalf("pre-check rejection should charge only the 1024B EOCD probe, remaining=%d want=%d", rem, maxReadBytesPerExec-1024)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `zip.list("many_entries.zip", { maxEntries: 1 })`,
	})
	if res.Error == "" || !strings.Contains(res.Error, "zip central directory entry count") {
		t.Fatalf("expected zip.list entry count limit error, got err=%q result=%v", res.Error, res.Result)
	}

	// 2. Synthetic ZIP64 EOCD with 16-bit entry sentinel (0xffff) and 70,000 ZIP64 entries.
	validLocSig := [4]byte{0x50, 0x4b, 0x06, 0x07}
	validZ64Sig := [4]byte{0x50, 0x4b, 0x06, 0x06}
	rawZ64, eocdOff := buildSyntheticZip64Image(12, 32, 12, 32, validLocSig, validZ64Sig, nil, nil)
	binary.LittleEndian.PutUint16(rawZ64[eocdOff+10:eocdOff+12], 0xffff)
	binary.LittleEndian.PutUint64(rawZ64[64+32:64+40], 70_000)
	z64Path := filepath.Join(ws, "z64_many.zip")
	mustWriteBytes(t, z64Path, rawZ64)

	if _, _, _, _, _, err := openZipReader(z64Path, newExecLedger()); err == nil || !strings.Contains(err.Error(), "zip central directory entry count") {
		t.Fatalf("expected ZIP64 entry count limit error, got: %v", err)
	}
}

func TestZipCacheFreshnessUsesPinnedRootLstat(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	mustMkdirAll(t, filepath.Join(ws, "sub"))
	mustMkdirAll(t, filepath.Join(outside, "sub"))

	wsZipBytes := makeZipBytes(t, []zipTestEntry{{name: "a.txt", data: []byte("workspace-data")}})
	outsideZipBytes := makeZipBytes(t, []zipTestEntry{{name: "a.txt", data: []byte("outside-secret")}})

	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	wsZip := filepath.Join(realWS, "sub", "archive.zip")
	outsideZip := filepath.Join(outside, "sub", "archive.zip")
	mustWriteBytes(t, wsZip, wsZipBytes)
	mustWriteBytes(t, outsideZip, outsideZipBytes)

	pinned, err := safepath.OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer pinned.Close()

	sb := &sandbox{
		ctx:        context.Background(),
		root:       realWS,
		realRoot:   realWS,
		pinnedRoot: pinned,
		readOnly:   false, // force verifyDisk=true on every getZipArchive call
		staged:     make(map[string][]byte),
		ledger:     newExecLedger(),
	}
	defer sb.closeZipCache()

	// 1. Prime cache and verify subsequent call hits cache via pinnedRoot.Lstat + os.SameFile.
	za1, err := sb.getZipArchive(wsZip)
	if err != nil {
		t.Fatalf("first getZipArchive: %v", err)
	}
	za2, err := sb.getZipArchive(wsZip)
	if err != nil {
		t.Fatalf("second getZipArchive: %v", err)
	}
	if za1 != za2 {
		t.Fatalf("expected cached zipArchive reuse via pinnedRoot.Lstat + os.SameFile")
	}

	// 2. Replace the archive with a symlink to outsideZip: freshness check via s.lstatPath
	// must invalidate the cache entry and reject opening the symlink.
	if err := os.Remove(wsZip); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, outsideZip, wsZip)
	if za3, err := sb.getZipArchive(wsZip); err == nil {
		t.Fatalf("getZipArchive after leaf symlink swap unexpectedly succeeded: %+v", za3)
	}

	// 3. Also test ancestor directory symlink swap: restore regular archive, prime cache,
	// then replace sub/ with a symlink to outside/sub/.
	if err := os.Remove(wsZip); err != nil {
		t.Fatal(err)
	}
	mustWriteBytes(t, wsZip, wsZipBytes)
	if _, err := sb.getZipArchive(wsZip); err != nil {
		t.Fatalf("re-prime getZipArchive: %v", err)
	}
	subDir := filepath.Join(realWS, "sub")
	if err := os.RemoveAll(subDir); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(outside, "sub"), subDir)
	if za4, err := sb.getZipArchive(wsZip); err == nil {
		t.Fatalf("getZipArchive after ancestor symlink swap unexpectedly succeeded: %+v", za4)
	}
}

func TestZipOpenRejectsForgedEOCDCentralDirectoryDifferential(t *testing.T) {
	ws := t.TempDir()

	// 1. Crafted ~10.03 MiB central directory (175 entries * 60,000-byte comments) with forged EOCD cdSize=46.
	// Go archive/zip resets baseOffset=0 when it finds a valid CD header at cdOffset and reads past cdSize.
	bigForgedPath := filepath.Join(ws, "forged_10mib_cd.zip")
	makeCommentedZip(t, bigForgedPath, 175, 60_000)
	rawBig, err := os.ReadFile(bigForgedPath)
	if err != nil {
		t.Fatal(err)
	}
	eocdOff := len(rawBig) - 22
	binary.LittleEndian.PutUint32(rawBig[eocdOff+12:eocdOff+16], 46)
	mustWriteBytes(t, bigForgedPath, rawBig)

	// Verify file handle is closed on error and archive is not cached.
	var openedFile *os.File
	cache := newZipArchiveCache(maxCachedZipArchives)
	defer cache.closeAll()
	ledger := newExecLedger()
	_, err = cache.getWithOpener(bigForgedPath, false, ledger, func(p string) (*os.File, os.FileInfo, error) {
		f, err := os.Open(p)
		if err != nil {
			return nil, nil, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		openedFile = f
		return f, info, nil
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "zip central directory size") {
		t.Fatalf("expected central directory size error for forged 10 MiB CD, got: %v", err)
	}
	if len(cache.entries) != 0 || cache.totalCDBytes != 0 {
		t.Fatalf("expected rejected forged archive not to be cached, entries=%d totalCDBytes=%d", len(cache.entries), cache.totalCDBytes)
	}
	if openedFile == nil {
		t.Fatalf("expected opener to be invoked")
	}
	if _, statErr := openedFile.Stat(); !errors.Is(statErr, os.ErrClosed) {
		t.Fatalf("expected file handle to be closed on rejection, got: %v", statErr)
	}
	charged := maxReadBytesPerExec - ledger.remainingReadBytes()
	if charged <= maxZipCentralDirBytes || charged > maxZipCentralDirBytes+maxZipInitOverheadBytes+1024+1 {
		t.Fatalf("expected abort right after crossing init limit, charged=%d", charged)
	}

	// End-to-end code_read checks reject forged 10 MiB CD across zip.list, zip.read, and zip.grep.
	for _, code := range []string{
		`zip.list("forged_10mib_cd.zip", { maxEntries: 1 })`,
		`zip.read("forged_10mib_cd.zip", "e_00000.txt")`,
		`zip.grep("forged_10mib_cd.zip", "hello")`,
	} {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     code,
		})
		if res.Error == "" || !strings.Contains(res.Error, "zip central directory size") {
			t.Fatalf("%s: expected central directory size error, got err=%q result=%v", code, res.Error, res.Result)
		}
	}

	// 2. Synthetic ZIP64 archive with cdSize == 0xffff sentinel + ZIP64 locator reporting > 8 MiB CD
	// must be rejected at pre-check without consuming read budget.
	validLocSig := [4]byte{0x50, 0x4b, 0x06, 0x07}
	validZ64Sig := [4]byte{0x50, 0x4b, 0x06, 0x06}
	const bigZ64CDSize = uint64(maxZipCentralDirBytes + 1024)
	z64Raw, z64EOCDOff := buildSyntheticZip64Image(0, bigZ64CDSize, 0, 0xffff, validLocSig, validZ64Sig, nil, nil)
	// Pad file so resolveZip64EOCD's cdSizeU <= size check passes and triggers findZipEOCD pre-check.
	padLen := int(bigZ64CDSize) + 128
	fullZ64 := make([]byte, padLen+len(z64Raw))
	copy(fullZ64[padLen:], z64Raw)
	// Patch ZIP64 locator offset to point to padded ZIP64 EOCD record (padLen + 64).
	locStart := padLen + int(z64EOCDOff) - 20
	binary.LittleEndian.PutUint64(fullZ64[locStart+8:locStart+16], uint64(padLen+64))
	z64Path := filepath.Join(ws, "z64_ffff_oversized.zip")
	mustWriteBytes(t, z64Path, fullZ64)

	z64Ledger := newExecLedger()
	if _, _, _, _, _, err := openZipReader(z64Path, z64Ledger); err == nil || !strings.Contains(err.Error(), "zip central directory size") {
		t.Fatalf("expected ZIP64 0xffff cdSize sentinel oversized archive to be rejected, got: %v", err)
	}
	const wantZ64ProbeBytes = 1024 + 4 + 20 + 56
	if rem := z64Ledger.remainingReadBytes(); rem != maxReadBytesPerExec-wantZ64ProbeBytes {
		t.Fatalf("expected ZIP64 pre-check rejection to charge only %dB EOCD/ZIP64 probe, remaining=%d want=%d", wantZ64ProbeBytes, rem, maxReadBytesPerExec-wantZ64ProbeBytes)
	}

	// 3. Under-limit archive with forged cdSize=46 opens cleanly, caches accurately, and allows
	// subsequent zip.read and zip.grep calls after boundedZipInitReader switches to pass-through mode.
	smallForgedPath := filepath.Join(ws, "forged_small_ok.zip")
	writeTestZip(t, smallForgedPath, []zipTestEntry{
		{name: "a.txt", data: []byte("alpha line\nmatch-here\n")},
		{name: "b.txt", data: []byte("beta content\n")},
	})
	rawSmall, err := os.ReadFile(smallForgedPath)
	if err != nil {
		t.Fatal(err)
	}
	smallEOCDOff := len(rawSmall) - 22
	binary.LittleEndian.PutUint32(rawSmall[smallEOCDOff+12:smallEOCDOff+16], 46)
	mustWriteBytes(t, smallForgedPath, rawSmall)

	sessID := "test-zip-passthrough-after-init"
	t.Cleanup(func() {
		globalSessionPool.acquire(sessID, true, true)
	})
	resOK := runCodeExec(ExecRequest{
		Cwd:       ws,
		ReadOnly:  true,
		SessionId: sessID,
		Code: `({
			list: zip.list("forged_small_ok.zip").length,
			readA: zip.read("forged_small_ok.zip", "a.txt"),
			readB: zip.read("forged_small_ok.zip", "b.txt"),
			grep: zip.grep("forged_small_ok.zip", "match-here").length,
		})`,
	})
	if resOK.Error != "" {
		t.Fatalf("expected under-limit forged archive read/grep after init to succeed, got err=%q", resOK.Error)
	}
	m := resOK.Result.(map[string]any)
	if m["readA"] != "alpha line\nmatch-here\n" || m["readB"] != "beta content\n" {
		t.Fatalf("unexpected entry contents: %#v", m)
	}
}

func TestZipOpenRejectsEmbeddedEOCDAndOutOfOrderZip64BeforeAllocation(t *testing.T) {
	ws := t.TempDir()

	// 1. Archive with an outer EOCD comment containing an embedded inner EOCD with inflated
	// cdEntries (60,000 > maxZipCentralDirEntries) and trailing bytes.
	baseZip := makeZipBytes(t, []zipTestEntry{
		{name: "hello.txt", data: []byte("hello world\n")},
	})
	origEOCDOff := len(baseZip) - 22
	origCDSize := binary.LittleEndian.Uint32(baseZip[origEOCDOff+12 : origEOCDOff+16])
	origCDOff := binary.LittleEndian.Uint32(baseZip[origEOCDOff+16 : origEOCDOff+20])

	innerEOCD := make([]byte, 22)
	copy(innerEOCD[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
	binary.LittleEndian.PutUint16(innerEOCD[8:10], 60_000)
	binary.LittleEndian.PutUint16(innerEOCD[10:12], 60_000)
	binary.LittleEndian.PutUint32(innerEOCD[12:16], origCDSize)
	binary.LittleEndian.PutUint32(innerEOCD[16:20], origCDOff)
	binary.LittleEndian.PutUint16(innerEOCD[20:22], 0)

	outerComment := append(append([]byte("pad"), innerEOCD...), []byte("trail")...)
	var embedBuf bytes.Buffer
	embedBuf.Write(baseZip[:origEOCDOff+20])
	var commentLenBuf [2]byte
	binary.LittleEndian.PutUint16(commentLenBuf[:], uint16(len(outerComment)))
	embedBuf.Write(commentLenBuf[:])
	embedBuf.Write(outerComment)

	embedPath := filepath.Join(ws, "embedded_eocd_inflated.zip")
	mustWriteBytes(t, embedPath, embedBuf.Bytes())

	var openedEmbed *os.File
	embedCache := newZipArchiveCache(maxCachedZipArchives)
	defer embedCache.closeAll()
	embedLedger := newExecLedger()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := embedCache.getWithOpener(embedPath, false, embedLedger, func(p string) (*os.File, os.FileInfo, error) {
		f, err := os.Open(p)
		if err != nil {
			return nil, nil, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		openedEmbed = f
		return f, info, nil
	}, nil)
	runtime.ReadMemStats(&after)

	if err == nil || !strings.Contains(err.Error(), "zip central directory entry count") {
		t.Fatalf("expected embedded EOCD inflated entry count error, got: %v", err)
	}
	if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 2<<20 {
		t.Fatalf("expected pre-allocation rejection (<2 MiB alloc), got %d bytes", allocDelta)
	}
	if charged := maxReadBytesPerExec - embedLedger.remainingReadBytes(); charged <= 0 || charged > 1024 {
		t.Fatalf("expected only bounded EOCD probe bytes charged on pre-validation rejection, charged=%d", charged)
	}
	if len(embedCache.entries) != 0 || embedCache.totalCDBytes != 0 {
		t.Fatalf("expected rejected archive not to be cached, entries=%d totalCDBytes=%d", len(embedCache.entries), embedCache.totalCDBytes)
	}
	if openedEmbed == nil {
		t.Fatalf("expected opener to be invoked")
	}
	if _, statErr := openedEmbed.Stat(); !errors.Is(statErr, os.ErrClosed) {
		t.Fatalf("expected file handle to be closed on rejection, got: %v", statErr)
	}

	for _, code := range []string{
		`zip.list("embedded_eocd_inflated.zip", { maxEntries: 1 })`,
		`zip.read("embedded_eocd_inflated.zip", "hello.txt")`,
		`zip.grep("embedded_eocd_inflated.zip", "hello")`,
	} {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     code,
		})
		if res.Error == "" || !strings.Contains(res.Error, "zip central directory entry count") {
			t.Fatalf("%s: expected central directory entry count error, got err=%q result=%v", code, res.Error, res.Result)
		}
	}

	// 2. Archive with cdSize == 0xffff and a ZIP64 locator at eocdOffset-20 pointing to a
	// forged ZIP64 EOCD inside the EOCD comment with 500,000,000 directoryRecords.
	// Must fail pre-validation with zip.ErrFormat before zip.NewReader runs.
	validLocSig := [4]byte{0x50, 0x4b, 0x06, 0x07}
	validZ64Sig := [4]byte{0x50, 0x4b, 0x06, 0x06}
	z64InComment := make([]byte, 56)
	copy(z64InComment[0:4], validZ64Sig[:])
	binary.LittleEndian.PutUint64(z64InComment[4:12], 56-12)
	binary.LittleEndian.PutUint64(z64InComment[32:40], 500_000_000) // would preallocate ~4 GiB in zip.NewReader
	binary.LittleEndian.PutUint64(z64InComment[40:48], uint64(origCDSize))
	binary.LittleEndian.PutUint64(z64InComment[48:56], uint64(origCDOff))

	const prefixPad = 0x10000
	const locLen = 20
	const eocdLen = 22
	z64EOCDOff := prefixPad + locLen
	z64CommentOff := uint64(z64EOCDOff + eocdLen)

	oooRaw := make([]byte, z64EOCDOff+eocdLen+len(z64InComment))
	copy(oooRaw, baseZip[:origEOCDOff])
	loc := oooRaw[z64EOCDOff-locLen : z64EOCDOff]
	copy(loc[0:4], validLocSig[:])
	binary.LittleEndian.PutUint32(loc[4:8], 0)
	binary.LittleEndian.PutUint64(loc[8:16], z64CommentOff)
	binary.LittleEndian.PutUint32(loc[16:20], 1)

	eoc := oooRaw[z64EOCDOff : z64EOCDOff+eocdLen]
	copy(eoc[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
	binary.LittleEndian.PutUint16(eoc[8:10], 1)
	binary.LittleEndian.PutUint16(eoc[10:12], 1)
	binary.LittleEndian.PutUint32(eoc[12:16], 0xffff)
	binary.LittleEndian.PutUint32(eoc[16:20], origCDOff)
	binary.LittleEndian.PutUint16(eoc[20:22], uint16(len(z64InComment)))
	copy(oooRaw[z64EOCDOff+eocdLen:], z64InComment)

	oooPath := filepath.Join(ws, "z64_in_comment.zip")
	mustWriteBytes(t, oooPath, oooRaw)

	var openedOOO *os.File
	oooCache := newZipArchiveCache(maxCachedZipArchives)
	defer oooCache.closeAll()
	oooLedger := newExecLedger()
	runtime.ReadMemStats(&before)
	_, err = oooCache.getWithOpener(oooPath, false, oooLedger, func(p string) (*os.File, os.FileInfo, error) {
		f, err := os.Open(p)
		if err != nil {
			return nil, nil, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		openedOOO = f
		return f, info, nil
	}, nil)
	runtime.ReadMemStats(&after)

	if !errors.Is(err, zip.ErrFormat) {
		t.Fatalf("expected zip.ErrFormat for out-of-order ZIP64 locator in comment, got: %v", err)
	}
	if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 2<<20 {
		t.Fatalf("expected pre-allocation rejection (<2 MiB alloc), got %d bytes", allocDelta)
	}
	if charged := maxReadBytesPerExec - oooLedger.remainingReadBytes(); charged <= 0 || charged > 1024+24 {
		t.Fatalf("expected only bounded EOCD/locator probe bytes charged on ZIP64 pre-validation rejection, charged=%d", charged)
	}
	if len(oooCache.entries) != 0 || oooCache.totalCDBytes != 0 {
		t.Fatalf("expected rejected ZIP64 archive not to be cached, entries=%d totalCDBytes=%d", len(oooCache.entries), oooCache.totalCDBytes)
	}
	if openedOOO == nil {
		t.Fatalf("expected opener to be invoked")
	}
	if _, statErr := openedOOO.Stat(); !errors.Is(statErr, os.ErrClosed) {
		t.Fatalf("expected file handle to be closed on ZIP64 rejection, got: %v", statErr)
	}

	for _, code := range []string{
		`zip.list("z64_in_comment.zip", { maxEntries: 1 })`,
		`zip.read("z64_in_comment.zip", "hello.txt")`,
		`zip.grep("z64_in_comment.zip", "hello")`,
	} {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     code,
		})
		if res.Error == "" || !strings.Contains(res.Error, zip.ErrFormat.Error()) {
			t.Fatalf("%s: expected zip.ErrFormat error, got err=%q result=%v", code, res.Error, res.Result)
		}
	}
}

func TestZipCacheTrailingBytesFingerprintParity(t *testing.T) {
	ws := t.TempDir()

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("note.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("signed payload\nmatch-token\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.SetComment("archive-comment"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	baseBytes := buf.Bytes()
	eocdOff := len(baseBytes) - 22 - len("archive-comment")
	wantCDOff := int64(binary.LittleEndian.Uint32(baseBytes[eocdOff+16 : eocdOff+20]))
	withTrailing := append(append([]byte(nil), baseBytes...), []byte("SIGNATURE-TRAILER-BYTES")...)

	trailPath := filepath.Join(ws, "trailing_valid.zip")
	mustWriteBytes(t, trailPath, withTrailing)

	cache := newZipArchiveCache(maxCachedZipArchives)
	defer cache.closeAll()
	ledger := newExecLedger()

	za1, err := cache.get(trailPath, true, ledger)
	if err != nil {
		t.Fatalf("expected valid archive with trailing bytes to open cleanly, got: %v", err)
	}
	if za1.cdOffset != wantCDOff {
		t.Fatalf("cached cdOffset=%d, want %d", za1.cdOffset, wantCDOff)
	}
	if !za1.cdVerifiable {
		t.Fatalf("expected cdVerifiable=true for valid archive with trailing bytes")
	}

	// Second lookup with verifyDisk=true must hit the cache via CRC-32 verification of [cdOffset..EOF].
	za2, err := cache.get(trailPath, true, ledger)
	if err != nil {
		t.Fatalf("second cache.get failed: %v", err)
	}
	if za2 != za1 {
		t.Fatalf("expected verifyDisk cache hit for unchanged archive with trailing bytes")
	}

	// End-to-end zip.list, zip.read, and zip.grep must succeed on the trailing-bytes archive.
	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `({
			list: zip.list("trailing_valid.zip").length,
			read: zip.read("trailing_valid.zip", "note.txt"),
			grep: zip.grep("trailing_valid.zip", "match-token").length,
		})`,
	})
	if res.Error != "" {
		t.Fatalf("expected zip operations on trailing-bytes archive to succeed, got err=%q", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["read"] != "signed payload\nmatch-token\n" {
		t.Fatalf("unexpected read result: %#v", m)
	}

	// Mutating a byte inside the trailing signature (same inode, same size, preserved modTime)
	// must invalidate the cache entry because computeZipDirFingerprintAt hashes [cdOffset..EOF].
	origInfo, err := os.Stat(trailPath)
	if err != nil {
		t.Fatal(err)
	}
	fMut, err := os.OpenFile(trailPath, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fMut.WriteAt([]byte("X"), int64(len(withTrailing)-1)); err != nil {
		_ = fMut.Close()
		t.Fatal(err)
	}
	if err := fMut.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(trailPath, origInfo.ModTime(), origInfo.ModTime()); err != nil {
		t.Fatal(err)
	}

	za3, err := cache.get(trailPath, true, ledger)
	if err != nil {
		t.Fatalf("cache.get after in-place mutation failed: %v", err)
	}
	if za3 == za1 {
		t.Fatalf("expected CRC-32 fingerprint check to invalidate cache after in-place modification")
	}
}

func TestPooledZipReadVerificationAndIntegrity(t *testing.T) {
	ws := t.TempDir()

	buildArchive := func(name string, method uint16, payload []byte) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:   name,
			Method: method,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	openCached := func(t *testing.T, p string) (*zipArchiveCache, *cachedZipArchive) {
		t.Helper()
		cache := newZipArchiveCache(4)
		t.Cleanup(func() {
			cache.closeAll()
			globalZipMetaCache.invalidatePath(p)
		})
		za, err := cache.get(p, true, newExecLedger())
		if err != nil {
			t.Fatalf("cache.get(%s): %v", p, err)
		}
		return cache, za
	}

	for _, method := range []struct {
		name string
		id   uint16
	}{
		{"store", zip.Store},
		{"deflate", zip.Deflate},
	} {
		t.Run(method.name+"_corrupted_crc32_rejected", func(t *testing.T) {
			raw := buildArchive("sample.txt", method.id, []byte("alpha\nbeta\ngamma\n"))
			// Corrupt CRC32 in central directory header (offset +16 from 0x02014b50).
			cdIdx := bytes.Index(raw, []byte{0x50, 0x4b, 0x01, 0x02})
			if cdIdx < 0 {
				t.Fatal("missing central directory signature")
			}
			raw[cdIdx+16] ^= 0xff
			p := filepath.Join(ws, method.name+"_bad_crc.zip")
			mustWriteBytes(t, p, raw)

			_, za := openCached(t, p)
			idx, target := za.findEntryWithIndex("sample.txt")
			if target == nil {
				t.Fatal("entry not found")
			}

			// Full pooled read must reject with zip.ErrChecksum.
			if _, _, _, err := readZipFileLimitedCached(za, idx, target, defaultZipMaxReadBytes); !errors.Is(err, zip.ErrChecksum) {
				t.Fatalf("full read: expected zip.ErrChecksum, got %v", err)
			}
			// Line-range pooled read reaching EOF must reject with zip.ErrChecksum.
			if _, _, _, err := readZipLineRangeCached(za, idx, target, context.Background(), newExecLedger(), defaultZipMaxReadBytes, 1, 10, true); !errors.Is(err, zip.ErrChecksum) {
				t.Fatalf("line range to EOF: expected zip.ErrChecksum, got %v", err)
			}
			// Small multi-line entry where bufio.Reader buffers through EOF even when endLine=1 must still surface zip.ErrChecksum.
			if _, _, _, err := readZipLineRangeCached(za, idx, target, context.Background(), newExecLedger(), defaultZipMaxReadBytes, 1, 1, true); !errors.Is(err, zip.ErrChecksum) {
				t.Fatalf("line range 1..1 buffered EOF: expected zip.ErrChecksum, got %v", err)
			}
		})

		t.Run(method.name+"_corrupted_data_descriptor_rejected", func(t *testing.T) {
			raw := buildArchive("dd.txt", method.id, []byte("first\nsecond\n"))
			// archive/zip.Writer writes a 16-byte data descriptor with signature 0x08074b50 when Flags&0x8 != 0.
			ddSig := []byte{0x50, 0x4b, 0x07, 0x08}
			ddIdx := bytes.Index(raw, ddSig)
			if ddIdx < 0 {
				t.Fatal("missing data descriptor signature")
			}
			// Corrupt CRC32 inside the data descriptor (immediately after 4-byte signature).
			raw[ddIdx+4] ^= 0xff
			p := filepath.Join(ws, method.name+"_bad_dd.zip")
			mustWriteBytes(t, p, raw)

			_, za := openCached(t, p)
			idx, target := za.findEntryWithIndex("dd.txt")
			if target == nil || target.Flags&0x8 == 0 {
				t.Fatalf("expected entry with data descriptor flag set")
			}

			if _, _, _, err := readZipFileLimitedCached(za, idx, target, defaultZipMaxReadBytes); !errors.Is(err, zip.ErrChecksum) {
				t.Fatalf("full read bad DD: expected zip.ErrChecksum, got %v", err)
			}
			if _, _, _, err := readZipLineRangeCached(za, idx, target, context.Background(), newExecLedger(), defaultZipMaxReadBytes, 1, 5, true); !errors.Is(err, zip.ErrChecksum) {
				t.Fatalf("line range bad DD: expected zip.ErrChecksum, got %v", err)
			}
		})

		t.Run(method.name+"_forged_uncompressed_size_rejected", func(t *testing.T) {
			raw := buildArchive("size.txt", method.id, []byte("0123456789\nabcdefghij\n"))
			cdIdx := bytes.Index(raw, []byte{0x50, 0x4b, 0x01, 0x02})
			if cdIdx < 0 {
				t.Fatal("missing central directory signature")
			}

			// 1. Forged smaller UncompressedSize64 -> zip.ErrFormat
			rawSmaller := append([]byte(nil), raw...)
			binary.LittleEndian.PutUint32(rawSmaller[cdIdx+24:cdIdx+28], 5)
			pSmall := filepath.Join(ws, method.name+"_forged_small.zip")
			mustWriteBytes(t, pSmall, rawSmaller)

			_, zaSmall := openCached(t, pSmall)
			idxS, targetS := zaSmall.findEntryWithIndex("size.txt")
			if _, _, _, err := readZipFileLimitedCached(zaSmall, idxS, targetS, defaultZipMaxReadBytes); !errors.Is(err, zip.ErrFormat) {
				t.Fatalf("full read forged smaller size: expected zip.ErrFormat, got %v", err)
			}
			if _, _, _, err := readZipLineRangeCached(zaSmall, idxS, targetS, context.Background(), newExecLedger(), defaultZipMaxReadBytes, 1, 10, true); !errors.Is(err, zip.ErrFormat) {
				t.Fatalf("line range forged smaller size: expected zip.ErrFormat, got %v", err)
			}

			// 2. Forged larger UncompressedSize64 (truncated payload) -> io.ErrUnexpectedEOF
			rawLarger := append([]byte(nil), raw...)
			binary.LittleEndian.PutUint32(rawLarger[cdIdx+24:cdIdx+28], 100)
			pLarge := filepath.Join(ws, method.name+"_forged_large.zip")
			mustWriteBytes(t, pLarge, rawLarger)

			_, zaLarge := openCached(t, pLarge)
			idxL, targetL := zaLarge.findEntryWithIndex("size.txt")
			if _, _, _, err := readZipFileLimitedCached(zaLarge, idxL, targetL, defaultZipMaxReadBytes); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("full read forged larger size: expected io.ErrUnexpectedEOF, got %v", err)
			}
			if _, _, _, err := readZipLineRangeCached(zaLarge, idxL, targetL, context.Background(), newExecLedger(), defaultZipMaxReadBytes, 1, 10, true); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("line range forged larger size: expected io.ErrUnexpectedEOF, got %v", err)
			}
		})
	}
}
