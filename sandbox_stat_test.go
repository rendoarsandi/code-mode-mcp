package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/dop251/goja"
)

func TestExecLedgerStatScanBudget(t *testing.T) {
	l := newExecLedger()
	if got := l.remainingStatScanBytes(); got != maxStatScanBytesPerExec {
		t.Fatalf("initial remainingStatScanBytes = %d, want %d", got, maxStatScanBytesPerExec)
	}

	if err := l.recordStatScanBytes(10 << 20); err != nil {
		t.Fatalf("recordStatScanBytes(10MiB) failed: %v", err)
	}
	if got, want := l.remainingStatScanBytes(), int64(maxStatScanBytesPerExec-(10<<20)); got != want {
		t.Fatalf("remainingStatScanBytes = %d, want %d", got, want)
	}
	if got := l.remainingReadBytes(); got != maxReadBytesPerExec {
		t.Fatalf("recordStatScanBytes must not affect remainingReadBytes: got %d, want %d", got, maxReadBytesPerExec)
	}

	if err := l.recordStatScanBytes(maxStatScanBytesPerExec); !errors.Is(err, errStatScanQuotaExceeded) {
		t.Fatalf("expected errStatScanQuotaExceeded on overflow, got: %v", err)
	}
	if got := l.remainingStatScanBytes(); got != 0 {
		t.Fatalf("remainingStatScanBytes after overflow = %d, want 0", got)
	}
	if got := l.remainingReadBytes(); got != maxReadBytesPerExec {
		t.Fatalf("overflowing stat scan must not affect remainingReadBytes: got %d, want %d", got, maxReadBytesPerExec)
	}

	var nilLedger *execLedger
	if got := nilLedger.remainingStatScanBytes(); got != maxStatScanBytesPerExec {
		t.Fatalf("nil remainingStatScanBytes = %d, want %d", got, maxStatScanBytesPerExec)
	}
	if err := nilLedger.recordStatScanBytes(maxStatScanBytesPerExec + 1); !errors.Is(err, errStatScanQuotaExceeded) {
		t.Fatalf("nil recordStatScanBytes(max+1) expected errStatScanQuotaExceeded, got: %v", err)
	}
}

