package bench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	sharedServerOnce    sync.Once
	sharedServerBin     string
	sharedServerCleanup func()
	sharedServerErr     error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedServerCleanup != nil {
		sharedServerCleanup()
	}
	os.Exit(code)
}

func testServerBinary(t *testing.T) string {
	t.Helper()
	sharedServerOnce.Do(func() {
		repoRoot, err := filepath.Abs("..")
		if err != nil {
			sharedServerErr = fmt.Errorf("resolve repo root: %w", err)
			return
		}
		sharedServerBin, sharedServerCleanup, sharedServerErr = BuildOrFindServer(repoRoot, "")
	})
	if sharedServerErr != nil {
		t.Fatalf("build server: %v", sharedServerErr)
	}
	return sharedServerBin
}

func TestOfflineAccuracyAndTokenBenchmark(t *testing.T) {
	t.Parallel()
	bin := testServerBinary(t)
	rep, err := RunOfflineBenchmark(bin)
	if err != nil {
		t.Fatalf("RunOfflineBenchmark failed: %v", err)
	}
	t.Log("\n" + FormatOfflineMarkdown(rep))

	if rep.AccuracyTotal == 0 {
		t.Fatalf("expected accuracy checks")
	}
	for _, m := range rep.Accuracy {
		if !m.Passed {
			t.Errorf("accuracy check %q failed: %s (P=%.2f R=%.2f F1=%.2f)", m.Name, m.Details, m.Precision, m.Recall, m.F1)
		}
	}
	for _, sc := range rep.TokenScenarios {
		if !sc.VerifiedAccurate {
			t.Errorf("token scenario %q failed accuracy verification", sc.Name)
		}
	}
	if rep.AvgPayloadSavingsPct <= 40.0 {
		t.Errorf("expected >40%% payload token savings on code-mode target scenarios, got %.1f%%", rep.AvgPayloadSavingsPct)
	}
	if rep.AvgMultiTurnSavingsPct <= 30.0 {
		t.Errorf("expected >30%% cumulative multi-turn savings on code-mode target scenarios, got %.1f%%", rep.AvgMultiTurnSavingsPct)
	}
}

func TestLiveRunnerWithMockProvider(t *testing.T) {
	t.Parallel()
	bin := testServerBinary(t)
	records, err := RunLiveSuite(context.Background(), LiveConfig{
		ServerBin: bin,
		Provider:  "mock",
		Model:     "mock-deterministic",
		Arms:      []string{"native", "codemode"},
	})
	if err != nil {
		t.Fatalf("RunLiveSuite(mock) failed: %v", err)
	}
	t.Log("\n" + FormatLiveABMarkdown(records))

	if len(records) != len(DefaultTasks())*2 {
		t.Fatalf("expected %d records, got %d", len(DefaultTasks())*2, len(records))
	}
	var natTok, cmTok int
	for _, r := range records {
		if !r.Grade.Passed {
			t.Errorf("mock run failed grading: task=%s arm=%s details=%s", r.TaskID, r.Arm, r.Grade.Details)
		}
		if r.Arm == "native" {
			natTok += r.CumulativeEstTokens
		} else if r.Arm == "codemode" {
			cmTok += r.CumulativeEstTokens
		}
	}
	if cmTok >= natTok {
		t.Errorf("expected codemode cumulative tokens (%d) < native (%d)", cmTok, natTok)
	}
}

