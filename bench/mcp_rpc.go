package bench

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	benchMCPName         = "code-mode-bench"
	benchMCPVersion      = "1.0.0"
	benchMCPProto        = "2024-11-05"
	maxBenchRPCLineBytes = 4 * 1024 * 1024
)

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
					"timeoutMs":      map[string]any{"type": "integer"},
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
					"timeoutMs":      map[string]any{"type": "integer"},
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