func TestFSStatLineCountSemantics(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	mustWrite("empty.txt", nil)
	mustWrite("single_no_nl.txt", []byte("hello"))
	mustWrite("multi_no_nl.txt", []byte("a\nb\nc"))
	mustWrite("multi_trailing_nl.txt", []byte("a\nb\nc\n"))
	mustWrite("crlf.txt", []byte("a\r\nb\r\n"))

	// Multi-chunk text file (> 64 KiB, spans multiple 32 KiB chunks).
	multiChunkLine := []byte("0123456789abcdef0123456789abcdef\n") // 33 bytes, 1 newline
	const multiChunkLines = 3000                                   // ~99 KiB
	mustWrite("multichunk.txt", bytes.Repeat(multiChunkLine, multiChunkLines))

	// Exactly 2 MiB text file (65536 lines of 32 bytes each = 2,097,152 bytes).
	exactLine := []byte("0123456789abcdef0123456789abcde\n") // 32 bytes
	const exact2MiBNewlines = (2 * 1024 * 1024) / 32
	mustWrite("exact_2mib.txt", bytes.Repeat(exactLine, exact2MiBNewlines))

	// Slightly over 2 MiB -> lines must be omitted.
	over2MiB := append(bytes.Repeat(exactLine, exact2MiBNewlines), 'x')
	mustWrite("over_2mib.txt", over2MiB)

	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "multi_trailing_nl.txt"), filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}

	for _, readOnly := range []bool{true, false} {
		name := "code_exec"
		if readOnly {
			name = "code_read"
		}
		t.Run(name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:      dir,
				ReadOnly: readOnly,
				Code: `
					function check(p) {
						var s = fs.stat(p);
						return {
							exists: s.exists,
							isDir: !!s.isDir,
							size: s.size || 0,
							hasLines: Object.prototype.hasOwnProperty.call(s, "lines"),
							lines: s.lines || 0
						};
					}
					({
						empty: check("empty.txt"),
						singleNoNL: check("single_no_nl.txt"),
						multiNoNL: check("multi_no_nl.txt"),
						multiTrailingNL: check("multi_trailing_nl.txt"),
						crlf: check("crlf.txt"),
						multichunk: check("multichunk.txt"),
						exact2MiB: check("exact_2mib.txt"),
						over2MiB: check("over_2mib.txt"),
						subdir: check("subdir"),
						missing: check("does_not_exist.txt"),
						link: check("link.txt")
					});
				`,
			})
			if res.Error != "" {
				t.Fatalf("unexpected error: %s", res.Error)
			}

			raw, err := json.Marshal(res.Result)
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}
			type statRes struct {
				Exists   bool  `json:"exists"`
				IsDir    bool  `json:"isDir"`
				Size     int64 `json:"size"`
				HasLines bool  `json:"hasLines"`
				Lines    int   `json:"lines"`
			}
			var got map[string]statRes
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal result: %v", err)
			}

			wantLines := map[string]int{
				"empty":           1,
				"singleNoNL":      1,
				"multiNoNL":       3,
				"multiTrailingNL": 4,
				"crlf":            3,
				"multichunk":      multiChunkLines + 1,
				"exact2MiB":       exact2MiBNewlines + 1,
				"link":            4,
			}
			for k, want := range wantLines {
				s := got[k]
				if !s.Exists || s.IsDir || !s.HasLines || s.Lines != want {
					t.Errorf("%s: got %+v, want exists=true hasLines=true lines=%d", k, s, want)
				}
			}

			if s := got["over2MiB"]; !s.Exists || s.HasLines {
				t.Errorf("over2MiB: expected exists=true hasLines=false, got %+v", s)
			}
			if s := got["subdir"]; !s.Exists || !s.IsDir || s.HasLines {
				t.Errorf("subdir: expected exists=true isDir=true hasLines=false, got %+v", s)
			}
			if s := got["missing"]; s.Exists || s.HasLines {
				t.Errorf("missing: expected exists=false hasLines=false, got %+v", s)
			}
		})
	}

	// Staged file in code_exec computes lines from memory without disk I/O.
	t.Run("staged_file", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: false,
			DryRun:   true,
			Code: `
				fs.write("staged.txt", "line1\nline2\nline3");
				fs.stat("staged.txt");
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		raw, _ := json.Marshal(res.Result)
		var got struct {
			Exists bool  `json:"exists"`
			Size   int64 `json:"size"`
			Lines  int   `json:"lines"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal staged stat: %v", err)
		}
		if !got.Exists || got.Size != 17 || got.Lines != 3 {
			t.Fatalf("staged stat: got %+v, want exists=true size=17 lines=3", got)
		}
	})
}

func TestFSStatBinarySniffing(t *testing.T) {
	dir := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	const fileSize = 512 * 1024
	for _, offset := range []int{0, 4096, scanStreamSniffBytes - 1} {
		t.Run(fmt.Sprintf("nul_at_%d", offset), func(t *testing.T) {
			data := bytes.Repeat([]byte("a"), fileSize)
			data[offset] = 0x00
			p := filepath.Join(dir, fmt.Sprintf("bin_%d.dat", offset))
			if err := os.WriteFile(p, data, 0644); err != nil {
				t.Fatal(err)
			}
			realPath := filepath.Join(realRoot, fmt.Sprintf("bin_%d.dat", offset))

			sb := &sandbox{
				root:            dir,
				realRoot:        realRoot,
				ctx:             context.Background(),
				originals:       make(map[string]origFileSnap),
				absByRel:        make(map[string]string),
				committedOnDisk: make(map[string]bool),
				staged:          make(map[string][]byte),
				ledger:          newExecLedger(),
			}

			lines, ok := sb.countFileLinesForStat(realPath, maxStatLineCountBytes)
			if ok || lines != 0 {
				t.Fatalf("expected binary file (NUL at %d) to omit lines, got lines=%d ok=%v", offset, lines, ok)
			}
			scanned := maxStatScanBytesPerExec - sb.ledger.remainingStatScanBytes()
			if scanned <= 0 || scanned > scanStreamSniffBytes {
				t.Fatalf("expected binary sniff to stop within %d bytes, scanned %d bytes", scanStreamSniffBytes, scanned)
			}
			if rem := sb.ledger.remainingReadBytes(); rem != maxReadBytesPerExec {
				t.Fatalf("expected 0 bytes charged to read quota, remainingReadBytes=%d", rem)
			}
		})
	}
}

