package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func createSparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		t.Fatalf("truncate %s to %d: %v", path, size, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
}

func TestExecLedgerReadBudget(t *testing.T) {
	l := newExecLedger()
	if got := l.remainingReadBytes(); got != maxReadBytesPerExec {
		t.Fatalf("initial remainingReadBytes = %d, want %d", got, maxReadBytesPerExec)
	}
	if err := l.checkReadBudget(maxReadBytesPerExec); err != nil {
		t.Fatalf("checkReadBudget(exact) failed: %v", err)
	}
	if err := l.checkReadBudget(maxReadBytesPerExec + 1); err == nil {
		t.Fatalf("checkReadBudget(exact+1) expected error, got nil")
	}
	// checkReadBudget must not consume quota.
	if got := l.remainingReadBytes(); got != maxReadBytesPerExec {
		t.Fatalf("remainingReadBytes mutated by checkReadBudget: got %d", got)
	}

	if err := l.recordReadBytes(10 << 20); err != nil {
		t.Fatalf("recordReadBytes(10MiB) failed: %v", err)
	}
	if got, want := l.remainingReadBytes(), int64(maxReadBytesPerExec-(10<<20)); got != want {
		t.Fatalf("remainingReadBytes = %d, want %d", got, want)
	}

	// Overflowing recordReadBytes must charge actual bytes read and leave 0 remaining.
	if err := l.recordReadBytes(maxReadBytesPerExec); err == nil {
		t.Fatalf("expected quota error on overflow")
	}
	if got := l.remainingReadBytes(); got != 0 {
		t.Fatalf("remainingReadBytes after overflow = %d, want 0", got)
	}
	if err := l.checkReadBudget(1); err == nil {
		t.Fatalf("checkReadBudget(1) after exhaustion expected error")
	}

	// Nil ledger still enforces per-call maxReadBytesPerExec cap.
	var nilLedger *execLedger
	if got := nilLedger.remainingReadBytes(); got != maxReadBytesPerExec {
		t.Fatalf("nil remainingReadBytes = %d, want %d", got, maxReadBytesPerExec)
	}
	if err := nilLedger.checkReadBudget(maxReadBytesPerExec + 1); err == nil {
		t.Fatalf("nil checkReadBudget(max+1) expected error")
	}
	if err := nilLedger.recordReadBytes(maxReadBytesPerExec + 1); err == nil {
		t.Fatalf("nil recordReadBytes(max+1) expected error")
	}
}

func TestReadFileBytesRejectsOversizedBeforeAllocation(t *testing.T) {
	dir := t.TempDir()
	bigPath := filepath.Join(dir, "big.bin")
	createSparseFile(t, bigPath, 80<<20)

	smallPath := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(smallPath, []byte("hello world"), 0644); err != nil {
		t.Fatal(err)
	}

	sb := &sandbox{
		root:            dir,
		realRoot:        dir,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := sb.readFileBytes(bigPath)
	runtime.ReadMemStats(&after)

	if err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota error for 80MiB file, got: %v", err)
	}
	allocDelta := after.TotalAlloc - before.TotalAlloc
	if allocDelta > 1<<20 {
		t.Fatalf("expected pre-allocation rejection (<1MiB alloc), got %d bytes allocated", allocDelta)
	}
	if sb.ledger.remainingReadBytes() != maxReadBytesPerExec {
		t.Fatalf("pre-check rejection should not consume budget, remaining=%d", sb.ledger.remainingReadBytes())
	}

	// Small file should still be readable afterward.
	got, err := sb.readFileBytes(smallPath)
	if err != nil {
		t.Fatalf("small file read failed: %v", err)
	}
	if string(got) != "hello world" {
		t.Fatalf("unexpected content: %q", string(got))
	}

	// Cumulative budget pre-check: leave 1024 bytes remaining, reject 2048-byte file before reading.
	if err := sb.ledger.recordReadBytes(sb.ledger.remainingReadBytes() - 1024); err != nil {
		t.Fatal(err)
	}
	medPath := filepath.Join(dir, "med.bin")
	createSparseFile(t, medPath, 2048)
	if _, err := sb.readFileBytes(medPath); err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota error for 2048B file with 1024B remaining, got: %v", err)
	}
}

func TestReadFileBytesBoundedOnNonRegularFIFO(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "stream.fifo")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Skipf("mkfifo not supported: %v", err)
	}

	sb := &sandbox{
		root:            dir,
		realRoot:        dir,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	// Leave exactly 4096 bytes of read budget.
	if err := sb.ledger.recordReadBytes(maxReadBytesPerExec - 4096); err != nil {
		t.Fatal(err)
	}

	doneWriter := make(chan struct{})
	go func() {
		defer close(doneWriter)
		wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		defer wf.Close()
		chunk := make([]byte, 8192)
		for range 8 {
			if _, err := wf.Write(chunk); err != nil {
				return
			}
		}
	}()

	_, err := sb.readFileBytes(fifoPath)
	<-doneWriter
	if err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota error on overflowing FIFO, got: %v", err)
	}
	// Bytes actually read (4097) must have been charged, exhausting remaining budget.
	if rem := sb.ledger.remainingReadBytes(); rem != 0 {
		t.Fatalf("expected remaining budget 0 after FIFO overflow, got %d", rem)
	}

	// Subsequent small read must be rejected immediately.
	smallPath := filepath.Join(dir, "tiny.txt")
	if err := os.WriteFile(smallPath, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.readFileBytes(smallPath); err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota error after budget exhaustion, got: %v", err)
	}
}

