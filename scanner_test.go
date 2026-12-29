package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// makeLargeGoRepo creates a synthetic Go repository with numFiles files (~12 KB each).
// On 1,000 files, a full scan reads ~12 MB, so 6 full scans exceed the 64 MiB read quota.
func makeLargeGoRepo(tb testing.TB, numFiles int) string {
	tb.Helper()
	root := tb.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	mustMkdirAll(tb, pkgDir)
	var pad strings.Builder
	for i := range 160 {
		fmt.Fprintf(&pad, "\t// padding comment line %03d to simulate realistic source file size in benchmark\n", i)
	}
	padding := pad.String()

	for i := range numFiles {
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
		mustWriteFile(tb, p, content)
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
	mustWriteFile(t, filepath.Join(root, "demo.go"), src)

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
	mustWriteBytes(t, filepath.Join(root, "00_large.txt"), large)
	for i := 1; i <= 10; i++ {
		name := fmt.Sprintf("%02d_small.txt", i)
		mustWriteFile(t, filepath.Join(root, name), "NEEDLE_HIT\n")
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
	for i := range 40 {
		fmt.Fprintf(&b, "func Caller_%02d() {\n\tTarget()\n}\n\n", i)
	}
	mustWriteFile(t, filepath.Join(root, "many.go"), b.String())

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

func BenchmarkScanner_Grep_EarlyCap10(b *testing.B) {
	root := makeLargeGoRepo(b, 1000)
	benchSearchCode(b, root, `fs.grep("TARGET_TOKEN", "**/*.go", { maxHits: 10 });`)
}

func BenchmarkScanner_GrepMany_EarlyCap(b *testing.B) {
	root := makeLargeGoRepo(b, 1000)
	benchSearchCode(b, root, `fs.grepMany(["TARGET_TOKEN", "HelperWork"], "**/*.go", { maxHits: 10 });`)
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

func makeMultiHitGoRepo(tb testing.TB, numFiles, hitsPerFn int) string {
	tb.Helper()
	root := tb.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	mustMkdirAll(tb, pkgDir)

	var body strings.Builder
	for h := range hitsPerFn {
		fmt.Fprintf(&body, "\tv += TargetCall(x + %d) // MATCH_NEEDLE_%02d\n", h, h)
	}
	for p := range 120 {
		fmt.Fprintf(&body, "\t// padding line %03d inside function body\n", p)
	}
	fnBody := body.String()

	for i := range numFiles {
		content := fmt.Sprintf(`package pkg

func TargetCall(v int) int { return v + 1 }

func MultiCallerA_%04d(x int) int {
	v := 0
%s	return v
}

func MultiCallerB_%04d(x int) int {
	v := 0
%s	return v
}
`, i, fnBody, i, fnBody)
		p := filepath.Join(pkgDir, fmt.Sprintf("m%04d.go", i))
		mustWriteFile(tb, p, content)
	}
	return root
}

func TestExtractFunctionAtMetaEquivalenceAndGuards(t *testing.T) {
	lines := []string{
		"package demo",
		"",
		"type Svc struct{}",
		"",
		"func (s *Svc) Run(x int) int {",
		"\ta := x + 1",
		"\tb := a + 2",
		"\treturn b",
		"}",
		"",
		"var topVal = 42",
	}
	syms := extractSymbolsWithText("demo.go", "", lines)

	for _, tc := range []struct {
		name     string
		lineNum  int
		maxLines int
	}{
		{name: "method_default_maxLines", lineNum: 6, maxLines: 0},
		{name: "method_truncated", lineNum: 6, maxLines: 4},
		{name: "method_clamped_high", lineNum: 7, maxLines: 5000},
		{name: "top_level", lineNum: 11, maxLines: 200},
		{name: "out_of_range_low", lineNum: 0, maxLines: 200},
		{name: "out_of_range_high", lineNum: 99, maxLines: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := extractFunctionAtMetaWithSymbols("demo.go", lines, syms, tc.lineNum, tc.maxLines)
			if meta.Text != "" {
				t.Fatalf("expected empty Text from metadata helper, got %q", meta.Text)
			}
			full := extractFunctionAtWithSymbols("demo.go", lines, syms, tc.lineNum, tc.maxLines)
			metaWithText := meta
			metaWithText.Text = formatFnResultText(lines, meta.StartLine, meta.EndLine)
			if metaWithText.Found != full.Found ||
				metaWithText.File != full.File ||
				metaWithText.Symbol != full.Symbol ||
				metaWithText.Receiver != full.Receiver ||
				metaWithText.Signature != full.Signature ||
				metaWithText.StartLine != full.StartLine ||
				metaWithText.EndLine != full.EndLine ||
				metaWithText.Truncated != full.Truncated ||
				metaWithText.Text != full.Text {
				t.Fatalf("mismatch between meta+format and full:\nmeta: %+v\nfull: %+v", metaWithText, full)
			}
		})
	}

	// Guard checks for formatFnResultText on invalid/out-of-range bounds.
	if got := formatFnResultText(lines, 0, 5); got != "" {
		t.Fatalf("expected empty for startLine=0, got %q", got)
	}
	if got := formatFnResultText(lines, 5, 3); got != "" {
		t.Fatalf("expected empty for endLine<startLine, got %q", got)
	}
	if got := formatFnResultText(lines, len(lines)+1, len(lines)+5); got != "" {
		t.Fatalf("expected empty for startLine>len(lines), got %q", got)
	}
	if got := formatFnResultText(lines, 10, 50); got != formatNumberedLines(lines[9:], 10) {
		t.Fatalf("expected endLine clamped to len(lines), got %q", got)
	}
}

func TestDeferredFormattingEquivalenceCallersAndGrepFn(t *testing.T) {
	root := t.TempDir()
	topSrc := "const initVal = 1;\nTarget(initVal); // TOP_HIT_1\n"
	mustWriteFile(t, filepath.Join(root, "a_top.js"), topSrc)

	var b strings.Builder
	b.WriteString("package demo\n\n")
	b.WriteString("type Worker struct{}\n\n")
	b.WriteString("func Target(v int) int { return v }\n\n")
	b.WriteString("func (w *Worker) MultiHit(x int) int {\n")
	b.WriteString("\ta := Target(x) // FN_HIT\n")
	b.WriteString("\tb := Target(a) // FN_HIT\n")
	b.WriteString("\tc := Target(b) // FN_HIT\n")
	b.WriteString("\td := Target(c) // FN_HIT\n")
	for i := range 20 {
		fmt.Fprintf(&b, "\t// filler line %02d\n", i)
	}
	b.WriteString("\treturn d\n")
	b.WriteString("}\n\n")
	b.WriteString("func SecondCaller(x int) int {\n")
	b.WriteString("\treturn Target(x) // FN_HIT\n")
	b.WriteString("}\n\n")
	b.WriteString("func ThirdCaller(x int) int {\n")
	b.WriteString("\treturn Target(x) // FN_HIT\n")
	b.WriteString("}\n")

	src := b.String()
	mustWriteFile(t, filepath.Join(root, "b_demo.go"), src)
	topLines := strings.Split(topSrc, "\n")
	topSyms := extractSymbolsWithText("a_top.js", "", topLines)
	lines := strings.Split(src, "\n")
	syms := extractSymbolsWithText("b_demo.go", "", lines)

	// Reference expectations computed via extractFunctionAtWithSymbols.
	topRef := extractFunctionAtWithSymbols("a_top.js", topLines, topSyms, 2, 200)
	if topRef.Found {
		t.Fatalf("expected top-level reference to have Found=false, got %+v", topRef)
	}
	multiRefFull := extractFunctionAtWithSymbols("b_demo.go", lines, syms, 8, 200)
	multiRefTrunc := extractFunctionAtWithSymbols("b_demo.go", lines, syms, 8, 6)
	secondRef := extractFunctionAtWithSymbols("b_demo.go", lines, syms, 35, 200)

	res := runCodeExec(ExecRequest{
		Cwd: root,
		Code: `
			var callersDefault = fs.callers("Target", "**/*");
			var callersWithText = fs.callers("Target", "**/*", { includeText: true });
			var callersLimited = fs.callers("Target", "**/*", { includeText: true, maxCallers: 2, maxLines: 6 });
			var grepAll = fs.grepFn("TOP_HIT_1|FN_HIT", "**/*");
			var grepLimited = fs.grepFn("TOP_HIT_1|FN_HIT", "**/*", { maxFns: 2, maxLines: 6 });
			({
				callersDefault: callersDefault,
				callersDefaultTrunc: callersDefault.truncated,
				callersWithText: callersWithText,
				callersLimited: callersLimited,
				callersLimitedTrunc: callersLimited.truncated,
				grepAll: grepAll,
				grepAllTrunc: grepAll.truncated,
				grepLimited: grepLimited,
				grepLimitedTrunc: grepLimited.truncated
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

	type callerOut struct {
		File      string   `json:"file"`
		Caller    string   `json:"caller"`
		Receiver  string   `json:"receiver"`
		StartLine int      `json:"startLine"`
		EndLine   int      `json:"endLine"`
		HitLines  []int    `json:"hitLines"`
		Snippets  []string `json:"snippets"`
		Text      string   `json:"text"`
	}
	type grepFnOut struct {
		Found     bool   `json:"found"`
		File      string `json:"file"`
		Symbol    string `json:"symbol"`
		Receiver  string `json:"receiver"`
		Signature string `json:"signature"`
		StartLine int    `json:"startLine"`
		EndLine   int    `json:"endLine"`
		HitLines  []int  `json:"hitLines"`
		Truncated bool   `json:"truncated"`
		Text      string `json:"text"`
	}
	var got struct {
		CallersDefault      []callerOut `json:"callersDefault"`
		CallersDefaultTrunc bool        `json:"callersDefaultTrunc"`
		CallersWithText     []callerOut `json:"callersWithText"`
		CallersLimited      []callerOut `json:"callersLimited"`
		CallersLimitedTrunc bool        `json:"callersLimitedTrunc"`
		GrepAll             []grepFnOut `json:"grepAll"`
		GrepAllTrunc        bool        `json:"grepAllTrunc"`
		GrepLimited         []grepFnOut `json:"grepLimited"`
		GrepLimitedTrunc    bool        `json:"grepLimitedTrunc"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	// Verify callers with includeText=false (default).
	if len(got.CallersDefault) != 4 || got.CallersDefaultTrunc {
		t.Fatalf("callersDefault: got len=%d trunc=%v, want len=4 trunc=false", len(got.CallersDefault), got.CallersDefaultTrunc)
	}
	for i, c := range got.CallersDefault {
		if c.Text != "" {
			t.Fatalf("callersDefault[%d]: expected empty text when includeText is false, got %q", i, c.Text)
		}
	}
	if got.CallersDefault[0].Caller != "<top-level>" || got.CallersDefault[0].StartLine != topRef.StartLine || got.CallersDefault[0].EndLine != topRef.EndLine {
		t.Fatalf("callersDefault[0] top-level mismatch: got %+v, ref %+v", got.CallersDefault[0], topRef)
	}
	if got.CallersDefault[1].Caller != "MultiHit" || got.CallersDefault[1].Receiver != "*Worker" || len(got.CallersDefault[1].HitLines) != 4 || len(got.CallersDefault[1].Snippets) != 3 {
		t.Fatalf("callersDefault[1] multi-hit mismatch: got %+v", got.CallersDefault[1])
	}

	// Verify callers with includeText=true matches reference text exactly.
	if len(got.CallersWithText) != 4 {
		t.Fatalf("callersWithText: got %d, want 4", len(got.CallersWithText))
	}
	if got.CallersWithText[0].Text != topRef.Text {
		t.Fatalf("callersWithText[0] top-level text mismatch:\ngot:\n%s\nwant:\n%s", got.CallersWithText[0].Text, topRef.Text)
	}
	if got.CallersWithText[1].Text != multiRefFull.Text {
		t.Fatalf("callersWithText[1] MultiHit text mismatch:\ngot:\n%s\nwant:\n%s", got.CallersWithText[1].Text, multiRefFull.Text)
	}
	if got.CallersWithText[2].Text != secondRef.Text {
		t.Fatalf("callersWithText[2] SecondCaller text mismatch:\ngot:\n%s\nwant:\n%s", got.CallersWithText[2].Text, secondRef.Text)
	}

	// Verify callers with maxCallers=2 and maxLines=6 truncation.
	if len(got.CallersLimited) != 2 || !got.CallersLimitedTrunc {
		t.Fatalf("callersLimited: got len=%d trunc=%v, want len=2 trunc=true", len(got.CallersLimited), got.CallersLimitedTrunc)
	}
	if got.CallersLimited[1].StartLine != multiRefTrunc.StartLine || got.CallersLimited[1].EndLine != multiRefTrunc.EndLine || got.CallersLimited[1].Text != multiRefTrunc.Text {
		t.Fatalf("callersLimited[1] truncated mismatch:\ngot:  %+v\nwant: %+v", got.CallersLimited[1], multiRefTrunc)
	}

	// Verify grepFn across top-level + multi-hit + multiple functions.
	if len(got.GrepAll) != 4 || got.GrepAllTrunc {
		t.Fatalf("grepAll: got len=%d trunc=%v, want len=4 trunc=false", len(got.GrepAll), got.GrepAllTrunc)
	}
	if got.GrepAll[0].Found || got.GrepAll[0].StartLine != topRef.StartLine || got.GrepAll[0].EndLine != topRef.EndLine || got.GrepAll[0].Text != topRef.Text {
		t.Fatalf("grepAll[0] top-level mismatch:\ngot:  %+v\nwant: %+v", got.GrepAll[0], topRef)
	}
	if !got.GrepAll[1].Found || got.GrepAll[1].Symbol != "MultiHit" || got.GrepAll[1].Receiver != "*Worker" || len(got.GrepAll[1].HitLines) != 4 || got.GrepAll[1].Text != multiRefFull.Text {
		t.Fatalf("grepAll[1] MultiHit mismatch:\ngot:  %+v\nwant: %+v", got.GrepAll[1], multiRefFull)
	}

	// Verify grepFn with maxFns=2 and maxLines=6 truncation.
	if len(got.GrepLimited) != 2 || !got.GrepLimitedTrunc {
		t.Fatalf("grepLimited: got len=%d trunc=%v, want len=2 trunc=true", len(got.GrepLimited), got.GrepLimitedTrunc)
	}
	if !got.GrepLimited[1].Truncated || got.GrepLimited[1].StartLine != multiRefTrunc.StartLine || got.GrepLimited[1].EndLine != multiRefTrunc.EndLine || got.GrepLimited[1].Text != multiRefTrunc.Text {
		t.Fatalf("grepLimited[1] truncated mismatch:\ngot:  %+v\nwant: %+v", got.GrepLimited[1], multiRefTrunc)
	}
}

func BenchmarkScanner_Callers_MultiHit_Default(b *testing.B) {
	root := makeMultiHitGoRepo(b, 60, 20)
	benchSearchCode(b, root, `fs.callers("TargetCall", "**/*.go", { maxCallers: 30 });`)
}

func BenchmarkScanner_Callers_MultiHit_IncludeText(b *testing.B) {
	root := makeMultiHitGoRepo(b, 60, 20)
	benchSearchCode(b, root, `fs.callers("TargetCall", "**/*.go", { maxCallers: 30, includeText: true });`)
}

func BenchmarkScanner_GrepFn_MultiHit(b *testing.B) {
	root := makeMultiHitGoRepo(b, 60, 20)
	benchSearchCode(b, root, `fs.grepFn("MATCH_NEEDLE_", "**/*.go", { maxFns: 20 });`)
}

func TestScanEntriesParallel_SymlinksLargeFilesStagedAndQuota(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	// Regular small files (enough to exercise parallel workers, > 4 entries).
	smallFiles := []string{"a.go", "b.go", "c.go", "d.go", "e.go"}
	for _, name := range smallFiles {
		p := filepath.Join(realRoot, name)
		mustWriteFile(t, p, "package p // "+name+"\n")
	}

	// File > 256 KiB (triggers scratch cap reset) but <= 2 MiB (must still be scanned).
	midPath := filepath.Join(realRoot, "mid.go")
	midData := bytes.Repeat([]byte("m"), 300*1024)
	mustWriteBytes(t, midPath, midData)

	// File > 2 MiB on disk (must be skipped and increment skippedLarge).
	largePath := filepath.Join(realRoot, "large.go")
	createSparseFile(t, largePath, maxScanFileBytes+1)

	// Subdirectory (must be skipped).
	subDir := filepath.Join(realRoot, "subdir")
	mustMkdirAll(t, subDir)

	// Symlink (must be rejected by O_NOFOLLOW when passed directly as verified abs).
	linkPath := filepath.Join(realRoot, "sym.go")
	createSymlinkOrSkip(t, filepath.Join(realRoot, "a.go"), linkPath)

	// Staged file that does not exist on disk (within 2 MiB cap -> must be scanned).
	stagedOKPath := filepath.Join(realRoot, "staged_ok.go")
	// Staged file exceeding 2 MiB cap (must be skipped and increment skippedLarge).
	stagedLargePath := filepath.Join(realRoot, "staged_large.go")

	sb := &sandbox{
		ctx:      context.Background(),
		root:     root,
		realRoot: realRoot,
		staged: map[string][]byte{
			stagedOKPath:    []byte("package p // staged_ok\n"),
			stagedLargePath: make([]byte, maxScanFileBytes+1),
		},
		ledger: newExecLedger(),
	}

	entries := []walkedFile{
		{rel: "a.go", abs: filepath.Join(realRoot, "a.go"), verified: true},
		{rel: "b.go", abs: filepath.Join(realRoot, "b.go"), verified: true},
		{rel: "c.go", abs: filepath.Join(realRoot, "c.go"), verified: true},
		{rel: "d.go", abs: filepath.Join(realRoot, "d.go"), verified: true},
		{rel: "e.go", abs: filepath.Join(realRoot, "e.go"), verified: true},
		{rel: "mid.go", abs: midPath, verified: true},
		{rel: "large.go", abs: largePath, verified: true},
		{rel: "subdir", abs: subDir, verified: true},
		{rel: "sym.go", abs: linkPath, verified: true},
		{rel: "staged_ok.go", abs: stagedOKPath, verified: true},
		{rel: "staged_large.go", abs: stagedLargePath, verified: true},
	}

	var mu sync.Mutex
	scanned := make(map[string]int)
	skippedLarge, err := sb.scanEntriesParallel(entries, 0, func(idx int, rel string, data []byte) int {
		mu.Lock()
		scanned[rel] = len(data)
		mu.Unlock()
		return 1
	})
	if err != nil {
		t.Fatalf("scanEntriesParallel unexpected error: %v", err)
	}

	if skippedLarge != 2 {
		t.Fatalf("skippedLarge = %d, want 2 (disk large.go + staged_large.go)", skippedLarge)
	}
	var gotNames []string
	for k := range scanned {
		gotNames = append(gotNames, k)
	}
	slices.Sort(gotNames)
	wantNames := []string{"a.go", "b.go", "c.go", "d.go", "e.go", "mid.go", "staged_ok.go"}
	if strings.Join(gotNames, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("scanned = %v, want %v", gotNames, wantNames)
	}
	if scanned["mid.go"] != len(midData) {
		t.Fatalf("mid.go len = %d, want %d", scanned["mid.go"], len(midData))
	}

	// Verify maxReadBytesPerExec enforcement and explicit error propagation in scanEntriesParallel.
	quotaSB := &sandbox{
		ctx:      context.Background(),
		root:     root,
		realRoot: realRoot,
		staged:   make(map[string][]byte),
		ledger:   newExecLedger(),
	}
	// Leave only 10 bytes of read budget — none of the small files (~20 bytes) fit.
	if err := quotaSB.ledger.recordReadBytes(maxReadBytesPerExec - 10); err != nil {
		t.Fatal(err)
	}
	var quotaVisited atomic.Int64
	quotaSkippedLarge, quotaErr := quotaSB.scanEntriesParallel(entries[:5], 0, func(idx int, rel string, data []byte) int {
		quotaVisited.Add(1)
		return 1
	})
	if !errors.Is(quotaErr, errReadQuotaExceeded) {
		t.Fatalf("expected errReadQuotaExceeded, got %v", quotaErr)
	}
	if quotaVisited.Load() != 0 {
		t.Fatalf("expected 0 files scanned when quota remaining is 10 bytes, got %d", quotaVisited.Load())
	}
	if quotaSkippedLarge != 0 {
		t.Fatalf("quota rejection must not increment skippedLarge, got %d", quotaSkippedLarge)
	}
}

func TestReadDiskFileBoundedInto_ReuseLargeAndFIFO(t *testing.T) {
	dir := t.TempDir()
	sb := &sandbox{
		root:     dir,
		realRoot: dir,
		ledger:   newExecLedger(),
	}

	p1 := filepath.Join(dir, "f1.txt")
	p2 := filepath.Join(dir, "f2.txt")
	mustWriteFile(t, p1, "hello world")
	mustWriteFile(t, p2, "short")

	// Reuse dst buffer without reallocating when capacity is sufficient.
	scratch := make([]byte, 0, 64)
	origPtr := &scratch[:1][0]
	d1, err := sb.readDiskFileBoundedInto(p1, scratch, maxScanFileBytes)
	if err != nil {
		t.Fatalf("read f1 failed: %v", err)
	}
	if string(d1) != "hello world" {
		t.Fatalf("f1 content = %q, want %q", string(d1), "hello world")
	}
	if &d1[0] != origPtr {
		t.Fatalf("expected readDiskFileBoundedInto to reuse caller scratch buffer")
	}
	d2, err := sb.readDiskFileBoundedInto(p2, d1, maxScanFileBytes)
	if err != nil {
		t.Fatalf("read f2 failed: %v", err)
	}
	if string(d2) != "short" || &d2[0] != origPtr {
		t.Fatalf("expected second read to reuse scratch buffer, got %q", string(d2))
	}

	// Regular file exceeding maxFileBytes returns errFileTooLarge without charging quota.
	remBefore := sb.ledger.remainingReadBytes()
	bigPath := filepath.Join(dir, "big.bin")
	createSparseFile(t, bigPath, 4096)
	if _, err := sb.readDiskFileBoundedInto(bigPath, d2, 1024); !errors.Is(err, errFileTooLarge) {
		t.Fatalf("expected errFileTooLarge, got %v", err)
	}
	if sb.ledger.remainingReadBytes() != remBefore {
		t.Fatalf("oversized regular file pre-check should not consume read quota")
	}

	// Non-regular FIFO with no writer is rejected immediately without blocking or charging quota.
	t.Run("fifo_rejected_without_charging_quota", func(t *testing.T) {
		fifoPath := filepath.Join(dir, "stream.fifo")
		mustMkfifoOrSkip(t, fifoPath, 0600)
		_, err := sb.readDiskFileBoundedInto(fifoPath, nil, 1024)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error for FIFO, got %v", err)
		}
		if sb.ledger.remainingReadBytes() != remBefore {
			t.Fatalf("rejected FIFO should not consume read quota")
		}
	})
}

func TestReadDiskFileBoundedInto_BinaryNilLedgerAndZeroQuota(t *testing.T) {
	dir := t.TempDir()

	t.Run("binary_payloads_with_nul_bytes", func(t *testing.T) {
		sb := &sandbox{
			root:     dir,
			realRoot: dir,
			ledger:   newExecLedger(),
		}

		// Small binary file (exercises readRegularForScanInto fast path with stopOnNul=false).
		smallBin := []byte("head\x00middle\x00tail")
		smallPath := filepath.Join(dir, "small.bin")
		mustWriteBytes(t, smallPath, smallBin)
		gotSmall, err := sb.readDiskFileBoundedInto(smallPath, nil, maxScanFileBytes)
		if err != nil {
			t.Fatalf("small binary read failed: %v", err)
		}
		if !bytes.Equal(gotSmall, smallBin) {
			t.Fatalf("small binary content mismatch: got %q, want %q", gotSmall, smallBin)
		}

		// Large binary file > scanSmallFileReadMaxBytes (exercises streaming loop with stopOnNul=false).
		largeBin := bytes.Repeat([]byte("A"), scanSmallFileReadMaxBytes+4096)
		largeBin[16] = 0x00
		largeBin[len(largeBin)-17] = 0x00
		largePath := filepath.Join(dir, "large.bin")
		mustWriteBytes(t, largePath, largeBin)
		gotLarge, err := sb.readDiskFileBoundedInto(largePath, nil, maxScanFileBytes)
		if err != nil {
			t.Fatalf("large binary read failed: %v", err)
		}
		if !bytes.Equal(gotLarge, largeBin) {
			t.Fatalf("large binary content mismatch: got len=%d, want len=%d", len(gotLarge), len(largeBin))
		}
	})

	t.Run("nil_ledger_quota_rejection", func(t *testing.T) {
		sb := &sandbox{
			root:     dir,
			realRoot: dir,
		}

		okPath := filepath.Join(dir, "nil_ok.txt")
		mustWriteFile(t, okPath, "ok")
		got, err := sb.readDiskFileBoundedInto(okPath, nil, 0)
		if err != nil || string(got) != "ok" {
			t.Fatalf("nil-ledger small read: got (%q, %v), want (%q, nil)", string(got), err, "ok")
		}

		overPath := filepath.Join(dir, "nil_over.bin")
		createSparseFile(t, overPath, maxReadBytesPerExec+1)
		if _, err := sb.readDiskFileBoundedInto(overPath, nil, 0); !errors.Is(err, errReadQuotaExceeded) {
			t.Fatalf("nil-ledger oversized read: got %v, want errReadQuotaExceeded", err)
		}
	})

	t.Run("empty_file_at_zero_quota", func(t *testing.T) {
		sb := &sandbox{
			root:     dir,
			realRoot: dir,
			ledger:   newExecLedger(),
		}
		if err := sb.ledger.recordReadBytes(maxReadBytesPerExec); err != nil {
			t.Fatal(err)
		}

		emptyPath := filepath.Join(dir, "empty_zero.txt")
		mustWriteFile(t, emptyPath, "")
		got, err := sb.readDiskFileBoundedInto(emptyPath, nil, maxScanFileBytes)
		if err != nil {
			t.Fatalf("empty file at zero quota failed: %v", err)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("empty file at zero quota: got %#v, want non-nil empty slice", got)
		}

		nonEmptyPath := filepath.Join(dir, "nonempty_zero.txt")
		mustWriteFile(t, nonEmptyPath, "x")
		if _, err := sb.readDiskFileBoundedInto(nonEmptyPath, nil, maxScanFileBytes); !errors.Is(err, errReadQuotaExceeded) {
			t.Fatalf("non-empty file at zero quota: got %v, want errReadQuotaExceeded", err)
		}
	})
}

func TestCallersEquivalenceAndEdgeCases(t *testing.T) {
	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	mustMkdirAll(t, pkgDir)

	longArg := strings.Repeat("a", 180)
	files := map[string]string{
		// Only comments and substring decoys: should produce zero callers.
		"pkg/01_decoy_and_comments.go": `package pkg

// Target is mentioned in a slash comment
/* Target in block comment */
 * Target in continuation comment
# Target in hash comment

func TargetExtra(x int) int {
	return MyTarget(x) + Target_v2(x)
}
`,
		// Definition line + multi-hit caller (>3 hits + >160-byte line) + top-level var.
		"pkg/02_defs_and_multihit.go": fmt.Sprintf(`package pkg

var TopLevelUse = Target(0)

func Target(x int) int {
	return x + 1
}

func MultiCaller(x int) int {
	a := Target(x)
	// Target comment inside caller should be skipped
	b := Target(x + 1)
	c := Target(x + 2)
	d := Target(x + 3) + len(%q)
	return a + b + c + d
}

func LongLineCaller(x int) int {
	return Target(x) + len(%q)
}
`, longArg, longArg),
		// CRLF line endings with comments, substring decoys, and a real call.
		"pkg/03_crlf.go": "package pkg\r\n\r\n// Target in CRLF comment\r\nfunc CRLFCaller(x int) int {\r\n\t_ = TargetDecoy(x)\r\n\treturn Target(x)\r\n}\r\n",
		// Top-level call outside any function/symbol definition.
		"pkg/04_toplevel.js": "// Target in JS comment\nTarget(42);\n",
	}

	for rel, content := range files {
		full := filepath.Join(root, rel)
		mustWriteFile(t, full, content)
	}

	res := runCodeExec(ExecRequest{
		Cwd: root,
		Code: `
			var all = fs.callers("Target", "pkg/*");
			var withText = fs.callers("Target", "pkg/*", { includeText: true });
			var capped = fs.callers("Target", "pkg/*", { maxCallers: 2 });
			({
				all: all,
				allTrunc: all.truncated,
				withTextFirst: withText[0].text,
				cappedLen: capped.length,
				cappedTrunc: capped.truncated,
				cappedCallers: capped.map(function(c) { return c.caller; })
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("fs.callers error: %s", res.Error)
	}

	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatal(err)
	}
	type callerItem struct {
		File      string   `json:"file"`
		Caller    string   `json:"caller"`
		StartLine int      `json:"startLine"`
		EndLine   int      `json:"endLine"`
		HitLines  []int    `json:"hitLines"`
		Snippets  []string `json:"snippets"`
		Text      string   `json:"text"`
	}
	var got struct {
		All           []callerItem `json:"all"`
		AllTrunc      bool         `json:"allTrunc"`
		WithTextFirst string       `json:"withTextFirst"`
		CappedLen     int          `json:"cappedLen"`
		CappedTrunc   bool         `json:"cappedTrunc"`
		CappedCallers []string     `json:"cappedCallers"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	if got.AllTrunc {
		t.Fatalf("expected allTrunc=false, got true")
	}
	if len(got.All) != 5 {
		t.Fatalf("expected 5 callers (TopLevelUse, MultiCaller, LongLineCaller, CRLFCaller, <top-level>), got %d: %+v", len(got.All), got.All)
	}

	// 1. TopLevelUse in pkg/02_defs_and_multihit.go
	if got.All[0].File != "pkg/02_defs_and_multihit.go" || got.All[0].Caller != "TopLevelUse" || !slices.Equal(got.All[0].HitLines, []int{3}) {
		t.Fatalf("unexpected caller[0]: %+v", got.All[0])
	}
	if got.All[0].Text != "" {
		t.Fatalf("expected empty text when includeText=false, got %q", got.All[0].Text)
	}
	if got.WithTextFirst == "" {
		t.Fatalf("expected non-empty text when includeText=true")
	}

	// 2. MultiCaller: 4 hit lines (10, 12, 13, 14), capped at 3 snippets.
	if got.All[1].File != "pkg/02_defs_and_multihit.go" || got.All[1].Caller != "MultiCaller" {
		t.Fatalf("unexpected caller[1]: %+v", got.All[1])
	}
	if !slices.Equal(got.All[1].HitLines, []int{10, 12, 13, 14}) {
		t.Fatalf("MultiCaller hitLines = %v, want [10 12 13 14]", got.All[1].HitLines)
	}
	if len(got.All[1].Snippets) != 3 {
		t.Fatalf("MultiCaller snippets len = %d, want 3: %+v", len(got.All[1].Snippets), got.All[1].Snippets)
	}

	// 3. LongLineCaller: snippet truncated to 160 bytes + "...".
	if got.All[2].File != "pkg/02_defs_and_multihit.go" || got.All[2].Caller != "LongLineCaller" {
		t.Fatalf("unexpected caller[2]: %+v", got.All[2])
	}
	if len(got.All[2].Snippets) != 1 || len(got.All[2].Snippets[0]) != 163 || !strings.HasSuffix(got.All[2].Snippets[0], "...") {
		t.Fatalf("expected 160-byte truncated snippet with '...', got len=%d %q", len(got.All[2].Snippets[0]), got.All[2].Snippets[0])
	}

	// 4. CRLFCaller in pkg/03_crlf.go: trimmed without trailing '\r'.
	if got.All[3].File != "pkg/03_crlf.go" || got.All[3].Caller != "CRLFCaller" || !slices.Equal(got.All[3].HitLines, []int{6}) {
		t.Fatalf("unexpected caller[3]: %+v", got.All[3])
	}
	if len(got.All[3].Snippets) != 1 || got.All[3].Snippets[0] != "return Target(x)" {
		t.Fatalf("unexpected CRLF snippet: %+v", got.All[3].Snippets)
	}

	// 5. <top-level> in pkg/04_toplevel.js
	if got.All[4].File != "pkg/04_toplevel.js" || got.All[4].Caller != "<top-level>" || !slices.Equal(got.All[4].HitLines, []int{2}) {
		t.Fatalf("unexpected caller[4]: %+v", got.All[4])
	}

	// 6. Capped maxCallers=2 sets truncated=true and preserves deterministic ordering.
	if got.CappedLen != 2 || !got.CappedTrunc {
		t.Fatalf("capped: got len=%d trunc=%v, want len=2 trunc=true", got.CappedLen, got.CappedTrunc)
	}
	if !slices.Equal(got.CappedCallers, []string{"TopLevelUse", "MultiCaller"}) {
		t.Fatalf("capped callers = %v, want [TopLevelUse MultiCaller]", got.CappedCallers)
	}
}

func makeDecoyCallersGoRepo(tb testing.TB, numFiles int) string {
	tb.Helper()
	root := tb.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	mustMkdirAll(tb, pkgDir)
	var body strings.Builder
	for i := range 120 {
		fmt.Fprintf(&body, "\t// Target comment mention %03d and ordinary padding text for benchmark\n", i)
		fmt.Fprintf(&body, "\tv += TargetDecoy_%03d(x) + MyTargetHelper(x)\n", i)
	}
	bodyText := body.String()

	for i := range numFiles {
		content := fmt.Sprintf("package pkg\n\nfunc DecoyWork_%04d(x int) int {\n\tv := 0\n%s\treturn v\n}\n", i, bodyText)
		p := filepath.Join(pkgDir, fmt.Sprintf("decoy_%04d.go", i))
		mustWriteFile(tb, p, content)
	}
	return root
}

func BenchmarkScanner_Callers_DecoyAndComments(b *testing.B) {
	root := makeDecoyCallersGoRepo(b, 400)
	benchSearchCode(b, root, `fs.callers("Target", "**/*.go");`)
}

type failingAfterReader struct {
	data []byte
	pos  int
	err  error
}

func (r *failingAfterReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

func TestReadDiskFileForScanInto(t *testing.T) {
	dir := t.TempDir()

	earlyNul := bytes.Repeat([]byte("A"), 1<<20)
	earlyNul[16] = 0x00
	earlyNulPath := filepath.Join(dir, "early_nul.bin")
	mustWriteBytes(t, earlyNulPath, earlyNul)

	lateNul := bytes.Repeat([]byte("B"), 1<<20)
	lateNul[20*1024] = 0x00
	lateNulPath := filepath.Join(dir, "late_nul.bin")
	mustWriteBytes(t, lateNulPath, lateNul)

	textData := bytes.Repeat([]byte("hello world line\n"), 200)
	textPath := filepath.Join(dir, "text.go")
	mustWriteBytes(t, textPath, textData)

	emptyPath := filepath.Join(dir, "empty.txt")
	mustWriteBytes(t, emptyPath, nil)

	oversizedPath := filepath.Join(dir, "oversized.bin")
	createSparseFile(t, oversizedPath, maxScanFileBytes+4096)

	exactPath := filepath.Join(dir, "exact_128.txt")
	mustWriteBytes(t, exactPath, bytes.Repeat([]byte("C"), 128))

	newSB := func() *sandbox {
		return &sandbox{
			ctx:      context.Background(),
			root:     dir,
			realRoot: dir,
			staged:   make(map[string][]byte),
			ledger:   newExecLedger(),
		}
	}

	t.Run("early_nul_reads_at_most_8kib", func(t *testing.T) {
		sb := newSB()
		buf, bytesRead, isBinary, err := sb.readDiskFileForScanInto(earlyNulPath, nil, maxScanFileBytes)
		if err != nil || !isBinary {
			t.Fatalf("got isBinary=%v err=%v, want isBinary=true err=nil", isBinary, err)
		}
		if bytesRead <= 0 || bytesRead > scanStreamSniffBytes {
			t.Fatalf("expected 0 < bytesRead <= %d, got %d", scanStreamSniffBytes, bytesRead)
		}
		if int64(len(buf)) != bytesRead {
			t.Fatalf("len(buf)=%d != bytesRead=%d", len(buf), bytesRead)
		}
		if sb.ledger.fileReadBytes != bytesRead {
			t.Fatalf("ledger.fileReadBytes=%d, want %d", sb.ledger.fileReadBytes, bytesRead)
		}
	})

	t.Run("late_nul_aborts_on_nul_chunk", func(t *testing.T) {
		sb := newSB()
		buf, bytesRead, isBinary, err := sb.readDiskFileForScanInto(lateNulPath, nil, maxScanFileBytes)
		if err != nil || !isBinary {
			t.Fatalf("got isBinary=%v err=%v, want isBinary=true err=nil", isBinary, err)
		}
		maxExpected := int64(scanStreamSniffBytes + scanStreamChunkBytes)
		if bytesRead <= scanStreamSniffBytes || bytesRead > maxExpected {
			t.Fatalf("expected %d < bytesRead <= %d, got %d", scanStreamSniffBytes, maxExpected, bytesRead)
		}
		if int64(len(buf)) != bytesRead {
			t.Fatalf("len(buf)=%d != bytesRead=%d", len(buf), bytesRead)
		}
		if sb.ledger.fileReadBytes != bytesRead {
			t.Fatalf("ledger.fileReadBytes=%d, want %d", sb.ledger.fileReadBytes, bytesRead)
		}
	})

	t.Run("oversized_file_charges_zero_quota", func(t *testing.T) {
		sb := newSB()
		remBefore := sb.ledger.remainingReadBytes()
		_, bytesRead, isBinary, err := sb.readDiskFileForScanInto(oversizedPath, nil, maxScanFileBytes)
		if !errors.Is(err, errFileTooLarge) {
			t.Fatalf("expected errFileTooLarge, got %v", err)
		}
		if isBinary || bytesRead != 0 {
			t.Fatalf("expected isBinary=false bytesRead=0, got isBinary=%v bytesRead=%d", isBinary, bytesRead)
		}
		if sb.ledger.remainingReadBytes() != remBefore {
			t.Fatalf("oversized file charged %d bytes, want 0", remBefore-sb.ledger.remainingReadBytes())
		}
	})

	t.Run("exact_boundary_and_stream_overflow", func(t *testing.T) {
		sb := newSB()
		buf, bytesRead, isBinary, err := sb.readDiskFileForScanInto(exactPath, nil, 128)
		if err != nil || isBinary || bytesRead != 128 || len(buf) != 128 {
			t.Fatalf("exact 128: len=%d bytesRead=%d isBinary=%v err=%v", len(buf), bytesRead, isBinary, err)
		}

		// Simulate file growing past maxFileBytes during streaming.
		sb2 := newSB()
		streamData := append(bytes.Repeat([]byte("D"), 128), 0x00)
		_, bytesRead, isBinary, err = sb2.readReaderForScanInto(bytes.NewReader(streamData), 0, false, nil, 128)
		if !errors.Is(err, errFileTooLarge) || isBinary || bytesRead != 129 {
			t.Fatalf("stream overflow: bytesRead=%d isBinary=%v err=%v", bytesRead, isBinary, err)
		}
		if sb2.ledger.fileReadBytes != 129 {
			t.Fatalf("stream overflow ledger=%d, want 129", sb2.ledger.fileReadBytes)
		}
	})

	t.Run("io_error_charges_exact_partial_bytes", func(t *testing.T) {
		sb := newSB()
		ioErr := errors.New("simulated disk read error")
		r := &failingAfterReader{
			data: bytes.Repeat([]byte("X"), 1024),
			err:  ioErr,
		}
		_, bytesRead, isBinary, err := sb.readReaderForScanInto(r, 4096, true, nil, maxScanFileBytes)
		if !errors.Is(err, ioErr) || isBinary {
			t.Fatalf("got isBinary=%v err=%v, want isBinary=false err=%v", isBinary, err, ioErr)
		}
		if bytesRead != 1024 || sb.ledger.fileReadBytes != 1024 {
			t.Fatalf("got bytesRead=%d ledger=%d, want 1024", bytesRead, sb.ledger.fileReadBytes)
		}
	})

	t.Run("zero_remaining_quota_edge", func(t *testing.T) {
		sb := newSB()
		if err := sb.ledger.recordReadBytes(maxReadBytesPerExec); err != nil {
			t.Fatal(err)
		}
		_, bytesRead, isBinary, err := sb.readDiskFileForScanInto(emptyPath, nil, maxScanFileBytes)
		if err != nil || isBinary || bytesRead != 0 {
			t.Fatalf("empty with 0 remaining: bytesRead=%d isBinary=%v err=%v", bytesRead, isBinary, err)
		}
		_, bytesRead, isBinary, err = sb.readDiskFileForScanInto(earlyNulPath, nil, maxScanFileBytes)
		if !errors.Is(err, errReadQuotaExceeded) || isBinary || bytesRead != 1 {
			t.Fatalf("non-empty with 0 remaining: bytesRead=%d isBinary=%v err=%v", bytesRead, isBinary, err)
		}
	})

	t.Run("fifo_rejected_without_charging_quota", func(t *testing.T) {
		fifoPath := filepath.Join(dir, "scan.fifo")
		mustMkfifoOrSkip(t, fifoPath, 0600)
		sb := newSB()
		remBefore := sb.ledger.remainingReadBytes()
		_, bytesRead, isBinary, err := sb.readDiskFileForScanInto(fifoPath, nil, maxScanFileBytes)
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error, got %v", err)
		}
		if isBinary || bytesRead != 0 || sb.ledger.remainingReadBytes() != remBefore {
			t.Fatalf("rejected FIFO should not consume quota: bytesRead=%d remBefore=%d remAfter=%d",
				bytesRead, remBefore, sb.ledger.remainingReadBytes())
		}
	})

	t.Run("scratch_buffer_reuse_across_binary_and_text", func(t *testing.T) {
		sb := newSB()
		scratch := make([]byte, 0, 16*1024)
		origPtr := &scratch[:1][0]

		b1, _, isBin1, err := sb.readDiskFileForScanInto(earlyNulPath, scratch, maxScanFileBytes)
		if err != nil || !isBin1 || &b1[0] != origPtr {
			t.Fatalf("binary read did not reuse scratch: isBin=%v err=%v reused=%v", isBin1, err, len(b1) > 0 && &b1[0] == origPtr)
		}
		b2, _, isBin2, err := sb.readDiskFileForScanInto(textPath, b1, maxScanFileBytes)
		if err != nil || isBin2 || !bytes.Equal(b2, textData) || &b2[0] != origPtr {
			t.Fatalf("text read did not reuse scratch: isBin=%v err=%v reused=%v", isBin2, err, len(b2) > 0 && &b2[0] == origPtr)
		}
	})
}

func TestWorkspaceSearch_80BinaryFilesBeforeGoFiles(t *testing.T) {
	root := t.TempDir()

	binPayload := make([]byte, 1<<20)
	copy(binPayload, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d})
	copy(binPayload[64:], []byte("UNIQUE_MATCH_TOKEN TargetSymbol CommonTarget"))
	for i := range 80 {
		p := filepath.Join(root, fmt.Sprintf("00_asset_%02d.bin", i))
		mustWriteBytes(t, p, binPayload)
	}

	for i := range 10 {
		src := fmt.Sprintf(`package pkg

func TargetSymbol_%02d(x int) int {
	// UNIQUE_MATCH_TOKEN_%02d
	return CommonTarget(x) + %d
}
`, i, i, i)
		p := filepath.Join(root, fmt.Sprintf("zz_src_%02d.go", i))
		mustWriteFile(t, p, src)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      root,
		ReadOnly: true,
		Code: `
			var grepHits = fs.grep("UNIQUE_MATCH_TOKEN");
			var grepFnHits = fs.grepFn("UNIQUE_MATCH_TOKEN", "**/*", { maxFns: 20 });
			var symHits = fs.findSymbol("TargetSymbol_00");
			var allSyms = [];
			for (var i = 0; i < 10; i++) {
				var name = "TargetSymbol_" + (i < 10 ? "0" + i : "" + i);
				allSyms = allSyms.concat(Array.prototype.slice.call(fs.findSymbol(name)));
			}
			var callerHits = fs.callers("CommonTarget");
			({
				grepCount: grepHits.length,
				grepFnCount: grepFnHits.length,
				sym0Count: symHits.length,
				allSymCount: allSyms.length,
				callerCount: callerHits.length,
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("workspace search with 80x1MiB binaries failed: %s", res.Error)
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		GrepCount   int `json:"grepCount"`
		GrepFnCount int `json:"grepFnCount"`
		Sym0Count   int `json:"sym0Count"`
		AllSymCount int `json:"allSymCount"`
		CallerCount int `json:"callerCount"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.GrepCount != 10 {
		t.Fatalf("fs.grep count = %d, want 10", got.GrepCount)
	}
	if got.GrepFnCount != 10 {
		t.Fatalf("fs.grepFn count = %d, want 10", got.GrepFnCount)
	}
	if got.Sym0Count != 1 || got.AllSymCount != 10 {
		t.Fatalf("fs.findSymbol counts = (sym0=%d, all=%d), want (1, 10)", got.Sym0Count, got.AllSymCount)
	}
	if got.CallerCount != 10 {
		t.Fatalf("fs.callers count = %d, want 10", got.CallerCount)
	}

	// Verify single scanEntriesParallel pass charges far less than 80 MiB (< 1 MiB).
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{
		ctx:      context.Background(),
		root:     root,
		realRoot: realRoot,
		staged:   make(map[string][]byte),
		ledger:   newExecLedger(),
	}
	entries, _, err := sb.walkEntries("**/*", 2000, nil)
	if err != nil {
		t.Fatal(err)
	}
	var textFiles atomic.Int64
	if _, err := sb.scanEntriesParallel(entries, 0, func(idx int, rel string, data []byte) int {
		textFiles.Add(1)
		return 1
	}); err != nil {
		t.Fatalf("scanEntriesParallel failed: %v", err)
	}
	if textFiles.Load() != 10 {
		t.Fatalf("scanned text files = %d, want 10", textFiles.Load())
	}
	if sb.ledger.fileReadBytes >= 1<<20 {
		t.Fatalf("expected ledger.fileReadBytes < 1 MiB for 80 early-NUL binaries + 10 Go files, got %d", sb.ledger.fileReadBytes)
	}
}

func TestWorkspaceSearch_QuotaExhaustionPropagatesError(t *testing.T) {
	root := t.TempDir()
	// 35 x 2 MiB = 70 MiB of valid text files (each <= maxScanFileBytes) exceeds the 64 MiB read quota.
	chunk := bytes.Repeat([]byte("alpha beta gamma delta epsilon zeta eta theta iota kappa lambda\n"), 32768)
	if len(chunk) > maxScanFileBytes {
		chunk = chunk[:maxScanFileBytes]
	}
	for i := range 35 {
		p := filepath.Join(root, fmt.Sprintf("text_%02d.go", i))
		mustWriteBytes(t, p, chunk)
	}

	cases := []struct {
		name string
		code string
	}{
		{"fs.grep", `fs.grep("NO_SUCH_PATTERN")`},
		{"fs.grepFn", `fs.grepFn("NO_SUCH_PATTERN")`},
		{"fs.findSymbol", `fs.findSymbol("NoSuchSymbol")`},
		{"fs.callers", `fs.callers("NoSuchCaller")`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:      root,
				ReadOnly: true,
				Code:     tc.code,
			})
			if !strings.Contains(res.Error, "file read byte quota exceeded") {
				t.Fatalf("%s: expected file read byte quota exceeded error, got err=%q result=%v", tc.name, res.Error, res.Result)
			}
		})
	}
}

func makeMixedBinaryAndTextFixture(tb testing.TB, numBinaries, numGoFiles int) string {
	tb.Helper()
	root := tb.TempDir()

	binData := make([]byte, 1<<20)
	copy(binData, []byte{0x7f, 'E', 'L', 'F', 0x02, 0x01, 0x01, 0x00})
	for i := 8; i < len(binData); i++ {
		binData[i] = byte((i * 31) & 0xff)
	}
	for i := range numBinaries {
		p := filepath.Join(root, fmt.Sprintf("assets_bin_%02d.bin", i))
		mustWriteBytes(tb, p, binData)
	}

	var body strings.Builder
	for line := range 60 {
		fmt.Fprintf(&body, "\t// benchmark padding line %03d alpha beta gamma delta epsilon zeta\n", line)
	}
	pad := body.String()

	for i := range numGoFiles {
		src := fmt.Sprintf("package pkg\n\nfunc BenchTarget_%02d(x int) int {\n\t// MIXED_BENCH_NEEDLE_%02d\n%s\treturn x + %d\n}\n", i, i, pad, i)
		p := filepath.Join(root, fmt.Sprintf("src_%02d.go", i))
		mustWriteFile(tb, p, src)
	}
	return root
}

func BenchmarkScanner_MixedBinaryAndText_Grep(b *testing.B) {
	root := makeMixedBinaryAndTextFixture(b, 40, 20)
	benchSearchCode(b, root, `fs.grep("MIXED_BENCH_NEEDLE");`)
}

func BenchmarkScanner_TextOnly_Grep(b *testing.B) {
	root := makeMixedBinaryAndTextFixture(b, 0, 20)
	benchSearchCode(b, root, `fs.grep("MIXED_BENCH_NEEDLE");`)
}

func BenchmarkScanner_MixedBinaryAndText_ScanEntriesParallel(b *testing.B) {
	root := makeMixedBinaryAndTextFixture(b, 40, 20)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		b.Fatal(err)
	}
	walkSB := &sandbox{ctx: context.Background(), root: root, realRoot: realRoot}
	entries, _, err := walkSB.walkEntries("**/*", 2000, nil)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	var totalReadBytes int64
	for i := 0; i < b.N; i++ {
		ledger := newExecLedger()
		sb := &sandbox{
			ctx:      context.Background(),
			root:     root,
			realRoot: realRoot,
			staged:   make(map[string][]byte),
			ledger:   ledger,
		}
		if _, err := sb.scanEntriesParallel(entries, 0, func(idx int, rel string, data []byte) int {
			return bytes.Count(data, []byte("MIXED_BENCH_NEEDLE"))
		}); err != nil {
			b.Fatalf("scanEntriesParallel: %v", err)
		}
		totalReadBytes += ledger.fileReadBytes
	}
	b.ReportMetric(float64(totalReadBytes)/float64(b.N), "read-bytes/op")
}

func BenchmarkScanner_TextOnly_ScanEntriesParallel(b *testing.B) {
	root := makeMixedBinaryAndTextFixture(b, 0, 20)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		b.Fatal(err)
	}
	walkSB := &sandbox{ctx: context.Background(), root: root, realRoot: realRoot}
	entries, _, err := walkSB.walkEntries("**/*", 2000, nil)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	var totalReadBytes int64
	for i := 0; i < b.N; i++ {
		ledger := newExecLedger()
		sb := &sandbox{
			ctx:      context.Background(),
			root:     root,
			realRoot: realRoot,
			staged:   make(map[string][]byte),
			ledger:   ledger,
		}
		if _, err := sb.scanEntriesParallel(entries, 0, func(idx int, rel string, data []byte) int {
			return bytes.Count(data, []byte("MIXED_BENCH_NEEDLE"))
		}); err != nil {
			b.Fatalf("scanEntriesParallel: %v", err)
		}
		totalReadBytes += ledger.fileReadBytes
	}
	b.ReportMetric(float64(totalReadBytes)/float64(b.N), "read-bytes/op")
}

func assertReadFnResultEqual(t *testing.T, label string, got, want readFnResult) {
	t.Helper()
	if got.Found != want.Found ||
		got.File != want.File ||
		got.Symbol != want.Symbol ||
		got.Receiver != want.Receiver ||
		got.Signature != want.Signature ||
		got.StartLine != want.StartLine ||
		got.EndLine != want.EndLine ||
		got.Truncated != want.Truncated ||
		got.Text != want.Text {
		t.Fatalf("%s: cursor=%+v, want=%+v", label, got, want)
	}
}

func TestSymbolCursorEquivalence(t *testing.T) {
	t.Run("nested_classes_methods_and_top_level", func(t *testing.T) {
		src := strings.Join([]string{
			"// top-level header",
			"const TOP = 1;",
			"class OuterA {",
			"  alpha() {",
			"    const x = 1;",
			"    return x;",
			"  }",
			"  beta() {",
			"    function innerHelper() {",
			"      return 42;",
			"    }",
			"    return innerHelper();",
			"  }",
			"}",
			"// top-level middle",
			"function standalone() {",
			"  return 7;",
			"}",
			"class OuterB {",
			"  gamma() {",
			"    return 9;",
			"  }",
			"}",
			"// top-level tail",
		}, "\n")
		lines := strings.Split(src, "\n")
		syms := extractSymbolsWithText("nested.ts", src, lines)
		if len(syms) < 5 {
			t.Fatalf("expected nested symbols to be extracted, got %d: %+v", len(syms), syms)
		}

		// Monotonic pass across all lines including out-of-range boundaries.
		cursor := newSymbolCursor(syms)
		for lineNum := 0; lineNum <= len(lines)+1; lineNum++ {
			got := cursor.atMeta("nested.ts", lines, lineNum, 200)
			want := extractFunctionAtMetaWithSymbols("nested.ts", lines, syms, lineNum, 200)
			assertReadFnResultEqual(t, fmt.Sprintf("monotonic line %d", lineNum), got, want)
		}

		// Duplicate lines, out-of-range interleaved, and non-monotonic backward/forward jumps.
		queries := []int{21, 21, 0, 10, 10, 999, 5, 1, 24, 15, 9, -3, 17, 4, 21}
		for i, lineNum := range queries {
			got := cursor.atMeta("nested.ts", lines, lineNum, 10)
			want := extractFunctionAtMetaWithSymbols("nested.ts", lines, syms, lineNum, 10)
			assertReadFnResultEqual(t, fmt.Sprintf("query[%d] line %d", i, lineNum), got, want)
		}
	})

	t.Run("equal_span_and_overlapping_ties", func(t *testing.T) {
		lines := make([]string, 30)
		for i := range lines {
			lines[i] = fmt.Sprintf("line %d", i+1)
		}
		// Ordered by non-decreasing Line, exercising:
		// - outer container staying active across multiple inner symbols
		// - equal-span class vs non-class (both orders)
		// - equal-span non-class vs non-class (earlier index must win after compaction)
		// - overlapping non-nested intervals
		syms := []symbolInfo{
			{Name: "ShortBefore", Kind: "function", Line: 2, EndLine: 3},
			{Name: "OuterContainer", Kind: "class", Line: 4, EndLine: 25},
			{Name: "ClassTieFirst", Kind: "class", Line: 6, EndLine: 10},
			{Name: "MethodTieSecond", Kind: "method", Line: 6, EndLine: 10},
			{Name: "MethodTieFirst", Kind: "method", Line: 12, EndLine: 15},
			{Name: "ClassTieSecond", Kind: "class", Line: 12, EndLine: 15},
			{Name: "FuncFirst", Kind: "function", Line: 17, EndLine: 20},
			{Name: "MethodSecond", Kind: "method", Line: 17, EndLine: 20},
			{Name: "OverlapA", Kind: "function", Line: 21, EndLine: 24},
			{Name: "OverlapB", Kind: "function", Line: 22, EndLine: 26},
		}

		cursor := newSymbolCursor(syms)
		for lineNum := 1; lineNum <= len(lines); lineNum++ {
			got := cursor.atMeta("ties.ts", lines, lineNum, 200)
			want := extractFunctionAtMetaWithSymbols("ties.ts", lines, syms, lineNum, 200)
			assertReadFnResultEqual(t, fmt.Sprintf("ties monotonic line %d", lineNum), got, want)
		}
		// Spot-check expected tie winners explicitly.
		if got := cursor.atMeta("ties.ts", lines, 8, 200); got.Symbol != "MethodTieSecond" {
			t.Fatalf("line 8: expected non-class MethodTieSecond, got %+v", got)
		}
		if got := cursor.atMeta("ties.ts", lines, 13, 200); got.Symbol != "MethodTieFirst" {
			t.Fatalf("line 13: expected non-class MethodTieFirst, got %+v", got)
		}
		if got := cursor.atMeta("ties.ts", lines, 18, 200); got.Symbol != "FuncFirst" {
			t.Fatalf("line 18: expected earlier FuncFirst, got %+v", got)
		}
		// Backward jump to line 8 after advancing to 18.
		if got := cursor.atMeta("ties.ts", lines, 8, 200); got.Symbol != "MethodTieSecond" {
			t.Fatalf("backward line 8: expected MethodTieSecond, got %+v", got)
		}
	})

	t.Run("empty_symbols_and_out_of_range", func(t *testing.T) {
		lines := make([]string, 40)
		for i := range lines {
			lines[i] = fmt.Sprintf("const x%d = %d;", i, i)
		}
		cursor := newSymbolCursor(nil)
		for _, lineNum := range []int{-1, 0, 1, 20, 40, 41, 10} {
			got := cursor.atMeta("empty.ts", lines, lineNum, 200)
			want := extractFunctionAtMetaWithSymbols("empty.ts", lines, nil, lineNum, 200)
			assertReadFnResultEqual(t, fmt.Sprintf("empty line %d", lineNum), got, want)
			if got.Found {
				t.Fatalf("line %d: expected Found=false, got %+v", lineNum, got)
			}
		}
	})
}

func makeManySymbolTSFixture(numClasses, methodsPerClass, hitsPerMethod int) (string, []string, []symbolInfo, []int) {
	var b strings.Builder
	var hitLines []int
	lineNum := 1
	writeLine := func(s string) {
		b.WriteString(s)
		b.WriteByte('\n')
		lineNum++
	}
	for c := range numClasses {
		writeLine(fmt.Sprintf("export class Service%04d {", c))
		for m := range methodsPerClass {
			writeLine(fmt.Sprintf("  handle_%04d_%02d(x: number): number {", c, m))
			for h := range hitsPerMethod {
				hitLines = append(hitLines, lineNum)
				writeLine(fmt.Sprintf("    x = targetCall(x + %d); // BENCH_HIT", h))
			}
			writeLine("    return x;")
			writeLine("  }")
		}
		writeLine("}")
	}
	src := b.String()
	lines := strings.Split(src, "\n")
	syms := extractSymbolsWithText("big.ts", src, lines)
	return src, lines, syms, hitLines
}

func BenchmarkSymbolLookup_2000Symbols(b *testing.B) {
	// 100 classes + 1900 methods = 2000 symbols; 1900 * 5 = 9500 hits.
	_, lines, syms, hitLines := makeManySymbolTSFixture(100, 19, 5)
	if len(syms) != 2000 {
		b.Fatalf("expected 2000 symbols, got %d", len(syms))
	}

	b.Run("linear", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		var sink int
		for range b.N {
			for _, ln := range hitLines {
				res := extractFunctionAtMetaWithSymbols("big.ts", lines, syms, ln, 200)
				sink += res.StartLine
			}
		}
		if sink == 0 {
			b.Fatal("unexpected zero sink")
		}
	})

	b.Run("cursor", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		var sink int
		for range b.N {
			cursor := newSymbolCursor(syms)
			for _, ln := range hitLines {
				res := cursor.atMeta("big.ts", lines, ln, 200)
				sink += res.StartLine
			}
		}
		if sink == 0 {
			b.Fatal("unexpected zero sink")
		}
	})
}