type cancelAfterNReadsReader struct {
	chunk      []byte
	reads      int
	cancelAt   int
	cancelFunc context.CancelFunc
}

func (r *cancelAfterNReadsReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == r.cancelAt {
		r.cancelFunc()
	}
	n := copy(p, r.chunk)
	return n, nil
}

func TestFSStatContextCancellation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(p, []byte("hello\nworld\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Already-canceled context aborts before reading.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	sb := &sandbox{
		root:     dir,
		realRoot: dir,
		ctx:      canceledCtx,
		ledger:   newExecLedger(),
	}
	if lines, ok := sb.countFileLinesForStat(p, maxStatLineCountBytes); ok || lines != 0 {
		t.Fatalf("expected canceled context to omit lines, got lines=%d ok=%v", lines, ok)
	}
	if scanned := maxStatScanBytesPerExec - sb.ledger.remainingStatScanBytes(); scanned != 0 {
		t.Fatalf("expected 0 bytes scanned on already-canceled ctx, got %d", scanned)
	}

	// Mid-stream cancellation aborts promptly on the next iteration.
	midCtx, midCancel := context.WithCancel(context.Background())
	defer midCancel()
	sb2 := &sandbox{
		root:     dir,
		realRoot: dir,
		ctx:      midCtx,
		ledger:   newExecLedger(),
	}
	reader := &cancelAfterNReadsReader{
		chunk:      bytes.Repeat([]byte("line\n"), 1024),
		cancelAt:   2,
		cancelFunc: midCancel,
	}
	if lines, ok := sb2.countReaderLinesForStat(reader, maxStatLineCountBytes); ok || lines != 0 {
		t.Fatalf("expected mid-stream cancellation to omit lines, got lines=%d ok=%v", lines, ok)
	}
	if reader.reads != 2 {
		t.Fatalf("expected reader to stop immediately after cancellation at read 2, got %d reads", reader.reads)
	}
}