func TestCodeReadOversizedAndTryCatchLoop(t *testing.T) {
	dir := t.TempDir()
	bigPath := filepath.Join(dir, "big.bin")
	createSparseFile(t, bigPath, 80<<20)

	// Repeated caught fs.read calls in a try/catch loop must reject before allocation.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `let caught = 0; for (let i = 0; i < 3; i++) { try { fs.read("big.bin"); } catch (e) { caught++; } } print("caught=" + caught);`,
	})
	runtime.ReadMemStats(&after)

	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if strings.TrimSpace(res.Stdout) != "caught=3" {
		t.Fatalf("expected stdout 'caught=3', got %q", res.Stdout)
	}
	allocDelta := after.TotalAlloc - before.TotalAlloc
	if allocDelta > 16<<20 {
		t.Fatalf("expected low allocation delta (<16MiB) for 3x caught 80MiB reads, got %d bytes", allocDelta)
	}

	// All code_read file helpers must reject the 80 MiB file with a quota error.
	helpers := []string{
		`fs.read("big.bin")`,
		`fs.readLines("big.bin", 1, 10)`,
		`fs.json("big.bin")`,
		`fs.readSmart("big.bin")`,
		`fs.symbols("big.bin")`,
		`fs.readFn("big.bin", "foo")`,
		`fs.readFnAt("big.bin", 1)`,
	}
	for _, expr := range helpers {
		r := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: true,
			Code:     expr,
		})
		if !strings.Contains(r.Error, "file read byte quota exceeded") {
			t.Fatalf("%s: expected quota error, got error=%q stdout=%q", expr, r.Error, r.Stdout)
		}
	}
}

func TestCodeExecWriteOversizedFileQuota(t *testing.T) {
	dir := t.TempDir()
	bigPath := filepath.Join(dir, "big.bin")
	const bigSize = 80 << 20
	createSparseFile(t, bigPath, bigSize)

	noShell := false
	for _, dryRun := range []bool{true, false} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		res := runCodeExec(ExecRequest{
			Cwd:        dir,
			AllowShell: &noShell,
			DryRun:     dryRun,
			DiffMode:   "none",
			Code:       `const r = fs.write("big.bin", "small"); print(JSON.stringify(r));`,
		})
		runtime.ReadMemStats(&after)

		if !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("dryRun=%v: expected quota error, got error=%q stdout=%q", dryRun, res.Error, res.Stdout)
		}
		allocDelta := after.TotalAlloc - before.TotalAlloc
		if allocDelta > 16<<20 {
			t.Fatalf("dryRun=%v: expected low allocation delta (<16MiB), got %d bytes", dryRun, allocDelta)
		}
		info, err := os.Stat(bigPath)
		if err != nil {
			t.Fatalf("stat big.bin: %v", err)
		}
		if info.Size() != bigSize {
			t.Fatalf("dryRun=%v: big.bin was modified, size=%d want=%d", dryRun, info.Size(), bigSize)
		}
	}
}

func TestComputeNetDiffsBoundedRead(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "tracked.txt")
	if err := os.WriteFile(target, []byte("before\n"), 0644); err != nil {
		t.Fatal(err)
	}

	sb := &sandbox{
		root:            dir,
		realRoot:        dir,
		diffMode:        "compact",
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	if err := sb.stageWrite(target, "tracked.txt", []byte("after\n")); err != nil {
		t.Fatalf("stageWrite failed: %v", err)
	}

	// Simulate a shell command growing the committed file on disk past 64 MiB before computeNetDiffs runs.
	createSparseFile(t, target, 80<<20)
	sb.invalidateCommittedData()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	edited, diffs := sb.computeNetDiffs(true)
	runtime.ReadMemStats(&after)

	allocDelta := after.TotalAlloc - before.TotalAlloc
	if allocDelta > 1<<20 {
		t.Fatalf("computeNetDiffs allocated too much memory (%d bytes) for oversized file", allocDelta)
	}
	if len(edited) != 1 || edited[0] != "tracked.txt" {
		t.Fatalf("expected tracked.txt in edited, got %v", edited)
	}
	if len(diffs) != 1 || !strings.Contains(diffs[0], "diff skipped") || !strings.Contains(diffs[0], "file read byte quota exceeded") {
		t.Fatalf("expected diff skipped quota note, got %v", diffs)
	}
}

func TestStageWriteWithOriginalDoesNotDoubleChargeQuota(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "mid.txt")
	payload := []byte(strings.Repeat("a", 1024))
	if err := os.WriteFile(target, payload, 0644); err != nil {
		t.Fatal(err)
	}

	sb := &sandbox{
		root:            dir,
		realRoot:        dir,
		dryRun:          true,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	// Leave 1500 bytes remaining: enough for one 1024-byte read, not two.
	if err := sb.ledger.recordReadBytes(maxReadBytesPerExec - 1500); err != nil {
		t.Fatal(err)
	}

	data, err := sb.readFileBytes(target)
	if err != nil {
		t.Fatalf("readFileBytes failed: %v", err)
	}
	if err := sb.stageWriteWithOriginal(target, "mid.txt", []byte("updated"), data, true); err != nil {
		t.Fatalf("stageWriteWithOriginal should not double-charge quota, got: %v", err)
	}
	if got := string(sb.originals[target].data); got != string(payload) {
		t.Fatalf("recorded original mismatch")
	}
}
