package bench

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	benchMCPName         = "code-mode-bench"
	benchMCPVersion      = "1.0.0"
	benchMCPProto        = "2024-11-05"
	maxActiveBenchRuns   = 8
	benchRunIdleTTL      = 30 * time.Minute
	maxBenchRPCLineBytes = 4 * 1024 * 1024
)

type activeRun struct {
	RunID         string
	Label         string
	Model         string
	Task          BenchTask
	Arm           string
	StartedAt     time.Time
	BasePromptTok int
	GroundTruth   *FixtureGroundTruth
	NativeWS      *NativeWorkspace
	MCPClient     *MCPClient
	Cleanup       func()

	mu                sync.Mutex
	Exchanges         [][]ToolExchange
	lastCallAt        time.Time
	ToolCalls         int
	ToolErrors        int
	NativeToolCalls   int
	CodeModeToolCalls int
}

func (r *activeRun) appendExchangeLocked(ex ToolExchange, now time.Time) {
	// Coalesce burst parallel tool calls arriving within 300ms into the same LLM turn
	// so parallel native tool batches are accounted fairly against single code_read calls.
	if len(r.Exchanges) > 0 && !r.lastCallAt.IsZero() && now.Sub(r.lastCallAt) <= 300*time.Millisecond {
		last := len(r.Exchanges) - 1
		r.Exchanges[last] = append(r.Exchanges[last], ex)
	} else {
		r.Exchanges = append(r.Exchanges, []ToolExchange{ex})
	}
	r.lastCallAt = now
}

func (r *activeRun) recordExchange(toolName string, args map[string]any, output string, isErr, isCodeMode bool, now time.Time) {
	argsB, _ := json.Marshal(args)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ToolCalls++
	if isCodeMode {
		r.CodeModeToolCalls++
	} else {
		r.NativeToolCalls++
	}
	if isErr {
		r.ToolErrors++
	}
	r.appendExchangeLocked(ToolExchange{
		ToolName: toolName,
		ArgsJSON: string(argsB),
		Output:   output,
	}, now)
}

func (r *activeRun) lastActivityAt() time.Time {
	r.mu.Lock()
	last := r.lastCallAt
	r.mu.Unlock()
	if last.IsZero() {
		return r.StartedAt
	}
	return last
}

func cleanupRun(run *activeRun) {
	if run == nil {
		return
	}
	if run.MCPClient != nil {
		_ = run.MCPClient.Close()
	}
	if run.Cleanup != nil {
		run.Cleanup()
	}
}

// MCPBenchServer exposes live A/B benchmarking and offline accuracy/token
// benchmarking as an MCP server (stdio JSON-RPC 2.0), allowing any MCP-enabled
// AI coding assistant (Antigravity, Claude Code, Cursor, etc.) to run real live
// A/B benchmarks directly without needing any external LLM API keys.
type MCPBenchServer struct {
	ServerBin   string
	ResultsPath string

	maxActiveRuns int
	idleTTL       time.Duration
	now           func() time.Time

	mu          sync.Mutex
	activeRuns  map[string]*activeRun
	pendingRuns int
	results     []LiveRunRecord
	seq         atomic.Int64
}

// NewMCPBenchServer creates a new live A/B benchmark MCP server.
// If resultsPath is non-empty, completed runs are persisted and reloaded as JSON.
func NewMCPBenchServer(serverBin, resultsPath string) *MCPBenchServer {
	s := &MCPBenchServer{
		ServerBin:   serverBin,
		ResultsPath: resultsPath,
		activeRuns:  make(map[string]*activeRun),
	}
	if resultsPath != "" {
		if data, err := os.ReadFile(resultsPath); err == nil {
			_ = json.Unmarshal(data, &s.results)
		}
	}
	return s
}

func (s *MCPBenchServer) saveResultsLocked() {
	if s.ResultsPath == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.ResultsPath), 0o755)
	b, err := json.MarshalIndent(s.results, "", "  ")
	if err == nil {
		_ = os.WriteFile(s.ResultsPath, b, 0o644)
	}
}

func (s *MCPBenchServer) maxActiveRunsLimit() int {
	if s.maxActiveRuns > 0 {
		return s.maxActiveRuns
	}
	return maxActiveBenchRuns
}

