package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// makeLargeGoRepo creates a synthetic Go repository with numFiles files (~12 KB each).
// On 1,000 files, a full scan reads ~12 MB, so 6 full scans exceed the 64 MiB read quota.
func makeLargeGoRepo(tb testing.TB, numFiles int) string {
	tb.Helper()
	root := tb.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		tb.Fatal(err)
	}
	var pad strings.Builder
	for i := 0; i < 160; i++ {
		fmt.Fprintf(&pad, "\t// padding comment line %03d to simulate realistic source file size in benchmark\n", i)
	}
	padding := pad.String()

	for i := 0; i < numFiles; i++ {
		content := fmt.Sprintf(`package pkg

func HandleRequest_%04d(x int) int {
	// TARGET_TOKEN_%04d and TARGET_TOKEN
	v := HelperWork(x)
%s	return v + %d
}

func HelperWork_%04d(x int) int {
	return x * 2
}

func CommonSymbol(x int) int {
	return x + 1
}
`, i, i, padding, i, i)
		p := filepath.Join(pkgDir, fmt.Sprintf("f%04d.go", i))
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			tb.Fatal(err)
		}
	}
	return root
}

func TestWaveScannerEarlyCapEquivalence(t *testing.T) {
	root := makeLargeGoRepo(t, 80)

	res := runCodeExec(ExecRequest{
		Cwd: root,
		Code: `
			var g = fs.grep("TARGET_TOKEN", "**/*.go", { maxHits: 5 });
			var gf = fs.grepFn("TARGET_TOKEN", "**/*.go", { maxFns: 8 });
			var syms = fs.findSymbol("CommonSymbol", "**/*.go", { maxResults: 10 });
			var callers = fs.callers("HelperWork", "**/*.go", { maxCallers: 12 });

			var gExact = fs.grep("TARGET_TOKEN_0005", "**/*.go", { maxHits: 5 });
			var gfExact = fs.grepFn("TARGET_TOKEN_0005", "**/*.go", { maxFns: 8 });

			({
				gLen: g.length, gTrunc: g.truncated, gFiles: g.map(function(x){ return x.file; }),
				gfLen: gf.length, gfTrunc: gf.truncated, gfFiles: gf.map(function(x){ return x.file; }),
				symLen: syms.length, symTrunc: syms.truncated, symFiles: syms.map(function(x){ return x.file; }),
				calLen: callers.length, calTrunc: callers.truncated, calFiles: callers.map(function(x){ return x.file; }),
				gExactLen: gExact.length, gExactTrunc: gExact.truncated,
				gfExactLen: gfExact.length, gfExactTrunc: gfExact.truncated
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		GLen        int      `json:"gLen"`
		GTrunc      bool     `json:"gTrunc"`
		GFiles      []string `json:"gFiles"`
		GFLen       int      `json:"gfLen"`
		GFTrunc     bool     `json:"gfTrunc"`
		GFFiles     []string `json:"gfFiles"`
		SymLen      int      `json:"symLen"`
		SymTrunc    bool     `json:"symTrunc"`
		SymFiles    []string `json:"symFiles"`
		CalLen      int      `json:"calLen"`
		CalTrunc    bool     `json:"calTrunc"`
		CalFiles    []string `json:"calFiles"`
		GExactLen   int      `json:"gExactLen"`
		GExactTrunc bool     `json:"gExactTrunc"`
		GFExactLen  int      `json:"gfExactLen"`
		GFExactTr   bool     `json:"gfExactTrunc"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	checkPrefix := func(name string, files []string, wantN int, trunc bool) {
		t.Helper()
		if len(files) != wantN {
			t.Fatalf("%s: got %d items, want %d", name, len(files), wantN)
		}
		if !trunc {
			t.Fatalf("%s: expected truncated=true", name)
		}
		for i, f := range files {
			want := fmt.Sprintf("pkg/f%04d.go", i)
			if f != want {
				t.Fatalf("%s[%d]: got %q, want %q (lexical ordering broken)", name, i, f, want)
			}
		}
	}

	checkPrefix("grep", got.GFiles, 5, got.GTrunc)
	checkPrefix("grepFn", got.GFFiles, 8, got.GFTrunc)
	checkPrefix("findSymbol", got.SymFiles, 10, got.SymTrunc)
	checkPrefix("callers", got.CalFiles, 12, got.CalTrunc)

	if got.GExactLen != 1 || got.GExactTrunc {
		t.Fatalf("grep exact: got len=%d trunc=%v, want len=1 trunc=false", got.GExactLen, got.GExactTrunc)
	}
	if got.GFExactLen != 1 || got.GFExactTr {
		t.Fatalf("grepFn exact: got len=%d trunc=%v, want len=1 trunc=false", got.GFExactLen, got.GFExactTr)
	}
}

func TestWaveScannerQuotaSixGrepFnAndRead(t *testing.T) {
	root := makeLargeGoRepo(t, 1000)

	res := runCodeExec(ExecRequest{
		Cwd: root,
		Code: `
			var counts = [];
			for (var i = 0; i < 6; i++) {
				var fns = fs.grepFn("TARGET_TOKEN", "**/*.go");
				if (fns.length !== 8 || !fns.truncated) {
					throw new Error("call " + i + " unexpected result: len=" + fns.length + " trunc=" + fns.truncated);
				}
				counts.push(fns.length);
			}
			var content = fs.read("pkg/f0000.go");
			({ counts: counts, readOk: content.indexOf("HandleRequest_0000") !== -1 });
		`,
	})
	if res.Error != "" {
		t.Fatalf("expected 6 consecutive fs.grepFn + fs.read to stay within 64 MiB quota, got error: %s", res.Error)
	}
	raw, _ := json.Marshal(res.Result)
	if !strings.Contains(string(raw), `"readOk":true`) {
		t.Fatalf("unexpected result: %s", raw)
	}
}

func TestWaveScannerLineAnchors(t *testing.T) {
	root := t.TempDir()
	src := strings.Join([]string{
		"package demo",
		"",
		"func Alpha() {",
		"    var x = 1 // foo",
		"    // func NotStart()",
		"    return x // end",
		"}",
		"",
		"func Beta() {",
		"    return foo",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(root, "demo.go"), []byte(src), 0644); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd: root,
		Code: `
			var startFunc = fs.grep("^func ", "**/*.go");
			var endFoo = fs.grep("foo$", "**/*.go");
			var emptyLines = fs.grep("^$", "**/*.go");
			var startFuncCI = fs.grep(/^FUNC /i, "**/*.go");
			var gfStart = fs.grepFn("^func ", "**/*.go");
			var gfEnd = fs.grepFn("foo$", "**/*.go");
			({
				startFuncLines: startFunc.map(function(h){ return h.line; }),
				endFooLines: endFoo.map(function(h){ return h.line; }),
				emptyCount: emptyLines.length,
				startFuncCILines: startFuncCI.map(function(h){ return h.line; }),
				gfStartSyms: gfStart.map(function(f){ return f.symbol; }),
				gfEndSyms: gfEnd.map(function(f){ return f.symbol; })
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	raw, _ := json.Marshal(res.Result)
	var got struct {
		StartFuncLines   []int    `json:"startFuncLines"`
		EndFooLines      []int    `json:"endFooLines"`
		EmptyCount       int      `json:"emptyCount"`
		StartFuncCILines []int    `json:"startFuncCILines"`
		GFStartSyms      []string `json:"gfStartSyms"`
		GFEndSyms        []string `json:"gfEndSyms"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	assertInts := func(name string, actual, want []int) {
		t.Helper()
		if len(actual) != len(want) {
			t.Fatalf("%s: got %v, want %v", name, actual, want)
		}
		for i := range want {
			if actual[i] != want[i] {
				t.Fatalf("%s[%d]: got %d, want %d (full=%v)", name, i, actual[i], want[i], actual)
			}
		}
	}

	assertInts("startFuncLines", got.StartFuncLines, []int{3, 9})
	assertInts("endFooLines", got.EndFooLines, []int{4, 10})
	// Lines 2, 8, and trailing empty line 12 after final '\n'
	if got.EmptyCount != 3 {
		t.Fatalf("emptyCount: got %d, want 3", got.EmptyCount)
	}
	assertInts("startFuncCILines", got.StartFuncCILines, []int{3, 9})

	if strings.Join(got.GFStartSyms, ",") != "Alpha,Beta" {
		t.Fatalf("gfStartSyms: got %v, want [Alpha Beta]", got.GFStartSyms)
	}
	if strings.Join(got.GFEndSyms, ",") != "Alpha,Beta" {
		t.Fatalf("gfEndSyms: got %v, want [Alpha Beta]", got.GFEndSyms)
	}
}

func TestWaveScannerSkippedLargeFiles(t *testing.T) {
	root := t.TempDir()
	// Create a >2 MiB file that sorts lexically first, followed by normal matching files.
	large := make([]byte, 2*1024*1024+128)
	for i := range large {
		large[i] = 'a'
	}
	if err := os.WriteFile(filepath.Join(root, "00_large.txt"), large, 0644); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 10; i++ {
		name := fmt.Sprintf("%02d_small.txt", i)
		if err := os.WriteFile(filepath.Join(root, name), []byte("NEEDLE_HIT\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	res := runCodeExec(ExecRequest{
		Cwd: root,
		Code: `
			var hits = fs.grep("NEEDLE_HIT", "**/*.txt", { maxHits: 2 });
			({ len: hits.length, truncated: hits.truncated, skippedLargeFiles: hits.skippedLargeFiles });
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	raw, _ := json.Marshal(res.Result)
	var got struct {
		Len               int  `json:"len"`
		Truncated         bool `json:"truncated"`
		SkippedLargeFiles int  `json:"skippedLargeFiles"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Len != 2 || !got.Truncated || got.SkippedLargeFiles != 1 {
		t.Fatalf("unexpected skippedLargeFiles result: %+v", got)
	}
}

func TestWaveScannerCutoffStopsEarly(t *testing.T) {
	root := makeLargeGoRepo(t, 200)
	sb := &sandbox{
		root:   root,
		ctx:    context.Background(),
		staged: make(map[string][]byte),
		ledger: newExecLedger(),
	}
	files, _, err := sb.walkFiles("**/*.go", 2000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 200 {
		t.Fatalf("expected 200 files, got %d", len(files))
	}

	var visited atomic.Int64
	sb.scanFilesParallel(files, 8, func(idx int, rel string, data []byte) int {
		visited.Add(1)
		return 1
	})

	// Initial wave is workers (2..8), second wave is workers*2 (4..16), so total visited
	// for target=9 (maxCount+1) must be far smaller than 200 (at most 24 even on 8 CPUs).
	if got := visited.Load(); got < 9 || got > 24 {
		t.Fatalf("expected wave cutoff between 9 and 24 files, visited %d", got)
	}
	// Verify read bytes ledger only charged for the visited files (~12 KB each, < 1 MiB total).
	if sb.ledger.fileReadBytes <= 0 || sb.ledger.fileReadBytes > 1<<20 {
		t.Fatalf("expected read bytes < 1 MiB for early cutoff, got %d bytes", sb.ledger.fileReadBytes)
	}

	// Verify unlimited scan (maxCount == 0) visits every file.
	var visitedAll atomic.Int64
	sbAll := &sandbox{
		root:   root,
		ctx:    context.Background(),
		staged: make(map[string][]byte),
		ledger: newExecLedger(),
	}
	sbAll.scanFilesParallel(files, 0, func(idx int, rel string, data []byte) int {
		visitedAll.Add(1)
		return 1
	})
	if got := visitedAll.Load(); got != int64(len(files)) {
		t.Fatalf("expected unlimited scan to visit all %d files, visited %d", len(files), got)
	}
}

func TestWaveScannerPerFileEarlyBreak(t *testing.T) {
	root := t.TempDir()
	var b strings.Builder
	b.WriteString("package single\n\nfunc Target() {}\n\n")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&b, "func Caller_%02d() {\n\tTarget()\n}\n\n", i)
	}
	if err := os.WriteFile(filepath.Join(root, "many.go"), []byte(b.String()), 0644); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd: root,
		Code: `
			var callers = fs.callers("Target", "**/*.go", { maxCallers: 3 });
			({
				len: callers.length,
				truncated: callers.truncated,
				names: callers.map(function(c){ return c.caller; })
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	raw, _ := json.Marshal(res.Result)
	var got struct {
		Len       int      `json:"len"`
		Truncated bool     `json:"truncated"`
		Names     []string `json:"names"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Len != 3 || !got.Truncated || strings.Join(got.Names, ",") != "Caller_00,Caller_01,Caller_02" {
		t.Fatalf("unexpected single-file callers result: %+v", got)
	}
}

func benchSearchCode(b *testing.B, root, code string) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := runCodeExec(ExecRequest{Cwd: root, Code: code})
		if res.Error != "" {
			b.Fatalf("benchmark error: %s", res.Error)
		}
	}
}

func BenchmarkScanner_GrepFn_EarlyCap(b *testing.B) {
	root := makeLargeGoRepo(b, 1000)
	benchSearchCode(b, root, `fs.grepFn("TARGET_TOKEN", "**/*.go");`)
}

func BenchmarkScanner_FindSymbol_EarlyCap(b *testing.B) {
	root := makeLargeGoRepo(b, 1000)
	benchSearchCode(b, root, `fs.findSymbol("CommonSymbol", "**/*.go");`)
}

func BenchmarkScanner_Callers_EarlyCap(b *testing.B) {
	root := makeLargeGoRepo(b, 1000)
	benchSearchCode(b, root, `fs.callers("HelperWork", "**/*.go");`)
}

func BenchmarkScanner_Grep_EarlyCap(b *testing.B) {
	root := makeLargeGoRepo(b, 1000)
	benchSearchCode(b, root, `fs.grep("TARGET_TOKEN", "**/*.go");`)
}

func BenchmarkScanner_Grep_ZeroMatch(b *testing.B) {
	root := makeLargeGoRepo(b, 1000)
	benchSearchCode(b, root, `fs.grep("NO_SUCH_TOKEN_XYZ", "**/*.go");`)
}

func BenchmarkScanner_GrepFn_ZeroMatch(b *testing.B) {
	root := makeLargeGoRepo(b, 1000)
	benchSearchCode(b, root, `fs.grepFn("NO_SUCH_TOKEN_XYZ", "**/*.go");`)
}

func BenchmarkScanner_FindSymbol_ZeroMatch(b *testing.B) {
	root := makeLargeGoRepo(b, 1000)
	benchSearchCode(b, root, `fs.findSymbol("NoSuchSymbolXYZ", "**/*.go");`)
}
