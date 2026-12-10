package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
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

func TestGeminiClientSendsAPIKeyHeader(t *testing.T) {
	t.Run("sets header and omits query parameter", func(t *testing.T) {
		const apiKey = "TEST_GEMINI_SECRET_KEY_1234"
		var gotHeader string
		var gotPath string
		var gotRawQuery string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeader = r.Header.Get("x-goog-api-key")
			gotPath = r.URL.Path
			gotRawQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
		}))
		defer srv.Close()

		client := &geminiClient{
			baseURL: srv.URL,
			apiKey:  apiKey,
			model:   "gemini-test",
		}
		resp, err := client.Chat(context.Background(), []LLMMessage{{Role: "user", Content: "hi"}}, nil)
		if err != nil {
			t.Fatalf("Chat failed: %v", err)
		}
		if resp.Content != "ok" {
			t.Fatalf("expected content 'ok', got %q", resp.Content)
		}
		if gotHeader != apiKey {
			t.Fatalf("expected x-goog-api-key header %q, got %q", apiKey, gotHeader)
		}
		if gotPath != "/models/gemini-test:generateContent" {
			t.Fatalf("expected path /models/gemini-test:generateContent, got %q", gotPath)
		}
		if gotRawQuery != "" {
			t.Fatalf("expected empty query string (no ?key=), got %q", gotRawQuery)
		}
	})

	t.Run("omits header when api key is empty", func(t *testing.T) {
		var hasHeader bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, hasHeader = r.Header["X-Goog-Api-Key"]
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
		}))
		defer srv.Close()

		client := &geminiClient{
			baseURL: srv.URL,
			apiKey:  "",
			model:   "gemini-test",
		}
		if _, err := client.Chat(context.Background(), []LLMMessage{{Role: "user", Content: "hi"}}, nil); err != nil {
			t.Fatalf("Chat failed: %v", err)
		}
		if hasHeader {
			t.Fatalf("expected x-goog-api-key header to be omitted when apiKey is empty")
		}
	})
}

func TestGeminiClientTransportErrorRedactsAPIKey(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	const apiKey = "INERT_GEMINI_API_KEY_MARKER_7391"
	const querySecret = "CUSTOM_QUERY_SECRET_9876"

	cases := []struct {
		name    string
		baseURL string
	}{
		{
			name:    "plain base URL",
			baseURL: "http://" + addr,
		},
		{
			name:    "base URL with query secrets",
			baseURL: "http://" + addr + "?key=" + apiKey + "&token=" + querySecret,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &geminiClient{
				baseURL: tc.baseURL,
				apiKey:  apiKey,
				model:   "gemini-test",
			}
			_, err := client.Chat(context.Background(), []LLMMessage{{Role: "user", Content: "hi"}}, nil)
			if err == nil {
				t.Fatalf("expected transport error against closed listener")
			}
			msg := err.Error()
			if strings.Contains(msg, apiKey) {
				t.Fatalf("transport error leaked apiKey: %s", msg)
			}
			if strings.Contains(msg, querySecret) {
				t.Fatalf("transport error leaked query secret: %s", msg)
			}
		})
	}
}