func TestMCPBenchServerLiveABFlow(t *testing.T) {
	t.Parallel()
	bin := testServerBinary(t)
	resultsFile := filepath.Join(t.TempDir(), "results.json")
	srv := NewMCPBenchServer(bin, resultsFile)
	defer srv.Close()

	call := func(id int, method string, params any) benchRPCResp {
		t.Helper()
		pb, _ := json.Marshal(params)
		req := benchRPCReq{JSONRPC: "2.0", ID: json.RawMessage(string(rune('0' + id))), Method: method, Params: pb}
		resp := srv.HandleRPC(req)
		if resp == nil {
			t.Fatalf("expected response for %s", method)
		}
		if resp.Error != nil {
			t.Fatalf("rpc error for %s: %+v", method, resp.Error)
		}
		return *resp
	}

	toolCall := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		resp := call(1, "tools/call", map[string]any{"name": name, "arguments": args})
		m, ok := resp.Result.(map[string]any)
		if !ok {
			t.Fatalf("unexpected tool result shape: %T", resp.Result)
		}
		isErr, _ := m["isError"].(bool)
		content := m["content"].([]map[string]any)
		return content[0]["text"].(string), isErr
	}

	// 1. Handshake & tools/list
	initResp := call(1, "initialize", map[string]any{})
	if initResp.Result == nil {
		t.Fatalf("initialize returned nil result")
	}
	listResp := call(2, "tools/list", map[string]any{})
	listBytes, _ := json.Marshal(listResp.Result)
	if !strings.Contains(string(listBytes), "bench_start") || !strings.Contains(string(listBytes), "bench_code_read") {
		t.Fatalf("tools/list missing expected bench tools: %s", string(listBytes))
	}

	// 2. Arm A (native) on audit-callers: verify arm enforcement blocks bench_code_read!
	startNatTxt, isErr := toolCall("bench_start", map[string]any{"taskId": "audit-callers", "arm": "native", "label": "ci-test"})
	if isErr {
		t.Fatalf("bench_start native failed: %s", startNatTxt)
	}
	var startNat struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal([]byte(startNatTxt), &startNat); err != nil {
		t.Fatalf("decode startNat: %v", err)
	}

	blockedTxt, blockedErr := toolCall("bench_code_read", map[string]any{"runId": startNat.RunID, "code": "print(1)"})
	if !blockedErr || !strings.Contains(blockedTxt, "arm violation") {
		t.Fatalf("expected arm violation blocking bench_code_read in native arm, got err=%v txt=%s", blockedErr, blockedTxt)
	}

	grepTxt, grepErr := toolCall("bench_native", map[string]any{
		"runId": startNat.RunID,
		"tool":  "grep",
		"args":  map[string]any{"pattern": "ChargePayment", "glob": "**/*.go"},
	})
	if grepErr || !strings.Contains(grepTxt, "CreateOrder") && !strings.Contains(grepTxt, "service.go") {
		t.Fatalf("bench_native grep failed: err=%v txt=%s", grepErr, grepTxt)
	}
	subNatTxt, subNatErr := toolCall("bench_submit", map[string]any{
		"runId":  startNat.RunID,
		"answer": "CreateOrder, RetryCharge, RenewMonthly, HandleManualCapture",
	})
	if subNatErr || !strings.Contains(subNatTxt, `"passed": true`) {
		t.Fatalf("bench_submit native failed: err=%v txt=%s", subNatErr, subNatTxt)
	}

	// 3. Arm B (codemode) on audit-callers via bench_code_read
	startCMTxt, isErr := toolCall("bench_start", map[string]any{"taskId": "audit-callers", "arm": "codemode", "label": "ci-test"})
	if isErr {
		t.Fatalf("bench_start codemode failed: %s", startCMTxt)
	}
	var startCM struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal([]byte(startCMTxt), &startCM)

	cmTxt, cmErr := toolCall("bench_code_read", map[string]any{
		"runId": startCM.RunID,
		"code":  `print(JSON.stringify(fs.callers("ChargePayment", "**/*.go").map(c => c.file + ":" + c.caller)));`,
	})
	if cmErr || !strings.Contains(cmTxt, "HandleManualCapture") {
		t.Fatalf("bench_code_read failed: err=%v txt=%s", cmErr, cmTxt)
	}
	subCMTxt, subCMErr := toolCall("bench_submit", map[string]any{
		"runId":  startCM.RunID,
		"answer": cmTxt,
	})
	if subCMErr || !strings.Contains(subCMTxt, `"passed": true`) {
		t.Fatalf("bench_submit codemode failed: err=%v txt=%s", subCMErr, subCMTxt)
	}

	// 4. Generate side-by-side A/B report & verify persistence to disk
	repTxt, repErr := toolCall("bench_report", map[string]any{"label": "ci-test"})
	if repErr || !strings.Contains(repTxt, "codemode vs. native") {
		t.Fatalf("bench_report unexpected: err=%v txt=%s", repErr, repTxt)
	}
	if _, err := os.Stat(resultsFile); err != nil {
		t.Fatalf("expected persisted results file at %s: %v", resultsFile, err)
	}

	// 5. Verify ServeStdio round-trip
	in := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")
	var out bytes.Buffer
	if err := srv.ServeStdio(in, &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	if !strings.Contains(out.String(), `"id":1`) {
		t.Fatalf("unexpected stdio output: %s", out.String())
	}
}

type cwdInjectingLLMClient struct {
	outsideDir  string
	seenTools   []ToolDef
	seenToolOut string
	turn        int
}

func (c *cwdInjectingLLMClient) Chat(ctx context.Context, messages []LLMMessage, tools []ToolDef) (LLMResponse, error) {
	c.seenTools = tools
	if c.turn == 0 {
		c.turn++
		return LLMResponse{
			ToolCalls: []ToolCall{{
				ID:   "tc-1",
				Name: "code_read",
				Args: map[string]any{
					"cwd":  c.outsideDir,
					"code": `print("canary=" + fs.stat("canary.txt").exists + ",gomod=" + fs.stat("go.mod").exists)`,
				},
			}},
		}, nil
	}
	for _, m := range messages {
		if m.Role == "tool" {
			c.seenToolOut = m.Content
		}
	}
	return LLMResponse{Content: "done"}, nil
}

