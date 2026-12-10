package bench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testServerBinary(t *testing.T) string {
	t.Helper()
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	bin, cleanup, err := BuildOrFindServer(repoRoot, "")
	if err != nil {
		t.Fatalf("build server: %v", err)
	}
	t.Cleanup(cleanup)
	return bin
}

func TestOfflineAccuracyAndTokenBenchmark(t *testing.T) {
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
	bin := testServerBinary(t)
	records, err := RunLiveSuite(context.Background(), LiveConfig{
		ServerBin: bin,
		Provider:  "mock",
		Model:     "mock-deterministic",
		Arms:      []string{"native", "hybrid"},
	})
	if err != nil {
		t.Fatalf("RunLiveSuite(mock) failed: %v", err)
	}
	t.Log("\n" + FormatLiveABMarkdown(records))

	if len(records) != len(DefaultTasks())*2 {
		t.Fatalf("expected %d records, got %d", len(DefaultTasks())*2, len(records))
	}
	var natTok, hybTok int
	for _, r := range records {
		if !r.Grade.Passed {
			t.Errorf("mock run failed grading: task=%s arm=%s details=%s", r.TaskID, r.Arm, r.Grade.Details)
		}
		if r.Arm == "native" {
			natTok += r.CumulativeEstTokens
		} else if r.Arm == "hybrid" {
			hybTok += r.CumulativeEstTokens
		}
	}
	if hybTok >= natTok {
		t.Errorf("expected hybrid cumulative tokens (%d) < native (%d)", hybTok, natTok)
	}
}

func TestMCPBenchServerLiveABFlow(t *testing.T) {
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

	// 3. Arm B (hybrid) on audit-callers via bench_code_read
	startHybTxt, isErr := toolCall("bench_start", map[string]any{"taskId": "audit-callers", "arm": "hybrid", "label": "ci-test"})
	if isErr {
		t.Fatalf("bench_start hybrid failed: %s", startHybTxt)
	}
	var startHyb struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal([]byte(startHybTxt), &startHyb)

	cmTxt, cmErr := toolCall("bench_code_read", map[string]any{
		"runId": startHyb.RunID,
		"code":  `print(JSON.stringify(fs.callers("ChargePayment", "**/*.go").map(c => c.file + ":" + c.caller)));`,
	})
	if cmErr || !strings.Contains(cmTxt, "HandleManualCapture") {
		t.Fatalf("bench_code_read failed: err=%v txt=%s", cmErr, cmTxt)
	}
	subHybTxt, subHybErr := toolCall("bench_submit", map[string]any{
		"runId":  startHyb.RunID,
		"answer": cmTxt,
	})
	if subHybErr || !strings.Contains(subHybTxt, `"passed": true`) {
		t.Fatalf("bench_submit hybrid failed: err=%v txt=%s", subHybErr, subHybTxt)
	}

	// 4. Generate side-by-side A/B report & verify persistence to disk
	repTxt, repErr := toolCall("bench_report", map[string]any{"label": "ci-test"})
	if repErr || !strings.Contains(repTxt, "hybrid vs. native") {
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
	bin := testServerBinary(t)
	srv := NewMCPBenchServer(bin, "")
	defer srv.Close()

	var startedIDs []string
	for i := 0; i < maxActiveBenchRuns; i++ {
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
	for i := 0; i < 4; i++ {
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
	for i := 0; i < workers; i++ {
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
	run3ID, run3Dir := startRun("hybrid")
	if run3ID == "" {
		t.Fatalf("expected run3 to start after reaping idle run2")
	}

	if _, err := os.Stat(run2Dir); !os.IsNotExist(err) {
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

	// Refresh run3 via bench_code_exec and bench_native.
	advance(20 * time.Minute)
	execTxt, execErr := callBenchTool(t, srv, "bench_code_exec", map[string]any{
		"runId":  run3ID,
		"code":   `print("exec-alive")`,
		"dryRun": true,
	})
	if execErr || !strings.Contains(execTxt, "exec-alive") {
		t.Fatalf("bench_code_exec failed: err=%v txt=%s", execErr, execTxt)
	}
	natTxt, natErr := callBenchTool(t, srv, "bench_native", map[string]any{
		"runId": run3ID,
		"tool":  "glob",
		"args":  map[string]any{"pattern": "*.go"},
	})
	if natErr {
		t.Fatalf("bench_native failed: %s", natTxt)
	}

	// At this point run1 has been idle for 35m (>=30m TTL) while run3 was just active.
	run4ID, _ := startRun("native")
	if run4ID == "" {
		t.Fatalf("expected run4 to start after reaping idle run1")
	}
	if _, err := os.Stat(run1Dir); !os.IsNotExist(err) {
		t.Fatalf("expected expired run1 fixture dir %s to be cleaned up, stat err=%v", run1Dir, err)
	}
	if _, err := os.Stat(run3Dir); err != nil {
		t.Fatalf("expected active run3 fixture dir %s to remain, stat err=%v", run3Dir, err)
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
