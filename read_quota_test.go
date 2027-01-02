package main

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

	// Nil ledger still enforces per-call maxReadBytesPerExec cap.
	var nilLedger *execLedger
	if got := nilLedger.remainingReadBytes(); got != maxReadBytesPerExec {
		t.Fatalf("nil remainingReadBytes = %d, want %d", got, maxReadBytesPerExec)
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
	mustWriteFile(t, smallPath, "hello world")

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
	mustMkfifoOrSkip(t, fifoPath, 0600)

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

	// Non-regular FIFO with no writer must be rejected immediately without blocking or charging quota.
	_, err := sb.readFileBytes(fifoPath)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file error on FIFO, got: %v", err)
	}
	if rem := sb.ledger.remainingReadBytes(); rem != 4096 {
		t.Fatalf("expected remaining budget 4096 after rejected FIFO, got %d", rem)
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

	// All full-read code_read file helpers must reject 80 MiB files with a quota error.
	// Note: fs.readSmart uses bounded head and tail reads on oversized files (both code and
	// non-code) so safe outlines succeed within quota, while full-read paths (fs.symbols,
	// fs.read, etc.) still enforce the 64 MiB quota.
	bigGoPath := filepath.Join(dir, "big.go")
	createSparseFile(t, bigGoPath, 80<<20)

	helpers := []string{
		`fs.read("big.bin")`,
		`fs.readLines("big.bin", 1, 10)`,
		`fs.json("big.bin")`,
		`fs.symbols("big.go")`,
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

	// Bounded head/tail readSmart on an 80 MiB non-code file succeeds safely with low allocation.
	runtime.ReadMemStats(&before)
	rSmart := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readSmart("big.bin")`,
	})
	runtime.ReadMemStats(&after)
	if rSmart.Error != "" {
		t.Fatalf("fs.readSmart(\"big.bin\") unexpected error: %s", rSmart.Error)
	}
	smartOut, _ := rSmart.Result.(string)
	if !strings.Contains(smartOut, "=== big.bin (83886080 bytes) [outline") {
		t.Fatalf("expected bounded outline header with exact byte size for big.bin, got:\n%s", smartOut)
	}
	if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 16<<20 {
		t.Fatalf("expected low allocation delta (<16MiB) for bounded readSmart on 80MiB file, got %d bytes", allocDelta)
	}

	// Bounded head/tail readSmart on an 80 MiB code file also succeeds safely with low allocation.
	runtime.ReadMemStats(&before)
	rSmartGo := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readSmart("big.go")`,
	})
	runtime.ReadMemStats(&after)
	if rSmartGo.Error != "" {
		t.Fatalf("fs.readSmart(\"big.go\") unexpected error: %s", rSmartGo.Error)
	}
	smartGoOut, _ := rSmartGo.Result.(string)
	if !strings.Contains(smartGoOut, "=== big.go (83886080 bytes) [outline") {
		t.Fatalf("expected bounded outline header with exact byte size for big.go, got:\n%s", smartGoOut)
	}
	if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 16<<20 {
		t.Fatalf("expected low allocation delta (<16MiB) for bounded readSmart on 80MiB code file, got %d bytes", allocDelta)
	}
}