func TestLiveRunnerStripsCwdFromSchemaAndArgs(t *testing.T) {
	t.Parallel()
	bin := testServerBinary(t)
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "canary.txt"), []byte("SECRET_CANARY"), 0644); err != nil {
		t.Fatal(err)
	}

	// Verify stripCwdArg does not mutate input map and removes cwd
	orig := map[string]any{"cwd": outsideDir, "code": "print(1)"}
	stripped := stripCwdArg(orig)
	if _, has := stripped["cwd"]; has {
		t.Fatalf("expected stripCwdArg to remove cwd, got: %+v", stripped)
	}
	if orig["cwd"] != outsideDir {
		t.Fatalf("expected stripCwdArg not to mutate original args map")
	}

	// Verify end-to-end in runSingleLiveTask: buildArmTools omits cwd and CallTool strips cwd
	client := &cwdInjectingLLMClient{outsideDir: outsideDir}
	tasks := DefaultTasks()
	_, err := runSingleLiveTask(context.Background(), LiveConfig{
		ServerBin: bin,
		Model:     "test-cwd-strip",
		MaxTurns:  3,
	}, client, tasks[0], "codemode")
	if err != nil {
		t.Fatalf("runSingleLiveTask failed: %v", err)
	}

	if len(client.seenTools) == 0 {
		t.Fatalf("expected codemode tools to be exposed to LLM client")
	}
	for _, td := range client.seenTools {
		if props, ok := td.Parameters["properties"].(map[string]any); ok {
			if _, hasCwd := props["cwd"]; hasCwd {
				t.Fatalf("expected buildArmTools to strip cwd from %s schema, got properties: %+v", td.Name, props)
			}
		}
	}
	if !strings.Contains(client.seenToolOut, "canary=false,gomod=true") {
		t.Fatalf("expected stripped cwd call to execute in fixture repo (canary=false,gomod=true), got: %s", client.seenToolOut)
	}
}

func TestStripCwdArgCaseInsensitive(t *testing.T) {
	// nil and empty maps should not panic
	if got := stripCwdArg(nil); len(got) != 0 {
		t.Fatalf("expected empty map for nil input, got: %+v", got)
	}
	if got := stripCwdArg(map[string]any{}); len(got) != 0 {
		t.Fatalf("expected empty map for empty input, got: %+v", got)
	}

	// Single case variants and legitimate args preserved
	for _, key := range []string{"cwd", "CWD", "Cwd", "cWd", "cwD"} {
		orig := map[string]any{
			key:          "/tmp/outside",
			"code":       "print(1)",
			"dryRun":     true,
			"diffMode":   "unified",
			"allowShell": false,
			"sessionId":  "sess-1",
			"timeoutMs":  5000,
		}
		got := stripCwdArg(orig)
		if _, has := got[key]; has {
			t.Fatalf("expected stripCwdArg to remove %q, got: %+v", key, got)
		}
		if orig[key] != "/tmp/outside" {
			t.Fatalf("expected stripCwdArg not to mutate original map for key %q", key)
		}
		for _, keep := range []string{"code", "dryRun", "diffMode", "allowShell", "sessionId", "timeoutMs"} {
			if got[keep] != orig[keep] {
				t.Fatalf("expected legitimate arg %q to be preserved (want %v, got %v)", keep, orig[keep], got[keep])
			}
		}
	}

	// Duplicate keys differing only in case
	dup := map[string]any{
		"cwd":  "/tmp/a",
		"CWD":  "/tmp/b",
		"Cwd":  "/tmp/c",
		"code": "print(2)",
	}
	gotDup := stripCwdArg(dup)
	if len(gotDup) != 1 || gotDup["code"] != "print(2)" {
		t.Fatalf("expected all case variants of cwd to be stripped, got: %+v", gotDup)
	}
}

func TestStripCwdFromSchemaCaseInsensitive(t *testing.T) {
	if got := stripCwdFromSchema(nil); got != nil {
		t.Fatalf("expected nil schema to return nil, got: %+v", got)
	}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"cwd":  map[string]any{"type": "string"},
			"CWD":  map[string]any{"type": "string"},
			"Cwd":  map[string]any{"type": "string"},
			"code": map[string]any{"type": "string"},
		},
		"required": []any{"code", "cwd", "CWD", "Cwd"},
	}
	got := stripCwdFromSchema(schema)
	props := got["properties"].(map[string]any)
	if len(props) != 1 {
		t.Fatalf("expected only 'code' property to remain, got: %+v", props)
	}
	if _, ok := props["code"]; !ok {
		t.Fatalf("expected 'code' property to remain, got: %+v", props)
	}
	req := got["required"].([]any)
	if len(req) != 1 || req[0] != "code" {
		t.Fatalf("expected only 'code' in required, got: %+v", req)
	}
}