func TestFSStatQuotaIsolation40x1800KiB(t *testing.T) {
	dir := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Create 40 text files of 1,800 KiB each (72,000 KiB total > 64 MiB read quota).
	line := []byte("0123456789abcdef0123456789abcde\n") // 32 bytes
	const fileBytes = 1800 * 1024
	content := bytes.Repeat(line, fileBytes/len(line))
	wantLines := (fileBytes / len(line)) + 1

	const numFiles = 40
	for i := range numFiles {
		name := fmt.Sprintf("f_%02d.txt", i)
		if err := os.WriteFile(filepath.Join(dir, name), content, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "after.txt"), []byte("still readable\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Direct sandbox + Goja binding check to inspect execLedger.remainingReadBytes().
	vm := goja.New()
	sb := &sandbox{
		root:            dir,
		realRoot:        realRoot,
		ctx:             context.Background(),
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	bindHostAPIs(vm, func() *sandbox { return sb }, true, false)

	fsObj := vm.Get("fs").ToObject(vm)
	statFn, ok := goja.AssertFunction(fsObj.Get("stat"))
	if !ok {
		t.Fatal("fs.stat is not a function")
	}
	readFn, ok := goja.AssertFunction(fsObj.Get("read"))
	if !ok {
		t.Fatal("fs.read is not a function")
	}

	withLines := 0
	omittedLines := 0
	for i := range numFiles {
		name := fmt.Sprintf("f_%02d.txt", i)
		val, err := statFn(fsObj, vm.ToValue(name))
		if err != nil {
			t.Fatalf("fs.stat(%s) failed: %v", name, err)
		}
		obj := val.ToObject(vm)
		if !obj.Get("exists").ToBoolean() {
			t.Fatalf("fs.stat(%s): expected exists=true", name)
		}
		if lv := obj.Get("lines"); lv != nil && !goja.IsUndefined(lv) {
			if got := int(lv.ToInteger()); got != wantLines {
				t.Fatalf("fs.stat(%s): lines=%d, want %d", name, got, wantLines)
			}
			withLines++
		} else {
			omittedLines++
		}
	}

	if withLines == 0 {
		t.Fatal("expected at least some files to report lines before hitting stat scan cap")
	}
	if omittedLines == 0 {
		t.Fatal("expected stat scan cap to omit lines once 64 MiB stat budget is exhausted")
	}
	if rem := sb.ledger.remainingReadBytes(); rem != maxReadBytesPerExec {
		t.Fatalf("remainingReadBytes after 40x1800KiB fs.stat = %d, want %d (full 64 MiB)", rem, maxReadBytesPerExec)
	}

	// Subsequent fs.read must succeed without errReadQuotaExceeded.
	readVal, err := readFn(fsObj, vm.ToValue("after.txt"))
	if err != nil {
		t.Fatalf("fs.read(after.txt) after 40x1800KiB fs.stat failed: %v", err)
	}
	if readVal.String() != "still readable\n" {
		t.Fatalf("unexpected fs.read content: %q", readVal.String())
	}
}

func TestFSStatConcurrentGrowthPastLimit(t *testing.T) {
	// Verify countReaderLinesForStat omits lines if the stream exceeds maxBytes
	// even if initial stat size was within bounds.
	sb := &sandbox{
		ctx:    context.Background(),
		ledger: newExecLedger(),
	}
	data := bytes.Repeat([]byte("a\n"), 100) // 200 bytes
	if lines, ok := sb.countReaderLinesForStat(io.NopCloser(bytes.NewReader(data)), 100); ok || lines != 0 {
		t.Fatalf("expected stream exceeding maxBytes to omit lines, got lines=%d ok=%v", lines, ok)
	}
}

func BenchmarkFSStatLineCount(b *testing.B) {
	dir := b.TempDir()
	realRoot, err := filepath.EvalSymlinks(dir)
	if err != nil {
		b.Fatal(err)
	}

	// 50-file mixed dataset (~34 MiB total, all <= 2 MiB):
	// 25 text files (512 KiB each = 12.5 MiB) and 25 binary files (880 KiB each = 21.5 MiB).
	textLine := []byte("func example(x int) int { return x*2 + 1 } // sample source line for stat bench\n")
	textChunk := bytes.Repeat(textLine, (512*1024)/len(textLine))

	binChunk := bytes.Repeat([]byte("BINHEADER"), (880*1024)/len("BINHEADER"))
	binChunk[128] = 0x00 // NUL byte within the first 8 KiB sniff window

	absFiles := make([]string, 0, 50)
	for i := range 25 {
		p := filepath.Join(dir, fmt.Sprintf("text_%02d.go", i))
		if err := os.WriteFile(p, textChunk, 0644); err != nil {
			b.Fatal(err)
		}
		absFiles = append(absFiles, filepath.Join(realRoot, fmt.Sprintf("text_%02d.go", i)))
	}
	for i := range 25 {
		p := filepath.Join(dir, fmt.Sprintf("blob_%02d.bin", i))
		if err := os.WriteFile(p, binChunk, 0644); err != nil {
			b.Fatal(err)
		}
		absFiles = append(absFiles, filepath.Join(realRoot, fmt.Sprintf("blob_%02d.bin", i)))
	}

	newBenchSB := func() *sandbox {
		return &sandbox{
			root:            dir,
			realRoot:        realRoot,
			ctx:             context.Background(),
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
	}

	b.Run("FullRead", func(b *testing.B) {
		sb := newBenchSB()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			sb.ledger = newExecLedger()
			total := 0
			for _, abs := range absFiles {
				if data, err := sb.readFileBytes(abs); err == nil {
					total += bytes.Count(data, statNewlineByte) + 1
				}
			}
			if total == 0 {
				b.Fatal("unexpected zero line count")
			}
		}
	})

	b.Run("Streaming", func(b *testing.B) {
		sb := newBenchSB()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			sb.ledger = newExecLedger()
			total := 0
			for _, abs := range absFiles {
				if lines, ok := sb.countFileLinesForStat(abs, maxStatLineCountBytes); ok {
					total += lines
				}
			}
			if total == 0 {
				b.Fatal("unexpected zero line count")
			}
		}
	})
}