func TestReadSmartBoundedQuotaAndFIFO(t *testing.T) {
	dir := t.TempDir()
	bigLog := filepath.Join(dir, "server.log")
	createSparseFile(t, bigLog, 2<<20)

	newSB := func(remainingBudget int64) *sandbox {
		sb := &sandbox{
			root:            dir,
			realRoot:        dir,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
		if remainingBudget < maxReadBytesPerExec {
			if err := sb.ledger.recordReadBytes(maxReadBytesPerExec - remainingBudget); err != nil {
				t.Fatal(err)
			}
		}
		return sb
	}

	// Remaining budget smaller than head window must reject before reading.
	sbHead := newSB(1024)
	if _, err := sbHead.readSmartFiles([]string{"server.log"}, readSmartOptions{MaxBytes: 8200, Symbols: true}); err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota error with 1024B remaining before head read, got: %v", err)
	}
	if got := sbHead.ledger.remainingReadBytes(); got != 1024 {
		t.Fatalf("expected pre-check rejection to preserve 1024B remaining, got %d", got)
	}

	// Remaining budget enough for head window (8200B) but smaller than tail window must reject before tail read.
	sbTail := newSB(9000)
	if _, err := sbTail.readSmartFiles([]string{"server.log"}, readSmartOptions{MaxBytes: 8200, Symbols: true}); err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota error with 9000B remaining before tail read, got: %v", err)
	}
	if got := sbTail.ledger.remainingReadBytes(); got != 800 {
		t.Fatalf("expected 800B remaining after 8200B head read and pre-check tail rejection, got %d", got)
	}

	// Non-regular FIFO must be rejected immediately without blocking or charging quota.
	t.Run("fifo_rejected_without_charging_quota", func(t *testing.T) {
		fifoPath := filepath.Join(dir, "stream.fifo")
		mustMkfifoOrSkip(t, fifoPath, 0600)
		sbFIFO := newSB(4096)
		if _, err := sbFIFO.readSmartFiles([]string{"stream.fifo"}, readSmartOptions{MaxBytes: 8200, Symbols: true}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error on FIFO, got: %v", err)
		}
		if got := sbFIFO.ledger.remainingReadBytes(); got != 4096 {
			t.Fatalf("expected remaining budget 4096 after rejected FIFO, got %d", got)
		}
	})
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
	mustWriteFile(t, target, "before\n")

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
	mustWriteBytes(t, target, payload)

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