func (s *MCPBenchServer) idleTTLDuration() time.Duration {
	if s.idleTTL > 0 {
		return s.idleTTL
	}
	return benchRunIdleTTL
}

func (s *MCPBenchServer) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *MCPBenchServer) pruneExpiredRunsLocked(now time.Time) []*activeRun {
	ttl := s.idleTTLDuration()
	var expired []*activeRun
	for id, run := range s.activeRuns {
		if now.Sub(run.lastActivityAt()) >= ttl {
			expired = append(expired, run)
			delete(s.activeRuns, id)
		}
	}
	return expired
}

func (s *MCPBenchServer) reserveRunSlot() (bool, int) {
	limit := s.maxActiveRunsLimit()
	now := s.nowTime()

	s.mu.Lock()
	expired := s.pruneExpiredRunsLocked(now)
	reserved := false
	if len(s.activeRuns)+s.pendingRuns < limit {
		s.pendingRuns++
		reserved = true
	}
	s.mu.Unlock()

	for _, run := range expired {
		cleanupRun(run)
	}
	return reserved, limit
}

func (s *MCPBenchServer) releaseRunSlot() {
	s.mu.Lock()
	if s.pendingRuns > 0 {
		s.pendingRuns--
	}
	s.mu.Unlock()
}

// Close cleans up any unsubmitted temporary workspaces & MCP subprocesses.
func (s *MCPBenchServer) Close() {
	s.mu.Lock()
	runs := make([]*activeRun, 0, len(s.activeRuns))
	for id, run := range s.activeRuns {
		runs = append(runs, run)
		delete(s.activeRuns, id)
	}
	s.mu.Unlock()

	for _, run := range runs {
		cleanupRun(run)
	}
}

type benchRPCReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type benchRPCResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *benchRPCErr    `json:"error,omitempty"`
}

type benchRPCErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const benchServerInstructions = `Live & Offline A/B Benchmark MCP Server for code-mode-mcp (no external LLM API key required).
Workflow for a fair Live A/B Benchmark:
1. Call bench_list_tasks to inspect available tasks and arms (native, hybrid, codemode).
2. For unbiased A/B runs, spawn fresh subagents (one per task+arm) so memory of the fixture repo does not leak between arms.
3. Each arm calls bench_start({ taskId, arm, label?, model? }) -> receives isolated runId + task prompt.
4. Solve the task using ONLY the allowed instrumented tools for that arm:
   - native arm: bench_native({ runId, tool, args }) ONLY (code-mode tools are blocked).
   - hybrid arm: bench_native AND bench_code_read / bench_code_exec following the Hybrid Policy.
   - codemode arm: bench_code_read / bench_code_exec ONLY.
5. Call bench_submit({ runId, answer }) to run automated ground-truth / go test grading and record telemetry.
6. Call bench_report({ label? }) to get the side-by-side accuracy & token comparison table.
Call bench_offline({}) anytime for instant deterministic tool-accuracy + payload-token benchmarking.`