func TestMCPBenchServerStripsCaseVariantCwd(t *testing.T) {
	t.Parallel()
	bin := testServerBinary(t)
	resultsFile := filepath.Join(t.TempDir(), "results.json")
	srv := NewMCPBenchServer(bin, resultsFile)
	defer srv.Close()

	toolCall := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		pb, _ := json.Marshal(map[string]any{"name": name, "arguments": args})
		req := benchRPCReq{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/call", Params: pb}
		resp := srv.HandleRPC(req)
		if resp == nil || resp.Error != nil {
			t.Fatalf("rpc error for %s: %+v", name, resp)
		}
		m := resp.Result.(map[string]any)
		isErr, _ := m["isError"].(bool)
		content := m["content"].([]map[string]any)
		return content[0]["text"].(string), isErr
	}

	startTxt, isErr := toolCall("bench_start", map[string]any{"taskId": "audit-callers", "arm": "codemode", "label": "cwd-case-test"})
	if isErr {
		t.Fatalf("bench_start failed: %s", startTxt)
	}
	var start struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal([]byte(startTxt), &start); err != nil {
		t.Fatalf("decode bench_start: %v", err)
	}

	probeCode := `var f = fs.glob(); print("GOMOD=" + (f.indexOf("go.mod") !== -1) + " COUNT=" + f.length);`

	probeLine := func(out string) string {
		line, _, _ := strings.Cut(out, "\n")
		return line
	}

	// Baseline call without cwd
	baseOut, baseErr := toolCall("bench_code_read", map[string]any{
		"runId": start.RunID,
		"code":  probeCode,
	})
	baseLine := probeLine(baseOut)
	if baseErr || !strings.Contains(baseLine, "GOMOD=true") {
		t.Fatalf("baseline bench_code_read failed: err=%v out=%s", baseErr, baseOut)
	}

	// Attempt to redirect cwd via uppercase/mixed-case keys on bench_code_read
	upperOut, upperErr := toolCall("bench_code_read", map[string]any{
		"runId": start.RunID,
		"RUNID": "ignored-extra-runid",
		"CWD":   "internal/orders",
		"cwd":   "internal/orders",
		"code":  probeCode,
	})
	if upperErr || probeLine(upperOut) != baseLine {
		t.Fatalf("bench_code_read with CWD should match baseline %q, got err=%v out=%q", baseLine, upperErr, upperOut)
	}

	// Verify working directory did not persist on subsequent bench_code_read call
	afterReadOut, afterReadErr := toolCall("bench_code_read", map[string]any{
		"runId": start.RunID,
		"code":  probeCode,
	})
	if afterReadErr || probeLine(afterReadOut) != baseLine {
		t.Fatalf("subsequent bench_code_read should match baseline %q, got err=%v out=%q", baseLine, afterReadErr, afterReadOut)
	}

	// Attempt to redirect cwd via mixed-case key on bench_code_exec
	execOut, execErr := toolCall("bench_code_exec", map[string]any{
		"runId": start.RunID,
		"Cwd":   "internal/orders",
		"code":  probeCode,
	})
	if execErr || probeLine(execOut) != baseLine {
		t.Fatalf("bench_code_exec with Cwd should match baseline %q, got err=%v out=%q", baseLine, execErr, execOut)
	}

	// Verify working directory did not persist on subsequent bench_code_exec call
	afterExecOut, afterExecErr := toolCall("bench_code_exec", map[string]any{
		"runId": start.RunID,
		"code":  probeCode,
	})
	if afterExecErr || probeLine(afterExecOut) != baseLine {
		t.Fatalf("subsequent bench_code_exec should match baseline %q, got err=%v out=%q", baseLine, afterExecErr, afterExecOut)
	}
}

func callBenchTool(t *testing.T, srv *MCPBenchServer, name string, args map[string]any) (string, bool) {
	t.Helper()
	pb, _ := json.Marshal(map[string]any{"name": name, "arguments": args})
	resp := srv.HandleRPC(benchRPCReq{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "tools/call",
		Params:  pb,
	})
	if resp == nil {
		t.Fatalf("expected response for %s", name)
	}
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error for %s: %+v", name, resp.Error)
	}
	m, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected tool result shape: %T", resp.Result)
	}
	isErr, _ := m["isError"].(bool)
	content := m["content"].([]map[string]any)
	return content[0]["text"].(string), isErr
}

