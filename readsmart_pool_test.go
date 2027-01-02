package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadSmartHeaderLenAndWriterParity(t *testing.T) {
	rels := []string{"", "a.go", "pkg/sub/deep/handler_test.go"}
	nums := []int{0, 1, 9, 10, 99, 100, 999, 1000, 9999, 10000, 1234567}

	for _, rel := range rels {
		wantMissing := fmt.Sprintf("=== %s [not found] ===\n", rel)
		if gotLen := readSmartMissingHeaderLen(rel); gotLen != len(wantMissing) {
			t.Fatalf("readSmartMissingHeaderLen(%q) = %d, want %d", rel, gotLen, len(wantMissing))
		}
		var mb strings.Builder
		writeReadSmartMissingHeader(&mb, rel)
		if mb.String() != wantMissing {
			t.Fatalf("writeReadSmartMissingHeader(%q) = %q, want %q", rel, mb.String(), wantMissing)
		}

		for _, lines := range nums {
			for _, size := range nums {
				want := fmt.Sprintf("=== %s (%d lines, %d bytes) ===\n", rel, lines, size)
				if gotLen := readSmartFullHeaderLen(rel, lines, size); gotLen != len(want) {
					t.Fatalf("readSmartFullHeaderLen(%q, %d, %d) = %d, want %d", rel, lines, size, gotLen, len(want))
				}
				var b strings.Builder
				writeReadSmartFullHeader(&b, rel, lines, size)
				if b.String() != want {
					t.Fatalf("writeReadSmartFullHeader(%q, %d, %d) = %q, want %q", rel, lines, size, b.String(), want)
				}
			}
		}
	}

	if allocs := testing.AllocsPerRun(50, func() {
		_ = readSmartFullHeaderLen("pkg/handler.go", 1234, 56789)
	}); allocs != 0 {
		t.Fatalf("readSmartFullHeaderLen allocated %.1f times, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(50, func() {
		var preGrown strings.Builder
		preGrown.Grow(256)
		writeReadSmartFullHeader(&preGrown, "pkg/handler.go", 1234, 56789)
	}); allocs > 1 {
		t.Fatalf("writeReadSmartFullHeader into pre-grown builder allocated %.1f times, want <= 1", allocs)
	}
}

