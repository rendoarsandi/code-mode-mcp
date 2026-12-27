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
		entry, err := sb.readSmartEntry(bigAbs, "oversized.go", normalizeReadSmartOptions(readSmartOptions{Symbols: true}), 4000)
		if err != nil {
			t.Fatalf("readSmartEntry(oversized.go) failed: %v", err)
		}
		if entry.pooledBuf != nil {
			t.Fatalf("oversized file (%d bytes) unexpectedly used pooledBuf", len(entry.Data))
		}
		entry.release()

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
		diskSymPtr := diskEntry.pooledSyms
		diskEntry.release()
		if diskEntry.pooledSyms != nil || diskEntry.Symbols != nil || diskEntry.SymbolsReady || diskEntry.pooledBuf != nil || diskEntry.Data != nil {
			t.Fatalf("release() on disk entry did not clear pooled fields")
		}
		if len(*diskSymPtr) != 0 {
			t.Fatalf("expected putSymbolScratch to reset pooled slice length to 0, got %d", len(*diskSymPtr))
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
		stagedSymPtr := stagedEntry.pooledSyms
		stagedEntry.release()
		if stagedEntry.pooledSyms != nil || stagedEntry.Symbols != nil || stagedEntry.SymbolsReady {
			t.Fatalf("release() on staged entry did not clear pooledSyms/Symbols/SymbolsReady")
		}
		if len(*stagedSymPtr) != 0 {
			t.Fatalf("expected putSymbolScratch to reset staged pooled slice length to 0, got %d", len(*stagedSymPtr))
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