func TestZipCentralDirQuotaAccounting(t *testing.T) {
	ws := t.TempDir()
	// Create a valid archive with ~120 KiB central directory and a readable entry.
	zipPath := filepath.Join(ws, "quota_cd.zip")
	makeCommentedZip(t, zipPath, 10, 12*1024)

	// Normal small archive for verifying regular reads succeed alongside quota enforcement.
	smallZip := filepath.Join(ws, "small.zip")
	writeTestZip(t, smallZip, []zipTestEntry{
		{name: "hello.txt", data: []byte("hello zip\n")},
	})

	// Measure exact central directory size of quota_cd.zip.
	f, err := os.Open(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	cdOffset, cdSize, _, _, ok, err := findZipEOCD(f, info.Size(), nil)
	_ = f.Close()
	if err != nil || !ok || cdSize <= 100*1024 {
		t.Fatalf("expected valid EOCD with cdSize > 100 KiB, got ok=%v cdSize=%d err=%v", ok, cdSize, err)
	}
	tailLen := info.Size() - cdOffset

	// 1. Pre-check rejection when remaining budget < cdSize must fail before CD allocation and charge only the 1024B EOCD probe.
	sbLow := &sandbox{
		root:            ws,
		realRoot:        ws,
		readOnly:        true,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	defer sbLow.closeZipCache()
	if err := sbLow.ledger.recordReadBytes(maxReadBytesPerExec - 2048); err != nil {
		t.Fatal(err)
	}

	if _, err := sbLow.getZipArchive(zipPath); err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota error with 2048B remaining for %dB CD, got: %v", cdSize, err)
	}
	if rem := sbLow.ledger.remainingReadBytes(); rem != 1024 {
		t.Fatalf("expected pre-check rejection to charge 1024B EOCD probe and leave 1024B remaining, got %d", rem)
	}

	// Small archive with EOCD + CD + fingerprint < 1024B should still succeed and charge its bytes.
	if _, err := sbLow.getZipArchive(smallZip); err != nil {
		t.Fatalf("expected small archive to open within 1024B budget, got: %v", err)
	}
	if rem := sbLow.ledger.remainingReadBytes(); rem >= 1024 {
		t.Fatalf("expected small archive cache miss to charge CD bytes, remaining=%d", rem)
	}

	// 2. Single-pass cache miss charges tailLen + EOCD probe (1x central directory); subsequent read-only cache hit in same sandbox does not double-charge.
	sbHit := &sandbox{
		root:            ws,
		realRoot:        ws,
		readOnly:        true,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	defer sbHit.closeZipCache()

	if _, err := sbHit.getZipArchive(zipPath); err != nil {
		t.Fatalf("first getZipArchive failed: %v", err)
	}
	wantMinMiss := tailLen
	wantMaxMiss := tailLen + maxZipInitOverheadBytes
	chargedAfterMiss := maxReadBytesPerExec - sbHit.ledger.remainingReadBytes()
	if chargedAfterMiss < wantMinMiss || chargedAfterMiss > wantMaxMiss {
		t.Fatalf("expected single-pass cache miss to charge tail+probe bytes in [%d, %d], got %d", wantMinMiss, wantMaxMiss, chargedAfterMiss)
	}
	if _, err := sbHit.getZipArchive(zipPath); err != nil {
		t.Fatalf("second getZipArchive failed: %v", err)
	}
	chargedAfterHit := maxReadBytesPerExec - sbHit.ledger.remainingReadBytes()
	if chargedAfterHit != chargedAfterMiss {
		t.Fatalf("expected read-only cache hit not to double-charge CD/verify bytes, got %d want %d", chargedAfterHit, chargedAfterMiss)
	}

	// 2b. Forged EOCD claiming cdSize=46 for a ~120 KiB CD must charge actual bytes read and enforce remaining quota.
	forgedPath := filepath.Join(ws, "forged_quota_cd.zip")
	rawQuotaZip, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	forgedEOCDOff := len(rawQuotaZip) - 22
	binary.LittleEndian.PutUint32(rawQuotaZip[forgedEOCDOff+12:forgedEOCDOff+16], 46)
	mustWriteBytes(t, forgedPath, rawQuotaZip)

	sbForgedOK := &sandbox{
		root:            ws,
		realRoot:        ws,
		readOnly:        true,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	defer sbForgedOK.closeZipCache()
	if _, err := sbForgedOK.getZipArchive(forgedPath); err != nil {
		t.Fatalf("expected under-limit forged EOCD archive to open, got: %v", err)
	}
	forgedCharged := maxReadBytesPerExec - sbForgedOK.ledger.remainingReadBytes()
	if forgedCharged < tailLen {
		t.Fatalf("expected forged EOCD archive to charge actual tail bytes >= %d (not forged 46), got %d", tailLen, forgedCharged)
	}

	sbForgedLow := &sandbox{
		root:            ws,
		realRoot:        ws,
		readOnly:        true,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	defer sbForgedLow.closeZipCache()
	if err := sbForgedLow.ledger.recordReadBytes(maxReadBytesPerExec - 16*1024); err != nil {
		t.Fatal(err)
	}
	if _, err := sbForgedLow.getZipArchive(forgedPath); err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected forged EOCD archive to fail quota check during init with 16 KiB remaining, got: %v", err)
	}

	// 3. End-to-end zip.list, zip.read, and zip.grep enforce cumulative execLedger quota across cache misses.
	// Create a ~1 MiB file to consume most of the 64 MiB read budget via repeated fs.read, leaving < 100 KiB.
	filler := filepath.Join(ws, "filler.bin")
	mustWriteBytes(t, filler, make([]byte, 1<<20))
	for _, tc := range []struct {
		name string
		call string
	}{
		{"zip.list", `zip.list("quota_cd.zip")`},
		{"zip.read", `zip.read("quota_cd.zip", "e_00000.txt")`},
		{"zip.grep", `zip.grep("quota_cd.zip", "hello")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:      ws,
				ReadOnly: true,
				Code: `
					for (let i = 0; i < 64; i++) { fs.read("filler.bin"); }
					` + tc.call + `;
				`,
			})
			if res.Error == "" || !strings.Contains(res.Error, "file read byte quota exceeded") {
				t.Fatalf("%s: expected file read byte quota exceeded after exhausting budget, got err=%q result=%v", tc.name, res.Error, res.Result)
			}
		})
	}

	// Normal small archive operations succeed cleanly.
	resOK := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `({
			list: zip.list("small.zip").length,
			read: zip.read("small.zip", "hello.txt"),
			grep: zip.grep("small.zip", "hello").length,
		})`,
	})
	if resOK.Error != "" {
		t.Fatalf("normal small zip operations failed: %s", resOK.Error)
	}
	m := resOK.Result.(map[string]any)
	if m["read"] != "hello zip\n" {
		t.Fatalf("unexpected small zip read: %q", m["read"])
	}
}

func TestZipCacheVerifyDiskQuotaAccounting(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "verify_quota.zip")
	makeCommentedZip(t, zipPath, 10, 12*1024)

	f, err := os.Open(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	cdOffset, cdSize, _, _, ok, err := findZipEOCD(f, info.Size(), nil)
	_ = f.Close()
	if err != nil || !ok || cdSize <= 100*1024 {
		t.Fatalf("expected valid EOCD with cdSize > 100 KiB, got ok=%v cdSize=%d err=%v", ok, cdSize, err)
	}
	tailLen := info.Size() - cdOffset

	t.Run("write_mode_verify_hit_charges_and_enforces_quota", func(t *testing.T) {
		sb := &sandbox{
			root:            ws,
			realRoot:        ws,
			readOnly:        false,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
		defer sb.closeZipCache()

		// Cache miss: single-pass tail read + EOCD probe.
		za1, err := sb.getZipArchive(zipPath)
		if err != nil {
			t.Fatalf("cache miss getZipArchive failed: %v", err)
		}
		if !za1.cdVerifiable {
			t.Fatalf("expected cdVerifiable=true on full-budget cache miss")
		}
		gotMiss := maxReadBytesPerExec - sb.ledger.remainingReadBytes()
		if gotMiss < tailLen || gotMiss > tailLen+maxZipInitOverheadBytes {
			t.Fatalf("cache miss charged %d bytes, want in [%d, %d]", gotMiss, tailLen, tailLen+maxZipInitOverheadBytes)
		}

		// Clean write-mode cache hit: metadata-only verification reuses entry and charges 0 bytes.
		zaClean, err := sb.getZipArchive(zipPath)
		if err != nil {
			t.Fatalf("clean write-mode cache hit getZipArchive failed: %v", err)
		}
		if zaClean != za1 {
			t.Fatalf("expected clean write-mode cache hit to reuse cached entry")
		}
		if gotClean := maxReadBytesPerExec - sb.ledger.remainingReadBytes(); gotClean != gotMiss {
			t.Fatalf("clean write-mode cache hit total charged %d bytes, want %d (0 extra)", gotClean, gotMiss)
		}

		// After shell execution, write-mode cache hit runs full CRC32 verification and charges tailLen.
		sb.shellExecuted = true
		za2, err := sb.getZipArchive(zipPath)
		if err != nil {
			t.Fatalf("shell-executed write-mode cache hit getZipArchive failed: %v", err)
		}
		if za2 != za1 {
			t.Fatalf("expected shell-executed write-mode verify hit to reuse cached entry")
		}
		gotHit := maxReadBytesPerExec - sb.ledger.remainingReadBytes()
		if gotHit != gotMiss+tailLen {
			t.Fatalf("shell-executed write-mode cache hit total charged %d bytes, want %d", gotHit, gotMiss+tailLen)
		}

		// Drain remaining budget to less than tailLen: pre-check must reject without reading or evicting entry.
		remTarget := tailLen - 1
		if err := sb.ledger.recordReadBytes(sb.ledger.remainingReadBytes() - remTarget); err != nil {
			t.Fatal(err)
		}
		if _, err := sb.getZipArchive(zipPath); !errors.Is(err, errReadQuotaExceeded) {
			t.Fatalf("expected errReadQuotaExceeded on low-budget full-verify hit, got: %v", err)
		}
		if rem := sb.ledger.remainingReadBytes(); rem != remTarget {
			t.Fatalf("expected pre-check rejection to preserve %d remaining bytes, got %d", remTarget, rem)
		}
		if len(sb.zipCache.entries) != 1 || sb.zipCache.entries[0] != za1 {
			t.Fatalf("expected cached entry to remain intact after quota error")
		}
		if _, err := za1.file.Stat(); err != nil {
			t.Fatalf("expected cached file handle to remain open after quota error, got %v", err)
		}

		// With a fresh ledger, the preserved cached entry is still reusable on full verification.
		sb.ledger = newExecLedger()
		za3, err := sb.getZipArchive(zipPath)
		if err != nil {
			t.Fatalf("getZipArchive with fresh ledger failed: %v", err)
		}
		if za3 != za1 {
			t.Fatalf("expected preserved cached entry to be reused on fresh ledger")
		}
		if charged := maxReadBytesPerExec - sb.ledger.remainingReadBytes(); charged != tailLen {
			t.Fatalf("expected fresh-ledger full-verify hit to charge tailLen=%d, got %d", tailLen, charged)
		}
	})

	t.Run("low_budget_cache_miss_skips_fingerprint_and_falls_back", func(t *testing.T) {
		// Insert a 32 KiB gap between the central directory and EOCD (EOCD remains at EOF-22):
		// findZipEOCD finds EOCD in the 1 KiB fast tail, unbuffered zip.NewReader reads ~cdSize+baseOffset probe,
		// while tailLen = info.Size() - cdOffset = cdSize + 32 KiB + 22 exceeds the tight budget.
		rawBase, err := os.ReadFile(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		eocdPos := len(rawBase) - 22
		gap := make([]byte, 32*1024)
		gapped := make([]byte, 0, len(rawBase)+len(gap))
		gapped = append(gapped, rawBase[:eocdPos]...)
		gapped = append(gapped, gap...)
		gapped = append(gapped, rawBase[eocdPos:]...)
		gappedPath := filepath.Join(ws, "verify_quota_gapped.zip")
		mustWriteBytes(t, gappedPath, gapped)

		tf, err := os.Open(gappedPath)
		if err != nil {
			t.Fatal(err)
		}
		tInfo, err := tf.Stat()
		if err != nil {
			_ = tf.Close()
			t.Fatal(err)
		}
		tCDOff, tCDSize, _, _, tOK, err := findZipEOCD(tf, tInfo.Size(), nil)
		_ = tf.Close()
		if err != nil || !tOK {
			t.Fatalf("findZipEOCD on gapped archive failed: ok=%v err=%v", tOK, err)
		}
		tTailLen := tInfo.Size() - tCDOff

		sb := &sandbox{
			root:            ws,
			realRoot:        ws,
			readOnly:        false,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
		defer sb.closeZipCache()

		// Leave enough budget for EOCD probe (1 KiB) + unbuffered init (~tCDSize + baseOffset probe),
		// but less than EOCD probe + tTailLen so openZipReaderWith falls back to unbuffered init.
		const slack = int64(24 * 1024)
		if err := sb.ledger.recordReadBytes(maxReadBytesPerExec - (tCDSize + slack)); err != nil {
			t.Fatal(err)
		}

		za1, err := sb.getZipArchive(gappedPath)
		if err != nil {
			t.Fatalf("low-budget cache miss should still open archive, got: %v", err)
		}
		if za1.cdVerifiable {
			t.Fatalf("expected cdVerifiable=false when remaining budget < tailLen")
		}
		if rem := sb.ledger.remainingReadBytes(); rem <= 0 || rem >= tTailLen {
			t.Fatalf("expected remaining budget in (0, tailLen=%d) without tail buffer charge, got %d", tTailLen, rem)
		}
		f1 := za1.file

		// Subsequent getZipArchive with fresh ledger sees !zipVerified (since cdVerifiable=false),
		// runs full verification, evicts za1, and reopens with single-pass tail buffer.
		sb.ledger = newExecLedger()
		za2, err := sb.getZipArchive(gappedPath)
		if err != nil {
			t.Fatalf("fallback reopen failed: %v", err)
		}
		if za2 == za1 {
			t.Fatalf("expected cdVerifiable=false entry to fall back to openZipReaderWith")
		}
		if !za2.cdVerifiable {
			t.Fatalf("expected reopened entry with full budget to have cdVerifiable=true")
		}
		if _, err := f1.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("expected evicted entry file handle to be closed, got %v", err)
		}
		if charged := maxReadBytesPerExec - sb.ledger.remainingReadBytes(); charged < tTailLen || charged > tTailLen+maxZipInitOverheadBytes {
			t.Fatalf("expected fallback reopen to charge tailLen+probe in [%d, %d], got %d", tTailLen, tTailLen+maxZipInitOverheadBytes, charged)
		}
	})

	t.Run("write_mode_code_exec_enforces_cumulative_verify_quota", func(t *testing.T) {
		// In a clean code_exec turn (no shell execution), repeated zip.list calls use metadata-only
		// verification on warm hits and do not charge extra read quota.
		filler := filepath.Join(ws, "filler_verify.bin")
		mustWriteBytes(t, filler, make([]byte, 1<<20))
		resClean := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: false,
			Code: `
				for (let i = 0; i < 63; i++) { fs.read("filler_verify.bin"); }
				let count = 0;
				for (let i = 0; i < 20; i++) { count = zip.list("verify_quota.zip").length; }
				count;
			`,
		})
		if resClean.Error != "" {
			t.Fatalf("expected clean write-mode repeated zip.list to succeed without CRC32 re-reads, got err=%q", resClean.Error)
		}

		// After shell execution, each write-mode zip.list runs full CRC32 verification (~120 KiB tail);
		// after consuming ~63 MiB via filler reads, repeated zip.list calls must hit the 64 MiB read quota.
		allowShell := true
		resDirty := runCodeExec(ExecRequest{
			Cwd:        ws,
			ReadOnly:   false,
			AllowShell: &allowShell,
			Code: `
				for (let i = 0; i < 63; i++) { fs.read("filler_verify.bin"); }
				sh.run("true");
				for (let i = 0; i < 20; i++) { zip.list("verify_quota.zip"); }
			`,
		})
		if resDirty.Error == "" || !strings.Contains(resDirty.Error, "file read byte quota exceeded") {
			t.Fatalf("expected shell-executed write-mode repeated zip.list to hit file read byte quota exceeded, got err=%q result=%v", resDirty.Error, resDirty.Result)
		}
	})
}

func TestZipFailedNonZipProbeQuotaEnforcement(t *testing.T) {
	ws := t.TempDir()
	nonZipPath := filepath.Join(ws, "nonzip.bin")
	nonZipData := make([]byte, 66*1024)
	for i := range nonZipData {
		nonZipData[i] = 'X'
	}
	mustWriteBytes(t, nonZipPath, nonZipData)

	for _, tc := range []struct {
		name string
		call string
	}{
		{"zip.list", `zip.list("nonzip.bin")`},
		{"zip.read", `zip.read("nonzip.bin", "a.txt")`},
		{"zip.grep", `zip.grep("nonzip.bin", "needle")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:      ws,
				ReadOnly: true,
				Code: `
					let hitAt = -1;
					let hitErr = "";
					for (let i = 0; i < 2000; i++) {
						try {
							` + tc.call + `;
						} catch (e) {
							const msg = String(e);
							if (msg.includes("file read byte quota exceeded")) {
								hitAt = i;
								hitErr = msg;
								break;
							}
						}
					}
					({ hitAt, hitErr });
				`,
			})
			if res.Error != "" {
				t.Fatalf("%s: unexpected top-level error: %s", tc.name, res.Error)
			}
			m := res.Result.(map[string]any)
			hitAt, ok := m["hitAt"].(int64)
			if !ok {
				if f, fok := m["hitAt"].(float64); fok {
					hitAt = int64(f)
					ok = true
				}
			}
			// Each failed probe reads 1024 + 65557 = 66581 bytes, so 64 MiB allows ~1007 full probes.
			if !ok || hitAt <= 0 || hitAt > 1024 {
				t.Fatalf("%s: expected quota error within 1024 iterations, got hitAt=%v err=%v", tc.name, m["hitAt"], m["hitErr"])
			}
		})
	}
}