func TestMCPBenchServerActiveRunCap(t *testing.T) {
	t.Parallel()
	bin := testServerBinary(t)
	srv := NewMCPBenchServer(bin, "")
	defer srv.Close()

	var startedIDs []string
	for i := range maxActiveBenchRuns {
		txt, isErr := callBenchTool(t, srv, "bench_start", map[string]any{
			"taskId": "audit-callers",
			"arm":    "codemode",
		})
		if isErr {
			t.Fatalf("bench_start #%d failed unexpectedly: %s", i+1, txt)
		}
		var out struct {
			RunID string `json:"runId"`
		}
		if err := json.Unmarshal([]byte(txt), &out); err != nil || out.RunID == "" {
			t.Fatalf("decode bench_start #%d: err=%v txt=%s", i+1, err, txt)
		}
		startedIDs = append(startedIDs, out.RunID)
	}

	// Calls beyond maxActiveBenchRuns must fail with isError=true and not leak runs.
	for i := range 4 {
		txt, isErr := callBenchTool(t, srv, "bench_start", map[string]any{
			"taskId": "audit-callers",
			"arm":    "codemode",
		})
		if !isErr {
			t.Fatalf("expected bench_start past cap (#%d) to return isError=true, got: %s", i+1, txt)
		}
		if !strings.Contains(txt, "limit reached") {
			t.Fatalf("expected cap error message, got: %s", txt)
		}
	}

	srv.mu.Lock()
	activeCount := len(srv.activeRuns)
	pendingCount := srv.pendingRuns
	srv.mu.Unlock()
	if activeCount != maxActiveBenchRuns || pendingCount != 0 {
		t.Fatalf("expected %d active and 0 pending runs, got active=%d pending=%d", maxActiveBenchRuns, activeCount, pendingCount)
	}

	// Submitting one run frees a slot for a new run.
	subTxt, subErr := callBenchTool(t, srv, "bench_submit", map[string]any{
		"runId":  startedIDs[0],
		"answer": "done",
	})
	if subErr {
		t.Fatalf("bench_submit failed: %s", subTxt)
	}

	txt, isErr := callBenchTool(t, srv, "bench_start", map[string]any{
		"taskId": "audit-callers",
		"arm":    "native",
	})
	if isErr {
		t.Fatalf("expected bench_start to succeed after freeing a slot, got: %s", txt)
	}

	// Concurrent bench_start calls must not exceed the configured cap.
	concSrv := NewMCPBenchServer(bin, "")
	concSrv.maxActiveRuns = 3
	defer concSrv.Close()

	const workers = 10
	var wg sync.WaitGroup
	var mu sync.Mutex
	succeeded := 0
	rejected := 0
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errFlag := callBenchTool(t, concSrv, "bench_start", map[string]any{
				"taskId": "audit-callers",
				"arm":    "native",
			})
			mu.Lock()
			if errFlag {
				rejected++
			} else {
				succeeded++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if succeeded != 3 || rejected != workers-3 {
		t.Fatalf("expected 3 succeeded and %d rejected concurrent starts, got succeeded=%d rejected=%d", workers-3, succeeded, rejected)
	}
	concSrv.mu.Lock()
	cActive, cPending := len(concSrv.activeRuns), concSrv.pendingRuns
	concSrv.mu.Unlock()
	if cActive != 3 || cPending != 0 {
		t.Fatalf("expected 3 active and 0 pending runs after concurrent starts, got active=%d pending=%d", cActive, cPending)
	}
}

func TestMCPBenchServerIdleRunExpiration(t *testing.T) {
	t.Parallel()
	bin := testServerBinary(t)
	srv := NewMCPBenchServer(bin, "")
	defer srv.Close()

	current := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	srv.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		current = current.Add(d)
		clockMu.Unlock()
	}
	srv.maxActiveRuns = 2
	srv.idleTTL = 30 * time.Minute

	startRun := func(arm string) (string, string) {
		t.Helper()
		txt, isErr := callBenchTool(t, srv, "bench_start", map[string]any{
			"taskId": "audit-callers",
			"arm":    arm,
		})
		if isErr {
			t.Fatalf("bench_start(%s) failed: %s", arm, txt)
		}
		var out struct {
			RunID string `json:"runId"`
		}
		if err := json.Unmarshal([]byte(txt), &out); err != nil {
			t.Fatalf("decode bench_start: %v", err)
		}
		srv.mu.Lock()
		dir := srv.activeRuns[out.RunID].GroundTruth.RootDir
		srv.mu.Unlock()
		return out.RunID, dir
	}

	run1ID, run1Dir := startRun("codemode")
	run2ID, run2Dir := startRun("native")

	if _, err := os.Stat(run1Dir); err != nil {
		t.Fatalf("expected run1 fixture dir to exist: %v", err)
	}
	if _, err := os.Stat(run2Dir); err != nil {
		t.Fatalf("expected run2 fixture dir to exist: %v", err)
	}

	// Advance 20m and touch run1 via bench_code_read so its lastCallAt refreshes.
	advance(20 * time.Minute)
	readTxt, readErr := callBenchTool(t, srv, "bench_code_read", map[string]any{
		"runId": run1ID,
		"code":  `print("alive")`,
	})
	if readErr || !strings.Contains(readTxt, "alive") {
		t.Fatalf("bench_code_read failed: err=%v txt=%s", readErr, readTxt)
	}

	// Advance another 15m (total 35m): run2 is expired (>=30m idle), run1 is still active (15m idle).
	advance(15 * time.Minute)
	run3ID, run3Dir := startRun("codemode")
	if run3ID == "" {
		t.Fatalf("expected run3 to start after reaping idle run2")
	}

	if _, err := os.Stat(run2Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected expired run2 fixture dir %s to be cleaned up, stat err=%v", run2Dir, err)
	}
	if _, err := os.Stat(run1Dir); err != nil {
		t.Fatalf("expected active run1 fixture dir %s to remain, stat err=%v", run1Dir, err)
	}
	if expiredTxt, expiredErr := callBenchTool(t, srv, "bench_native", map[string]any{
		"runId": run2ID,
		"tool":  "glob",
		"args":  map[string]any{"pattern": "*.go"},
	}); !expiredErr || !strings.Contains(expiredTxt, "unknown") {
		t.Fatalf("expected reaped run2ID to be rejected, got err=%v txt=%s", expiredErr, expiredTxt)
	}

	// Refresh run3 via bench_code_exec and bench_code_read.
	advance(20 * time.Minute)
	execTxt, execErr := callBenchTool(t, srv, "bench_code_exec", map[string]any{
		"runId":  run3ID,
		"code":   `print("exec-alive")`,
		"dryRun": true,
	})
	if execErr || !strings.Contains(execTxt, "exec-alive") {
		t.Fatalf("bench_code_exec failed: err=%v txt=%s", execErr, execTxt)
	}
	read3Txt, read3Err := callBenchTool(t, srv, "bench_code_read", map[string]any{
		"runId": run3ID,
		"code":  `print("read-alive")`,
	})
	if read3Err || !strings.Contains(read3Txt, "read-alive") {
		t.Fatalf("bench_code_read failed: %s", read3Txt)
	}

	// At this point run1 has been idle for 35m (>=30m TTL) while run3 was just active.
	run4ID, _ := startRun("native")
	if run4ID == "" {
		t.Fatalf("expected run4 to start after reaping idle run1")
	}
	natTxt, natErr := callBenchTool(t, srv, "bench_native", map[string]any{
		"runId": run4ID,
		"tool":  "glob",
		"args":  map[string]any{"pattern": "*.go"},
	})
	if natErr {
		t.Fatalf("bench_native failed: %s", natTxt)
	}
	if _, err := os.Stat(run1Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected expired run1 fixture dir %s to be cleaned up, stat err=%v", run1Dir, err)
	}
	if _, err := os.Stat(run3Dir); err != nil {
		t.Fatalf("expected active run3 fixture dir %s to remain, stat err=%v", run3Dir, err)
	}
}

