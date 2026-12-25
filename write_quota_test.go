package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dop251/goja"
)

func TestExecLedgerWriteBudget(t *testing.T) {
	l := newExecLedger()
	if got := l.remainingWriteBytes(); got != maxWriteBytesPerExec {
		t.Fatalf("initial remainingWriteBytes = %d, want %d", got, maxWriteBytesPerExec)
	}

	if err := l.recordWriteBytes(10 << 20); err != nil {
		t.Fatalf("recordWriteBytes(10MiB) failed: %v", err)
	}
	if got, want := l.remainingWriteBytes(), int64(maxWriteBytesPerExec-(10<<20)); got != want {
		t.Fatalf("remainingWriteBytes = %d, want %d", got, want)
	}
	// Write charges must not affect read or stat-scan budgets.
	if got := l.remainingReadBytes(); got != maxReadBytesPerExec {
		t.Fatalf("recordWriteBytes mutated remainingReadBytes: got %d, want %d", got, maxReadBytesPerExec)
	}
	if got := l.remainingStatScanBytes(); got != maxStatScanBytesPerExec {
		t.Fatalf("recordWriteBytes mutated remainingStatScanBytes: got %d, want %d", got, maxStatScanBytesPerExec)
	}

	// Read charges must not affect write budget.
	if err := l.recordReadBytes(maxReadBytesPerExec); err != nil {
		t.Fatalf("recordReadBytes(max) failed: %v", err)
	}
	if got, want := l.remainingWriteBytes(), int64(maxWriteBytesPerExec-(10<<20)); got != want {
		t.Fatalf("recordReadBytes mutated remainingWriteBytes: got %d, want %d", got, want)
	}

	// Overflowing recordWriteBytes returns errWriteQuotaExceeded and leaves 0 remaining.
	if err := l.recordWriteBytes(maxWriteBytesPerExec); !errors.Is(err, errWriteQuotaExceeded) {
		t.Fatalf("expected errWriteQuotaExceeded on overflow, got: %v", err)
	}
	if got := l.remainingWriteBytes(); got != 0 {
		t.Fatalf("remainingWriteBytes after overflow = %d, want 0", got)
	}

	// Nil ledger still enforces per-call maxWriteBytesPerExec cap.
	var nilLedger *execLedger
	if got := nilLedger.remainingWriteBytes(); got != maxWriteBytesPerExec {
		t.Fatalf("nil remainingWriteBytes = %d, want %d", got, maxWriteBytesPerExec)
	}
	if err := nilLedger.recordWriteBytes(maxWriteBytesPerExec); err != nil {
		t.Fatalf("nil recordWriteBytes(max) failed: %v", err)
	}
	if err := nilLedger.recordWriteBytes(maxWriteBytesPerExec + 1); !errors.Is(err, errWriteQuotaExceeded) {
		t.Fatalf("nil recordWriteBytes(max+1) expected errWriteQuotaExceeded, got: %v", err)
	}
}