func TestReadSmartPoolStagedErrorAndCancelSafety(t *testing.T) {
	dir := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(dir)
	if err != nil {
		realRoot = dir
	}

	makeGoFile := func(pkg string, funcs int) []byte {
		var sb strings.Builder
		fmt.Fprintf(&sb, "package %s\n\n", pkg)
		for i := range funcs {
			fmt.Fprintf(&sb, "func Fn%03d(x int) int {\n\treturn x + %d\n}\n\n", i, i)
		}
		return []byte(sb.String())
	}

	for i := range 12 {
		name := fmt.Sprintf("disk_%02d.go", i)
		mustWriteFile(t, filepath.Join(dir, name), string(makeGoFile(fmt.Sprintf("disk%02d", i), 25)))
	}
	mustWriteFile(t, filepath.Join(dir, "small_disk.go"), "package small\n\nfunc Tiny() int { return 1 }\n")

	stagedSmallContent := []byte("package stagedsmall\n\nfunc StagedTiny() string { return \"immutable-small\" }\n")
	stagedLargeContent := makeGoFile("stagedlarge", 35)
	stagedSmallCopy := append([]byte(nil), stagedSmallContent...)
	stagedLargeCopy := append([]byte(nil), stagedLargeContent...)

	stagedSmallAbs := filepath.Join(realRoot, "staged_small.go")
	stagedLargeAbs := filepath.Join(realRoot, "staged_large.go")

	newSB := func(ctx context.Context) *sandbox {
		return &sandbox{
			ctx:             ctx,
			root:            dir,
			realRoot:        realRoot,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged: map[string][]byte{
				stagedSmallAbs: stagedSmallContent,
				stagedLargeAbs: stagedLargeContent,
			},
			ledger: newExecLedger(),
		}
	}

	t.Run("staged_edits_untouched_and_unpooled", func(t *testing.T) {
		sb := newSB(context.Background())

		// Verify staged entries never attach a pooledBuf and release() is a no-op.
		stagedEntry, err := sb.readSmartEntry(stagedLargeAbs, "staged_large.go", normalizeReadSmartOptions(readSmartOptions{Symbols: true}), 4000)
		if err != nil {
			t.Fatalf("readSmartEntry(staged) failed: %v", err)
		}
		if stagedEntry.pooledBuf != nil {
			t.Fatalf("staged entry unexpectedly attached pooledBuf")
		}
		stagedEntry.release()
		if !bytes.Equal(stagedEntry.Data, stagedLargeCopy) {
			t.Fatalf("release() mutated staged entry data")
		}

		// Mixed sequential (n=4) and parallel (n=10) batches with staged, missing optional, small, and large disk files.
		seqPaths := []string{"staged_small.go", "missing_opt.go", "small_disk.go", "staged_large.go"}
		parPaths := []string{
			"disk_00.go", "staged_small.go", "missing_opt.go", "disk_01.go", "staged_large.go",
			"small_disk.go", "disk_02.go", "disk_03.go", "disk_04.go", "disk_05.go",
		}

		for _, tc := range []struct {
			name  string
			paths []string
			opts  readSmartOptions
		}{
			{"seq_outline_symbols", seqPaths, readSmartOptions{MaxBytes: 1600, Symbols: true, Optional: true}},
			{"seq_full", []string{"staged_small.go", "missing_opt.go", "small_disk.go"}, readSmartOptions{MaxBytes: 64000, Symbols: true, Optional: true}},
			{"par_outline_symbols", parPaths, readSmartOptions{MaxBytes: 3200, Symbols: true, Optional: true}},
			{"par_outline_nosymbols", parPaths, readSmartOptions{MaxBytes: 3200, Symbols: false, Optional: true}},
			{"par_full", []string{"staged_small.go", "small_disk.go", "missing_opt.go", "staged_small.go", "small_disk.go"}, readSmartOptions{MaxBytes: 64000, Symbols: true, Optional: true}},
		} {
			sb.ledger = newExecLedger()
			first, err := sb.readSmartFiles(tc.paths, tc.opts)
			if err != nil {
				t.Fatalf("%s first run failed: %v", tc.name, err)
			}
			// Run a second time to force pool reuse across batches and confirm deterministic output.
			sb.ledger = newExecLedger()
			second, err := sb.readSmartFiles(tc.paths, tc.opts)
			if err != nil {
				t.Fatalf("%s second run failed: %v", tc.name, err)
			}
			if first != second {
				t.Fatalf("%s output differed across pooled runs:\nfirst:\n%s\nsecond:\n%s", tc.name, first, second)
			}
			if !bytes.Equal(stagedSmallContent, stagedSmallCopy) {
				t.Fatalf("%s corrupted stagedSmallContent", tc.name)
			}
			if !bytes.Equal(stagedLargeContent, stagedLargeCopy) {
				t.Fatalf("%s corrupted stagedLargeContent", tc.name)
			}
		}
	})

	t.Run("error_mid_wave_cleanup_and_staged_intact", func(t *testing.T) {
		paths := []string{
			"disk_00.go", "disk_01.go", "staged_small.go", "disk_02.go",
			"disk_03.go", "staged_large.go", "does_not_exist.go",
			"disk_04.go", "disk_05.go", "disk_06.go", "disk_07.go", "disk_08.go",
		}
		for _, symbols := range []bool{true, false} {
			sb := newSB(context.Background())
			_, err := sb.readSmartFiles(paths, readSmartOptions{MaxBytes: 8200, Symbols: symbols, Optional: false})
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("symbols=%v expected os.ErrNotExist mid-wave, got %v", symbols, err)
			}
			if !bytes.Equal(stagedSmallContent, stagedSmallCopy) || !bytes.Equal(stagedLargeContent, stagedLargeCopy) {
				t.Fatalf("symbols=%v mid-wave error corrupted staged bytes", symbols)
			}
		}

		// Subsequent valid batch must succeed cleanly after mid-wave error buffer returns.
		sb := newSB(context.Background())
		out, err := sb.readSmartFiles(
			[]string{"disk_00.go", "staged_small.go", "disk_01.go", "disk_02.go", "disk_03.go", "staged_large.go"},
			readSmartOptions{MaxBytes: 8200, Symbols: true},
		)
		if err != nil {
			t.Fatalf("post-error readSmartFiles failed: %v", err)
		}
		if !strings.Contains(out, "staged_small.go") || !strings.Contains(out, "disk_00.go") {
			t.Fatalf("post-error output missing expected sections:\n%s", out)
		}
	})

	t.Run("context_cancellation_cleanup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		paths := []string{
			"disk_00.go", "staged_small.go", "disk_01.go", "disk_02.go",
			"disk_03.go", "staged_large.go", "disk_04.go", "disk_05.go",
		}
		sb := newSB(ctx)
		_, err := sb.readSmartFiles(paths, readSmartOptions{MaxBytes: 8200, Symbols: true})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if !bytes.Equal(stagedSmallContent, stagedSmallCopy) || !bytes.Equal(stagedLargeContent, stagedLargeCopy) {
			t.Fatalf("context cancellation corrupted staged bytes")
		}

		// Also exercise mid-wave cancellation inside readSmartWaveRange directly.
		sb2 := newSB(context.Background())
		waveCtx, waveCancel := context.WithCancel(context.Background())
		waveCancel()
		entries := make([]readSmartEntry, len(paths))
		errs := make([]error, len(paths))
		done := make([]bool, len(paths))
		err = sb2.readSmartWaveRange(waveCtx, paths, normalizeReadSmartOptions(readSmartOptions{Symbols: true}), 1000, 0, len(paths), false, entries, errs, done)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("readSmartWaveRange expected context.Canceled, got %v", err)
		}
		for i := range entries {
			entries[i].release()
		}
		if !bytes.Equal(stagedSmallContent, stagedSmallCopy) || !bytes.Equal(stagedLargeContent, stagedLargeCopy) {
			t.Fatalf("wave cancellation cleanup corrupted staged bytes")
		}
	})

	t.Run("oversized_buffer_not_retained_and_idempotent_release", func(t *testing.T) {
		// Oversized file (> maxReadSmartPoolBytes = 256 KiB) must not attach a pooledBuf.
		bigContent := strings.Repeat("// padding line for oversized go file test\n", 7000) // ~301 KiB
		bigAbs := filepath.Join(dir, "oversized.go")
		mustWriteFile(t, bigAbs, "package big\n\n"+bigContent+"func End() {}\n")

		sb := newSB(context.Background())
		entry, err := sb.readSmartEntry(bigAbs, "oversized.go", normalizeReadSmartOptions(readSmartOptions{MaxBytes: 350 * 1024, Symbols: true}), 4000)
		if err != nil {
			t.Fatalf("readSmartEntry(oversized.go) failed: %v", err)
		}
		if entry.pooledBuf != nil {
			t.Fatalf("oversized file (%d bytes) unexpectedly used pooledBuf", len(entry.Data))
		}
		entry.release()

		// Default MaxBytes on a >256 KiB code file must use bounded head/tail reads instead of full-file reads.
		sbBounded := newSB(context.Background())
		bEntry, err := sbBounded.readSmartEntry(bigAbs, "oversized.go", normalizeReadSmartOptions(readSmartOptions{Symbols: true}), 4000)
		if err != nil {
			t.Fatalf("readSmartEntry(oversized.go default) failed: %v", err)
		}
		if !bEntry.Bounded {
			t.Fatalf("expected >256 KiB code file with default MaxBytes to use bounded read path")
		}
		bEntry.release()

		// Direct putReadSmartBuf with > maxReadSmartPoolBytes clears *p and does not retain it.
		oversized := make([]byte, 0, maxReadSmartPoolBytes+1024)
		p := &oversized
		putReadSmartBuf(p)
		if *p != nil {
			t.Fatalf("putReadSmartBuf did not clear oversized slice pointer")
		}

		// Double release on a pooled entry must be a safe no-op.
		smallAbs := filepath.Join(dir, "small_disk.go")
		pooledEntry, err := sb.readSmartEntry(smallAbs, "small_disk.go", normalizeReadSmartOptions(readSmartOptions{Symbols: true}), 4000)
		if err != nil {
			t.Fatalf("readSmartEntry(small_disk.go) failed: %v", err)
		}
		if pooledEntry.pooledBuf == nil {
			t.Fatalf("expected small disk file to use pooledBuf")
		}
		pooledEntry.release()
		if pooledEntry.pooledBuf != nil || pooledEntry.Data != nil || pooledEntry.Symbols != nil {
			t.Fatalf("first release() did not clear entry fields")
		}
		pooledEntry.release() // second release must be a safe no-op
	})

	t.Run("pooled_symbols_release_disk_staged_and_idempotent", func(t *testing.T) {
		sb := newSB(context.Background())
		opts := normalizeReadSmartOptions(readSmartOptions{Symbols: true, MaxBytes: 1600})

		// Disk entry with pooled symbols: release returns both pooledSyms and pooledBuf and clears fields.
		diskAbs := filepath.Join(dir, "disk_00.go")
		diskEntry, err := sb.readSmartEntry(diskAbs, "disk_00.go", opts, 400)
		if err != nil {
			t.Fatalf("readSmartEntry(disk_00.go) failed: %v", err)
		}
		diskEntry = prepareSmartEntryWithSymbols(diskEntry, opts, 400)
		if diskEntry.pooledBuf == nil {
			t.Fatalf("expected disk entry to have pooledBuf")
		}
		if diskEntry.pooledSyms == nil || !diskEntry.SymbolsReady || len(diskEntry.Symbols) == 0 {
			t.Fatalf("expected disk entry to have pooledSyms and extracted symbols, got ready=%v len=%d", diskEntry.SymbolsReady, len(diskEntry.Symbols))
		}
		if diskEntry.LineCount <= 0 {
			t.Fatalf("expected prepareSmartEntryWithSymbols to cache LineCount, got %d", diskEntry.LineCount)
		}
		// Verify putSymbolScratch semantics on a private slice without dereferencing a returned pool entry.
		diskEntry.release()
		if diskEntry.pooledSyms != nil || diskEntry.Symbols != nil || diskEntry.SymbolsReady || diskEntry.pooledBuf != nil || diskEntry.Data != nil {
			t.Fatalf("release() on disk entry did not clear pooled fields")
		}
		// Double release must be an idempotent no-op.
		diskEntry.release()

		// Staged entry with pooled symbols: release returns pooledSyms independently of nil pooledBuf and keeps staged data intact.
		stagedEntry, err := sb.readSmartEntry(stagedLargeAbs, "staged_large.go", opts, 400)
		if err != nil {
			t.Fatalf("readSmartEntry(staged_large.go) failed: %v", err)
		}
		stagedEntry = prepareSmartEntryWithSymbols(stagedEntry, opts, 400)
		if stagedEntry.pooledBuf != nil {
			t.Fatalf("staged entry unexpectedly attached pooledBuf")
		}
		if stagedEntry.pooledSyms == nil || !stagedEntry.SymbolsReady || len(stagedEntry.Symbols) == 0 {
			t.Fatalf("expected staged entry to have pooledSyms and extracted symbols, got ready=%v len=%d", stagedEntry.SymbolsReady, len(stagedEntry.Symbols))
		}
		stagedEntry.release()
		if stagedEntry.pooledSyms != nil || stagedEntry.Symbols != nil || stagedEntry.SymbolsReady {
			t.Fatalf("release() on staged entry did not clear pooledSyms/Symbols/SymbolsReady")
		}
		if !bytes.Equal(stagedEntry.Data, stagedLargeCopy) || !bytes.Equal(stagedLargeContent, stagedLargeCopy) {
			t.Fatalf("release() mutated staged buffer")
		}
		// Double release on staged entry must be an idempotent no-op.
		stagedEntry.release()
		if !bytes.Equal(stagedEntry.Data, stagedLargeCopy) || !bytes.Equal(stagedLargeContent, stagedLargeCopy) {
			t.Fatalf("second release() mutated staged buffer")
		}
	})
}

