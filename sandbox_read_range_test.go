package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/dop251/goja"
)

func buildLargeLinesFile(tb testing.TB, dir, name string, targetBytes int) string {
	tb.Helper()
	var buf bytes.Buffer
	buf.Grow(targetBytes + 128)
	lineIdx := 1
	for buf.Len() < targetBytes {
		fmt.Fprintf(&buf, "line %06d: the quick brown fox jumps over the lazy dog 0123456789abcdef0123456789abcdef\n", lineIdx)
		lineIdx++
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, buf.Bytes(), 0644); err != nil {
		tb.Fatalf("write %s: %v", name, err)
	}
	return p
}

func referenceReadFileRange(text string, startLine int, endLine int, hasEnd bool, numbered bool) string {
	lines := strings.Split(text, "\n")
	if startLine < 1 {
		startLine = 1
	}
	if !hasEnd {
		endLine = len(lines)
	}
	if endLine > len(lines) {
		endLine = len(lines)
	}
	if startLine > endLine {
		return ""
	}
	slice := lines[startLine-1 : endLine]
	if numbered {
		return formatNumberedLines(slice, startLine)
	}
	return strings.Join(slice, "\n")
}

func TestReadFileRangeParityWithStringsSplit(t *testing.T) {
	longLine160K := strings.Repeat("L", 160*1024)
	exactBuf32K := strings.Repeat("B", readRangeBufSize)

	fixtures := []struct {
		name    string
		content string
	}{
		{name: "empty", content: ""},
		{name: "single_newline", content: "\n"},
		{name: "two_newlines", content: "\n\n"},
		{name: "single_line_no_nl", content: "hello"},
		{name: "single_line_with_nl", content: "hello\n"},
		{name: "lf_no_trailing_nl", content: "a\nb\nc"},
		{name: "lf_with_trailing_nl", content: "a\nb\nc\n"},
		{name: "crlf_with_trailing_nl", content: "alpha\r\nbeta\r\ngamma\r\n"},
		{name: "crlf_no_trailing_nl", content: "alpha\r\nbeta\r\ngamma\r"},
		{name: "mixed_cr_and_lf", content: "a\rb\n\r\nc\r"},
		{name: "long_line_160k_collected", content: "head\n" + longLine160K + "\ntail\n"},
		{name: "long_line_160k_skipped_then_read", content: longLine160K + "\nsecond\nthird"},
		{name: "long_line_160k_no_trailing_nl", content: "pre\n" + longLine160K},
		{name: "exact_buf_multiple_no_nl", content: exactBuf32K},
		{name: "exact_buf_multiple_with_nl", content: exactBuf32K + "\n"},
	}

	type rangeSpec struct {
		name      string
		start     int
		end       int
		hasEnd    bool
		jsArgs    string
		wantJSErr bool
	}
	ranges := []rangeSpec{
		{name: "default_all", start: 1, hasEnd: false, jsArgs: ""},
		{name: "first_line", start: 1, end: 1, hasEnd: true, jsArgs: ", 1, 1"},
		{name: "lines_1_2", start: 1, end: 2, hasEnd: true, jsArgs: ", 1, 2"},
		{name: "lines_2_3", start: 2, end: 3, hasEnd: true, jsArgs: ", 2, 3"},
		{name: "lines_2_4", start: 2, end: 4, hasEnd: true, jsArgs: ", 2, 4"},
		{name: "from_line_2_to_eof", start: 2, hasEnd: false, jsArgs: ", 2"},
		{name: "undef_start_end_2", start: 1, end: 2, hasEnd: true, jsArgs: ", undefined, 2"},
		{name: "clamped_neg_start", start: -5, end: 2, hasEnd: true, jsArgs: ", -5, 2", wantJSErr: true},
		{name: "clamped_zero_start", start: 0, end: 100, hasEnd: true, jsArgs: ", 0, 100", wantJSErr: true},
		{name: "clamped_past_end", start: 10, end: 20, hasEnd: true, jsArgs: ", 10, 20"},
		{name: "inverted_3_2", start: 3, end: 2, hasEnd: true, jsArgs: ", 3, 2", wantJSErr: true},
		{name: "inverted_neg_end", start: -5, end: -1, hasEnd: true, jsArgs: ", -5, -1", wantJSErr: true},
		{name: "inverted_zero_end", start: 1, end: 0, hasEnd: true, jsArgs: ", 1, 0", wantJSErr: true},
	}

	ws := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}

	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			relPath := fx.name + ".txt"
			absPath := filepath.Join(realRoot, relPath)
			mustWriteFile(t, absPath, fx.content)

			for _, rs := range ranges {
				for _, numbered := range []bool{false, true} {
					want := referenceReadFileRange(fx.content, rs.start, rs.end, rs.hasEnd, numbered)
					if !numbered && rs.jsArgs == "" {
						// Full unnumbered fs.read(path) returns exact raw text.
						want = fx.content
					}

					// 1. Disk streaming path via sandbox JS runtime.
					fn := "fs.read"
					if numbered {
						fn = "fs.readLines"
					}
					res := runCodeExec(ExecRequest{
						Cwd:      ws,
						ReadOnly: true,
						Code:     fmt.Sprintf(`%s(%q%s)`, fn, relPath, rs.jsArgs),
					})
					if rs.wantJSErr {
						if !strings.Contains(res.Error, "TypeError") {
							t.Fatalf("disk %s(%q%s) expected TypeError, got err=%q result=%v", fn, relPath, rs.jsArgs, res.Error, res.Result)
						}
					} else {
						if res.Error != "" {
							t.Fatalf("disk %s(%q%s) unexpected error: %s", fn, relPath, rs.jsArgs, res.Error)
						}
						got, _ := res.Result.(string)
						if got != want {
							t.Fatalf("disk %s(%q%s): got len=%d %q, want len=%d %q",
								fn, relPath, rs.jsArgs, len(got), previewShort(got), len(want), previewShort(want))
						}
					}

					// 2. Staged byte slice path (direct readFileLineRange with staged data, 0 quota bytes).
					sb := &sandbox{
						root:     ws,
						realRoot: realRoot,
						ctx:      context.Background(),
						ledger:   newExecLedger(),
						staged:   map[string][]byte{absPath: []byte(fx.content)},
					}
					startClamped := max(rs.start, 1)
					format := lineRangePlain
					if numbered {
						format = lineRangeNumbered
					}
					gotStaged, _, err := sb.readFileLineRange(absPath, startClamped, rs.end, rs.hasEnd, format)
					if err != nil {
						t.Fatalf("staged readFileLineRange(%s, %s) error: %v", fx.name, rs.name, err)
					}
					if sb.ledger.fileReadBytes != 0 {
						t.Fatalf("staged read charged %d quota bytes, want 0", sb.ledger.fileReadBytes)
					}
					if gotStaged != want {
						t.Fatalf("staged %s(%s, numbered=%v): got len=%d %q, want len=%d %q",
							fx.name, rs.name, numbered, len(gotStaged), previewShort(gotStaged), len(want), previewShort(want))
					}
				}

				// 3. Compact numbered parity (disk streaming and staged byte slice vs formatCompactNumberedLines).
				startClamped := max(rs.start, 1)
				refLines := strings.Split(fx.content, "\n")
				refEnd := rs.end
				if !rs.hasEnd || refEnd > len(refLines) {
					refEnd = len(refLines)
				}
				var wantCompact string
				wantCompactCount := 0
				if startClamped <= refEnd {
					slice := refLines[startClamped-1 : refEnd]
					wantCompact = formatCompactNumberedLines(slice, startClamped)
					wantCompactCount = len(slice)
				}
				gotStreamCompact, gotStreamCount, err := streamLineRange(strings.NewReader(fx.content), context.Background(), newExecLedger(), startClamped, rs.end, rs.hasEnd, lineRangeCompactNumbered)
				if err != nil {
					t.Fatalf("stream compact %s(%s) error: %v", fx.name, rs.name, err)
				}
				if gotStreamCompact != wantCompact || gotStreamCount != wantCompactCount {
					t.Fatalf("stream compact %s(%s): got (%d, %q), want (%d, %q)",
						fx.name, rs.name, gotStreamCount, previewShort(gotStreamCompact), wantCompactCount, previewShort(wantCompact))
				}
				gotBytesCompact, gotBytesCount, err := extractLineRangeFromBytes([]byte(fx.content), context.Background(), startClamped, rs.end, rs.hasEnd, lineRangeCompactNumbered)
				if err != nil {
					t.Fatalf("bytes compact %s(%s) error: %v", fx.name, rs.name, err)
				}
				if gotBytesCompact != wantCompact || gotBytesCount != wantCompactCount {
					t.Fatalf("bytes compact %s(%s): got (%d, %q), want (%d, %q)",
						fx.name, rs.name, gotBytesCount, previewShort(gotBytesCompact), wantCompactCount, previewShort(wantCompact))
				}
			}
		})
	}
}