func TestApplySpanReplacementsBytesCapAndOverflow(t *testing.T) {
	// 1 MiB input with 10,000 matches expanding to ~10 GiB must fail before allocation (<1 MiB heap delta).
	const numMatches = 10000
	data := bytes.Repeat([]byte("X"+strings.Repeat("a", 104)), numMatches) // ~1.05 MiB
	spans := findLiteralMatchesBytes(data, []byte("X"), false)
	if len(spans) != numMatches {
		t.Fatalf("expected %d matches, got %d", numMatches, len(spans))
	}
	replacement := bytes.Repeat([]byte("B"), 1<<20) // 1 MiB per replacement -> ~10 GiB output

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out, err := applySpanReplacementsBytes(data, spans, replacement, maxWriteBytesPerExec)
	runtime.ReadMemStats(&after)

	if !errors.Is(err, errWriteQuotaExceeded) {
		t.Fatalf("expected errWriteQuotaExceeded, got out=%d err=%v", len(out), err)
	}
	if out != nil {
		t.Fatalf("expected nil output on quota rejection, got len=%d", len(out))
	}
	if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 1<<20 {
		t.Fatalf("expected pre-allocation rejection (<1MiB alloc), got %d bytes allocated", allocDelta)
	}

	// Exceeding maxBytes even by 1 byte must be rejected before allocation.
	smallData := []byte("hello world")
	smallSpans := [][2]int{{0, 5}}
	if _, err := applySpanReplacementsBytes(smallData, smallSpans, []byte("123456"), int64(len(smallData))); !errors.Is(err, errWriteQuotaExceeded) {
		t.Fatalf("expected errWriteQuotaExceeded for 12B output with 11B budget, got: %v", err)
	}

	// Shrinking edit whose initial len(data) > maxBytes but final outLen <= maxBytes must succeed.
	bigInput := bytes.Repeat([]byte("a"), 100)
	shrinkSpans := make([][2]int, 60)
	for i := range shrinkSpans {
		shrinkSpans[i] = [2]int{i, i + 1}
	}
	shrunk, err := applySpanReplacementsBytes(bigInput, shrinkSpans, nil, 50)
	if err != nil {
		t.Fatalf("expected shrinking edit to succeed within 50B budget, got: %v", err)
	}
	if len(shrunk) != 40 {
		t.Fatalf("expected shrunk len=40, got %d", len(shrunk))
	}

	// applyFSEditSpecBounded must return a hard failure (soft=false, err=errWriteQuotaExceeded) even when opts.soft=true.
	spec := fsEditSpec{
		target:      "X",
		replacement: string(replacement),
		opts:        fsEditOpts{replaceAll: true, soft: true},
	}
	_, _, applied, fail := applyFSEditSpecBounded(data, "amp.txt", 0, spec, false, "fs.replaceAll", maxWriteBytesPerExec)
	if applied || fail == nil {
		t.Fatalf("expected failure from applyFSEditSpecBounded, got applied=%v fail=%v", applied, fail)
	}
	if fail.soft {
		t.Fatalf("expected hard failure (soft=false) on write quota exceeded, got soft=true")
	}
	if !errors.Is(fail.err, errWriteQuotaExceeded) {
		t.Fatalf("expected fail.err to wrap errWriteQuotaExceeded, got: %v", fail.err)
	}
}

func TestFSReplaceAllAmplificationRejectedBeforeAllocation(t *testing.T) {
	dir := t.TempDir()
	// 64 KiB file with 2,048 matches of "X"; replacing each with 256 KiB expands to 512 MiB.
	const numMatches = 2048
	origContent := strings.Repeat("X"+strings.Repeat("a", 31), numMatches)
	targetPath := filepath.Join(dir, "amp.txt")
	mustWriteFile(t, targetPath, origContent)

	sb := &sandbox{
		ctx:             context.Background(),
		root:            dir,
		realRoot:        dir,
		atomic:          true,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		netDiffCache:    make(map[string]cachedNetDiff),
		ledger:          newExecLedger(),
	}
	vm := goja.New()
	if err := vm.Set("rep", strings.Repeat("Z", 256<<10)); err != nil {
		t.Fatal(err)
	}
	fsObj := vm.NewObject()
	_ = fsObj.Set("replaceAll", func(call goja.FunctionCall) goja.Value {
		return fsReplaceAll(vm, sb, call)
	})
	_ = vm.Set("fs", fsObj)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := vm.RunString(`fs.replaceAll("amp.txt", "X", rep, { soft: true })`)
	runtime.ReadMemStats(&after)

	if err == nil || !strings.Contains(err.Error(), errWriteQuotaExceeded.Error()) {
		t.Fatalf("expected write quota error even with soft:true, got: %v", err)
	}
	if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 1<<20 {
		t.Fatalf("expected pre-allocation rejection (<1MiB alloc), got %d bytes allocated", allocDelta)
	}
	if got := sb.ledger.remainingWriteBytes(); got != maxWriteBytesPerExec {
		t.Fatalf("pre-check rejection consumed write budget: remaining=%d, want %d", got, maxWriteBytesPerExec)
	}
	if len(sb.staged) != 0 || len(sb.originals) != 0 {
		t.Fatalf("pre-check rejection mutated sandbox maps: staged=%d originals=%d", len(sb.staged), len(sb.originals))
	}
	diskBytes, rerr := os.ReadFile(targetPath)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(diskBytes) != origContent {
		t.Fatalf("disk file was modified after rejected replaceAll")
	}
}