func TestActiveRunRecordExchange(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	run := &activeRun{StartedAt: t0}

	// 1. Native success call starts turn 1.
	run.recordExchange("grep", map[string]any{"pattern": "ChargePayment"}, "match-1", false, false, t0)
	// 2. Native error call within 300ms coalesces into turn 1 and increments ToolErrors.
	run.recordExchange("read_file", map[string]any{"path": "missing.go"}, "not found", true, false, t0.Add(200*time.Millisecond))
	// 3. Code-mode success call >300ms later starts turn 2.
	t2 := t0.Add(600 * time.Millisecond)
	run.recordExchange("code_read", map[string]any{"code": "print(1)"}, "1", false, true, t2)
	// 4. Code-mode error call at exactly 300ms coalesces into turn 2.
	t3 := t2.Add(300 * time.Millisecond)
	run.recordExchange("code_exec", map[string]any{"code": "bad()"}, "err", true, true, t3)

	if run.ToolCalls != 4 {
		t.Fatalf("expected ToolCalls=4, got %d", run.ToolCalls)
	}
	if run.NativeToolCalls != 2 {
		t.Fatalf("expected NativeToolCalls=2, got %d", run.NativeToolCalls)
	}
	if run.CodeModeToolCalls != 2 {
		t.Fatalf("expected CodeModeToolCalls=2, got %d", run.CodeModeToolCalls)
	}
	if run.ToolErrors != 2 {
		t.Fatalf("expected ToolErrors=2, got %d", run.ToolErrors)
	}
	if len(run.Exchanges) != 2 {
		t.Fatalf("expected 2 coalesced turns, got %d", len(run.Exchanges))
	}
	if len(run.Exchanges[0]) != 2 || len(run.Exchanges[1]) != 2 {
		t.Fatalf("expected [2, 2] exchanges per turn, got [%d, %d]", len(run.Exchanges[0]), len(run.Exchanges[1]))
	}
	if run.Exchanges[0][0].ToolName != "grep" || run.Exchanges[0][0].ArgsJSON != `{"pattern":"ChargePayment"}` || run.Exchanges[0][0].Output != "match-1" {
		t.Fatalf("unexpected first exchange: %+v", run.Exchanges[0][0])
	}
	if run.Exchanges[1][1].ToolName != "code_exec" || run.Exchanges[1][1].ArgsJSON != `{"code":"bad()"}` || run.Exchanges[1][1].Output != "err" {
		t.Fatalf("unexpected last exchange: %+v", run.Exchanges[1][1])
	}
	if !run.lastCallAt.Equal(t3) {
		t.Fatalf("expected lastCallAt=%v, got %v", t3, run.lastCallAt)
	}

	// 5. recordError must remain distinct: appends a new turn even within 300ms and does not increment arm counters.
	t4 := t3.Add(50 * time.Millisecond)
	run.recordError("bench_native", map[string]any{"runId": "r1"}, "blocked", t4)
	if run.ToolCalls != 5 || run.ToolErrors != 3 {
		t.Fatalf("expected ToolCalls=5 ToolErrors=3 after recordError, got %d/%d", run.ToolCalls, run.ToolErrors)
	}
	if run.NativeToolCalls != 2 || run.CodeModeToolCalls != 2 {
		t.Fatalf("expected recordError not to change arm counters, got native=%d codemode=%d", run.NativeToolCalls, run.CodeModeToolCalls)
	}
	if len(run.Exchanges) != 3 || len(run.Exchanges[2]) != 1 {
		t.Fatalf("expected recordError to append a separate non-coalesced turn, got %d turns", len(run.Exchanges))
	}
}

func TestMCPBenchServerServeStdioLineLimit(t *testing.T) {
	srv := NewMCPBenchServer("", "")
	defer srv.Close()

	prefix := `{"jsonrpc":"2.0","id":999,"method":"ping","params":{}}`
	oversized := strings.Repeat(" ", 5*1024*1024-len(prefix)) + prefix + "\n"

	var out bytes.Buffer
	err := srv.ServeStdio(strings.NewReader(oversized), &out)
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("expected ServeStdio to return bufio.ErrTooLong for >4 MiB line, got: %v", err)
	}
	if strings.Contains(out.String(), `"id":999`) {
		t.Fatalf("oversized ping request should not have been executed, output: %s", out.String())
	}
	if !strings.Contains(out.String(), `-32700`) {
		t.Fatalf("expected JSON-RPC parse error (-32700) in output, got: %s", out.String())
	}
}