func TestAppendNumberedLinesFromBytesParity(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{name: "nil", data: nil},
		{name: "empty", data: []byte{}},
		{name: "single_line", data: []byte("package main")},
		{name: "single_line_trailing_newline", data: []byte("package main\n")},
		{name: "only_newline", data: []byte("\n")},
		{name: "multiple_newlines", data: []byte("\n\n\n")},
		{name: "multi_line_no_trailing", data: []byte("line1\nline2\nline3")},
		{name: "multi_line_trailing", data: []byte("line1\nline2\nline3\n")},
		{name: "crlf_lines", data: []byte("a\r\nb\r\nc\r\n")},
		{name: "ten_plus_lines", data: []byte("1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11")},
	}

	for _, startLine := range []int{1, 9, 100} {
		for _, tc := range cases {
			var want, got strings.Builder
			lines := strings.Split(string(tc.data), "\n")
			appendNumberedLines(&want, lines, startLine)
			appendNumberedLinesFromBytes(&got, tc.data, startLine)
			if got.String() != want.String() {
				t.Fatalf("case=%s startLine=%d mismatch:\ngot:  %q\nwant: %q", tc.name, startLine, got.String(), want.String())
			}
		}
	}

	// Verify prepareReadSmartEntry reuses cached LineCount when positive.
	entry := readSmartEntry{
		Rel:       "cached.go",
		Data:      []byte("a\nb\nc\n"),
		LineCount: 4,
	}
	pe, _ := prepareReadSmartEntry(entry, normalizeReadSmartOptions(readSmartOptions{}))
	if pe.lineCount != 4 {
		t.Fatalf("prepareReadSmartEntry lineCount = %d, want 4", pe.lineCount)
	}
}