func (s *MCPBenchServer) toolsList() []map[string]any {
	return []map[string]any{
		{
			"name":        "bench_offline",
			"description": "Run the deterministic offline accuracy (precision/recall/F1) and native-vs-code-mode token benchmark suite against the real code-mode-mcp binary.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"format": map[string]any{"type": "string", "enum": []string{"markdown", "json"}, "description": "Output format (default markdown)."},
				},
			},
		},
		{
			"name":        "bench_list_tasks",
			"description": "List available live A/B benchmark tasks, arms (native, hybrid, codemode), and fair A/B execution instructions.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			"name":        "bench_start",
			"description": "Start an isolated live benchmark run for a (taskId, arm) pair. Creates a fresh temporary fixture repo by default, or a detached temporary git worktree when repoPath is provided.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"taskId":           map[string]any{"type": "string", "description": "Task ID from bench_list_tasks (or custom task ID when repoPath is set)."},
					"arm":              map[string]any{"type": "string", "enum": []string{"native", "hybrid", "codemode"}, "description": "Benchmark arm controlling which tools are permitted."},
					"label":            map[string]any{"type": "string", "description": "Optional experiment label to group A/B runs in bench_report."},
					"model":            map[string]any{"type": "string", "description": "Optional model name label for reporting."},
					"repoPath":         map[string]any{"type": "string", "description": "Optional path to a real git repository. When set, creates an isolated detached git worktree at gitRef instead of the synthetic fixture."},
					"gitRef":           map[string]any{"type": "string", "description": "Optional git ref/commit/branch for repoPath (default HEAD)."},
					"prompt":           map[string]any{"type": "string", "description": "Task prompt (required when repoPath is provided)."},
					"verifyCmd":        map[string]any{"type": "string", "description": "Optional shell command run inside the worktree during bench_submit to grade pass/fail."},
					"expectSubstrings": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional case-insensitive substrings required in the final answer for grading."},
				},
				"required": []string{"taskId", "arm"},
			},
		},
		{
			"name":        "bench_native",
			"description": "Execute an instrumented native baseline tool (read_file, glob, grep, edit_file, write_file, run_command) inside a benchmark run's isolated workspace. Allowed in 'native' and 'hybrid' arms.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"runId": map[string]any{"type": "string", "description": "Active runId returned by bench_start."},
					"tool":  map[string]any{"type": "string", "enum": []string{"read_file", "glob", "grep", "edit_file", "write_file", "run_command"}},
					"args":  map[string]any{"type": "object", "description": "Arguments for the native tool (e.g. {path}, {pattern, glob}, {path, target, replacement, replaceAll}, {command})."},
				},
				"required": []string{"runId", "tool"},
			},
		},
		{
			"name":        "bench_code_read",
			"description": "Execute real code-mode-mcp code_read inside a benchmark run's isolated workspace with automatic token/error telemetry. Allowed in 'hybrid' and 'codemode' arms (blocked in 'native').",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"runId":          map[string]any{"type": "string", "description": "Active runId returned by bench_start."},
					"code":           map[string]any{"type": "string", "description": "Read-only JS script."},
					"sessionId":      map[string]any{"type": "string"},
					"resetSession":   map[string]any{"type": "boolean"},
					"maxOutputBytes": map[string]any{"type": "integer"},
					"outputId":       map[string]any{"type": "string"},
					"outputOffset":   map[string]any{"type": "integer"},
				},
				"required": []string{"runId"},
			},
		},
		{
			"name":        "bench_code_exec",
			"description": "Execute real code-mode-mcp code_exec inside a benchmark run's isolated workspace with automatic token/error telemetry. Allowed in 'hybrid' and 'codemode' arms (blocked in 'native').",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"runId":          map[string]any{"type": "string", "description": "Active runId returned by bench_start."},
					"code":           map[string]any{"type": "string", "description": "JS script to execute (optional when files is provided)."},
					"vars":           map[string]any{"type": "object", "description": "Optional key/value map exposed as global vars in JS (avoids template-literal escaping)."},
					"files":          map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Optional map of workspace-relative paths to raw file contents staged atomically before code runs."},
					"dryRun":         map[string]any{"type": "boolean"},
					"atomic":         map[string]any{"type": "boolean"},
					"diffMode":       map[string]any{"type": "string", "enum": []string{"auto", "stat", "compact", "full", "none"}},
					"allowShell":     map[string]any{"type": "boolean"},
					"sessionId":      map[string]any{"type": "string"},
					"resetSession":   map[string]any{"type": "boolean"},
					"maxOutputBytes": map[string]any{"type": "integer"},
				},
				"required": []string{"runId"},
			},
		},
		{
			"name":        "bench_submit",
			"description": "Submit the final answer for a benchmark run, execute automated ground-truth / go test grading, record telemetry, and clean up the isolated workspace.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"runId":                map[string]any{"type": "string", "description": "Active runId returned by bench_start."},
					"answer":               map[string]any{"type": "string", "description": "Final answer text for automated grading."},
					"reportedInputTokens":  map[string]any{"type": "integer", "description": "Optional exact input tokens if known from host client."},
					"reportedOutputTokens": map[string]any{"type": "integer", "description": "Optional exact output tokens if known from host client."},
				},
				"required": []string{"runId", "answer"},
			},
		},
		{
			"name":        "bench_report",
			"description": "Generate a side-by-side Live A/B Comparison Report (Markdown or JSON) across all submitted runs.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"label":  map[string]any{"type": "string", "description": "Optional experiment label filter."},
					"format": map[string]any{"type": "string", "enum": []string{"markdown", "json"}, "description": "Output format (default markdown)."},
					"clear":  map[string]any{"type": "boolean", "description": "If true, clear stored run history before returning."},
				},
			},
		},
	}
}

