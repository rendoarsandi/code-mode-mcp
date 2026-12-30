package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/parser"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTargetedReadsStagedIsolation(t *testing.T) {
	tmp := t.TempDir()

	diskGo := "package demo\n\n" + strings.Repeat("// disk filler line for pool reuse\n", 120) +
		"type DiskSvc struct{}\n\nfunc (d *DiskSvc) DiskMethod() int {\n\treturn 99\n}\n"
	diskJSON := `{"source":"disk","items":[1,2,3,4,5],"padding":"` + strings.Repeat("Z", 4096) + `"}`

	stagedGo := "package demo\n\ntype StagedSvc struct{}\n\nfunc (s *StagedSvc) StagedMethod() string {\n\treturn \"staged-original\"\n}\n"
	stagedJSON := `{"source":"staged","token":"keep-intact"}`

	if err := os.WriteFile(filepath.Join(tmp, "disk.go"), []byte(diskGo), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "disk.json"), []byte(diskJSON), 0644); err != nil {
		t.Fatal(err)
	}

	// Verify via dryRun code_exec that fs.readFn, fs.readFnAt, fs.symbols, and fs.json
	// on staged files followed by disk reads never corrupt the staged buffers.
	res := runCodeExec(ExecRequest{
		Cwd:    tmp,
		DryRun: true,
		Vars: map[string]any{
			"stagedGo":   stagedGo,
			"stagedJSON": stagedJSON,
		},
		Code: `
			fs.write("staged.go", vars.stagedGo);
			fs.write("staged.json", vars.stagedJSON);

			const sFn1 = fs.readFn("staged.go", "StagedMethod");
			const sAt1 = fs.readFnAt("staged.go", 6);
			const sSyms1 = fs.symbols("staged.go");
			const sJson1 = fs.json("staged.json");

			// Repeatedly read un-staged disk files to exercise scanScratchPool reuse.
			for (let i = 0; i < 4; i++) {
				const dFn = fs.readFn("disk.go", "DiskMethod");
				const dAt = fs.readFnAt("disk.go", 126);
				const dSyms = fs.symbols("disk.go");
				const dJson = fs.json("disk.json");
				if (!dFn.found || !dAt.found || dSyms.length === 0 || dJson.source !== "disk") {
					throw new Error("disk read failed at iter " + i);
				}
			}

			const stagedGoAfter = fs.read("staged.go");
			const stagedJSONAfter = fs.read("staged.json");
			({
				sFnFound: sFn1.found,
				sAtFound: sAt1.found,
				sSymsLen: sSyms1.length,
				sJsonToken: sJson1.token,
				goIntact: stagedGoAfter === vars.stagedGo,
				jsonIntact: stagedJSONAfter === vars.stagedJSON,
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("staged isolation script failed: %s", res.Error)
	}
	m, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T: %#v", res.Result, res.Result)
	}
	if m["sFnFound"] != true || m["sAtFound"] != true || m["sJsonToken"] != "keep-intact" || m["goIntact"] != true || m["jsonIntact"] != true {
		t.Fatalf("unexpected staged isolation result: %#v", m)
	}

	// Also verify directly at sandbox.readFileBytesInto level that staged slice is never
	// returned as scratch and its backing bytes remain unchanged after disk reads.
	sb := &sandbox{
		root:   tmp,
		staged: make(map[string][]byte),
		ledger: newExecLedger(),
	}
	stagedAbs := filepath.Join(tmp, "staged.go")
	origBytes := []byte(stagedGo)
	sb.staged[stagedAbs] = origBytes

	scratchPtr := getScanScratch()
	defer putScanScratch(scratchPtr)

	data, scratch, err := sb.readFileBytesInto(stagedAbs, *scratchPtr)
	if err != nil {
		t.Fatalf("readFileBytesInto(staged) err: %v", err)
	}
	if !bytes.Equal(data, []byte(stagedGo)) {
		t.Fatalf("staged data mismatch")
	}
	if len(scratch) > 0 && &scratch[0] == &origBytes[0] {
		t.Fatalf("readFileBytesInto returned staged slice as scratch buffer")
	}
	*scratchPtr = scratch

	diskAbs := filepath.Join(tmp, "disk.go")
	diskData, diskScratch, err := sb.readFileBytesInto(diskAbs, *scratchPtr)
	*scratchPtr = diskScratch
	if err != nil {
		t.Fatalf("readFileBytesInto(disk) err: %v", err)
	}
	if !bytes.Equal(diskData, []byte(diskGo)) {
		t.Fatalf("disk data mismatch")
	}
	if !bytes.Equal(sb.staged[stagedAbs], []byte(stagedGo)) {
		t.Fatalf("staged buffer mutated after disk read")
	}
}

func TestFSSymbolsLazyJSParity(t *testing.T) {
	tmp := t.TempDir()
	src := `package sample

type Client struct{}

func TopLevel() int {
	return 1
}

func (c *Client) Fetch(id string) error {
	return nil
}
`
	if err := os.WriteFile(filepath.Join(tmp, "sample.go"), []byte(src), 0644); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			const syms = fs.symbols("sample.go");
			const isArr = Array.isArray(syms);
			const sameRef = syms[0] === syms[0];
			const fnSym = syms.find(s => s.name === "TopLevel");
			const methSym = syms.find(s => s.name === "Fetch");

			const fnKeys = Object.keys(fnSym);
			const methKeys = Object.keys(methSym);
			const fnHasRecv = "receiver" in fnSym;
			const fnHasSig = "signature" in fnSym;
			const fnHasName = "name" in fnSym;
			const methHasRecv = "receiver" in methSym;
			const jsonBefore = JSON.stringify(syms);

			// Mutate and delete properties on lazy view.
			fnSym.name = "TopLevelRenamed";
			fnSym.extra = 42;
			delete fnSym.kind;
			const fnKeysAfter = Object.keys(fnSym);
			const fnHasKindAfter = "kind" in fnSym;
			const fnHasExtraAfter = "extra" in fnSym;
			const jsonAfter = JSON.stringify(fnSym);

			({
				isArr,
				sameRef,
				fnKeys,
				methKeys,
				fnHasRecv,
				fnHasSig,
				fnHasName,
				methHasRecv,
				jsonBefore,
				fnKeysAfter,
				fnHasKindAfter,
				fnHasExtraAfter,
				jsonAfter,
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("fs.symbols JS parity test failed: %s", res.Error)
	}
	m, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", res.Result)
	}
	if m["isArr"] != true {
		t.Fatalf("Array.isArray(syms) = %v, want true", m["isArr"])
	}
	if m["sameRef"] != true {
		t.Fatalf("syms[0] === syms[0] = %v, want true", m["sameRef"])
	}
	if m["fnHasRecv"] != false || m["fnHasSig"] != false || m["fnHasName"] != true || m["methHasRecv"] != true {
		t.Fatalf("unexpected 'in' checks: %#v", m)
	}
	jsonBefore, _ := m["jsonBefore"].(string)
	if strings.Contains(jsonBefore, `"receiver":""`) || strings.Contains(jsonBefore, `"signature":""`) {
		t.Fatalf("JSON.stringify should omit empty receiver/signature, got: %s", jsonBefore)
	}
	if !strings.Contains(jsonBefore, `"receiver":"*Client"`) {
		t.Fatalf("JSON.stringify missing method receiver, got: %s", jsonBefore)
	}
	if m["fnHasKindAfter"] != false || m["fnHasExtraAfter"] != true {
		t.Fatalf("delete/set checks failed: %#v", m)
	}
	jsonAfter, _ := m["jsonAfter"].(string)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonAfter), &parsed); err != nil {
		t.Fatalf("unmarshal jsonAfter: %v", err)
	}
	if parsed["name"] != "TopLevelRenamed" || parsed["extra"] != float64(42) {
		t.Fatalf("unexpected mutated JSON: %s", jsonAfter)
	}
	if _, exists := parsed["kind"]; exists {
		t.Fatalf("deleted key 'kind' still present in JSON: %s", jsonAfter)
	}
}

func TestFSSymbolsCompactFormatting(t *testing.T) {
	tmp := t.TempDir()
	src := `package fmtpkg

type Svc struct{}

func (s *Svc) Run() {}
func (s *Svc) Start() {}
func (s *Svc) Stop() {}
func (s *Svc) Reload() {}
func (s *Svc) Status() {}
func (s *Svc) HealthCheck() {}

func Helper() {}
`
	if err := os.WriteFile(filepath.Join(tmp, "svc.go"), []byte(src), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Direct return of fs.symbols(path) renders via searchSliceSymbols plain-text formatting.
	resDirect := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code:     `fs.symbols("svc.go")`,
	})
	if resDirect.Error != "" {
		t.Fatalf("direct fs.symbols failed: %s", resDirect.Error)
	}
	txtDirect := formatExecResult(resDirect)
	if !strings.Contains(txtDirect, "method *Svc.Run L5") || !strings.Contains(txtDirect, "func Helper L12") {
		t.Fatalf("expected searchSliceSymbols plain-text output for direct return, got:\n%s", txtDirect)
	}
	if strings.Contains(txtDirect, `"endLine"`) {
		t.Fatalf("expected compact plain-text output, not JSON, got:\n%s", txtDirect)
	}

	// 2. Top-level result map containing fs.symbols(path) also renders via searchSliceSymbols.
	resMap := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code:     `({ syms: fs.symbols("svc.go") })`,
	})
	if resMap.Error != "" {
		t.Fatalf("map fs.symbols failed: %s", resMap.Error)
	}
	txtMap := formatExecResult(resMap)
	if !strings.Contains(txtMap, "method *Svc.Run L5") || !strings.Contains(txtMap, "func Helper L12") {
		t.Fatalf("expected searchSliceSymbols plain-text output inside top-level map, got:\n%s", txtMap)
	}

	// 3. Mutated fs.symbols array (valid symbol field edit -> mixed []any) still renders cleanly via searchSliceSymbols.
	resMutValid := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			const syms = fs.symbols("svc.go");
			syms[0].name = "RenamedSvc";
			syms;
		`,
	})
	if resMutValid.Error != "" {
		t.Fatalf("mutated valid fs.symbols failed: %s", resMutValid.Error)
	}
	txtMutValid := formatExecResult(resMutValid)
	if !strings.Contains(txtMutValid, "type RenamedSvc L3") || !strings.Contains(txtMutValid, "method *Svc.Run L5") {
		t.Fatalf("expected mutated fs.symbols with valid keys to render via searchSliceSymbols, got:\n%s", txtMutValid)
	}

	// 4. Mutated fs.symbols array with extra custom key falls back cleanly to JSON without losing data.
	resMutExtra := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			const syms = fs.symbols("svc.go");
			syms[0].note = "custom-tag";
			syms;
		`,
	})
	if resMutExtra.Error != "" {
		t.Fatalf("mutated extra fs.symbols failed: %s", resMutExtra.Error)
	}
	txtMutExtra := formatExecResult(resMutExtra)
	if !strings.Contains(txtMutExtra, `"note":"custom-tag"`) {
		t.Fatalf("expected JSON fallback preserving custom key, got:\n%s", txtMutExtra)
	}

	// 5. Direct unit tests for extractSearchSliceUnchecked with []symbolInfo, []*symbolInfo, and mixed []any.
	sym1 := symbolInfo{Name: "A", Kind: "func", Line: 1, EndLine: 2}
	sym2 := symbolInfo{Name: "B", Kind: "method", Receiver: "*T", Line: 4, EndLine: 8}
	symMap := map[string]any{"name": "C", "kind": "type", "line": 10, "endLine": 12}

	cases := []struct {
		name string
		in   any
		want int
		ok   bool
	}{
		{"[]symbolInfo", []symbolInfo{sym1, sym2}, 2, true},
		{"empty []symbolInfo", []symbolInfo{}, 0, false},
		{"[]*symbolInfo", []*symbolInfo{&sym1, &sym2}, 2, true},
		{"[]*symbolInfo with nil", []*symbolInfo{&sym1, nil}, 0, false},
		{"[]any symbolInfo first + map", []any{sym1, &sym2, symMap}, 3, true},
		{"[]any map first + symbolInfo", []any{symMap, sym1, &sym2}, 3, true},
		{"[]any map first + nil *symbolInfo", []any{symMap, (*symbolInfo)(nil)}, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ss, ok := extractSearchSliceUnchecked(tc.in)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && (ss.kind != searchSliceSymbols || len(ss.symbols) != tc.want) {
				t.Fatalf("got kind=%v len=%d, want searchSliceSymbols len=%d", ss.kind, len(ss.symbols), tc.want)
			}
		})
	}
}

func TestGoDeclScannerPointerReceivers(t *testing.T) {
	// 1. Compare parseReceiverType directly against formatGoReceiverType on all required forms.
	exprs := []string{
		"*Client",
		"* Client",
		"* /* c */ Client",
		"*Map[K, V]",
		"*pkg.Client",
		"**T",
		"** Client",
		"*Outer[Inner[K], *V]",
	}
	for _, exprSrc := range exprs {
		t.Run(exprSrc, func(t *testing.T) {
			astExpr, err := parser.ParseExpr(exprSrc)
			if err != nil {
				t.Fatalf("parser.ParseExpr(%q): %v", exprSrc, err)
			}
			want := formatGoReceiverType(astExpr)

			var g goDeclScanner
			g.src = exprSrc
			g.line = 1
			g.next()
			got, ok := g.parseReceiverType()
			if !ok {
				t.Fatalf("parseReceiverType(%q) failed", exprSrc)
			}
			if got != want {
				t.Fatalf("parseReceiverType(%q) = %q, want %q", exprSrc, got, want)
			}
		})
	}

	// 2. Compare full Go file symbol extraction between fast scanner and AST fallback.
	goSrc := `package recvtest