func TestWriteQuotaCumulativeEnforcement(t *testing.T) {
	t.Run("repeated fs.write", func(t *testing.T) {
		dir := t.TempDir()
		noShell := false
		// 4 writes of 15 MiB = 60 MiB (fits within 64 MiB), 5th write of 8 MiB exceeds 64 MiB and fails without
		// consuming the remaining 4 MiB, so a subsequent 1 MiB write still succeeds.
		res := runCodeExec(ExecRequest{
			Cwd:        dir,
			AllowShell: &noShell,
			DiffMode:   "none",
			Code: `
				const chunk15 = "a".repeat(15 * 1024 * 1024);
				const chunk8 = "b".repeat(8 * 1024 * 1024);
				const chunk1 = "c".repeat(1 * 1024 * 1024);
				for (let i = 0; i < 4; i++) {
					fs.write("f" + i + ".txt", chunk15);
				}
				let errMsg = "";
				try {
					fs.write("overflow.txt", chunk8);
				} catch (e) {
					errMsg = String(e);
				}
				fs.write("ok_after.txt", chunk1);
				JSON.stringify({ errMsg });
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		got, _ := res.Result.(string)
		if !strings.Contains(got, errWriteQuotaExceeded.Error()) {
			t.Fatalf("expected write quota error in caught exception, got: %s", got)
		}
		if _, err := os.Stat(filepath.Join(dir, "overflow.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("overflow.txt should not exist on disk, stat err=%v", err)
		}
		if info, err := os.Stat(filepath.Join(dir, "ok_after.txt")); err != nil || info.Size() != 1<<20 {
			t.Fatalf("ok_after.txt should be 1MiB after pre-check rejection preserved remaining budget, err=%v info=%v", err, info)
		}
	})

	t.Run("fs.editLines pre-check and soft hard error", func(t *testing.T) {
		dir := t.TempDir()
		targetPath := filepath.Join(dir, "lines.txt")
		mustWriteFile(t, targetPath, "line1\nline2\nline3\n")

		sb := &sandbox{
			ctx:             context.Background(),
			root:            dir,
			realRoot:        dir,
			atomic:          true,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
			ledger:          newExecLedger(),
		}
		// Leave only 1024 bytes of write budget.
		if err := sb.ledger.recordWriteBytes(maxWriteBytesPerExec - 1024); err != nil {
			t.Fatal(err)
		}

		vm := goja.New()
		if err := vm.Set("bigLine", strings.Repeat("L", 4096)); err != nil {
			t.Fatal(err)
		}
		fsObj := vm.NewObject()
		_ = fsObj.Set("editLines", func(call goja.FunctionCall) goja.Value {
			return fsEditLines(vm, sb, call)
		})
		_ = vm.Set("fs", fsObj)

		_, err := vm.RunString(`fs.editLines("lines.txt", 2, 2, bigLine, { soft: true })`)
		if err == nil || !strings.Contains(err.Error(), errWriteQuotaExceeded.Error()) {
			t.Fatalf("expected hard write quota error on fs.editLines with soft:true, got: %v", err)
		}
		if got := sb.ledger.remainingWriteBytes(); got != 1024 {
			t.Fatalf("expected remainingWriteBytes=1024 preserved, got %d", got)
		}
		if len(sb.staged) != 0 || len(sb.originals) != 0 {
			t.Fatalf("expected staged/originals untouched, got staged=%d originals=%d", len(sb.staged), len(sb.originals))
		}
		diskBytes, rerr := os.ReadFile(targetPath)
		if rerr != nil || string(diskBytes) != "line1\nline2\nline3\n" {
			t.Fatalf("expected disk file unchanged, got %q err=%v", string(diskBytes), rerr)
		}
	})

	t.Run("fs.edit soft hard error", func(t *testing.T) {
		dir := t.TempDir()
		targetPath := filepath.Join(dir, "edit.txt")
		mustWriteFile(t, targetPath, "hello TARGET world\n")

		sb := &sandbox{
			ctx:             context.Background(),
			root:            dir,
			realRoot:        dir,
			atomic:          true,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
			ledger:          newExecLedger(),
		}
		if err := sb.ledger.recordWriteBytes(maxWriteBytesPerExec - 100); err != nil {
			t.Fatal(err)
		}

		vm := goja.New()
		if err := vm.Set("bigRep", strings.Repeat("R", 500)); err != nil {
			t.Fatal(err)
		}
		fsObj := vm.NewObject()
		_ = fsObj.Set("edit", func(call goja.FunctionCall) goja.Value {
			return fsEdit(vm, sb, call)
		})
		_ = vm.Set("fs", fsObj)

		_, err := vm.RunString(`fs.edit("edit.txt", "TARGET", bigRep, { soft: true })`)
		if err == nil || !strings.Contains(err.Error(), errWriteQuotaExceeded.Error()) {
			t.Fatalf("expected hard write quota error on fs.edit with soft:true, got: %v", err)
		}
		if got := sb.ledger.remainingWriteBytes(); got != 100 {
			t.Fatalf("expected remainingWriteBytes=100 preserved, got %d", got)
		}
		if len(sb.staged) != 0 || len(sb.originals) != 0 {
			t.Fatalf("expected staged/originals untouched, got staged=%d originals=%d", len(sb.staged), len(sb.originals))
		}
	})

	t.Run("req.Files cumulative write quota", func(t *testing.T) {
		dir := t.TempDir()
		noShell := false
		chunk := strings.Repeat("x", 16<<20) // 16 MiB
		res := runCodeExec(ExecRequest{
			Cwd:        dir,
			AllowShell: &noShell,
			DiffMode:   "none",
			Files: map[string]string{
				"a.txt": chunk,
				"b.txt": chunk,
				"c.txt": chunk,
				"d.txt": chunk,
				"e.txt": "overflow",
			},
			Code: `true`,
		})
		if !strings.Contains(res.Error, errWriteQuotaExceeded.Error()) {
			t.Fatalf("expected write quota error for req.Files > 64MiB, got: %q", res.Error)
		}
		// Atomic mode (default): none of the files should be committed to disk.
		for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"} {
			if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s not written on atomic failure, stat err=%v", name, err)
			}
		}
	})

	t.Run("multi-file fs.replaceAll cumulative write quota", func(t *testing.T) {
		dir := t.TempDir()
		files := []string{"m1.txt", "m2.txt", "m3.txt", "m4.txt", "m5.txt"}
		for _, name := range files {
			mustWriteFile(t, filepath.Join(dir, name), strings.Repeat("X\n", 16))
		}

		sb := &sandbox{
			ctx:             context.Background(),
			root:            dir,
			realRoot:        dir,
			atomic:          true,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
			ledger:          newExecLedger(),
		}
		vm := goja.New()
		// Each file has 16 occurrences of "X"; 1 MiB replacement => 16 MiB per file; 5 files => 80 MiB > 64 MiB.
		if err := vm.Set("rep", strings.Repeat("M", 1<<20)); err != nil {
			t.Fatal(err)
		}
		fsObj := vm.NewObject()
		_ = fsObj.Set("replaceAll", func(call goja.FunctionCall) goja.Value {
			return fsReplaceAll(vm, sb, call)
		})
		_ = vm.Set("fs", fsObj)

		_, err := vm.RunString(`fs.replaceAll(["m1.txt","m2.txt","m3.txt","m4.txt","m5.txt"], "X", rep, { soft: true })`)
		if err == nil || !strings.Contains(err.Error(), errWriteQuotaExceeded.Error()) {
			t.Fatalf("expected write quota error for multi-file fs.replaceAll > 64MiB, got: %v", err)
		}
		// Rejected in Phase 1 before Phase 2 staging: 0 files staged, full budget preserved.
		if len(sb.staged) != 0 || len(sb.originals) != 0 {
			t.Fatalf("expected 0 staged/originals after Phase 1 rejection, got staged=%d originals=%d", len(sb.staged), len(sb.originals))
		}
		if got := sb.ledger.remainingWriteBytes(); got != maxWriteBytesPerExec {
			t.Fatalf("expected full write budget preserved after Phase 1 rejection, got %d", got)
		}
	})
}

func TestWriteQuotaNilLedgerAndRollbackCompatibility(t *testing.T) {
	t.Run("stageWriteResolved nil ledger and pre-check state preservation", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.txt")
		mustWriteFile(t, target, "original")

		// Nil ledger enforces per-call maxWriteBytesPerExec cap.
		sbNil := &sandbox{
			root:            dir,
			realRoot:        dir,
			allowShell:      true,
			atomic:          true,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
			ledger:          nil,
		}
		oversized := make([]byte, maxWriteBytesPerExec+1)
		if err := sbNil.stageWriteResolved(target, "target.txt", oversized, nil, false); !errors.Is(err, errWriteQuotaExceeded) {
			t.Fatalf("nil-ledger stageWriteResolved(max+1) expected errWriteQuotaExceeded, got: %v", err)
		}
		if len(sbNil.staged) != 0 || len(sbNil.originals) != 0 {
			t.Fatalf("nil-ledger pre-check rejection mutated maps: staged=%d originals=%d", len(sbNil.staged), len(sbNil.originals))
		}

		// Non-nil ledger with 1024B remaining rejects 2048B write without touching disk, staged, originals, or budget.
		sb := &sandbox{
			root:            dir,
			realRoot:        dir,
			allowShell:      true,
			atomic:          false,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
			ledger:          newExecLedger(),
		}
		if err := sb.ledger.recordWriteBytes(maxWriteBytesPerExec - 1024); err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(target, "target.txt", make([]byte, 2048), nil, false); !errors.Is(err, errWriteQuotaExceeded) {
			t.Fatalf("expected errWriteQuotaExceeded for 2048B with 1024B remaining, got: %v", err)
		}
		if got := sb.ledger.remainingWriteBytes(); got != 1024 {
			t.Fatalf("expected remainingWriteBytes=1024, got %d", got)
		}
		if len(sb.staged) != 0 || len(sb.originals) != 0 || len(sb.committedOnDisk) != 0 {
			t.Fatalf("pre-check rejection mutated state: staged=%d originals=%d committed=%d", len(sb.staged), len(sb.originals), len(sb.committedOnDisk))
		}
		diskBytes, err := os.ReadFile(target)
		if err != nil || string(diskBytes) != "original" {
			t.Fatalf("disk file changed after rejected write: %q err=%v", string(diskBytes), err)
		}
	})

	t.Run("revertAll succeeds at zero write budget", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "revert.txt")
		mustWriteFile(t, target, "before")

		sb := &sandbox{
			root:            dir,
			realRoot:        dir,
			allowShell:      true,
			atomic:          false,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
			ledger:          newExecLedger(),
		}
		if err := sb.stageWriteResolved(target, "revert.txt", []byte("after"), nil, false); err != nil {
			t.Fatalf("stageWriteResolved failed: %v", err)
		}
		// Exhaust remaining write budget completely.
		if err := sb.ledger.recordWriteBytes(sb.ledger.remainingWriteBytes()); err != nil {
			t.Fatal(err)
		}
		if sb.ledger.remainingWriteBytes() != 0 {
			t.Fatalf("expected 0 remaining write bytes, got %d", sb.ledger.remainingWriteBytes())
		}

		reverted, err := sb.revertAll()
		if err != nil {
			t.Fatalf("revertAll failed with 0 write budget: %v", err)
		}
		if reverted != 1 {
			t.Fatalf("expected reverted=1, got %d", reverted)
		}
		diskBytes, rerr := os.ReadFile(target)
		if rerr != nil || string(diskBytes) != "before" {
			t.Fatalf("expected disk restored to 'before', got %q err=%v", string(diskBytes), rerr)
		}
	})

	t.Run("rollbackCommitBatch succeeds at zero write budget", func(t *testing.T) {
		dir := t.TempDir()
		fileA := filepath.Join(dir, "a.txt")
		fileB := filepath.Join(dir, "b.txt")
		mustWriteFile(t, fileA, "orig-a")
		mustWriteFile(t, fileB, "orig-b")

		sb := &sandbox{
			root:            dir,
			realRoot:        dir,
			allowShell:      true,
			atomic:          true,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
			ledger:          newExecLedger(),
		}
		if err := sb.stageWriteResolved(fileA, "a.txt", []byte("new-a"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(fileB, "b.txt", []byte("new-b"), nil, false); err != nil {
			t.Fatal(err)
		}
		// Exhaust remaining write budget completely before commit.
		if err := sb.ledger.recordWriteBytes(sb.ledger.remainingWriteBytes()); err != nil {
			t.Fatal(err)
		}
		// Inject a failure on fileB to trigger rollbackCommitBatch for fileA.
		sb.writeResolvedHook = func(resolvedAbs string, data []byte, next func() error) error {
			if resolvedAbs == fileB && string(data) == "new-b" {
				return errors.New("injected disk error")
			}
			return next()
		}
		err := sb.commitStaged()
		if err == nil || isCommitRollbackFailed(err) {
			t.Fatalf("expected commit error with clean rollback at 0 write budget, got: %v", err)
		}
		gotA, _ := os.ReadFile(fileA)
		gotB, _ := os.ReadFile(fileB)
		if string(gotA) != "orig-a" || string(gotB) != "orig-b" {
			t.Fatalf("expected rollback to restore orig-a/orig-b, got %q / %q", string(gotA), string(gotB))
		}
	})
}