func textResult(text string, isErr bool) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isErr,
	}
}

// HandleRPC processes a single JSON-RPC 2.0 request.
func (s *MCPBenchServer) HandleRPC(req benchRPCReq) *benchRPCResp {
	switch req.Method {
	case "initialize":
		return &benchRPCResp{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": benchMCPProto,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": benchMCPName, "version": benchMCPVersion},
				"instructions":    benchServerInstructions,
			},
		}
	case "notifications/initialized":
		return nil
	case "ping":
		return &benchRPCResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return &benchRPCResp{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": s.toolsList()},
		}
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &benchRPCResp{JSONRPC: "2.0", ID: req.ID, Error: &benchRPCErr{Code: -32602, Message: "invalid params: " + err.Error()}}
		}
		if params.Arguments == nil {
			params.Arguments = map[string]any{}
		}
		res := s.handleToolCall(params.Name, params.Arguments)
		return &benchRPCResp{JSONRPC: "2.0", ID: req.ID, Result: res}
	default:
		if len(req.ID) == 0 || string(req.ID) == "null" {
			return nil
		}
		return &benchRPCResp{JSONRPC: "2.0", ID: req.ID, Error: &benchRPCErr{Code: -32601, Message: "method not found: " + req.Method}}
	}
}

func argString(args map[string]any, k string) string {
	if v, ok := args[k].(string); ok {
		return v
	}
	return ""
}

func argInt(args map[string]any, k string) int {
	if v, ok := args[k].(float64); ok {
		return int(v)
	}
	return 0
}

func argBool(args map[string]any, k string) bool {
	if v, ok := args[k].(bool); ok {
		return v
	}
	return false
}

func (s *MCPBenchServer) handleToolCall(name string, args map[string]any) map[string]any {
	switch name {
	case "bench_offline":
		return s.handleBenchOffline(args)
	case "bench_list_tasks":
		return s.handleBenchListTasks()
	case "bench_start":
		return s.handleBenchStart(args)
	case "bench_native":
		return s.handleBenchNative(args)
	case "bench_code_read", "bench_code_exec":
		return s.handleBenchCodeMode(name, args)
	case "bench_submit":
		return s.handleBenchSubmit(args)
	case "bench_report":
		return s.handleBenchReport(args)
	default:
		return textResult("unknown tool: "+name, true)
	}
}

func (s *MCPBenchServer) handleBenchOffline(args map[string]any) map[string]any {
	rep, err := RunOfflineBenchmark(s.ServerBin)
	if err != nil {
		return textResult("offline benchmark error: "+err.Error(), true)
	}
	if strings.EqualFold(argString(args, "format"), "json") {
		b, _ := json.MarshalIndent(rep, "", "  ")
		return textResult(string(b), false)
	}
	return textResult(FormatOfflineMarkdown(rep), false)
}

func (s *MCPBenchServer) handleBenchListTasks() map[string]any {
	tasks := DefaultTasks()
	var list []map[string]any
	for _, t := range tasks {
		list = append(list, map[string]any{
			"id":       t.ID,
			"title":    t.Title,
			"category": t.Category,
		})
	}
	payload := map[string]any{
		"arms":        []string{"native", "hybrid", "codemode"},
		"tasks":       list,
		"fairnessTip": "For true blind A/B testing without cross-arm memory contamination, run each (taskId, arm) in a separate fresh subagent that calls bench_start -> bench_* -> bench_submit, then call bench_report from the coordinator.",
	}
	b, _ := json.MarshalIndent(payload, "", "  ")
	return textResult(string(b), false)
}

type runWorkspace struct {
	nativeWS  *NativeWorkspace
	mcpClient *MCPClient
	gt        *FixtureGroundTruth
	gitSHA    string
	cleanup   func()
}