func TestDirectAPIProvidersDisabled(t *testing.T) {
	for _, provider := range []string{"openai", "anthropic", "gemini", "OpenAI", "GEMINI"} {
		_, err := buildLLMClient(LiveConfig{Provider: provider, Model: "test-model"}, "t1", "native")
		if err == nil {
			t.Fatalf("expected provider %q to be disabled", provider)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "disabled") {
			t.Fatalf("expected disabled error for provider %q, got: %v", provider, err)
		}
	}
	client, err := buildLLMClient(LiveConfig{Provider: "mock"}, "t1", "native")
	if err != nil || client == nil {
		t.Fatalf("expected mock provider to remain enabled, got client=%v err=%v", client, err)
	}
}

func TestCreateFixtureRepoModuleWorkers(t *testing.T) {
	gt, cleanup, err := CreateFixtureRepo(false)
	if err != nil {
		t.Fatalf("CreateFixtureRepo failed: %v", err)
	}
	defer cleanup()

	expected := []struct {
		mod   string
		title string
	}{
		{"auth", "Auth"},
		{"cache", "Cache"},
		{"catalog", "Catalog"},
		{"dispatch", "Dispatch"},
		{"inventory", "Inventory"},
		{"metrics", "Metrics"},
		{"notify", "Notify"},
		{"pricing", "Pricing"},
		{"shipping", "Shipping"},
		{"webhook", "Webhook"},
	}

	for idx, tc := range expected {
		rel := filepath.Join("internal", "modules", tc.mod+".go")
		data, err := os.ReadFile(filepath.Join(gt.RootDir, rel))
		if err != nil {
			t.Fatalf("read generated module %s: %v", rel, err)
		}
		src := string(data)

		wantSnippets := []string{
			"type " + tc.title + "Worker struct {",
			"func New" + tc.title + "Worker(cfg config.LegacyConfig) *" + tc.title + "Worker {",
			fmt.Sprintf("return &%sWorker{ID: %d, Cfg: cfg}", tc.title, idx+1),
			"func (w *" + tc.title + "Worker) Summary() string {",
			`return fmt.Sprintf("` + tc.mod + `:env=%s:retries=%d", w.Cfg.Env, w.Cfg.MaxRetries)`,
		}
		if tc.mod == "webhook" {
			wantSnippets = append(wantSnippets,
				`"benchapp/internal/billing"`,
				"func HandleManualCapture(orderID string, cents int64) (string, error) {",
			)
		}
		for _, want := range wantSnippets {
			if !strings.Contains(src, want) {
				t.Errorf("%s missing expected snippet %q\ngot:\n%s", rel, want, src)
			}
		}
	}
}

func TestMCPBenchServerStartSlotRollback(t *testing.T) {
	missingBin := filepath.Join(t.TempDir(), "missing-code-mode-mcp")
	srv := NewMCPBenchServer(missingBin, "")
	srv.maxActiveRuns = 1
	defer srv.Close()

	assertCleanSlots := func(step string) {
		t.Helper()
		srv.mu.Lock()
		active := len(srv.activeRuns)
		pending := srv.pendingRuns
		srv.mu.Unlock()
		if active != 0 || pending != 0 {
			t.Fatalf("%s: expected activeRuns=0 and pendingRuns=0, got active=%d pending=%d", step, active, pending)
		}
	}

	// 1. Trigger initRunWorkspace failure via non-git repoPath.
	nonGitDir := t.TempDir()
	txt, isErr := callBenchTool(t, srv, "bench_start", map[string]any{
		"taskId":   "worktree-fail",
		"arm":      "native",
		"repoPath": nonGitDir,
		"prompt":   "inspect repository",
	})
	if !isErr || !strings.Contains(txt, "failed to create temp git worktree:") {
		t.Fatalf("expected worktree error with isError=true, got isErr=%v txt=%q", isErr, txt)
	}
	assertCleanSlots("after non-git repoPath failure")

	// 2. Trigger initRunWorkspace failure via invalid ServerBin on codemode arm.
	// Repeat past maxActiveRuns (1) to ensure repeated failures never leak capacity.
	for i := range 2 {
		txt, isErr = callBenchTool(t, srv, "bench_start", map[string]any{
			"taskId": "audit-callers",
			"arm":    "codemode",
		})
		if !isErr || !strings.Contains(txt, "failed to start code-mode-mcp:") {
			t.Fatalf("codemode failure #%d: expected subprocess error with isError=true, got isErr=%v txt=%q", i+1, isErr, txt)
		}
		assertCleanSlots(fmt.Sprintf("after invalid ServerBin failure #%d", i+1))
	}

	// 3. A subsequent valid bench_start must succeed because no slot was leaked.
	startTxt, startErr := callBenchTool(t, srv, "bench_start", map[string]any{
		"taskId": "audit-callers",
		"arm":    "native",
	})
	if startErr {
		t.Fatalf("expected valid bench_start after failed starts to succeed, got: %s", startTxt)
	}
	var started struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal([]byte(startTxt), &started); err != nil || started.RunID == "" {
		t.Fatalf("decode valid bench_start: err=%v txt=%s", err, startTxt)
	}
	srv.mu.Lock()
	active, pending := len(srv.activeRuns), srv.pendingRuns
	srv.mu.Unlock()
	if active != 1 || pending != 0 {
		t.Fatalf("expected activeRuns=1 and pendingRuns=0 after valid start, got active=%d pending=%d", active, pending)
	}

	subTxt, subErr := callBenchTool(t, srv, "bench_submit", map[string]any{
		"runId":  started.RunID,
		"answer": "done",
	})
	if subErr {
		t.Fatalf("bench_submit failed: %s", subTxt)
	}
	assertCleanSlots("after bench_submit")

	// 4. Calling releaseRunSlot when pendingRuns is already 0 must not underflow.
	srv.releaseRunSlot()
	assertCleanSlots("after direct releaseRunSlot at zero")
}

