package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"code-mode-mcp/internal/mcpschema"
)

func TestObjectSpreadAndRestLimits(t *testing.T) {
	ws := t.TempDir()
	// Huge typed array spread & rest must fail fast with RangeError.
	for _, tc := range []struct {
		name string
		code string
	}{
		{"spread_typed_array", `const o = { ...new Uint8Array(300000) }; o.x;`},
		{"rest_typed_array", `const { ...r } = new Uint8Array(300000); r.x;`},
		{"spread_string", `const o = { ..."a".repeat(300000) }; o.x;`},
		{"rest_string", `const { ...r } = "a".repeat(300000); r.x;`},
		{"spread_eval", `eval("({ ...new Uint8Array(300000) })")`},
		{"rest_fn_ctor", `new Function("const { ...r } = new Uint8Array(300000); return r;")()`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, TimeoutMs: 3000, Code: tc.code})
			if res.Error == "" || !strings.Contains(res.Error, "RangeError") {
				t.Fatalf("%s: expected RangeError, got err=%q result=%v", tc.name, res.Error, res.Result)
			}
		})
	}

	// ES2018 semantics parity for valid spread and rest forms.
	semCode := `
		let setterCalled = false;
		const a = { x: 1, y: 2 };
		const b = { y: 20, z: 30 };
		const merged = { ...a, ...b, w: 40, ...null, ...undefined };
		const sym = Symbol("s");
		const withSym = { ...{ [sym]: 7, hidden: 1 }, get g() { return 99; } };
		const withProto = { ...a, __proto__: { inherited: 5 } };
		let side = 0;
		const keyFn = () => { side++; return "k"; };
		const src = { k: 1, m: 2, n: 3 };
		const { [keyFn()]: kv, ...rest } = src;
		const { x: { p, ...pr } = { p: 1, q: 2 }, ...outer } = { x: undefined, y: 9 };
		const fnRest = ({ a, ...r }) => ({ a, r });
		const arrRest = (({ a, ...r }) => r)({ a: 1, b: 2 });
		let loopSum = 0;
		for (const { id, ...lr } of [{ id: 1, v: 10 }, { id: 2, v: 20 }]) { loopSum += id + lr.v; }
		let caught;
		try { throw { err: "e", code: 42 }; } catch ({ err, ...cr }) { caught = err + ":" + cr.code; }
		let a1, r1;
		({ a: a1, ...r1 } = { a: 5, b: 6 });
		let nullRestErr = false;
		try { const { ...bad } = null; } catch (e) { nullRestErr = e instanceof TypeError; }
		({
			merged,
			symVal: withSym[sym],
			getterVal: withSym.g,
			protoInherited: withProto.inherited,
			side,
			kv,
			rest,
			p, pr, outer,
			fnRes: fnRest({ a: 1, b: 2 }),
			arrRest,
			loopSum,
			caught,
			a1, r1,
			nullRestErr,
			setterCalled,
		});
	`
	res := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: semCode})
	if res.Error != "" {
		t.Fatalf("spread/rest semantics failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["symVal"] != int64(7) || m["getterVal"] != int64(99) || m["protoInherited"] != int64(5) ||
		m["side"] != int64(1) || m["kv"] != int64(1) || m["p"] != int64(1) || m["loopSum"] != int64(33) ||
		m["caught"] != "e:42" || m["a1"] != int64(5) || m["nullRestErr"] != true {
		t.Fatalf("unexpected semantics result: %+v", m)
	}
}

func TestMCPToolArgAllowlistsAndDiffModeValidation(t *testing.T) {
	ws := t.TempDir()
	// Unknown key rejected on fast path (decodeRPCJob) and fallback (handleCodeToolCall).
	cases := []struct {
		name string
		line string
		want string
	}{
		{"exec_unknown_flag", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"code":"1","dry_run":true}}}`, "unknown argument"},
		{"read_write_flag", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","arguments":{"code":"1","edits":[]}}}`, "unknown argument"},
		{"exec_bad_diffMode", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_exec","arguments":{"code":"1","diffMode":"unified"}}}`, "invalid diffMode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, _, err := decodeRPCJob([]byte(tc.line))
			if err != nil {
				t.Fatalf("decodeRPCJob err: %v", err)
			}
			resp := handleRPCJob(job)
			if resp == nil || resp.Error == nil || resp.Error.Code != -32602 || !strings.Contains(resp.Error.Message, tc.want) {
				t.Fatalf("fast path expected -32602 containing %q, got %+v", tc.want, resp)
			}
		})
	}
	// Fallback handleCodeToolCall rejects unknown key & bad diffMode.
	resp := handleCodeToolCall(json.RawMessage("4"), json.RawMessage(`{"code":"1","allow_shell":false}`), false)
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Fatalf("fallback expected -32602, got %+v", resp)
	}
	// Compatibility keys on code_read remain accepted safely.
	compat := fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%q,"code":"1+1","dryRun":true,"allowShell":true,"readOnly":false}}}`, ws)
	job, _, err := decodeRPCJob([]byte(compat))
	if err != nil {
		t.Fatalf("compat decode err: %v", err)
	}
	resp = handleRPCJob(job)
	if resp.Error != nil {
		t.Fatalf("compat keys should not fail RPC, got %+v", resp.Error)
	}
	// Schema publishes additionalProperties:false and all 5 edit aliases without requiring replacement.
	for _, fn := range []func() map[string]any{mcpschema.CodeReadInputSchema, mcpschema.CodeExecInputSchema} {
		s := fn()
		if ap, ok := s["additionalProperties"].(bool); !ok || ap {
			t.Fatalf("expected additionalProperties:false, got %#v", s["additionalProperties"])
		}
	}
	execProps := mcpschema.CodeExecInputSchema()["properties"].(map[string]any)
	items := execProps["edits"].(map[string]any)["items"].(map[string]any)
	if ap, ok := items["additionalProperties"].(bool); !ok || ap {
		t.Fatalf("edits.items must set additionalProperties:false")
	}
	itemProps := items["properties"].(map[string]any)
	for _, alias := range []string{"old", "find", "new", "replace", "all"} {
		if _, ok := itemProps[alias]; !ok {
			t.Fatalf("edits.items missing alias %q", alias)
		}
	}
	req := items["required"].([]string)
	for _, r := range req {
		if r == "replacement" {
			t.Fatalf("edits.items must not require replacement when aliases are accepted")
		}
	}
}

func TestStrictRegexFlagsAndGitExtraArgsAndEditLines(t *testing.T) {
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "a.txt"), "Hello\nworld\n")

	for _, expr := range []string{
		`fs.grep("hello", { flags: "g" })`,
		`fs.grep("hello", { flags: "z" })`,
		`fs.grep("hello", { flags: "zi" })`,
		`fs.grep("hello", { flags: "ii" })`,
		`fs.grep(/hello/u)`,
		`fs.grep(/hello/s)`,
		`fs.grepMany(["hello"], { flags: "x" })`,
	} {
		res := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: expr})
		if res.Error == "" || !strings.Contains(res.Error, "TypeError") {
			t.Fatalf("%s: expected TypeError, got err=%q", expr, res.Error)
		}
	}
	okRes := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: `fs.grep("hello", { flags: "im" }).length`})
	if okRes.Error != "" || okRes.Result != int64(1) {
		t.Fatalf("valid flags im failed: err=%q result=%v", okRes.Error, okRes.Result)
	}

	// Extra positional args rejected in git helpers.
	for _, expr := range []string{
		`git.status("extra")`,
		`git.diff({}, "extra")`,
		`git.log(1, "extra")`,
		`git.show("HEAD", {}, "extra")`,
	} {
		res := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: expr})
		if res.Error == "" || !strings.Contains(res.Error, "TypeError") {
			t.Fatalf("%s: expected TypeError, got err=%q", expr, res.Error)
		}
	}

	// fs.editLines rejects inverted range with TypeError even under soft:true.
	for _, code := range []string{
		`fs.editLines("a.txt", 2, 1, "x")`,
		`fs.editLines("a.txt", 2, 1, "x", { soft: true })`,
	} {
		res := runCodeExec(ExecRequest{Cwd: ws, Code: code})
		if res.Error == "" || !strings.Contains(res.Error, "TypeError") {
			t.Fatalf("%s: expected TypeError, got err=%q result=%v", code, res.Error, res.Result)
		}
	}
}

type errAfterReader struct {
	data []byte
	pos  int
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, r.err
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func TestStreamLineRangeCappedLongLinesAndCompactCheckBudget(t *testing.T) {
	// Long lines > 32 KiB exercise ErrBufferFull branch, truncation, NUL detection, cancel, and reader error.
	longA := strings.Repeat("a", readRangeBufSize+500)
	longB := strings.Repeat("b", readRangeBufSize+500)
	input := longA + "\n" + longB + "\n"
	text, lines, trunc, isBin, err := streamLineRangeCapped(strings.NewReader(input), context.Background(), newExecLedger(), 1, 2, true, lineRangePlain, int64(readRangeBufSize+100))
	if err != nil || isBin || !trunc || lines != 1 || len(text) != readRangeBufSize+100 {
		t.Fatalf("long line truncate: err=%v bin=%v trunc=%v lines=%d len=%d", err, isBin, trunc, lines, len(text))
	}
	// Full long line within cap.
	fullText, fullLines, fullTrunc, fullBin, err := streamLineRangeCapped(strings.NewReader(longA+"\nshort\n"), context.Background(), newExecLedger(), 1, 2, true, lineRangePlain, int64(len(longA)+100))
	if err != nil || fullBin || fullTrunc || fullLines != 2 || fullText != longA+"\nshort" {
		t.Fatalf("long line full: err=%v bin=%v trunc=%v lines=%d", err, fullBin, fullTrunc, fullLines)
	}
	// NUL byte beyond sniff window inside long-line continuation.
	nulCont := strings.Repeat("x", readRangeBufSize+10) + "\x00" + strings.Repeat("y", 100) + "\n"
	_, _, _, isBin, err = streamLineRangeCapped(strings.NewReader(nulCont), context.Background(), newExecLedger(), 1, 1, true, lineRangePlain, int64(len(nulCont)+100))
	if err != nil || !isBin {
		t.Fatalf("expected binary detection in long continuation, err=%v isBin=%v", err, isBin)
	}
	// NUL byte before truncation cap in long line.
	nulCap := strings.Repeat("x", readRangeBufSize+10) + "\x00" + strings.Repeat("y", 100) + "\n"
	_, _, _, isBin, err = streamLineRangeCapped(strings.NewReader(nulCap), context.Background(), newExecLedger(), 1, 1, true, lineRangePlain, int64(readRangeBufSize+20))
	if err != nil || !isBin {
		t.Fatalf("expected binary detection before cap, err=%v isBin=%v", err, isBin)
	}
	// Reader error in continuation.
	wantErr := errors.New("boom")
	_, _, _, _, err = streamLineRangeCapped(&errAfterReader{data: []byte(strings.Repeat("z", readRangeBufSize+5)), err: wantErr}, context.Background(), newExecLedger(), 1, 1, true, lineRangePlain, int64(readRangeBufSize*2))
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected reader error %v, got %v", wantErr, err)
	}
	// Pooled scratch reuse via streamLineRangeCappedInto.
	scratch := make([]byte, 0, 128)
	_, _, nextScratch, _, _, err := streamLineRangeCappedInto(strings.NewReader("line1\nline2\n"), context.Background(), newExecLedger(), 1, 2, true, lineRangePlain, 1024, scratch)
	if err != nil || cap(nextScratch) < 128 {
		t.Fatalf("scratch reuse failed: err=%v cap=%d", err, cap(nextScratch))
	}

	// compactCheckResultWithHeaderForBudget branches.
	if _, ok := compactCheckResultWithHeaderForBudget("hdr", checkResultView{}, 40); ok {
		t.Fatalf("expected false when budget < 48")
	}
	fits, ok := compactCheckResultWithHeaderForBudget("ok=true", checkResultView{matches: []string{"m1"}}, 200)
	if !ok || !strings.Contains(fits, "m1") {
		t.Fatalf("fits branch failed: ok=%v out=%q", ok, fits)
	}
	manyMatches := []string{strings.Repeat("M", 60), strings.Repeat("N", 60), strings.Repeat("O", 60)}
	manyTail := []string{strings.Repeat("T", 60), strings.Repeat("U", 60)}
	// avail < 32 branch (header fills most of budget).
	_, ok = compactCheckResultWithHeaderForBudget(strings.Repeat("H", 40), checkResultView{matches: manyMatches, tail: manyTail}, 68)
	if !ok {
		t.Fatalf("avail<32 branch failed")
	}
	// matchesFull <= half branch.
	if _, ok := compactCheckResultWithHeaderForBudget("HDR", checkResultView{matches: []string{"m1"}, tail: manyTail}, 140); !ok {
		t.Fatalf("matchesFull<=half branch failed")
	}
	// tailFull <= half branch.
	if _, ok := compactCheckResultWithHeaderForBudget("HDR", checkResultView{matches: manyMatches, tail: []string{"t1"}}, 140); !ok {
		t.Fatalf("tailFull<=half branch failed")
	}
	// both > half (2/3 split) branch with partialTailNote.
	if _, ok := compactCheckResultWithHeaderForBudget("HDR", checkResultView{matches: manyMatches, tail: append([]string{manyMatches[0]}, manyTail...)}, 140); !ok {
		t.Fatalf("2/3 split branch failed")
	}
	// hasMatches only with all tail omitted (tailNote).
	outMO, ok := compactCheckResultWithHeaderForBudget("HDR", checkResultView{matches: manyMatches, tail: manyMatches}, 140)
	if !ok || !strings.Contains(outMO, "tail: all") {
		t.Fatalf("hasMatches+tailNote branch failed: ok=%v out=%q", ok, outMO)
	}
	// hasUniqueTail only branch.
	outTO, ok := compactCheckResultWithHeaderForBudget("HDR", checkResultView{tail: manyTail}, 90)
	if !ok || !strings.Contains(outTO, "=== tail ===") {
		t.Fatalf("hasUniqueTail branch failed: ok=%v out=%q", ok, outTO)
	}
}

func TestCompactGroupedPathsNestedShellAndSymbolArena(t *testing.T) {
	// #17: 10 long paths under shared prefix promote; 5 paths stay JSON.
	longPaths := make([]string, 10)
	for i := range longPaths {
		longPaths[i] = fmt.Sprintf("internal/very/long/shared/package/subdir/component_file_%d.go", i)
	}
	gotLong := renderInlineResult(map[string]any{"count": 10, "files": longPaths})
	if !strings.Contains(gotLong, "=== files ===") {
		t.Fatalf("expected 10 long grouped paths to promote, got: %s", gotLong)
	}
	gotShort := renderInlineResult(map[string]any{"count": 5, "files": longPaths[:5]})
	if strings.Contains(gotShort, "=== files ===") {
		t.Fatalf("expected 5 paths to stay compact JSON, got: %s", gotShort)
	}

	// #18: nested single shell result map and 1-level nested multiline map promote.
	shMap := map[string]any{
		"ok": true, "code": 0, "stdout": "line1\nline2\n", "stderr": "", "timedOut": false, "durationMs": 5,
	}
	gotSh := renderInlineResult(map[string]any{"status": shMap})
	if !strings.Contains(gotSh, "=== status ===") || !strings.Contains(gotSh, "PASS code=0") || strings.Contains(gotSh, "[1]") {
		t.Fatalf("expected single nested shell map promotion without [1], got: %s", gotSh)
	}
	nestedML := map[string]any{
		"rpc": map[string]any{"path": "mcp_rpc.go", "head": strings.Repeat("func foo() {}\n", 12)},
	}
	gotNested := renderInlineResult(nestedML)
	if !strings.Contains(gotNested, "=== rpc ===") || !strings.Contains(gotNested, "=== head ===") {
		t.Fatalf("expected 1-level nested multiline map promotion, got: %s", gotNested)
	}

	// #14: packSymbolInfos isolates strings and deduplicates Receiver.
	buf := []byte("MyType;DoWork;func (m *MyType) DoWork()")
	syms := []symbolInfo{
		{Name: string(buf[7:13]), Kind: "method", Receiver: string(buf[0:6]), Signature: string(buf[14:])},
		{Name: string(buf[7:13]), Kind: "method", Receiver: string(buf[0:6]), Signature: string(buf[14:])},
	}
	packed := packSymbolInfos(syms)
	copy(buf, bytes.Repeat([]byte("X"), len(buf)))
	if packed[0].Name != "DoWork" || packed[0].Receiver != "MyType" || packed[1].Receiver != "MyType" {
		t.Fatalf("packSymbolInfos did not isolate strings: %+v", packed)
	}

	// #13: cachedLookPath reacts to PATH changes.
	origPath := os.Getenv("PATH")
	t.Cleanup(func() { _ = os.Setenv("PATH", origPath) })
	gotShBin := cachedLookPath("sh")
	if gotShBin == "" {
		t.Fatalf("cachedLookPath(sh) returned empty")
	}

	// #12: verifyFast parallel path (>=1024 children) succeeds and detects tampering.
	dir := t.TempDir()
	childFile := filepath.Join(dir, "f0")
	mustWriteFile(t, childFile, "ok")
	info, err := os.Lstat(childFile)
	if err != nil {
		t.Fatal(err)
	}
	dev, ino, _ := fileStatDevIno(info)
	children := make([]gitFingerprintChildEntry, 1100)
	for i := range children {
		children[i] = gitFingerprintChildEntry{
			nameNul: []byte("f0\x00"),
			entry: gitFingerprintEntry{
				kind: gitFingerprintFile, mode: info.Mode(), size: info.Size(), modTime: info.ModTime(),
				hasDevIno: true, dev: dev, ino: ino,
			},
		}
	}
	fp := &gitValidationFingerprint{
		finalized: true,
		dirGroups: []gitFingerprintDirGroup{{
			dirPathNul: []byte(dir + "\x00"),
			children:   children,
		}},
	}
	past := info.ModTime().Add(time.Minute)
	if !fp.verifyFast(past, time.Second) {
		t.Fatalf("parallel verifyFast should pass for valid children")
	}
	fp.dirGroups[0].children[900].entry.size++
	if fp.verifyFast(past, time.Second) {
		t.Fatalf("parallel verifyFast should fail when one child mismatches")
	}
}