func previewShort(s string) string {
	if len(s) <= 80 {
		return s
	}
	return s[:40] + "..." + s[len(s)-20:]
}

func TestReadFileRangeStagedAndErrors(t *testing.T) {
	ws := t.TempDir()
	if err := os.Mkdir(filepath.Join(ws, "subdir"), 0755); err != nil {
		t.Fatal(err)
	}

	// 1. Staged file during dry-run mode (never hits disk).
	resStaged := runCodeExec(ExecRequest{
		Cwd:    ws,
		DryRun: true,
		Code: `
			fs.write("staged_only.txt", "first\r\nsecond\r\nthird\r\n");
			({
				unnumbered: fs.read("staged_only.txt", 1, 2),
				numbered: fs.readLines("staged_only.txt", 2, 4),
			});
		`,
	})
	if resStaged.Error != "" {
		t.Fatalf("dry-run staged read error: %s", resStaged.Error)
	}
	m := resStaged.Result.(map[string]any)
	if m["unnumbered"] != "first\r\nsecond\r" {
		t.Fatalf("staged unnumbered: got %q, want %q", m["unnumbered"], "first\r\nsecond\r")
	}
	if m["numbered"] != "2: second\r\n3: third\r\n4: " {
		t.Fatalf("staged numbered: got %q", m["numbered"])
	}

	resStagedInverted := runCodeExec(ExecRequest{
		Cwd:    ws,
		DryRun: true,
		Code: `
			fs.write("staged_only.txt", "first\r\nsecond\r\nthird\r\n");
			fs.read("staged_only.txt", 3, 1);
		`,
	})
	if !strings.Contains(resStagedInverted.Error, "TypeError") {
		t.Fatalf("staged inverted: expected TypeError, got err=%q result=%v", resStagedInverted.Error, resStagedInverted.Result)
	}

	// 2. Missing file, directory, and escape errors on valid ranges; inverted ranges fail fast with TypeError.
	for _, tc := range []struct {
		name    string
		code    string
		wantSub string
	}{
		{"missing_normal", `fs.read("does_not_exist.txt", 1, 5)`, ""},
		{"missing_inverted_read", `fs.read("does_not_exist.txt", 5, 2)`, "TypeError"},
		{"missing_inverted_readLines", `fs.readLines("does_not_exist.txt", 5, 2)`, "TypeError"},
		{"dir_normal", `fs.read("subdir", 1, 5)`, ""},
		{"dir_inverted", `fs.read("subdir", 5, 2)`, "TypeError"},
		{"escape_path", `fs.read("../outside.txt", 1, 2)`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: tc.code})
			if r.Error == "" {
				t.Fatalf("%s: expected error, got result=%v", tc.name, r.Result)
			}
			if tc.wantSub != "" && !strings.Contains(r.Error, tc.wantSub) {
				t.Fatalf("%s: expected error containing %q, got %q", tc.name, tc.wantSub, r.Error)
			}
			if tc.wantSub == "" && strings.Contains(r.Error, "TypeError") {
				t.Fatalf("%s: expected filesystem/containment error, got TypeError %q", tc.name, r.Error)
			}
		})
	}
}

func TestReadFileRangeContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// 1. Streaming path respects canceled context immediately on Read.
	_, _, err := streamLineRange(strings.NewReader("a\nb\nc\n"), ctx, newExecLedger(), 1, 2, true, lineRangePlain)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("streamLineRange with canceled ctx: got err=%v, want context.Canceled", err)
	}

	// 2. Staged byte slice path respects canceled context during long prefix scan (>4096 lines).
	big := bytes.Repeat([]byte("x\n"), 5000)
	_, _, err = extractLineRangeFromBytes(big, ctx, 4900, 4950, true, lineRangePlain)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("extractLineRangeFromBytes with canceled ctx: got err=%v, want context.Canceled", err)
	}
}

type repeatingChunkReader struct {
	chunk []byte
	off   int
}

func (r *repeatingChunkReader) Read(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		n := copy(p[written:], r.chunk[r.off:])
		written += n
		r.off += n
		if r.off == len(r.chunk) {
			r.off = 0
		}
	}
	return written, nil
}

func TestReadFileRangeQuotaAccounting(t *testing.T) {
	ws := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	buildLargeLinesFile(t, ws, "big20.log", 20<<20)

	// 1. Four consecutive 50-line slices of a 20 MiB file succeed via JS runtime
	//    (previously failed on the 4th call because 4 * 20 MiB > 64 MiB).
	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `
			var s1 = fs.readLines("big20.log", 1, 50);
			var s2 = fs.readLines("big20.log", 1, 50);
			var s3 = fs.read("big20.log", 1, 50);
			var s4 = fs.readLines("big20.log", 1, 50);
			({
				n1: s1.split("\n").length,
				n2: s2.split("\n").length,
				n3: s3.split("\n").length,
				n4: s4.split("\n").length,
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("4 consecutive 50-line reads on 20 MiB file failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	for _, k := range []string{"n1", "n2", "n3", "n4"} {
		if m[k] != int64(50) {
			t.Fatalf("%s: got %v, want 50", k, m[k])
		}
	}

	// 2. Verify execLedger charges only the scanned bytes (far below 64 MiB).
	sb := &sandbox{
		root:     ws,
		realRoot: realRoot,
		ctx:      context.Background(),
		ledger:   newExecLedger(),
		staged:   make(map[string][]byte),
	}
	absBig := filepath.Join(realRoot, "big20.log")
	for i := range 4 {
		_, lineCount, err := sb.readFileLineRange(absBig, 1, 50, true, lineRangePlain)
		if err != nil {
			t.Fatalf("slice %d failed: %v", i+1, err)
		}
		if lineCount != 50 {
			t.Fatalf("slice %d: got %d lines, want 50", i+1, lineCount)
		}
	}
	if sb.ledger.fileReadBytes <= 0 || sb.ledger.fileReadBytes > 4*int64(readRangeBufSize) {
		t.Fatalf("expected 4 slices to charge <= %d bytes, got %d", 4*readRangeBufSize, sb.ledger.fileReadBytes)
	}

	// 3. A single read exceeding 64 MiB (even on a single line with no '\n') fails with quota exceeded.
	quotaLedger := newExecLedger()
	singleLineReader := &repeatingChunkReader{chunk: bytes.Repeat([]byte{'A'}, 4096)}
	_, _, err = streamLineRange(io.LimitReader(singleLineReader, maxReadBytesPerExec+readRangeBufSize), context.Background(), quotaLedger, 1, 1, true, lineRangePlain)
	if err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota exceeded on >64 MiB single line, got: %v", err)
	}

	// 4. Multi-line stream exceeding 64 MiB also fails with quota exceeded.
	quotaLedger2 := newExecLedger()
	multiLineChunk := append(bytes.Repeat([]byte{'x'}, 1023), '\n')
	multiLineReader := &repeatingChunkReader{chunk: multiLineChunk}
	_, _, err = streamLineRange(io.LimitReader(multiLineReader, maxReadBytesPerExec+readRangeBufSize), context.Background(), quotaLedger2, 1, 100_000_000, true, lineRangePlain)
	if err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota exceeded on >64 MiB multi-line stream, got: %v", err)
	}
}

type failingReader struct {
	prefix []byte
	err    error
	sent   bool
}

func (f *failingReader) Read(p []byte) (int, error) {
	if !f.sent && len(f.prefix) > 0 {
		f.sent = true
		n := copy(p, f.prefix)
		return n, nil
	}
	return 0, f.err
}

func TestStreamLineRangePoolReuseAndErrors(t *testing.T) {
	longLine := strings.Repeat("Z", readRangeBufSize*2+137)

	// 1. Sequential calls with mixed early-stop, long lines (>32 KiB), CRLF, and empty inputs.
	seqCases := []struct {
		name    string
		input   string
		start   int
		end     int
		hasEnd  bool
		want    []string
	}{
		{
			name:   "early_stop_leaves_unread_bytes",
			input:  "alpha\nbeta\ngamma\ndelta\n",
			start:  1,
			end:    1,
			hasEnd: true,
			want:   []string{"alpha"},
		},
		{
			name:   "subsequent_read_sees_no_stale_data",
			input:  "one\ntwo\n",
			start:  1,
			end:    2,
			hasEnd: true,
			want:   []string{"one", "two"},
		},
		{
			name:   "long_line_exceeding_buffer",
			input:  "hdr\n" + longLine + "\nftr",
			start:  2,
			end:    3,
			hasEnd: true,
			want:   []string{longLine, "ftr"},
		},
		{
			name:   "empty_input_after_long_line",
			input:  "",
			start:  1,
			end:    5,
			hasEnd: true,
			want:   []string{""},
		},
		{
			name:   "crlf_after_empty",
			input:  "first\r\nsecond\r\n",
			start:  1,
			end:    2,
			hasEnd: true,
			want:   []string{"first\r", "second\r"},
		},
	}

	for _, tc := range seqCases {
		got, gotCount, err := streamLineRange(strings.NewReader(tc.input), context.Background(), newExecLedger(), tc.start, tc.end, tc.hasEnd, lineRangePlain)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if got != strings.Join(tc.want, "\n") || gotCount != len(tc.want) {
			t.Fatalf("%s: got (%d, %q), want (%d, %q)", tc.name, gotCount, got, len(tc.want), strings.Join(tc.want, "\n"))
		}
	}

	// 2. Error returns (canceled context, quota exceeded, I/O error) must reset and return
	//    pooled readers cleanly without poisoning subsequent calls.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := streamLineRange(strings.NewReader("stale1\nstale2\n"), canceledCtx, newExecLedger(), 1, 2, true, lineRangePlain); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx: got %v, want context.Canceled", err)
	}

	exhaustedLedger := newExecLedger()
	exhaustedLedger.fileReadBytes = maxReadBytesPerExec
	if _, _, err := streamLineRange(strings.NewReader("quota1\nquota2\n"), context.Background(), exhaustedLedger, 1, 2, true, lineRangePlain); err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("quota exceeded: got %v, want quota error", err)
	}

	ioBoom := errors.New("synthetic io failure")
	if _, _, err := streamLineRange(&failingReader{prefix: []byte("partial line"), err: ioBoom}, context.Background(), newExecLedger(), 1, 2, true, lineRangePlain); !errors.Is(err, ioBoom) {
		t.Fatalf("io error: got %v, want %v", err, ioBoom)
	}

	got, gotCount, err := streamLineRange(strings.NewReader("clean1\nclean2\n"), context.Background(), newExecLedger(), 1, 2, true, lineRangePlain)
	if err != nil {
		t.Fatalf("clean call after errors failed: %v", err)
	}
	if gotCount != 2 || got != "clean1\nclean2" {
		t.Fatalf("clean call after errors: got (%d, %q), want (2, %q)", gotCount, got, "clean1\nclean2")
	}
}

func TestStreamLineRangePoolConcurrent(t *testing.T) {
	const (
		goroutines = 16
		iterations = 50
	)
	longPayload := strings.Repeat("Q", readRangeBufSize+512)

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)

	for g := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				switch (id + i) % 4 {
				case 0:
					payload := fmt.Sprintf("g%d-i%d-l1\ng%d-i%d-l2\ng%d-i%d-l3\n", id, i, id, i, id, i)
					got, gotCount, err := streamLineRange(strings.NewReader(payload), context.Background(), newExecLedger(), 1, 2, true, lineRangePlain)
					if err != nil {
						errCh <- fmt.Errorf("g=%d i=%d normal: %w", id, i, err)
						return
					}
					want := fmt.Sprintf("g%d-i%d-l1\ng%d-i%d-l2", id, i, id, i)
					if gotCount != 2 || got != want {
						errCh <- fmt.Errorf("g=%d i=%d normal: got (%d, %q), want (2, %q)", id, i, gotCount, got, want)
						return
					}
				case 1:
					payload := fmt.Sprintf("hdr-%d-%d\n%s\ntail-%d-%d", id, i, longPayload, id, i)
					got, gotCount, err := streamLineRange(strings.NewReader(payload), context.Background(), newExecLedger(), 2, 3, true, lineRangePlain)
					if err != nil {
						errCh <- fmt.Errorf("g=%d i=%d long: %w", id, i, err)
						return
					}
					want := fmt.Sprintf("%s\ntail-%d-%d", longPayload, id, i)
					if gotCount != 2 || got != want {
						errCh <- fmt.Errorf("g=%d i=%d long: mismatch count=%d len=%d", id, i, gotCount, len(got))
						return
					}
				case 2:
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					if _, _, err := streamLineRange(strings.NewReader("a\nb\n"), ctx, newExecLedger(), 1, 2, true, lineRangePlain); !errors.Is(err, context.Canceled) {
						errCh <- fmt.Errorf("g=%d i=%d cancel: got %v, want context.Canceled", id, i, err)
						return
					}
				case 3:
					ledger := newExecLedger()
					ledger.fileReadBytes = maxReadBytesPerExec
					if _, _, err := streamLineRange(strings.NewReader("a\nb\n"), context.Background(), ledger, 1, 2, true, lineRangePlain); err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
						errCh <- fmt.Errorf("g=%d i=%d quota: got %v, want quota error", id, i, err)
						return
					}
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestStreamLineRangePoolAvoids32KiBPerCall(t *testing.T) {
	payload := []byte("line1: alpha\nline2: beta\nline3: gamma\nline4: delta\n")
	var r bytes.Reader
	ctx := context.Background()

	// Warm the pool before measuring.
	r.Reset(payload)
	if _, _, err := streamLineRange(&r, ctx, newExecLedger(), 1, 2, true, lineRangePlain); err != nil {
		t.Fatalf("warmup failed: %v", err)
	}

	const calls = 200
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range calls {
		r.Reset(payload)
		got, gotCount, err := streamLineRange(&r, ctx, newExecLedger(), 1, 2, true, lineRangePlain)
		if err != nil {
			t.Fatalf("streamLineRange failed: %v", err)
		}
		if gotCount != 2 || got != "line1: alpha\nline2: beta" {
			t.Fatalf("unexpected lines: (%d, %q)", gotCount, got)
		}
	}
	runtime.ReadMemStats(&after)

	bytesPerCall := (after.TotalAlloc - before.TotalAlloc) / calls
	if bytesPerCall >= readRangeBufSize {
		t.Fatalf("expected pooled streamLineRange to allocate far less than %d B/call, got %d B/call", readRangeBufSize, bytesPerCall)
	}
}

func BenchmarkReadFileRange(b *testing.B) {
	dir := b.TempDir()
	buildLargeLinesFile(b, dir, "1mib.log", 1<<20)
	buildLargeLinesFile(b, dir, "10mib.log", 10<<20)

	cases := []struct {
		name     string
		file     string
		start    int
		end      int
		numbered bool
	}{
		{name: "1MiB_read_1_50", file: "1mib.log", start: 1, end: 50, numbered: false},
		{name: "1MiB_readLines_1_50", file: "1mib.log", start: 1, end: 50, numbered: true},
		{name: "10MiB_read_1_50", file: "10mib.log", start: 1, end: 50, numbered: false},
		{name: "10MiB_readLines_1_50", file: "10mib.log", start: 1, end: 50, numbered: true},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			vm := goja.New()
			realRoot, err := filepath.EvalSymlinks(dir)
			if err != nil {
				b.Fatal(err)
			}
			sb := &sandbox{
				root:     dir,
				realRoot: realRoot,
				ctx:      context.Background(),
				staged:   make(map[string][]byte),
			}
			call := goja.FunctionCall{
				Arguments: []goja.Value{
					vm.ToValue(tc.file),
					vm.ToValue(tc.start),
					vm.ToValue(tc.end),
				},
			}
			sig := "fs.read(path, startLine?, endLine?)"
			if tc.numbered {
				sig = "fs.readLines(path, startLine?, endLine?)"
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				sb.ledger = newExecLedger()
				val := readFileRange(vm, sb, call, sig, tc.numbered)
				if val == nil || !strings.Contains(val.String(), "line 000001:") {
					b.Fatalf("unexpected benchmark output: %v", val)
				}
			}
		})
	}
}