func TestFSCallers_ZeroCopyPooledBufferSafety(t *testing.T) {
	root := t.TempDir()
	const numFiles = 64

	// Create 64 .go files (many more than worker count) so pooled scratch
	// buffers are heavily reused across files. Include CRLF endings and >160-byte
	// lines so snippet trimming/truncation and owned string cloning are exercised.
	longPad := strings.Repeat("x", 180)
	for i := range numFiles {
		nl := "\n"
		if i%3 == 0 {
			nl = "\r\n"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "package p%02d%s%s", i, nl, nl)
		fmt.Fprintf(&b, "type Svc%02d struct{}%s%s", i, nl, nl)
		fmt.Fprintf(&b, "func (s *Svc%02d) HandleCall%02d(v int) int {%s", i, i, nl)
		fmt.Fprintf(&b, "\tfirst := TargetWork(%d)%s", i, nl)
		fmt.Fprintf(&b, "\tsecond := TargetWork(%d) // %s%s", i*10, longPad, nl)
		fmt.Fprintf(&b, "\treturn first + second%s}%s", nl, nl)
		p := filepath.Join(root, fmt.Sprintf("f%02d.go", i))
		mustWriteFile(t, p, b.String())
	}

	// Malformed .go file that triggers extractGoSymbolsFromBytesInto -> false fallback.
	malformed := "package broken\nfunc BrokenCaller( {\n\tTargetWork(999)\n}\n"
	mustWriteFile(t, filepath.Join(root, "z_malformed.go"), malformed)

	// Run fs.callers without includeText (exercises zero-copy Go path) and with includeText.
	code := `({
		noText: fs.callers("TargetWork", "**/*.go", { maxCallers: 100 }),
		withText: fs.callers("TargetWork", "**/*.go", { maxCallers: 100, includeText: true }),
	})`
	res := runCodeExec(ExecRequest{Cwd: root, Code: code})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}

	type callerItem struct {
		File      string   `json:"file"`
		Caller    string   `json:"caller"`
		Receiver  string   `json:"receiver"`
		StartLine int      `json:"startLine"`
		EndLine   int      `json:"endLine"`
		HitLines  []int    `json:"hitLines"`
		Snippets  []string `json:"snippets"`
		Text      string   `json:"text"`
	}
	var got struct {
		NoText   []callerItem `json:"noText"`
		WithText []callerItem `json:"withText"`
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	wantCount := numFiles + 1
	if len(got.NoText) != wantCount || len(got.WithText) != wantCount {
		t.Fatalf("got len noText=%d withText=%d, want %d", len(got.NoText), len(got.WithText), wantCount)
	}

	for i := range numFiles {
		item := got.NoText[i]
		ref := got.WithText[i]
		wantFile := fmt.Sprintf("f%02d.go", i)
		wantCaller := fmt.Sprintf("HandleCall%02d", i)
		wantReceiver := fmt.Sprintf("*Svc%02d", i)
		wantSnip0 := fmt.Sprintf("first := TargetWork(%d)", i)
		wantSnip1Full := fmt.Sprintf("second := TargetWork(%d) // %s", i*10, longPad)
		wantSnip1 := wantSnip1Full[:160] + "..."

		if item.File != wantFile || item.Caller != wantCaller || item.Receiver != wantReceiver {
			t.Fatalf("file %d corrupted: got {File:%q Caller:%q Receiver:%q}, want {%q %q %q}",
				i, item.File, item.Caller, item.Receiver, wantFile, wantCaller, wantReceiver)
		}
		if item.StartLine != 5 || item.EndLine != 9 {
			t.Fatalf("file %d noText exact bounds mismatch: got (%d,%d), want (5,9)",
				i, item.StartLine, item.EndLine)
		}
		if ref.StartLine != 3 || ref.EndLine != 10 {
			t.Fatalf("file %d withText padded bounds mismatch: got (%d,%d), want (3,10)",
				i, ref.StartLine, ref.EndLine)
		}
		if len(item.HitLines) != 2 || item.HitLines[0] != 6 || item.HitLines[1] != 7 {
			t.Fatalf("file %d hitLines=%v, want [6 7]", i, item.HitLines)
		}
		if len(item.Snippets) != 2 || item.Snippets[0] != wantSnip0 || item.Snippets[1] != wantSnip1 {
			t.Fatalf("file %d snippets mismatch:\ngot:  %q\nwant: [%q %q]", i, item.Snippets, wantSnip0, wantSnip1)
		}
		if item.Snippets[0] != ref.Snippets[0] || item.Snippets[1] != ref.Snippets[1] {
			t.Fatalf("file %d snippets differ from includeText path: %q vs %q", i, item.Snippets, ref.Snippets)
		}
		if item.Text != "" || ref.Text == "" {
			t.Fatalf("file %d text presence mismatch: noText=%q withTextLen=%d", i, item.Text, len(ref.Text))
		}
	}

	// Verify malformed .go file fallback parity.
	malNoText := got.NoText[numFiles]
	malWithText := got.WithText[numFiles]
	if malNoText.File != "z_malformed.go" || malNoText.Caller != malWithText.Caller ||
		malNoText.StartLine != 2 || malNoText.EndLine != 4 ||
		malWithText.StartLine != 1 || malWithText.EndLine != 5 ||
		!slices.Equal(malNoText.Snippets, malWithText.Snippets) {
		t.Fatalf("malformed .go fallback mismatch:\nnoText:   %+v\nwithText: %+v", malNoText, malWithText)
	}
}