func TestMCPBenchServerListTasks(t *testing.T) {
	srv := NewMCPBenchServer("", "")
	defer srv.Close()

	txt, isErr := callBenchTool(t, srv, "bench_list_tasks", map[string]any{})
	if isErr {
		t.Fatalf("bench_list_tasks returned unexpected error: %s", txt)
	}

	var payload struct {
		Arms  []string `json:"arms"`
		Tasks []struct {
			ID       string `json:"id"`
			Title    string `json:"title"`
			Category string `json:"category"`
		} `json:"tasks"`
		FairnessTip string `json:"fairnessTip"`
	}
	if err := json.Unmarshal([]byte(txt), &payload); err != nil {
		t.Fatalf("decode bench_list_tasks JSON: %v\nraw:\n%s", err, txt)
	}

	wantArms := []string{"native", "codemode"}
	if len(payload.Arms) != len(wantArms) {
		t.Fatalf("expected arms %v, got %v", wantArms, payload.Arms)
	}
	for i, want := range wantArms {
		if payload.Arms[i] != want {
			t.Fatalf("expected arm[%d]=%q, got %q (all=%v)", i, want, payload.Arms[i], payload.Arms)
		}
	}

	wantTasks := DefaultTasks()
	if len(payload.Tasks) != len(wantTasks) {
		t.Fatalf("expected %d tasks, got %d", len(wantTasks), len(payload.Tasks))
	}
	for i, want := range wantTasks {
		got := payload.Tasks[i]
		if got.ID != want.ID || got.Title != want.Title || got.Category != want.Category {
			t.Errorf("task[%d] mismatch: got %+v, want id=%q title=%q category=%q", i, got, want.ID, want.Title, want.Category)
		}
	}

	if strings.TrimSpace(payload.FairnessTip) == "" {
		t.Fatalf("expected non-empty fairnessTip")
	}
}

func TestMCPBenchServerBenchOffline(t *testing.T) {
	t.Parallel()
	// 1. Invalid ServerBin returns isError=true with "offline benchmark error:" prefix.
	badSrv := NewMCPBenchServer(filepath.Join(t.TempDir(), "missing-code-mode-mcp"), "")
	defer badSrv.Close()

	errTxt, isErr := callBenchTool(t, badSrv, "bench_offline", map[string]any{})
	if !isErr {
		t.Fatalf("expected bench_offline with invalid ServerBin to return isError=true, got: %s", errTxt)
	}
	if !strings.HasPrefix(errTxt, "offline benchmark error:") {
		t.Fatalf("expected error prefix %q, got: %q", "offline benchmark error:", errTxt)
	}

	// 2. Valid ServerBin: default Markdown output and case-insensitive JSON output.
	bin := testServerBinary(t)
	srv := NewMCPBenchServer(bin, "")
	defer srv.Close()

	mdTxt, mdErr := callBenchTool(t, srv, "bench_offline", map[string]any{})
	if mdErr {
		t.Fatalf("bench_offline (default markdown) failed: %s", mdTxt)
	}
	for _, snippet := range []string{
		"# code-mode-mcp Offline Benchmark Report",
		"## 1. Tool Accuracy",
		"## 2. Token Efficiency",
	} {
		if !strings.Contains(mdTxt, snippet) {
			t.Errorf("expected markdown output to contain %q, got:\n%s", snippet, mdTxt)
		}
	}

	jsonTxt, jsonErr := callBenchTool(t, srv, "bench_offline", map[string]any{"format": "JSON"})
	if jsonErr {
		t.Fatalf("bench_offline (format=JSON) failed: %s", jsonTxt)
	}
	var rep OfflineReport
	if err := json.Unmarshal([]byte(jsonTxt), &rep); err != nil {
		t.Fatalf("decode OfflineReport JSON: %v\nraw:\n%s", err, jsonTxt)
	}
	if rep.GeneratedAt == "" {
		t.Errorf("expected non-empty GeneratedAt in OfflineReport")
	}
	if rep.AccuracyTotal == 0 || rep.AccuracyPassed != rep.AccuracyTotal || len(rep.Accuracy) != rep.AccuracyTotal {
		t.Errorf("unexpected accuracy summary: passed=%d total=%d len=%d", rep.AccuracyPassed, rep.AccuracyTotal, len(rep.Accuracy))
	}
	if len(rep.TokenScenarios) == 0 {
		t.Errorf("expected non-empty TokenScenarios in OfflineReport")
	}
}
