package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

	// Baseline call without cwd
	baseOut, baseErr := toolCall("bench_code_read", map[string]any{
		"runId": start.RunID,
		"code":  probeCode,
	})
	if baseErr || !strings.Contains(baseOut, "GOMOD=true") {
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
	if upperErr || upperOut != baseOut {
		t.Fatalf("bench_code_read with CWD should match baseline %q, got err=%v out=%q", baseOut, upperErr, upperOut)
	}

	// Verify working directory did not persist on subsequent bench_code_read call
	afterReadOut, afterReadErr := toolCall("bench_code_read", map[string]any{
		"runId": start.RunID,
		"code":  probeCode,
	})
	if afterReadErr || afterReadOut != baseOut {
		t.Fatalf("subsequent bench_code_read should match baseline %q, got err=%v out=%q", baseOut, afterReadErr, afterReadOut)
	}

	// Attempt to redirect cwd via mixed-case key on bench_code_exec
	execOut, execErr := toolCall("bench_code_exec", map[string]any{
		"runId": start.RunID,
		"Cwd":   "internal/orders",
		"code":  probeCode,
	})
	if execErr || execOut != baseOut {
		t.Fatalf("bench_code_exec with Cwd should match baseline %q, got err=%v out=%q", baseOut, execErr, execOut)
	}

	// Verify working directory did not persist on subsequent bench_code_exec call
	afterExecOut, afterExecErr := toolCall("bench_code_exec", map[string]any{
		"runId": start.RunID,
		"code":  probeCode,
	})
	if afterExecErr || afterExecOut != baseOut {
		t.Fatalf("subsequent bench_code_exec should match baseline %q, got err=%v out=%q", baseOut, afterExecErr, afterExecOut)
	}
}