func TestReadSmartBoundedPoolLifecycle(t *testing.T) {
	dir := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(dir)
	if err != nil {
		realRoot = dir
	}

	makeLogContent := func(tag string, lines int) []byte {
		var sb strings.Builder
		for i := range lines {
			fmt.Fprintf(&sb, "2026-01-01T00:00:%02dZ INFO [%s] log entry line %05d payload=abcdefghijklmnopqrstuvwxyz\n", i%60, tag, i+1)
		}
		return []byte(sb.String())
	}

	for i := range 8 {
		name := fmt.Sprintf("bounded_%02d.log", i)
		mustWriteFile(t, filepath.Join(dir, name), string(makeLogContent(fmt.Sprintf("f%02d", i), 600)))
	}
	stagedLogContent := makeLogContent("staged", 600)
	stagedLogCopy := append([]byte(nil), stagedLogContent...)
	stagedLogAbs := filepath.Join(realRoot, "staged_bounded.log")

	newSB := func(ctx context.Context) *sandbox {
		return &sandbox{
			ctx:             ctx,
			root:            dir,
			realRoot:        realRoot,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged: map[string][]byte{
				stagedLogAbs: stagedLogContent,
			},
			ledger: newExecLedger(),
		}
	}

	t.Run("dual_buffer_release_and_idempotent_double_release", func(t *testing.T) {
		sb := newSB(context.Background())
		opts := normalizeReadSmartOptions(readSmartOptions{MaxBytes: 8200, HeadLines: 20, TailLines: 10, Symbols: false})
		abs := filepath.Join(dir, "bounded_00.log")

		entry, err := sb.readSmartEntry(abs, "bounded_00.log", opts, 8200)
		if err != nil {
			t.Fatalf("readSmartEntry(bounded_00.log) failed: %v", err)
		}
		if !entry.Bounded {
			t.Fatalf("expected bounded entry for large log file")
		}
		if entry.pooledBuf == nil || entry.pooledTailBuf == nil {
			t.Fatalf("expected both pooledBuf and pooledTailBuf to be attached, got head=%v tail=%v", entry.pooledBuf != nil, entry.pooledTailBuf != nil)
		}
		if entry.pooledBuf == entry.pooledTailBuf {
			t.Fatalf("pooledBuf and pooledTailBuf must be distinct pool buffers")
		}
		if entry.HeadCount != 20 || entry.TailCount != 10 {
			t.Fatalf("unexpected counts: HeadCount=%d TailCount=%d, want 20 and 10", entry.HeadCount, entry.TailCount)
		}
		if entry.HeadLines != nil || entry.TailLines != nil {
			t.Fatalf("bounded entry should not populate []string HeadLines/TailLines")
		}

		// Verify formatted output matches legacy []string bounded outline formatter.
		raw, err := os.ReadFile(abs)
		if err != nil {
			t.Fatalf("ReadFile failed: %v", err)
		}
		windowCap := min(max(8200, readSmartMinWindowBytes), readSmartMaxWindowBytes)
		wantHead := extractBoundedHeadLines(raw[:windowCap], opts.HeadLines, windowCap < len(raw))
		wantTail := extractBoundedTailLines(raw[len(raw)-windowCap:], true, opts.TailLines)
		want := formatReadSmartBoundedOutline("bounded_00.log", int64(len(raw)), wantHead, wantTail, 8200, opts)

		var got strings.Builder
		appendReadSmartBoundedOutlineFromBytes(&got, entry.Rel, entry.ByteSize, entry.HeadBytes, entry.HeadCount, entry.TailBytes, entry.TailCount, 8200, opts)
		if got.String() != want {
			t.Fatalf("bounded outline mismatch:\ngot:\n%s\nwant:\n%s", got.String(), want)
		}

		entry.release()
		if entry.pooledBuf != nil || entry.pooledTailBuf != nil || entry.HeadBytes != nil || entry.HeadCount != 0 || entry.TailBytes != nil || entry.TailCount != 0 || entry.Data != nil {
			t.Fatalf("first release() did not clear dual-buffer bounded fields")
		}
		entry.release() // idempotent double-release
	})

	t.Run("fit_in_head_buf_ownership_transfer", func(t *testing.T) {
		sb := newSB(context.Background())
		payload := makeLogContent("small", 25) // ~2.2 KiB < readSmartMinWindowBytes (4096)
		opts := normalizeReadSmartOptions(readSmartOptions{MaxBytes: 1024, HeadLines: 10, TailLines: 5})

		entry, err := sb.readSmartBoundedFromOpenFile(bytes.NewReader(payload), "small.log", int64(len(payload)), opts, 1024)
		if err != nil {
			t.Fatalf("readSmartBoundedFromOpenFile failed: %v", err)
		}
		if entry.Bounded {
			t.Fatalf("expected fit-in-headBuf to promote to full entry (Bounded=false)")
		}
		if entry.pooledBuf == nil || entry.pooledTailBuf != nil {
			t.Fatalf("expected pooledBuf != nil and pooledTailBuf == nil, got head=%v tail=%v", entry.pooledBuf != nil, entry.pooledTailBuf != nil)
		}
		if !bytes.Equal(entry.Data, payload) {
			t.Fatalf("promoted entry data mismatch: got %d bytes, want %d bytes", len(entry.Data), len(payload))
		}
		entry.release()
		if entry.pooledBuf != nil || entry.Data != nil {
			t.Fatalf("release() did not clear promoted entry fields")
		}
		entry.release()
	})

	t.Run("overlap_promotion_with_head_and_zero_head", func(t *testing.T) {
		sb := newSB(context.Background())
		// 6000 bytes with windowCap=4096 => headCap=4096, tailStart=1904 <= 4096 (overlap promotion).
		payload := makeLogContent("overlap", 70)
		if len(payload) <= readSmartMinWindowBytes || len(payload) >= 2*readSmartMinWindowBytes {
			t.Fatalf("test payload size %d not in (4096, 8192)", len(payload))
		}
		opts := normalizeReadSmartOptions(readSmartOptions{MaxBytes: 4096, HeadLines: 10, TailLines: 10})
		entry, err := sb.readSmartBoundedFromOpenFile(bytes.NewReader(payload), "overlap.log", int64(len(payload)), opts, 4096)
		if err != nil {
			t.Fatalf("overlap readSmartBoundedFromOpenFile failed: %v", err)
		}
		if entry.Bounded {
			t.Fatalf("expected overlap read to promote to full entry (Bounded=false)")
		}
		if entry.pooledBuf == nil || entry.pooledTailBuf != nil {
			t.Fatalf("expected pooledBuf != nil and pooledTailBuf == nil on overlap promotion")
		}
		if !bytes.Equal(entry.Data, payload) {
			t.Fatalf("overlap promoted data mismatch")
		}
		entry.release()
		entry.release()

		// HeadLines=0 with fileSize <= tailCap: headBufPtr starts nil, overlap path borrows and promotes pooledBuf.
		smallPayload := makeLogContent("tailonly", 30) // < 4096 bytes
		tailOnlyOpts := readSmartOptions{MaxBytes: 2048, HeadLines: 0, TailLines: 10}
		entry2, err := sb.readSmartBoundedFromOpenFile(bytes.NewReader(smallPayload), "tailonly.log", int64(len(smallPayload)), tailOnlyOpts, 2048)
		if err != nil {
			t.Fatalf("tail-only overlap readSmartBoundedFromOpenFile failed: %v", err)
		}
		if entry2.Bounded || entry2.pooledBuf == nil || entry2.pooledTailBuf != nil {
			t.Fatalf("expected tail-only overlap promotion with pooledBuf, got Bounded=%v head=%v tail=%v", entry2.Bounded, entry2.pooledBuf != nil, entry2.pooledTailBuf != nil)
		}
		if !bytes.Equal(entry2.Data, smallPayload) {
			t.Fatalf("tail-only overlap promoted data mismatch")
		}
		entry2.release()
		entry2.release()
	})

	t.Run("bounded_mid_wave_error_and_cancel_cleanup", func(t *testing.T) {
		pathsWithErr := []string{
			"bounded_00.log", "bounded_01.log", "staged_bounded.log", "bounded_02.log",
			"bounded_03.log", "does_not_exist.log", "bounded_04.log", "bounded_05.log",
		}
		sb := newSB(context.Background())
		_, err := sb.readSmartFiles(pathsWithErr, readSmartOptions{MaxBytes: 8200, Symbols: false, Optional: false})
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected os.ErrNotExist mid-wave, got %v", err)
		}
		if !bytes.Equal(stagedLogContent, stagedLogCopy) {
			t.Fatalf("mid-wave bounded error mutated staged bytes")
		}

		// Subsequent valid parallel batch must produce identical output across pooled runs.
		validPaths := []string{
			"bounded_00.log", "staged_bounded.log", "bounded_01.log", "bounded_02.log",
			"bounded_03.log", "bounded_04.log", "bounded_05.log", "bounded_06.log",
		}
		sb1 := newSB(context.Background())
		first, err := sb1.readSmartFiles(validPaths, readSmartOptions{MaxBytes: 8200, Symbols: false})
		if err != nil {
			t.Fatalf("first valid bounded batch failed: %v", err)
		}
		sb2 := newSB(context.Background())
		second, err := sb2.readSmartFiles(validPaths, readSmartOptions{MaxBytes: 8200, Symbols: false})
		if err != nil {
			t.Fatalf("second valid bounded batch failed: %v", err)
		}
		if first != second {
			t.Fatalf("bounded parallel batch output differed across pooled runs")
		}
		if !bytes.Equal(stagedLogContent, stagedLogCopy) {
			t.Fatalf("bounded parallel batch mutated staged bytes")
		}

		// Context cancellation mid-wave on bounded files.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sb3 := newSB(ctx)
		_, err = sb3.readSmartFiles(validPaths, readSmartOptions{MaxBytes: 8200, Symbols: false})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if !bytes.Equal(stagedLogContent, stagedLogCopy) {
			t.Fatalf("context cancellation mutated staged bytes")
		}
	})
}