func buildBenchTask(taskID, repoPath string, args map[string]any) (BenchTask, string) {
	if repoPath == "" {
		task, ok := FindTask(taskID)
		if !ok {
			return BenchTask{}, fmt.Sprintf("unknown taskId %q; call bench_list_tasks first (or pass repoPath + prompt for a git worktree task)", taskID)
		}
		return task, ""
	}

	customPrompt := strings.TrimSpace(argString(args, "prompt"))
	if customPrompt == "" {
		return BenchTask{}, "prompt is required when repoPath is set"
	}
	verifyCmd := strings.TrimSpace(argString(args, "verifyCmd"))
	var expectSubstrings []string
	if rawArr, ok := args["expectSubstrings"].([]any); ok {
		for _, elem := range rawArr {
			if s, ok := elem.(string); ok && strings.TrimSpace(s) != "" {
				expectSubstrings = append(expectSubstrings, s)
			}
		}
	}
	return BenchTask{
		ID:       taskID,
		Title:    fmt.Sprintf("Worktree task (%s)", filepath.Base(repoPath)),
		Category: "worktree",
		Prompt:   customPrompt,
		Grade: func(ws *NativeWorkspace, _ *FixtureGroundTruth, finalAnswer string) GradeResult {
			return GradeWorktreeTask(ws.Root, verifyCmd, expectSubstrings, finalAnswer)
		},
	}, ""
}

func (s *MCPBenchServer) initRunWorkspace(repoPath, gitRef, arm string, withTaxBug bool) (*runWorkspace, string) {
	var (
		wsRoot  string
		gt      *FixtureGroundTruth
		cleanup func()
		gitSHA  string
	)
	if repoPath != "" {
		wt, err := CreateTempWorktree(repoPath, gitRef)
		if err != nil {
			return nil, "failed to create temp git worktree: " + err.Error()
		}
		wsRoot = wt.WorktreeDir
		gitSHA = wt.GitSHA
		cleanup = wt.Cleanup
	} else {
		var err error
		gt, cleanup, err = CreateFixtureRepo(withTaxBug)
		if err != nil {
			return nil, "failed to create fixture workspace: " + err.Error()
		}
		wsRoot = gt.RootDir
	}

	nativeWS, err := NewNativeWorkspace(wsRoot)
	if err != nil {
		cleanup()
		return nil, "failed to init workspace: " + err.Error()
	}
	var mcpClient *MCPClient
	if arm == "hybrid" || arm == "codemode" {
		mcpClient, err = StartMCPClient(s.ServerBin, wsRoot)
		if err != nil {
			cleanup()
			return nil, "failed to start code-mode-mcp: " + err.Error()
		}
	}
	return &runWorkspace{
		nativeWS:  nativeWS,
		mcpClient: mcpClient,
		gt:        gt,
		gitSHA:    gitSHA,
		cleanup:   cleanup,
	}, ""
}