type Client struct{}
type Map[K comparable, V any] struct{}

func (c *Client) Contiguous() {}
func (c * Client) Spaced() {}
func (c * /* c */ Client) Commented() {}
func (m *Map[K, V]) Generic() {}
`
	astSyms, ok := extractGoSymbolsAST("recv.go", goSrc)
	if !ok {
		t.Fatalf("extractGoSymbolsAST failed")
	}
	fastSyms := extractSymbolsFromBytesInto("recv.go", []byte(goSrc), nil)
	if len(fastSyms) != len(astSyms) {
		t.Fatalf("symbol count mismatch: fast=%d ast=%d", len(fastSyms), len(astSyms))
	}
	for i := range astSyms {
		if fastSyms[i] != astSyms[i] {
			t.Fatalf("symbol[%d] mismatch: fast=%+v ast=%+v", i, fastSyms[i], astSyms[i])
		}
	}
}

func make48KBGoBenchFile() string {
	var b strings.Builder
	b.Grow(50 * 1024)
	b.WriteString("package benchpkg\n\ntype Service struct {\n\tcount int\n}\n\n")
	for i := 0; b.Len() < 48*1024; i++ {
		fmt.Fprintf(&b, "func (s *Service) Method%03d(x int) int {\n\tif x < 0 {\n\t\treturn s.count - x\n\t}\n\treturn s.count + x + %d\n}\n\n", i, i)
	}
	return b.String()
}

func BenchmarkFSReadFn(b *testing.B) {
	tmp := b.TempDir()
	src := make48KBGoBenchFile()
	for i := 0; i < 10; i++ {
		if err := os.WriteFile(filepath.Join(tmp, fmt.Sprintf("f%d.go", i)), []byte(src), 0644); err != nil {
			b.Fatal(err)
		}
	}
	code := `
		let found = 0;
		for (let i = 0; i < 10; i++) {
			const r = fs.readFn("f" + i + ".go", "Method050");
			if (r.found) found++;
		}
		found;
	`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, Code: code})
		if res.Error != "" {
			b.Fatal(res.Error)
		}
	}
}

func BenchmarkFSReadFnAt(b *testing.B) {
	tmp := b.TempDir()
	src := make48KBGoBenchFile()
	for i := 0; i < 10; i++ {
		if err := os.WriteFile(filepath.Join(tmp, fmt.Sprintf("f%d.go", i)), []byte(src), 0644); err != nil {
			b.Fatal(err)
		}
	}
	code := `
		let found = 0;
		for (let i = 0; i < 10; i++) {
			const r = fs.readFnAt("f" + i + ".go", 350);
			if (r.found) found++;
		}
		found;
	`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, Code: code})
		if res.Error != "" {
			b.Fatal(res.Error)
		}
	}
}

func BenchmarkFSSymbols(b *testing.B) {
	tmp := b.TempDir()
	src := make48KBGoBenchFile()
	for i := 0; i < 10; i++ {
		if err := os.WriteFile(filepath.Join(tmp, fmt.Sprintf("f%d.go", i)), []byte(src), 0644); err != nil {
			b.Fatal(err)
		}
	}
	code := `
		let total = 0;
		for (let i = 0; i < 10; i++) {
			const syms = fs.symbols("f" + i + ".go");
			total += syms.length;
		}
		total;
	`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := runCodeExec(ExecRequest{Cwd: tmp, ReadOnly: true, Code: code})
		if res.Error != "" {
			b.Fatal(res.Error)
		}
	}
}