func TestReadSmartByteStreamingParity(t *testing.T) {
	samples := []struct {
		name string
		data []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"single_nl", []byte("\n")},
		{"double_nl", []byte("\n\n")},
		{"no_nl", []byte("single-long-line-without-newline")},
		{"single_line_nl", []byte("only-line\n")},
		{"multi_no_trailing", []byte("alpha\nbeta\ngamma\npartial")},
		{"multi_trailing", []byte("alpha\nbeta\ngamma\n")},
		{"multi_blank_tail", []byte("alpha\n\n")},
		{"partial_start_only", []byte("partial-only")},
		{"partial_start_empty_after", []byte("partial\n")},
		{"partial_start_one_blank", []byte("partial\n\n")},
		{"partial_start_multi", []byte("partial\nline-1\nline-2\nline-3\n")},
		{"partial_start_no_trailing", []byte("partial\nline-1\nline-2\nline-3")},
		{"crlf", []byte("first\r\nsecond\r\nthird\r\nfourth\r\n")},
		{"many_lines", []byte("1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n")},
	}

	t.Run("bounded_head_parity", func(t *testing.T) {
		for _, tc := range samples {
			for _, truncatedEnd := range []bool{false, true} {
				for _, maxLines := range []int{0, 1, 2, 5, 30} {
					wantLines := extractBoundedHeadLines(tc.data, maxLines, truncatedEnd)
					trimmed, count := trimBoundedHeadBytes(tc.data, maxLines, truncatedEnd)
					if count != len(wantLines) {
						t.Fatalf("case=%s trunc=%v max=%d: count=%d want=%d", tc.name, truncatedEnd, maxLines, count, len(wantLines))
					}
					for _, maxBytes := range []int{0, 5, 12, 24, 64, 512} {
						var wantB, gotB strings.Builder
						appendBoundedNumberedLinesAt(&wantB, wantLines, 1, maxBytes)
						appendBoundedNumberedLinesFromBytes(&gotB, trimmed, 1, count, maxBytes)
						if gotB.String() != wantB.String() {
							t.Fatalf("head stream mismatch case=%s trunc=%v max=%d maxBytes=%d:\ngot:  %q\nwant: %q",
								tc.name, truncatedEnd, maxLines, maxBytes, gotB.String(), wantB.String())
						}
					}
				}
			}
		}
	})

	t.Run("bounded_tail_parity", func(t *testing.T) {
		for _, tc := range samples {
			for _, partialStart := range []bool{false, true} {
				for _, maxLines := range []int{0, 1, 2, 5, 15} {
					wantLines := extractBoundedTailLines(tc.data, partialStart, maxLines)
					trimmed, count := trimBoundedTailBytes(tc.data, partialStart, maxLines)
					if count != len(wantLines) {
						t.Fatalf("case=%s partial=%v max=%d: count=%d want=%d", tc.name, partialStart, maxLines, count, len(wantLines))
					}
					for _, maxBytes := range []int{0, 5, 12, 24, 64, 512} {
						var wantB, gotB strings.Builder
						appendBoundedUnnumberedLines(&wantB, wantLines, maxBytes)
						appendBoundedUnnumberedLinesFromBytes(&gotB, trimmed, count, maxBytes)
						if gotB.String() != wantB.String() {
							t.Fatalf("tail stream mismatch case=%s partial=%v max=%d maxBytes=%d:\ngot:  %q\nwant: %q",
								tc.name, partialStart, maxLines, maxBytes, gotB.String(), wantB.String())
						}
					}
				}
			}
		}
	})

	t.Run("first_and_last_n_lines_parity", func(t *testing.T) {
		for _, tc := range samples {
			for _, n := range []int{0, 1, 2, 5, 20} {
				wantFirst := extractFirstNLinesFromBytes(tc.data, n)
				wantLast := extractLastNLinesFromBytes(tc.data, n)
				lastBytes, lastCount := trimLastNLinesBytes(tc.data, n)
				if lastCount != len(wantLast) {
					t.Fatalf("trimLastNLinesBytes case=%s n=%d: count=%d want=%d", tc.name, n, lastCount, len(wantLast))
				}
				for _, maxBytes := range []int{0, 8, 25, 256} {
					var wantFB, gotFB strings.Builder
					appendBoundedNumberedLinesAt(&wantFB, wantFirst, 1, maxBytes)
					appendBoundedNumberedLinesFromBytes(&gotFB, tc.data, 1, n, maxBytes)
					if gotFB.String() != wantFB.String() {
						t.Fatalf("firstN stream mismatch case=%s n=%d maxBytes=%d:\ngot:  %q\nwant: %q",
							tc.name, n, maxBytes, gotFB.String(), wantFB.String())
					}

					var wantLB, gotLB strings.Builder
					appendBoundedNumberedLinesAt(&wantLB, wantLast, 10, maxBytes)
					appendBoundedNumberedLinesFromBytes(&gotLB, lastBytes, 10, lastCount, maxBytes)
					if gotLB.String() != wantLB.String() {
						t.Fatalf("lastN stream mismatch case=%s n=%d maxBytes=%d:\ngot:  %q\nwant: %q",
							tc.name, n, maxBytes, gotLB.String(), wantLB.String())
					}
				}
			}
		}
	})

	t.Run("bounded_outline_and_symbols_outline_parity", func(t *testing.T) {
		headRaw := []byte("alpha\nbeta\ngamma\ndelta\nepsilon\npartial")
		tailRaw := []byte("partial\nomega-1\nomega-2\nomega-3\nomega-4\n")
		headLines := extractBoundedHeadLines(headRaw, 5, true)
		tailLines := extractBoundedTailLines(tailRaw, true, 4)
		headBytes, headCount := trimBoundedHeadBytes(headRaw, 5, true)
		tailBytes, tailCount := trimBoundedTailBytes(tailRaw, true, 4)

		for _, opts := range []readSmartOptions{
			{HeadLines: 3, TailLines: 2},
			{HeadLines: 5, TailLines: 4},
			{HeadLines: 0, TailLines: 2},
			{HeadLines: 3, TailLines: 0},
		} {
			for _, share := range []int{0, 80, 120, 130, 150, 220, 500} {
				want := formatReadSmartBoundedOutline("huge.log", 123456, headLines, tailLines, share, opts)
				var got strings.Builder
				appendReadSmartBoundedOutlineFromBytes(&got, "huge.log", 123456, headBytes, headCount, tailBytes, tailCount, share, opts)
				if got.String() != want {
					t.Fatalf("bounded outline parity mismatch opts=%+v share=%d:\ngot:\n%s\nwant:\n%s", opts, share, got.String(), want)
				}
			}
		}

		// Verify appendReadSmartOutlineWithSymbolsFrom with lines==nil matches lines!=nil both with and without symbols.
		goSrc := []byte("package demo\n\nfunc Alpha(x int) int {\n\treturn x + 1\n}\n\nfunc Beta() {}\n\n// tail line 1\n// tail line 2\n")
		goLines := strings.Split(string(goSrc), "\n")
		syms := extractSymbolsFromBytesInto("demo.go", goSrc, nil)
		for _, withSyms := range []bool{false, true} {
			var preSyms []symbolInfo
			if withSyms {
				preSyms = syms
			}
			for _, share := range []int{100, 180, 260, 400, 800} {
				opts := readSmartOptions{HeadLines: 4, TailLines: 3, Symbols: withSyms}
				want := formatReadSmartOutlineWithSymbolsFrom("demo.go", string(goSrc), nil, goLines, len(goLines), preSyms, true, len(goSrc), share, opts)
				got := formatReadSmartOutlineWithSymbolsFrom("demo.go", "", goSrc, nil, len(goLines), preSyms, true, len(goSrc), share, opts)
				if got != want {
					t.Fatalf("withSymbols parity mismatch withSyms=%v share=%d:\ngot:\n%s\nwant:\n%s", withSyms, share, got, want)
				}
			}
		}
	})

	t.Run("streaming_formatters_zero_allocs_into_pregrown_builder", func(t *testing.T) {
		headRaw := bytes.Repeat([]byte("2026-01-01 INFO head line payload for alloc check\n"), 40)
		tailRaw := append([]byte("partial\n"), bytes.Repeat([]byte("2026-01-01 INFO tail line payload for alloc check\n"), 20)...)
		headBytes, headCount := trimBoundedHeadBytes(headRaw, 30, true)
		tailBytes, tailCount := trimBoundedTailBytes(tailRaw, true, 15)
		fullData := bytes.Repeat([]byte("func sampleLine(x int) int { return x + 1 }\n"), 200)
		lineCount := bytes.Count(fullData, []byte{'\n'}) + 1
		syms := []symbolInfo{{Kind: "func", Name: "sampleLine", Signature: "(x int) int", Line: 1, EndLine: 1}}
		opts := normalizeReadSmartOptions(readSmartOptions{MaxBytes: 8200, HeadLines: 30, TailLines: 15, Symbols: true})

		var b strings.Builder
		b.Grow(16 * 1024)

		if allocs := testing.AllocsPerRun(50, func() {
			b.Reset()
			b.Grow(16 * 1024)
			appendReadSmartBoundedOutlineFromBytes(&b, "huge.log", 1048576, headBytes, headCount, tailBytes, tailCount, 8200, opts)
		}); allocs > 1 {
			t.Fatalf("appendReadSmartBoundedOutlineFromBytes allocated %.1f times, want <= 1", allocs)
		}

		if allocs := testing.AllocsPerRun(50, func() {
			b.Reset()
			b.Grow(16 * 1024)
			appendReadSmartOutlineFromBytes(&b, "big.txt", fullData, lineCount, 8200, opts)
		}); allocs > 1 {
			t.Fatalf("appendReadSmartOutlineFromBytes allocated %.1f times, want <= 1", allocs)
		}

		if allocs := testing.AllocsPerRun(50, func() {
			b.Reset()
			b.Grow(16 * 1024)
			appendReadSmartOutlineWithSymbolsFrom(&b, "big.go", "", fullData, nil, lineCount, syms, true, len(fullData), 8200, opts)
		}); allocs > 1 {
			t.Fatalf("appendReadSmartOutlineWithSymbolsFrom(lines=nil, syms!=nil) allocated %.1f times, want <= 1", allocs)
		}

		noSymOpts := normalizeReadSmartOptions(readSmartOptions{MaxBytes: 8200, HeadLines: 30, TailLines: 15, Symbols: false})
		if allocs := testing.AllocsPerRun(50, func() {
			b.Reset()
			b.Grow(16 * 1024)
			appendReadSmartOutlineWithSymbolsFrom(&b, "big.go", "", fullData, nil, lineCount, nil, true, len(fullData), 8200, noSymOpts)
		}); allocs > 1 {
			t.Fatalf("appendReadSmartOutlineWithSymbolsFrom(lines=nil, syms=nil) allocated %.1f times, want <= 1", allocs)
		}
	})
}