func (s *MCPBenchServer) handleBenchStart(args map[string]any) map[string]any {
	taskID := argString(args, "taskId")
	arm := argString(args, "arm")
	repoPath := strings.TrimSpace(argString(args, "repoPath"))
	if arm != "native" && arm != "hybrid" && arm != "codemode" {
		return textResult(fmt.Sprintf("invalid arm %q (must be native, hybrid, or codemode)", arm), true)
	}

	task, errText := buildBenchTask(taskID, repoPath, args)
	if errText != "" {
		return textResult(errText, true)
	}

	reserved, limit := s.reserveRunSlot()
	if !reserved {
		return textResult(fmt.Sprintf("active benchmark run limit reached (%d); submit or wait for idle runs to expire before starting a new run", limit), true)
	}
	committed := false
	defer func() {
		if !committed {
			s.releaseRunSlot()
		}
	}()

	ws, errText := s.initRunWorkspace(repoPath, argString(args, "gitRef"), arm, task.WithTaxBug)
	if errText != "" {
		return textResult(errText, true)
	}

	id := fmt.Sprintf("run_%d_%s_%s", s.seq.Add(1), taskID, arm)
	policy := ArmPolicyPrompt(arm)
	run := &activeRun{
		RunID:         id,
		Label:         argString(args, "label"),
		Model:         argString(args, "model"),
		Task:          task,
		Arm:           arm,
		StartedAt:     s.nowTime(),
		BasePromptTok: EstimateTokens(policy) + EstimateTokens(task.Prompt) + 600,
		GroundTruth:   ws.gt,
		NativeWS:      ws.nativeWS,
		MCPClient:     ws.mcpClient,
		Cleanup:       ws.cleanup,
	}
	s.mu.Lock()
	s.activeRuns[id] = run
	if s.pendingRuns > 0 {
		s.pendingRuns--
	}
	committed = true
	s.mu.Unlock()

	allowed := []string{"bench_native", "bench_submit"}
	switch arm {
	case "hybrid":
		allowed = []string{"bench_native", "bench_code_read", "bench_code_exec", "bench_submit"}
	case "codemode":
		allowed = []string{"bench_code_read", "bench_code_exec", "bench_submit"}
	}

	respPayload := map[string]any{
		"runId":        id,
		"taskId":       task.ID,
		"taskTitle":    task.Title,
		"arm":          arm,
		"allowedTools": allowed,
		"policy":       policy,
		"prompt":       task.Prompt,
		"instructions": "Solve the prompt using ONLY the allowedTools for this runId, then call bench_submit({ runId, answer }). Do NOT inspect host filesystem outside bench_* tools.",
	}
	if ws.gitSHA != "" {
		respPayload["gitSha"] = ws.gitSHA
	}
	out, _ := json.MarshalIndent(respPayload, "", "  ")
	return textResult(string(out), false)
}

func (s *MCPBenchServer) handleBenchNative(args map[string]any) map[string]any {
	run, errText := s.getRun(argString(args, "runId"))
	if errText != "" {
		return textResult(errText, true)
	}
	if run.Arm == "codemode" {
		run.recordError("bench_native", args, "native tools are blocked in codemode arm", s.nowTime())
		return textResult("arm violation: bench_native is blocked in 'codemode' arm (use bench_code_read / bench_code_exec)", true)
	}
	toolName := argString(args, "tool")
	toolArgs, _ := args["args"].(map[string]any)
	if toolArgs == nil {
		toolArgs = map[string]any{}
	}
	out, isErr := run.NativeWS.Dispatch(toolName, toolArgs)
	run.recordExchange(toolName, toolArgs, out, isErr, false, s.nowTime())
	return textResult(out, isErr)
}

func (s *MCPBenchServer) handleBenchCodeMode(name string, args map[string]any) map[string]any {
	run, errText := s.getRun(argString(args, "runId"))
	if errText != "" {
		return textResult(errText, true)
	}
	if run.Arm == "native" || run.MCPClient == nil {
		run.recordError(name, args, "code-mode tools are blocked in native arm", s.nowTime())
		return textResult("arm violation: "+name+" is blocked in 'native' arm (use bench_native)", true)
	}
	mcpTool := "code_read"
	if name == "bench_code_exec" {
		mcpTool = "code_exec"
	}
	fwdArgs := make(map[string]any, len(args))
	for k, v := range args {
		if strings.EqualFold(k, "runId") || strings.EqualFold(k, "cwd") {
			continue // always jail to isolated run workspace!
		}
		fwdArgs[k] = v
	}
	res, err := run.MCPClient.CallTool(mcpTool, fwdArgs)
	out := res.Text
	isErr := res.IsError
	if err != nil {
		out = "mcp call error: " + err.Error()
		isErr = true
	}
	run.recordExchange(mcpTool, fwdArgs, out, isErr, true, s.nowTime())
	return textResult(out, isErr)
}