func TestFSCallers_ExactBoundsLongFunction(t *testing.T) {
	root := t.TempDir()
	var b strings.Builder
	b.WriteString("package longpkg\n\n")
	b.WriteString("func helper() int { return 1 }\n\n")
	b.WriteString("func BigCaller() int {\n")
	for i := 0; i < 250; i++ {
		if i == 20 || i == 230 {
			b.WriteString("\t_ = TargetWork()\n")
		} else {
			b.WriteString("\t_ = helper()\n")
		}
	}
	b.WriteString("\treturn 0\n}\n")
	mustWriteFile(t, filepath.Join(root, "long.go"), b.String())

	res := runCodeExec(ExecRequest{
		Cwd: root,
		Code: `({
			noText: fs.callers("TargetWork", "**/*.go"),
			withText: fs.callers("TargetWork", "**/*.go", { includeText: true }),
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	type callerItem struct {
		Caller    string `json:"caller"`
		StartLine int    `json:"startLine"`
		EndLine   int    `json:"endLine"`
		HitLines  []int  `json:"hitLines"`
		Text      string `json:"text"`
	}
	var got struct {
		NoText   []callerItem `json:"noText"`
		WithText []callerItem `json:"withText"`
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.NoText) != 1 || len(got.WithText) != 1 {
		t.Fatalf("expected 1 caller, got noText=%d withText=%d", len(got.NoText), len(got.WithText))
	}
	if c := got.NoText[0]; c.Caller != "BigCaller" || c.StartLine != 5 || c.EndLine != 257 || !slices.Equal(c.HitLines, []int{26, 236}) {
		t.Fatalf("noText: got %s (%d-%d) hits=%v, want BigCaller (5-257) hits=[26 236]", c.Caller, c.StartLine, c.EndLine, c.HitLines)
	}
	if c := got.WithText[0]; c.Caller != "BigCaller" || c.StartLine != 3 || c.EndLine != 202 || !slices.Equal(c.HitLines, []int{26, 236}) {
		t.Fatalf("withText: got %s (%d-%d) hits=%v, want BigCaller (3-202) hits=[26 236]", c.Caller, c.StartLine, c.EndLine, c.HitLines)
	}
	if got.NoText[0].Text != "" || got.WithText[0].Text == "" {
		t.Fatalf("unexpected text fields: noText=%q withTextLen=%d", got.NoText[0].Text, len(got.WithText[0].Text))
	}
}

func TestFormatFnResultTextBytes_Parity(t *testing.T) {
	samples := []struct {
		name string
		data string
	}{
		{name: "empty", data: ""},
		{name: "single_no_nl", data: "package main"},
		{name: "single_with_nl", data: "package main\n"},
		{name: "multi_no_trailing_nl", data: "line1\nline2\nline3"},
		{name: "multi_with_trailing_nl", data: "line1\nline2\nline3\n"},
		{name: "crlf", data: "a\r\nb\r\nc\r\n"},
		{name: "blank_lines", data: "\n\nfoo\n\n"},
	}

	ranges := [][2]int{
		{0, 1},
		{1, 0},
		{1, 1},
		{1, 2},
		{1, 3},
		{1, 10},
		{2, 2},
		{2, 4},
		{3, 3},
		{4, 5},
		{5, 6},
	}

	for _, s := range samples {
		lines := strings.Split(s.data, "\n")
		data := []byte(s.data)
		for _, r := range ranges {
			want := formatFnResultText(lines, r[0], r[1])
			got := formatFnResultTextBytes(data, r[0], r[1])
			if got != want {
				t.Fatalf("%s [%d..%d]:\ngot:  %q\nwant: %q", s.name, r[0], r[1], got, want)
			}
		}
	}

	// Also verify 5-digit line numbers (>= 10000).
	var big strings.Builder
	for i := range 10005 {
		fmt.Fprintf(&big, "line_%05d\n", i+1)
	}
	bigStr := big.String()
	bigLines := strings.Split(bigStr, "\n")
	bigBytes := []byte(bigStr)
	for _, r := range [][2]int{{9998, 10003}, {10000, 10006}} {
		want := formatFnResultText(bigLines, r[0], r[1])
		got := formatFnResultTextBytes(bigBytes, r[0], r[1])
		if got != want {
			t.Fatalf("big [%d..%d]:\ngot:  %q\nwant: %q", r[0], r[1], got, want)
		}
	}
}

func TestZeroCopyAndDeferredFormatting_CallersAndGrepFn(t *testing.T) {
	root := t.TempDir()

	// Create enough Go files to force worker scratch buffer reuse across files,
	// plus a malformed Go file (AST fallback), a top-level caller, and non-Go files.
	for i := range 12 {
		src := fmt.Sprintf(`package svc

type Worker%02d struct{}

func (w *Worker%02d) Run%02d(x int) int {
	// MATCH_TOKEN_%02d
	return TargetOp(x + %d)
}
`, i, i, i, i, i)
		mustWriteFile(t, filepath.Join(root, fmt.Sprintf("a_%02d.go", i)), src)
	}
	mustWriteFile(t, filepath.Join(root, "b_toplevel.go"), "package svc\n\nvar _ = TargetOp(42) // MATCH_TOKEN_TOP\n")
	mustWriteFile(t, filepath.Join(root, "c_malformed.go"), "package broken\nfunc BrokenFn( {\n\t// MATCH_TOKEN_MAL\n\tTargetOp(99)\n}\n")
	mustWriteFile(t, filepath.Join(root, "d_script.js"), "function jsCaller(x) {\n  // MATCH_TOKEN_JS\n  return TargetOp(x);\n}\n")
	mustWriteFile(t, filepath.Join(root, "e_py.py"), "def py_caller(x):\n    # MATCH_TOKEN_PY\n    return TargetOp(x)\n")
	mustWriteFile(t, filepath.Join(root, "f_staged.js"), "// disk placeholder without matches\n")

	// Stage edits (modify an existing Go file and create a new staged JS file) inside
	// code_exec, then run fs.callers(includeText: true), fs.callers(default), and fs.grepFn
	// both uncapped and capped (maxCount truncation).
	res := runCodeExec(ExecRequest{
		Cwd:    root,
		DryRun: true,
		Code: `
			fs.write("a_00.go", [
				"package svc",
				"",
				"type StagedSvc struct{}",
				"",
				"func (s *StagedSvc) StagedRun(x int) int {",
				"\t// MATCH_TOKEN_STAGED_GO",
				"\treturn TargetOp(x + 777)",
				"}",
				""
			].join("\n"));
			fs.write("f_staged.js", [
				"function stagedJsCaller(v) {",
				"  // MATCH_TOKEN_STAGED_JS",
				"  return TargetOp(v);",
				"}",
				""
			].join("\n"));

			var callersAll = fs.callers("TargetOp", "**/*", { includeText: true, maxCallers: 50 });
			var callersCap = fs.callers("TargetOp", "**/*", { includeText: true, maxCallers: 3 });
			var callersJSON = JSON.stringify(fs.callers("TargetOp", "b_toplevel.go"));
			var callersWithTextJSON = JSON.stringify(fs.callers("TargetOp", "a_00.go", { includeText: true }));

			var grepAll = fs.grepFn("MATCH_TOKEN_", "**/*", { maxFns: 30 });
			var grepCap = fs.grepFn("MATCH_TOKEN_", "**/*", { maxFns: 4 });

			({
				callersAll: callersAll,
				callersAllTrunc: callersAll.truncated,
				callersCap: callersCap,
				callersCapTrunc: callersCap.truncated,
				callersJSON: callersJSON,
				callersWithTextJSON: callersWithTextJSON,
				grepAll: grepAll,
				grepAllTrunc: grepAll.truncated,
				grepCap: grepCap,
				grepCapTrunc: grepCap.truncated,
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}

	type callerOut struct {
		File      string   `json:"file"`
		Caller    string   `json:"caller"`
		Receiver  string   `json:"receiver"`
		StartLine int      `json:"startLine"`
		EndLine   int      `json:"endLine"`
		HitLines  []int    `json:"hitLines"`
		Snippets  []string `json:"snippets"`
		Text      string   `json:"text"`
	}
	type grepFnOut struct {
		Found     bool   `json:"found"`
		File      string `json:"file"`
		Symbol    string `json:"symbol"`
		Receiver  string `json:"receiver"`
		Signature string `json:"signature"`
		StartLine int    `json:"startLine"`
		EndLine   int    `json:"endLine"`
		HitLines  []int  `json:"hitLines"`
		Truncated bool   `json:"truncated"`
		Text      string `json:"text"`
	}
	var got struct {
		CallersAll          []callerOut `json:"callersAll"`
		CallersAllTrunc     bool        `json:"callersAllTrunc"`
		CallersCap          []callerOut `json:"callersCap"`
		CallersCapTrunc     bool        `json:"callersCapTrunc"`
		CallersJSON         string      `json:"callersJSON"`
		CallersWithTextJSON string      `json:"callersWithTextJSON"`
		GrepAll             []grepFnOut `json:"grepAll"`
		GrepAllTrunc        bool        `json:"grepAllTrunc"`
		GrepCap             []grepFnOut `json:"grepCap"`
		GrepCapTrunc        bool        `json:"grepCapTrunc"`
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	// 12 Go files + b_toplevel.go + c_malformed.go + d_script.js + e_py.py + f_staged.js = 17
	if len(got.CallersAll) != 17 || got.CallersAllTrunc {
		t.Fatalf("callersAll: got len=%d trunc=%v, want 17 trunc=false", len(got.CallersAll), got.CallersAllTrunc)
	}
	if len(got.GrepAll) != 17 || got.GrepAllTrunc {
		t.Fatalf("grepAll: got len=%d trunc=%v, want 17 trunc=false", len(got.GrepAll), got.GrepAllTrunc)
	}

	// Verify truncation and deterministic prefix equivalence.
	if len(got.CallersCap) != 3 || !got.CallersCapTrunc {
		t.Fatalf("callersCap: got len=%d trunc=%v, want 3 trunc=true", len(got.CallersCap), got.CallersCapTrunc)
	}
	for i := range 3 {
		if got.CallersCap[i].File != got.CallersAll[i].File ||
			got.CallersCap[i].Caller != got.CallersAll[i].Caller ||
			got.CallersCap[i].Receiver != got.CallersAll[i].Receiver ||
			got.CallersCap[i].Text != got.CallersAll[i].Text {
			t.Fatalf("callersCap[%d] differs from callersAll[%d]:\ncap: %+v\nall: %+v", i, i, got.CallersCap[i], got.CallersAll[i])
		}
	}
	if len(got.GrepCap) != 4 || !got.GrepCapTrunc {
		t.Fatalf("grepCap: got len=%d trunc=%v, want 4 trunc=true", len(got.GrepCap), got.GrepCapTrunc)
	}
	for i := range 4 {
		if got.GrepCap[i].File != got.GrepAll[i].File ||
			got.GrepCap[i].Symbol != got.GrepAll[i].Symbol ||
			got.GrepCap[i].Receiver != got.GrepAll[i].Receiver ||
			got.GrepCap[i].Text != got.GrepAll[i].Text {
			t.Fatalf("grepCap[%d] differs from grepAll[%d]:\ncap: %+v\nall: %+v", i, i, got.GrepCap[i], got.GrepAll[i])
		}
	}

	// Verify staged Go file (a_00.go) reflects staged content, not disk content.
	if c0 := got.CallersAll[0]; c0.File != "a_00.go" || c0.Caller != "StagedRun" || c0.Receiver != "*StagedSvc" || !strings.Contains(c0.Text, "TargetOp(x + 777)") {
		t.Fatalf("staged Go caller mismatch: %+v", c0)
	}
	if g0 := got.GrepAll[0]; g0.File != "a_00.go" || g0.Symbol != "StagedRun" || g0.Receiver != "*StagedSvc" || !strings.Contains(g0.Text, "MATCH_TOKEN_STAGED_GO") {
		t.Fatalf("staged Go grepFn mismatch: %+v", g0)
	}

	// Verify uncorrupted cloned symbols/receivers across all 11 disk Go files.
	for i := 1; i < 12; i++ {
		wantFile := fmt.Sprintf("a_%02d.go", i)
		wantSym := fmt.Sprintf("Run%02d", i)
		wantRecv := fmt.Sprintf("*Worker%02d", i)
		wantNeedle := fmt.Sprintf("MATCH_TOKEN_%02d", i)
		c := got.CallersAll[i]
		if c.File != wantFile || c.Caller != wantSym || c.Receiver != wantRecv || !strings.Contains(c.Text, wantNeedle) {
			t.Fatalf("disk Go caller[%d] mismatch: %+v", i, c)
		}
		g := got.GrepAll[i]
		if g.File != wantFile || g.Symbol != wantSym || g.Receiver != wantRecv || !strings.Contains(g.Text, wantNeedle) {
			t.Fatalf("disk Go grepFn[%d] mismatch: %+v", i, g)
		}
	}

	// Verify top-level, malformed Go, JS, Python, and staged JS entries.
	if c := got.CallersAll[12]; c.File != "b_toplevel.go" || c.Caller != "<top-level>" || !strings.Contains(c.Text, "TargetOp(42)") {
		t.Fatalf("top-level caller mismatch: %+v", c)
	}
	if c := got.CallersAll[13]; c.File != "c_malformed.go" || c.Caller != "BrokenFn" || !strings.Contains(c.Text, "TargetOp(99)") {
		t.Fatalf("malformed Go caller mismatch: %+v", c)
	}
	if c := got.CallersAll[14]; c.File != "d_script.js" || c.Caller != "jsCaller" || !strings.Contains(c.Text, "MATCH_TOKEN_JS") {
		t.Fatalf("JS caller mismatch: %+v", c)
	}
	if c := got.CallersAll[15]; c.File != "e_py.py" || c.Caller != "py_caller" || !strings.Contains(c.Text, "MATCH_TOKEN_PY") {
		t.Fatalf("Python caller mismatch: %+v", c)
	}
	if c := got.CallersAll[16]; c.File != "f_staged.js" || c.Caller != "stagedJsCaller" || !strings.Contains(c.Text, "MATCH_TOKEN_STAGED_JS") {
		t.Fatalf("staged JS caller mismatch: %+v", c)
	}
	if g := got.GrepAll[16]; g.File != "f_staged.js" || g.Symbol != "stagedJsCaller" || !strings.Contains(g.Text, "MATCH_TOKEN_STAGED_JS") {
		t.Fatalf("staged JS grepFn mismatch: %+v", g)
	}

	// Verify JSON.stringify omitempty and no HTML-escaping of "<top-level>".
	if strings.Contains(got.CallersJSON, `"receiver"`) || strings.Contains(got.CallersJSON, `"text"`) {
		t.Fatalf("expected empty receiver/text omitted in JSON.stringify: %s", got.CallersJSON)
	}
	if !strings.Contains(got.CallersJSON, `"caller":"<top-level>"`) {
		t.Fatalf("expected unescaped <top-level> in JSON.stringify, got: %s", got.CallersJSON)
	}
	if !strings.Contains(got.CallersWithTextJSON, `"receiver":"*StagedSvc"`) || !strings.Contains(got.CallersWithTextJSON, `"text":`) {
		t.Fatalf("expected receiver and text present in includeText JSON.stringify, got: %s", got.CallersWithTextJSON)
	}
}

func TestDeferredFormat_NoDoubleQuotaChargeAndMissingFileSafe(t *testing.T) {
	root := t.TempDir()
	content := "package p\n\nfunc Caller() {\n\t// NEEDLE\n\tTarget()\n}\n"
	p := filepath.Join(root, "a.go")
	mustWriteFile(t, p, content)

	sb := &sandbox{
		ctx:    context.Background(),
		root:   root,
		staged: make(map[string][]byte),
		ledger: &execLedger{},
	}

	entries, _, err := sb.walkEntries("**/*.go", 100, nil)
	if err != nil || len(entries) != 1 {
		t.Fatalf("walkEntries: len=%d err=%v", len(entries), err)
	}

	// Pass 1: scan charges quota once.
	var skipped atomic.Int64
	data1, scratch, ok, err := sb.readEntryForScan(entries[0], nil, &skipped)
	if err != nil || !ok || len(data1) != len(content) {
		t.Fatalf("readEntryForScan: ok=%v len=%d err=%v", ok, len(data1), err)
	}
	afterScan := maxReadBytesPerExec - sb.ledger.remainingReadBytes()
	if afterScan != int64(len(content)) {
		t.Fatalf("expected charged=%d after scan, got %d", len(content), afterScan)
	}

	// Pass 2: deferred format re-read must NOT charge quota again.
	data2, scratch, ok := sb.readEntryForDeferredFormat(entries[0], scratch)
	if !ok || string(data2) != content {
		t.Fatalf("readEntryForDeferredFormat: ok=%v data=%q", ok, string(data2))
	}
	if afterFormat := maxReadBytesPerExec - sb.ledger.remainingReadBytes(); afterFormat != afterScan {
		t.Fatalf("readEntryForDeferredFormat double-charged readQuota: before=%d after=%d", afterScan, afterFormat)
	}

	// Missing file on second read must return ok=false without panicking.
	missingEntry := walkedFile{rel: "missing.go", abs: filepath.Join(root, "missing.go"), verified: true}
	dataMissing, _, okMissing := sb.readEntryForDeferredFormat(missingEntry, scratch)
	if okMissing || dataMissing != nil {
		t.Fatalf("expected missing file to return ok=false, got ok=%v len=%d", okMissing, len(dataMissing))
	}
}

func TestCallers_LazySeenMapNestedClosuresAndIncludeText(t *testing.T) {
	root := t.TempDir()

	// 1. Go file with 12 distinct callers (> lazySeenMapThreshold=8):
	//    - single-hit callers
	//    - multi-hit caller with 4 hits (verifying HitLines keeps all 4 while Snippets caps at 3)
	var goSrc strings.Builder
	goSrc.WriteString("package callers\n\nfunc Target() {}\n\n")
	for i := range 12 {
		if i == 0 {
			goSrc.WriteString("func SingleHit() {\n\tTarget()\n}\n\n")
		} else if i == 1 {
			goSrc.WriteString("func MultiHit() {\n\tTarget()\n\tTarget()\n\tTarget()\n\tTarget()\n}\n\n")
		} else {
			fmt.Fprintf(&goSrc, "func Caller%02d() {\n\t// GREP_NEEDLE\n\tTarget()\n}\n\n", i)
		}
	}
	mustWriteFile(t, filepath.Join(root, "many.go"), goSrc.String())

	// 2. TypeScript file with nested closures that revisit an outer caller,
	//    plus >8 distinct callers to exercise lazy map promotion on non-Go files.
	var tsSrc strings.Builder
	tsSrc.WriteString("export function outerRevisit() {\n")
	tsSrc.WriteString("  Target(1);\n")
	tsSrc.WriteString("  const inner = () => {\n")
	tsSrc.WriteString("    Target(2);\n")
	tsSrc.WriteString("  };\n")
	tsSrc.WriteString("  Target(3);\n")
	tsSrc.WriteString("  return inner;\n")
	tsSrc.WriteString("}\n\n")
	for i := range 10 {
		fmt.Fprintf(&tsSrc, "export function tsCaller%02d() {\n  // GREP_NEEDLE\n  Target(%d);\n}\n\n", i, i+10)
	}
	mustWriteFile(t, filepath.Join(root, "nested.ts"), tsSrc.String())

	res := runCodeExec(ExecRequest{
		Cwd:    root,
		DryRun: true,
		Code: `
			var goDefault = fs.callers("Target", "many.go", { maxCallers: 30 });
			var goWithText = fs.callers("Target", "many.go", { maxCallers: 30, includeText: true });
			var tsDefault = fs.callers("Target", "nested.ts", { maxCallers: 30 });
			var tsWithText = fs.callers("Target", "nested.ts", { maxCallers: 30, includeText: true });
			var grepGo = fs.grepFn("GREP_NEEDLE", "many.go", { maxFns: 20 });
			var grepTS = fs.grepFn("GREP_NEEDLE", "nested.ts", { maxFns: 20 });
			({
				goDefault: goDefault,
				goWithText: goWithText,
				tsDefault: tsDefault,
				tsWithText: tsWithText,
				grepGo: grepGo,
				grepTS: grepTS,
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}

	type callerOut struct {
		File      string   `json:"file"`
		Caller    string   `json:"caller"`
		StartLine int      `json:"startLine"`
		EndLine   int      `json:"endLine"`
		HitLines  []int    `json:"hitLines"`
		Snippets  []string `json:"snippets"`
		Text      string   `json:"text"`
	}
	type grepFnOut struct {
		Symbol   string `json:"symbol"`
		HitLines []int  `json:"hitLines"`
	}
	var got struct {
		GoDefault  []callerOut `json:"goDefault"`
		GoWithText []callerOut `json:"goWithText"`
		TSDefault  []callerOut `json:"tsDefault"`
		TSWithText []callerOut `json:"tsWithText"`
		GrepGo     []grepFnOut `json:"grepGo"`
		GrepTS     []grepFnOut `json:"grepTS"`
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	// Verify 12 Go callers (> 8 threshold).
	if len(got.GoDefault) != 12 || len(got.GoWithText) != 12 {
		t.Fatalf("Go callers count mismatch: default=%d withText=%d, want 12", len(got.GoDefault), len(got.GoWithText))
	}
	if got.GoDefault[0].Caller != "SingleHit" || len(got.GoDefault[0].HitLines) != 1 || len(got.GoDefault[0].Snippets) != 1 {
		t.Fatalf("SingleHit mismatch: %+v", got.GoDefault[0])
	}
	if got.GoDefault[1].Caller != "MultiHit" || len(got.GoDefault[1].HitLines) != 4 || len(got.GoDefault[1].Snippets) != 3 {
		t.Fatalf("MultiHit mismatch (want 4 hitLines, 3 snippets): %+v", got.GoDefault[1])
	}
	// Exact bounds when includeText=false vs ±2 context padding when includeText=true.
	if got.GoDefault[0].Text != "" {
		t.Fatalf("expected empty text for includeText=false, got %q", got.GoDefault[0].Text)
	}
	if got.GoDefault[0].StartLine != 5 || got.GoDefault[0].EndLine != 7 {
		t.Fatalf("SingleHit exact bounds mismatch: got %d..%d, want 5..7", got.GoDefault[0].StartLine, got.GoDefault[0].EndLine)
	}
	if got.GoWithText[0].Text == "" || got.GoWithText[0].StartLine != 3 || got.GoWithText[0].EndLine != 9 {
		t.Fatalf("SingleHit includeText bounds/text mismatch: %+v", got.GoWithText[0])
	}
	if !slices.Equal(got.GoDefault[1].HitLines, got.GoWithText[1].HitLines) || !slices.Equal(got.GoDefault[1].Snippets, got.GoWithText[1].Snippets) {
		t.Fatalf("MultiHit hitLines/snippets differ between includeText modes:\ndefault:  %+v\nwithText: %+v", got.GoDefault[1], got.GoWithText[1])
	}
	for i := 2; i < 12; i++ {
		wantName := fmt.Sprintf("Caller%02d", i)
		if got.GoDefault[i].Caller != wantName || got.GoWithText[i].Caller != wantName {
			t.Fatalf("Go caller[%d] mismatch: default=%q withText=%q want=%q", i, got.GoDefault[i].Caller, got.GoWithText[i].Caller, wantName)
		}
	}

	// Verify TS nested closure revisiting outerRevisit + 10 extra callers (12 total > 8 threshold).
	if len(got.TSDefault) != 12 || len(got.TSWithText) != 12 {
		t.Fatalf("TS callers count mismatch: default=%d withText=%d, want 12", len(got.TSDefault), len(got.TSWithText))
	}
	outer := got.TSDefault[0]
	if outer.Caller != "outerRevisit" || !slices.Equal(outer.HitLines, []int{2, 6}) || len(outer.Snippets) != 2 {
		t.Fatalf("outerRevisit mismatch (expected hits at lines 2 and 6): %+v", outer)
	}
	inner := got.TSDefault[1]
	if inner.Caller != "inner" || !slices.Equal(inner.HitLines, []int{4}) || len(inner.Snippets) != 1 {
		t.Fatalf("inner closure mismatch (expected hit at line 4): %+v", inner)
	}
	if !slices.Equal(got.TSWithText[0].HitLines, []int{2, 6}) || got.TSWithText[0].Text == "" {
		t.Fatalf("outerRevisit includeText mismatch: %+v", got.TSWithText[0])
	}
	for i := range 10 {
		wantName := fmt.Sprintf("tsCaller%02d", i)
		if got.TSDefault[i+2].Caller != wantName {
			t.Fatalf("TS caller[%d] mismatch: got %q want %q", i+2, got.TSDefault[i+2].Caller, wantName)
		}
	}

	// Verify fs.grepFn also handles >8 distinct functions in one file.
	if len(got.GrepGo) != 10 {
		t.Fatalf("grepGo len=%d, want 10", len(got.GrepGo))
	}
	if len(got.GrepTS) != 10 {
		t.Fatalf("grepTS len=%d, want 10", len(got.GrepTS))
	}
}

func TestCallers_InlineSpillTopLevelWindowsAndJSViews(t *testing.T) {
	root := t.TempDir()

	// 1. Go file with >4 hits in a single function (spills inline [4]int to heap while capping snippets at 3)
	//    and a same-line definition that must be skipped by advancing defIdx.
	goSrc := strings.Join([]string{
		"package spill",
		"",
		"func Helper() {}; func Target() {}",
		"",
		"func SixHits() {",
		"\tTarget(1)",
		"\tTarget(2)",
		"\tTarget(3)",
		"\tTarget(4)",
		"\tTarget(5)",
		"\tTarget(6)",
		"}",
		"",
	}, "\n")
	mustWriteFile(t, filepath.Join(root, "spill.go"), goSrc)

	// 2. JS file with top-level calls in the same ±15 window (lines 2 & 3, both clamped to 1..17/18 -> distinct windows
	//    except in a short file, plus far-apart top-level calls separated by a function).
	var topSrc strings.Builder
	topSrc.WriteString("// header\n")
	topSrc.WriteString("Target('top1');\n")
	topSrc.WriteString("function middle() {\n  Target('mid');\n}\n")
	for range 40 {
		topSrc.WriteString("const pad = 0;\n")
	}
	topSrc.WriteString("Target('top2');\n")
	mustWriteFile(t, filepath.Join(root, "top.js"), topSrc.String())

	// Short JS file where two top-level hits separated by a function share the exact same [1..end] window.
	shortTop := strings.Join([]string{
		"Target('a');",
		"function mid() {",
		"  Target('mid');",
		"}",
		"Target('b');",
	}, "\n")
	mustWriteFile(t, filepath.Join(root, "short_top.js"), shortTop)

	res := runCodeExec(ExecRequest{
		Cwd:      root,
		ReadOnly: true,
		Code: `
			const spill = fs.callers("Target", "spill.go");
			const sameHitLines = spill[0].hitLines === spill[0].hitLines;
			const sameSnippets = spill[0].snippets === spill[0].snippets;
			const rawJSON = JSON.stringify(spill);
			spill[0].hitLines.push(999);
			spill[0].snippets.push("extra");

			const top = fs.callers("Target", "top.js");
			const shortTop = fs.callers("Target", "short_top.js");
			({
				sameHitLines,
				sameSnippets,
				rawJSON,
				spill,
				top,
				shortTop,
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}

	m := res.Result.(map[string]any)
	if m["sameHitLines"] != true || m["sameSnippets"] != true {
		t.Fatalf("expected lazy slice identity on []callerEntry, got %#v", m)
	}
	rawJSON := m["rawJSON"].(string)
	if strings.Contains(rawJSON, `"receiver"`) || strings.Contains(rawJSON, `"text"`) {
		t.Fatalf("expected empty receiver/text omitted in JSON.stringify, got %s", rawJSON)
	}
	if !strings.Contains(rawJSON, `"hitLines":[6,7,8,9,10,11]`) {
		t.Fatalf("expected all 6 spilled hitLines in rawJSON, got %s", rawJSON)
	}

	type callerOut struct {
		Caller    string   `json:"caller"`
		StartLine int      `json:"startLine"`
		EndLine   int      `json:"endLine"`
		HitLines  []int    `json:"hitLines"`
		Snippets  []string `json:"snippets"`
	}
	var parsed struct {
		Spill    []callerOut `json:"spill"`
		Top      []callerOut `json:"top"`
		ShortTop []callerOut `json:"shortTop"`
	}
	b, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Spill) != 1 || parsed.Spill[0].Caller != "SixHits" {
		t.Fatalf("expected only SixHits caller (same-line Target def skipped), got %+v", parsed.Spill)
	}
	if !slices.Equal(parsed.Spill[0].HitLines, []int{6, 7, 8, 9, 10, 11, 999}) {
		t.Fatalf("expected 6 spilled hitLines + pushed 999, got %+v", parsed.Spill[0].HitLines)
	}
	if len(parsed.Spill[0].Snippets) != 4 || parsed.Spill[0].Snippets[3] != "extra" {
		t.Fatalf("expected 3 capped snippets + pushed 'extra', got %+v", parsed.Spill[0].Snippets)
	}
	// top.js should produce 3 distinct entries: <top-level> (line 2), middle (line 4), <top-level> (line 46).
	if len(parsed.Top) != 3 || parsed.Top[0].Caller != "<top-level>" || parsed.Top[1].Caller != "middle" || parsed.Top[2].Caller != "<top-level>" {
		t.Fatalf("expected 3 distinct entries in top.js, got %+v", parsed.Top)
	}
	// short_top.js should deduplicate the two <top-level> hits sharing [1..5] even across middle function.
	if len(parsed.ShortTop) != 2 || parsed.ShortTop[0].Caller != "<top-level>" || !slices.Equal(parsed.ShortTop[0].HitLines, []int{1, 5}) || parsed.ShortTop[1].Caller != "mid" {
		t.Fatalf("expected deduplicated <top-level> [1,5] + mid in short_top.js, got %+v", parsed.ShortTop)
	}
}

