package bench

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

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