func (s *MCPBenchServer) handleBenchSubmit(args map[string]any) map[string]any {
	runID := argString(args, "runId")
	s.mu.Lock()
	run, ok := s.activeRuns[runID]
	if ok {
		delete(s.activeRuns, runID)
	}
	s.mu.Unlock()
	if !ok {
		return textResult(fmt.Sprintf("unknown or already-submitted runId %q", runID), true)
	}
	defer cleanupRun(run)

	answer := argString(args, "answer")
	grade := run.Task.Grade(run.NativeWS, run.GroundTruth, answer)

	run.mu.Lock()
	tokSum := ComputeMultiTurnTokens(run.BasePromptTok, run.Exchanges)
	rec := LiveRunRecord{
		RunID:               run.RunID,
		Source:              "mcp",
		Label:               run.Label,
		Model:               run.Model,
		TaskID:              run.Task.ID,
		TaskTitle:           run.Task.Title,
		Arm:                 run.Arm,
		StartedAt:           run.StartedAt.UTC().Format(time.RFC3339),
		CompletedAt:         time.Now().UTC().Format(time.RFC3339),
		DurationMs:          time.Since(run.StartedAt).Milliseconds(),
		Turns:               tokSum.Turns,
		ToolCalls:           run.ToolCalls,
		ToolErrors:          run.ToolErrors,
		NativeToolCalls:     run.NativeToolCalls,
		CodeModeToolCalls:   run.CodeModeToolCalls,
		ArgEstTokens:        tokSum.CallInputTokens,
		ResultEstTokens:     tokSum.ToolResultTokens,
		CumulativeEstTokens: tokSum.CumulativeInputTokens,
		ExactInputTokens:    argInt(args, "reportedInputTokens"),
		ExactOutputTokens:   argInt(args, "reportedOutputTokens"),
		Grade:               grade,
		FinalAnswerPreview:  trimForGrade(answer, 180),
	}
	run.mu.Unlock()

	s.mu.Lock()
	s.results = append(s.results, rec)
	s.saveResultsLocked()
	s.mu.Unlock()

	b, _ := json.MarshalIndent(rec, "", "  ")
	return textResult(string(b), false)
}

func (s *MCPBenchServer) handleBenchReport(args map[string]any) map[string]any {
	label := argString(args, "label")
	clear := argBool(args, "clear")
	s.mu.Lock()
	var filtered []LiveRunRecord
	for _, r := range s.results {
		if label == "" || r.Label == label {
			filtered = append(filtered, r)
		}
	}
	if clear {
		s.results = nil
		s.saveResultsLocked()
	}
	s.mu.Unlock()

	if strings.EqualFold(argString(args, "format"), "json") {
		b, _ := json.MarshalIndent(filtered, "", "  ")
		return textResult(string(b), false)
	}
	return textResult(FormatLiveABMarkdown(filtered), false)
}

func (s *MCPBenchServer) getRun(id string) (*activeRun, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, ok := s.activeRuns[id]
	if !ok {
		return nil, fmt.Sprintf("unknown or already-submitted runId %q", id)
	}
	return run, ""
}

func (r *activeRun) recordError(tool string, args map[string]any, msg string, now time.Time) {
	b, _ := json.Marshal(args)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ToolCalls++
	r.ToolErrors++
	r.lastCallAt = now
	r.Exchanges = append(r.Exchanges, []ToolExchange{{
		ToolName: tool,
		ArgsJSON: string(b),
		Output:   msg,
	}})
}

// ServeStdio runs the benchmark MCP server over stdio newline-delimited JSON-RPC.
func (s *MCPBenchServer) ServeStdio(r io.Reader, w io.Writer) error {
	defer s.Close()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxBenchRPCLineBytes)
	for scanner.Scan() {
		trimmed := bytes.TrimSpace(scanner.Bytes())
		if len(trimmed) == 0 {
			continue
		}
		var req benchRPCReq
		if decErr := json.Unmarshal(trimmed, &req); decErr != nil {
			resp := benchRPCResp{JSONRPC: "2.0", Error: &benchRPCErr{Code: -32700, Message: "parse error: " + decErr.Error()}}
			out, _ := json.Marshal(resp)
			_, _ = w.Write(append(out, '\n'))
			continue
		}
		if resp := s.HandleRPC(req); resp != nil {
			out, _ := json.Marshal(resp)
			if _, wErr := w.Write(append(out, '\n')); wErr != nil {
				return wErr
			}
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			resp := benchRPCResp{
				JSONRPC: "2.0",
				Error:   &benchRPCErr{Code: -32700, Message: fmt.Sprintf("parse error: request line exceeds maximum size of %d bytes", maxBenchRPCLineBytes)},
			}
			out, _ := json.Marshal(resp)
			_, _ = w.Write(append(out, '\n'))
		}
		return err
	}
	return nil
}
