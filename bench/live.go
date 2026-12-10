package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// ToolDef is a provider-neutral tool schema.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ToolCall represents a single tool invocation requested by an LLM.
type ToolCall struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

// LLMMessage is a provider-neutral chat message.
type LLMMessage struct {
	Role       string     `json:"role"` // "system", "user", "assistant", "tool"
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"toolCalls,omitempty"`
	ToolCallID string     `json:"toolCallId,omitempty"`
	ToolName   string     `json:"toolName,omitempty"`
}

// LLMUsage records exact API-reported token usage for one LLM turn.
type LLMUsage struct {
	InputTokens  int `json:"inputTokens"`
	CachedTokens int `json:"cachedTokens"`
	OutputTokens int `json:"outputTokens"`
}

// LLMResponse is one turn returned by an LLMClient.
type LLMResponse struct {
	Content   string
	ToolCalls []ToolCall
	Usage     LLMUsage
}

// LLMClient abstracts any chat-with-tools LLM provider (mock, OpenAI-compatible,
// Anthropic, Gemini).
type LLMClient interface {
	Chat(ctx context.Context, messages []LLMMessage, tools []ToolDef) (LLMResponse, error)
}

// LiveRunRecord captures all accuracy and token telemetry for one (task, arm) run.
// Shared between the headless CLI live runner and the zero-API-key MCP harness.
type LiveRunRecord struct {
	RunID               string      `json:"runId"`
	Source              string      `json:"source"` // "mcp" or "cli"
	Label               string      `json:"label,omitempty"`
	Model               string      `json:"model,omitempty"`
	TaskID              string      `json:"taskId"`
	TaskTitle           string      `json:"taskTitle"`
	Arm                 string      `json:"arm"` // "native", "hybrid", "codemode"
	StartedAt           string      `json:"startedAt"`
	CompletedAt         string      `json:"completedAt"`
	DurationMs          int64       `json:"durationMs"`
	Turns               int         `json:"turns"`
	ToolCalls           int         `json:"toolCalls"`
	ToolErrors          int         `json:"toolErrors"`
	NativeToolCalls     int         `json:"nativeToolCalls"`
	CodeModeToolCalls   int         `json:"codeModeToolCalls"`
	ArgEstTokens        int         `json:"argEstTokens"`        // Estimated tokens in tool-call arguments (output proxy)
	ResultEstTokens     int         `json:"resultEstTokens"`     // Estimated tokens in tool outputs (context payload)
	CumulativeEstTokens int         `json:"cumulativeEstTokens"` // Estimated cumulative multi-turn prompt tokens
	ExactInputTokens    int         `json:"exactInputTokens"`    // Exact API/host-reported input tokens (0 if unavailable)
	ExactCachedTokens   int         `json:"exactCachedTokens"`   // Exact API/host-reported cached input tokens
	ExactOutputTokens   int         `json:"exactOutputTokens"`   // Exact API/host-reported output tokens
	Grade               GradeResult `json:"grade"`
	FinalAnswerPreview  string      `json:"finalAnswerPreview,omitempty"`
}

// LiveConfig configures a headless CLI live A/B benchmark run.
type LiveConfig struct {
	ServerBin string
	Provider  string // "mock", "openai", "anthropic", "gemini"
	Model     string
	BaseURL   string
	APIKey    string
	Label     string
	Arms      []string
	TaskIDs   []string
	MaxTurns  int
}

// RunLiveSuite runs the selected tasks across the requested arms using an LLMClient.
func RunLiveSuite(ctx context.Context, cfg LiveConfig) ([]LiveRunRecord, error) {
	if len(cfg.Arms) == 0 {
		cfg.Arms = []string{"native", "hybrid"}
	}
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = 20
	}
	tasks := DefaultTasks()
	if len(cfg.TaskIDs) > 0 {
		filter := map[string]bool{}
		for _, id := range cfg.TaskIDs {
			filter[id] = true
		}
		var picked []BenchTask
		for _, t := range tasks {
			if filter[t.ID] {
				picked = append(picked, t)
			}
		}
		tasks = picked
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("no matching benchmark tasks")
	}

	var results []LiveRunRecord
	for _, task := range tasks {
		for _, arm := range cfg.Arms {
			client, err := buildLLMClient(cfg, task.ID, arm)
			if err != nil {
				return nil, err
			}
			rec, err := runSingleLiveTask(ctx, cfg, client, task, arm)
			if err != nil {
				return nil, fmt.Errorf("task=%s arm=%s: %w", task.ID, arm, err)
			}
			results = append(results, rec)
		}
	}
	return results, nil
}

func runSingleLiveTask(ctx context.Context, cfg LiveConfig, client LLMClient, task BenchTask, arm string) (LiveRunRecord, error) {
	gt, cleanup, err := CreateFixtureRepo(task.WithTaxBug)
	if err != nil {
		return LiveRunRecord{}, err
	}
	defer cleanup()

	nativeWS, err := NewNativeWorkspace(gt.RootDir)
	if err != nil {
		return LiveRunRecord{}, err
	}

	var mcpClient *MCPClient
	if arm == "hybrid" || arm == "codemode" {
		mcpClient, err = StartMCPClient(cfg.ServerBin, gt.RootDir)
		if err != nil {
			return LiveRunRecord{}, err
		}
		defer mcpClient.Close()
	}

	tools, err := buildArmTools(arm, mcpClient)
	if err != nil {
		return LiveRunRecord{}, err
	}

	started := time.Now()
	messages := []LLMMessage{
		{Role: "system", Content: ArmPolicyPrompt(arm)},
		{Role: "user", Content: task.Prompt},
	}

	baseTok := EstimateTokens(messages[0].Content) + EstimateTokens(messages[1].Content)
	var exchanges [][]ToolExchange
	rec := LiveRunRecord{
		RunID:     fmt.Sprintf("cli-%s-%s-%d", task.ID, arm, started.UnixNano()%100000),
		Source:    "cli",
		Label:     cfg.Label,
		Model:     cfg.Model,
		TaskID:    task.ID,
		TaskTitle: task.Title,
		Arm:       arm,
		StartedAt: started.UTC().Format(time.RFC3339),
	}

	var finalAnswer string
	for turn := 0; turn < cfg.MaxTurns; turn++ {
		resp, err := client.Chat(ctx, messages, tools)
		if err != nil {
			return rec, err
		}
		rec.Turns++
		rec.ExactInputTokens += resp.Usage.InputTokens
		rec.ExactCachedTokens += resp.Usage.CachedTokens
		rec.ExactOutputTokens += resp.Usage.OutputTokens

		if len(resp.ToolCalls) == 0 {
			finalAnswer = resp.Content
			break
		}

		messages = append(messages, LLMMessage{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})

		var turnEx []ToolExchange
		for _, tc := range resp.ToolCalls {
			rec.ToolCalls++
			argsBytes, _ := json.Marshal(tc.Args)
			var (
				out   string
				isErr bool
			)
			switch tc.Name {
			case "code_read", "code_exec", "code_api":
				rec.CodeModeToolCalls++
				if mcpClient == nil {
					out = "error: code-mode tools are disabled in this arm"
					isErr = true
				} else {
					fwdArgs := stripCwdArg(tc.Args)
					res, callErr := mcpClient.CallTool(tc.Name, fwdArgs)
					if callErr != nil {
						out = "error: " + callErr.Error()
						isErr = true
					} else {
						out = res.Text
						isErr = res.IsError
					}
				}
			default:
				rec.NativeToolCalls++
				if arm == "codemode" {
					out = "error: native tools are disabled in codemode arm"
					isErr = true
				} else {
					out, isErr = nativeWS.Dispatch(tc.Name, tc.Args)
				}
			}
			if isErr {
				rec.ToolErrors++
			}
			turnEx = append(turnEx, ToolExchange{
				ToolName: tc.Name,
				ArgsJSON: string(argsBytes),
				Output:   out,
			})
			messages = append(messages, LLMMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Content:    out,
			})
		}
		exchanges = append(exchanges, turnEx)
	}

	tokSum := ComputeMultiTurnTokens(baseTok, exchanges)
	rec.ArgEstTokens = tokSum.CallInputTokens
	rec.ResultEstTokens = tokSum.ToolResultTokens
	rec.CumulativeEstTokens = tokSum.CumulativeInputTokens
	rec.DurationMs = time.Since(started).Milliseconds()
	rec.CompletedAt = time.Now().UTC().Format(time.RFC3339)
	rec.Grade = task.Grade(nativeWS, gt, finalAnswer)
	rec.FinalAnswerPreview = trimForGrade(finalAnswer, 180)
	return rec, nil
}

func buildArmTools(arm string, mcpClient *MCPClient) ([]ToolDef, error) {
	var tools []ToolDef
	if arm == "native" || arm == "hybrid" {
		tools = append(tools, NativeToolSchemas()...)
	}
	if (arm == "hybrid" || arm == "codemode") && mcpClient != nil {
		rawTools, err := mcpClient.ListTools()
		if err != nil {
			return nil, err
		}
		for _, raw := range rawTools {
			name, _ := raw["name"].(string)
			desc, _ := raw["description"].(string)
			schema, _ := raw["inputSchema"].(map[string]any)
			if name == "code_api" {
				continue // skip optional helper doc tool from default schema overhead
			}
			schema = stripCwdFromSchema(schema)
			tools = append(tools, ToolDef{Name: name, Description: desc, Parameters: schema})
		}
	}
	return tools, nil
}

func stripCwdArg(args map[string]any) map[string]any {
	fwdArgs := make(map[string]any, len(args))
	for k, v := range args {
		if k == "cwd" {
			continue // always jail to isolated run workspace
		}
		fwdArgs[k] = v
	}
	return fwdArgs
}

func stripCwdFromSchema(schema map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	out := make(map[string]any, len(schema))
	for k, v := range schema {
		out[k] = v
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		newProps := make(map[string]any, len(props))
		for k, v := range props {
			if k == "cwd" {
				continue
			}
			newProps[k] = v
		}
		out["properties"] = newProps
	}
	if req, ok := schema["required"].([]any); ok {
		newReq := make([]any, 0, len(req))
		for _, r := range req {
			if s, ok := r.(string); ok && s == "cwd" {
				continue
			}
			newReq = append(newReq, r)
		}
		out["required"] = newReq
	}
	return out
}

func buildLLMClient(cfg LiveConfig, taskID, arm string) (LLMClient, error) {
	switch strings.ToLower(cfg.Provider) {
	case "", "mock":
		return &mockAgentClient{taskID: taskID, arm: arm}, nil
	case "openai":
		key := cfg.APIKey
		if key == "" {
			key = os.Getenv("OPENAI_API_KEY")
		}
		base := cfg.BaseURL
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		if cfg.Model == "" {
			return nil, fmt.Errorf("-model is required for openai provider")
		}
		return &openAIClient{baseURL: strings.TrimRight(base, "/"), apiKey: key, model: cfg.Model}, nil
	case "anthropic":
		key := cfg.APIKey
		if key == "" {
			key = os.Getenv("ANTHROPIC_API_KEY")
		}
		base := cfg.BaseURL
		if base == "" {
			base = "https://api.anthropic.com/v1"
		}
		if cfg.Model == "" {
			return nil, fmt.Errorf("-model is required for anthropic provider")
		}
		return &anthropicClient{baseURL: strings.TrimRight(base, "/"), apiKey: key, model: cfg.Model}, nil
	case "gemini":
		key := cfg.APIKey
		if key == "" {
			key = os.Getenv("GEMINI_API_KEY")
		}
		base := cfg.BaseURL
		if base == "" {
			base = "https://generativelanguage.googleapis.com/v1beta"
		}
		if cfg.Model == "" {
			return nil, fmt.Errorf("-model is required for gemini provider")
		}
		return &geminiClient{baseURL: strings.TrimRight(base, "/"), apiKey: key, model: cfg.Model}, nil
	default:
		return nil, fmt.Errorf("unsupported provider %q (use mock, openai, anthropic, or gemini)", cfg.Provider)
	}
}

// --- MOCK DETERMINISTIC AGENT (offline dry-run of the live A/B loop) ---

type mockAgentClient struct {
	taskID string
	arm    string
	step   int
}

func (m *mockAgentClient) Chat(_ context.Context, msgs []LLMMessage, _ []ToolDef) (LLMResponse, error) {
	m.step++
	inTok := 0
	for _, msg := range msgs {
		inTok += EstimateTokens(msg.Content)
	}
	useCM := m.arm == "hybrid" || m.arm == "codemode"
	var resp LLMResponse

	switch m.taskID {
	case "audit-callers":
		if useCM {
			if m.step == 1 {
				resp.ToolCalls = []ToolCall{{
					ID: "tc_1", Name: "code_read",
					Args: map[string]any{"code": `print(JSON.stringify(fs.callers("ChargePayment", "**/*.go").map(c => c.file + ":" + c.caller)));`},
				}}
			} else {
				resp.Content = "Callers of ChargePayment:\n- internal/orders/service.go:CreateOrder\n- internal/orders/service.go:RetryCharge\n- internal/subscriptions/renew.go:RenewMonthly\n- internal/modules/webhook.go:HandleManualCapture"
			}
		} else {
			switch m.step {
			case 1:
				resp.ToolCalls = []ToolCall{{ID: "tc_1", Name: "grep", Args: map[string]any{"pattern": "ChargePayment", "glob": "**/*.go"}}}
			case 2:
				resp.ToolCalls = []ToolCall{
					{ID: "tc_2", Name: "read_file", Args: map[string]any{"path": "internal/orders/service.go", "startLine": 1, "endLine": 120}},
					{ID: "tc_3", Name: "read_file", Args: map[string]any{"path": "internal/subscriptions/renew.go"}},
					{ID: "tc_4", Name: "read_file", Args: map[string]any{"path": "internal/modules/webhook.go"}},
				}
			default:
				resp.Content = "Callers of ChargePayment: CreateOrder, RetryCharge, RenewMonthly, HandleManualCapture."
			}
		}

	case "bugfix-large-file":
		if useCM {
			switch m.step {
			case 1:
				resp.ToolCalls = []ToolCall{{
					ID: "tc_1", Name: "code_read",
					Args: map[string]any{"code": `print(fs.readFn("internal/orders/service.go", "ComputeTaxCents").text);`},
				}}
			case 2:
				if m.arm == "hybrid" {
					// Hybrid policy: use native edit_file for 1-file edit!
					resp.ToolCalls = []ToolCall{{
						ID: "tc_2", Name: "edit_file",
						Args: map[string]any{
							"path":        "internal/orders/service.go",
							"target":      "return (subtotalCents * int64(s.cfg.TaxBasisPoints)) / 1000",
							"replacement": "return (subtotalCents * int64(s.cfg.TaxBasisPoints)) / 10000",
						},
					}}
				} else {
					resp.ToolCalls = []ToolCall{{
						ID: "tc_2", Name: "code_exec",
						Args: map[string]any{
							"code": `fs.edit("internal/orders/service.go", "return (subtotalCents * int64(s.cfg.TaxBasisPoints)) / 1000", "return (subtotalCents * int64(s.cfg.TaxBasisPoints)) / 10000"); const r = sh.check("go test ./..."); print(JSON.stringify({ok: r.ok, code: r.code}));`,
						},
					}}
				}
			case 3:
				if m.arm == "hybrid" {
					resp.ToolCalls = []ToolCall{{
						ID: "tc_3", Name: "code_exec",
						Args: map[string]any{"code": `const r = sh.check("go test ./..."); print(JSON.stringify({ok: r.ok, code: r.code}));`},
					}}
				} else {
					resp.Content = "Fixed ComputeTaxCents divisor from 1000 to 10000; go test ./... passes."
				}
			default:
				resp.Content = "Fixed ComputeTaxCents divisor from 1000 to 10000; go test ./... passes."
			}
		} else {
			switch m.step {
			case 1:
				resp.ToolCalls = []ToolCall{{ID: "tc_1", Name: "run_command", Args: map[string]any{"command": "go test ./..."}}}
			case 2:
				resp.ToolCalls = []ToolCall{{ID: "tc_2", Name: "read_file", Args: map[string]any{"path": "internal/orders/service.go"}}}
			case 3:
				resp.ToolCalls = []ToolCall{{
					ID: "tc_3", Name: "edit_file",
					Args: map[string]any{
						"path":        "internal/orders/service.go",
						"target":      "return (subtotalCents * int64(s.cfg.TaxBasisPoints)) / 1000",
						"replacement": "return (subtotalCents * int64(s.cfg.TaxBasisPoints)) / 10000",
					},
				}}
			case 4:
				resp.ToolCalls = []ToolCall{{ID: "tc_4", Name: "run_command", Args: map[string]any{"command": "go test ./..."}}}
			default:
				resp.Content = "Fixed ComputeTaxCents divisor from 1000 to 10000; go test ./... passes."
			}
		}

	case "bulk-refactor-12":
		if useCM {
			if m.step == 1 {
				resp.ToolCalls = []ToolCall{{
					ID: "tc_1", Name: "code_exec",
					Args: map[string]any{
						"diffMode": "stat",
						"code": `const files = [...new Set(fs.grep("LegacyConfig", "**/*.go").map(h => h.file))];
for (const f of files) { fs.edit(f, "LegacyConfig", "RuntimeConfig", { replaceAll: true }); }
const r = sh.check("go test ./...");
print(JSON.stringify({ files: files.length, ok: r.ok, code: r.code }));`,
					},
				}}
			} else {
				resp.Content = "Renamed LegacyConfig -> RuntimeConfig across all 14 Go files; go test ./... passes."
			}
		} else {
			files := []string{
				"internal/config/config.go", "internal/orders/service.go", "internal/orders/service_test.go",
				"internal/subscriptions/renew.go", "internal/modules/auth.go", "internal/modules/cache.go",
				"internal/modules/catalog.go", "internal/modules/dispatch.go", "internal/modules/inventory.go",
				"internal/modules/metrics.go", "internal/modules/notify.go", "internal/modules/pricing.go",
				"internal/modules/shipping.go", "internal/modules/webhook.go",
			}
			switch m.step {
			case 1:
				resp.ToolCalls = []ToolCall{{ID: "tc_1", Name: "grep", Args: map[string]any{"pattern": "LegacyConfig", "glob": "**/*.go"}}}
			case 2:
				for i, f := range files[:7] {
					resp.ToolCalls = append(resp.ToolCalls, ToolCall{
						ID: fmt.Sprintf("tc_a_%d", i), Name: "edit_file",
						Args: map[string]any{"path": f, "target": "LegacyConfig", "replacement": "RuntimeConfig", "replaceAll": true},
					})
				}
			case 3:
				for i, f := range files[7:] {
					resp.ToolCalls = append(resp.ToolCalls, ToolCall{
						ID: fmt.Sprintf("tc_b_%d", i), Name: "edit_file",
						Args: map[string]any{"path": f, "target": "LegacyConfig", "replacement": "RuntimeConfig", "replaceAll": true},
					})
				}
			case 4:
				resp.ToolCalls = []ToolCall{{ID: "tc_test", Name: "run_command", Args: map[string]any{"command": "go test ./..."}}}
			default:
				resp.Content = "Renamed LegacyConfig -> RuntimeConfig across all 14 Go files; go test ./... passes."
			}
		}

	case "multi-lang-trace":
		if useCM {
			if m.step == 1 {
				resp.ToolCalls = []ToolCall{{
					ID: "tc_1", Name: "code_read",
					Args: map[string]any{
						"code": `print(fs.readSmart(["internal/config/config.go","web/client.ts","scripts/reconcile.py","native/pricing.rs","android/PaymentHelper.smali"]));`,
					},
				}}
			} else {
				resp.Content = "1. Shared tax basis points: 825\n2. Rust struct: TaxCalculator\n3. Smali overloads: compute(I)I and compute(Ljava/lang/String;)V"
			}
		} else {
			if m.step == 1 {
				for i, p := range []string{"internal/config/config.go", "web/client.ts", "scripts/reconcile.py", "native/pricing.rs", "android/PaymentHelper.smali"} {
					resp.ToolCalls = append(resp.ToolCalls, ToolCall{
						ID: fmt.Sprintf("tc_%d", i), Name: "read_file", Args: map[string]any{"path": p},
					})
				}
			} else {
				resp.Content = "1. Shared tax basis points: 825\n2. Rust struct: TaxCalculator\n3. Smali overloads: compute(I)I and compute(Ljava/lang/String;)V"
			}
		}
	}

	outTok := EstimateTokens(resp.Content)
	for _, tc := range resp.ToolCalls {
		b, _ := json.Marshal(tc.Args)
		outTok += 12 + EstimateTokens(tc.Name) + EstimateTokens(string(b))
	}
	resp.Usage = LLMUsage{InputTokens: inTok, OutputTokens: outTok}
	return resp, nil
}

// --- OPTIONAL HTTP PROVIDERS (OpenAI-compatible, Anthropic, Gemini) ---

type openAIClient struct {
	baseURL string
	apiKey  string
	model   string
}

func (c *openAIClient) Chat(ctx context.Context, msgs []LLMMessage, tools []ToolDef) (LLMResponse, error) {
	var oaiMsgs []map[string]any
	for _, m := range msgs {
		item := map[string]any{"role": m.Role}
		if m.Content != "" {
			item["content"] = m.Content
		}
		if m.Role == "tool" {
			item["tool_call_id"] = m.ToolCallID
		}
		if len(m.ToolCalls) > 0 {
			var tcs []map[string]any
			for _, tc := range m.ToolCalls {
				argsB, _ := json.Marshal(tc.Args)
				tcs = append(tcs, map[string]any{
					"id":   tc.ID,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": string(argsB),
					},
				})
			}
			item["tool_calls"] = tcs
		}
		oaiMsgs = append(oaiMsgs, item)
	}
	var oaiTools []map[string]any
	for _, t := range tools {
		oaiTools = append(oaiTools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			},
		})
	}
	payload := map[string]any{
		"model":       c.model,
		"messages":    oaiMsgs,
		"tools":       oaiTools,
		"temperature": 0,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return LLMResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return LLMResponse{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return LLMResponse{}, fmt.Errorf("openai http %d: %s", resp.StatusCode, string(raw))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return LLMResponse{}, err
	}
	if len(parsed.Choices) == 0 {
		return LLMResponse{}, fmt.Errorf("empty openai choices")
	}
	msg := parsed.Choices[0].Message
	out := LLMResponse{
		Content: msg.Content,
		Usage: LLMUsage{
			InputTokens:  parsed.Usage.PromptTokens,
			CachedTokens: parsed.Usage.PromptTokensDetails.CachedTokens,
			OutputTokens: parsed.Usage.CompletionTokens,
		},
	}
	for _, tc := range msg.ToolCalls {
		args := map[string]any{}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		out.ToolCalls = append(out.ToolCalls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Args: args})
	}
	return out, nil
}

type anthropicClient struct {
	baseURL string
	apiKey  string
	model   string
}

func (c *anthropicClient) Chat(ctx context.Context, msgs []LLMMessage, tools []ToolDef) (LLMResponse, error) {
	var systemText string
	var antMsgs []map[string]any
	for _, m := range msgs {
		switch m.Role {
		case "system":
			systemText = m.Content
		case "user":
			antMsgs = append(antMsgs, map[string]any{"role": "user", "content": m.Content})
		case "assistant":
			var blocks []map[string]any
			if m.Content != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				blocks = append(blocks, map[string]any{"type": "tool_use", "id": tc.ID, "name": tc.Name, "input": tc.Args})
			}
			antMsgs = append(antMsgs, map[string]any{"role": "assistant", "content": blocks})
		case "tool":
			block := map[string]any{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": m.Content}
			if len(antMsgs) > 0 && antMsgs[len(antMsgs)-1]["role"] == "user" {
				if arr, ok := antMsgs[len(antMsgs)-1]["content"].([]map[string]any); ok {
					antMsgs[len(antMsgs)-1]["content"] = append(arr, block)
					continue
				}
			}
			antMsgs = append(antMsgs, map[string]any{"role": "user", "content": []map[string]any{block}})
		}
	}
	var antTools []map[string]any
	for _, t := range tools {
		antTools = append(antTools, map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": t.Parameters,
		})
	}
	payload := map[string]any{
		"model":       c.model,
		"max_tokens":  4096,
		"temperature": 0,
		"system":      systemText,
		"messages":    antMsgs,
		"tools":       antTools,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/messages", bytes.NewReader(body))
	if err != nil {
		return LLMResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return LLMResponse{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return LLMResponse{}, fmt.Errorf("anthropic http %d: %s", resp.StatusCode, string(raw))
	}
	var parsed struct {
		Content []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
		Usage struct {
			InputTokens          int `json:"input_tokens"`
			CacheReadInputTokens int `json:"cache_read_input_tokens"`
			OutputTokens         int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return LLMResponse{}, err
	}
	out := LLMResponse{
		Usage: LLMUsage{
			InputTokens:  parsed.Usage.InputTokens + parsed.Usage.CacheReadInputTokens,
			CachedTokens: parsed.Usage.CacheReadInputTokens,
			OutputTokens: parsed.Usage.OutputTokens,
		},
	}
	var texts []string
	for _, b := range parsed.Content {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "tool_use":
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: b.ID, Name: b.Name, Args: b.Input})
		}
	}
	out.Content = strings.Join(texts, "\n")
	return out, nil
}

type geminiClient struct {
	baseURL string
	apiKey  string
	model   string
}

func sanitizeTransportError(err error, apiKey string) error {
	if err == nil {
		return nil
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		sanitizedURL := uerr.URL
		if parsed, parseErr := url.Parse(sanitizedURL); parseErr == nil {
			parsed.RawQuery = ""
			parsed.User = nil
			sanitizedURL = parsed.String()
		} else if idx := strings.IndexByte(sanitizedURL, '?'); idx >= 0 {
			sanitizedURL = sanitizedURL[:idx]
		}
		if apiKey != "" {
			sanitizedURL = strings.ReplaceAll(sanitizedURL, apiKey, "[REDACTED]")
		}
		cleaned := &url.Error{
			Op:  uerr.Op,
			URL: sanitizedURL,
			Err: uerr.Err,
		}
		if apiKey != "" && strings.Contains(cleaned.Error(), apiKey) {
			return fmt.Errorf("%s", strings.ReplaceAll(cleaned.Error(), apiKey, "[REDACTED]"))
		}
		return cleaned
	}
	if apiKey != "" && strings.Contains(err.Error(), apiKey) {
		return fmt.Errorf("%s", strings.ReplaceAll(err.Error(), apiKey, "[REDACTED]"))
	}
	return err
}

func (c *geminiClient) Chat(ctx context.Context, msgs []LLMMessage, tools []ToolDef) (LLMResponse, error) {
	var sysText string
	var contents []map[string]any
	for _, m := range msgs {
		switch m.Role {
		case "system":
			sysText = m.Content
		case "user":
			contents = append(contents, map[string]any{"role": "user", "parts": []map[string]any{{"text": m.Content}}})
		case "assistant":
			var parts []map[string]any
			if m.Content != "" {
				parts = append(parts, map[string]any{"text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				parts = append(parts, map[string]any{"functionCall": map[string]any{"name": tc.Name, "args": tc.Args}})
			}
			contents = append(contents, map[string]any{"role": "model", "parts": parts})
		case "tool":
			part := map[string]any{
				"functionResponse": map[string]any{
					"name":     m.ToolName,
					"response": map[string]any{"result": m.Content},
				},
			}
			contents = append(contents, map[string]any{"role": "user", "parts": []map[string]any{part}})
		}
	}
	var decls []map[string]any
	for _, t := range tools {
		decls = append(decls, map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"parameters":  t.Parameters,
		})
	}
	payload := map[string]any{
		"contents":         contents,
		"tools":            []map[string]any{{"functionDeclarations": decls}},
		"generationConfig": map[string]any{"temperature": 0},
	}
	if sysText != "" {
		payload["systemInstruction"] = map[string]any{"parts": []map[string]any{{"text": sysText}}}
	}
	body, _ := json.Marshal(payload)
	reqURL := fmt.Sprintf("%s/models/%s:generateContent", c.baseURL, c.model)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return LLMResponse{}, sanitizeTransportError(err, c.apiKey)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("x-goog-api-key", c.apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return LLMResponse{}, sanitizeTransportError(err, c.apiKey)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return LLMResponse{}, fmt.Errorf("gemini http %d: %s", resp.StatusCode, string(raw))
	}
	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text         string `json:"text"`
					FunctionCall *struct {
						Name string         `json:"name"`
						Args map[string]any `json:"args"`
					} `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount        int `json:"promptTokenCount"`
			CachedContentTokenCount int `json:"cachedContentTokenCount"`
			CandidatesTokenCount    int `json:"candidatesTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return LLMResponse{}, err
	}
	if len(parsed.Candidates) == 0 {
		return LLMResponse{}, fmt.Errorf("empty gemini candidates")
	}
	out := LLMResponse{
		Usage: LLMUsage{
			InputTokens:  parsed.UsageMetadata.PromptTokenCount,
			CachedTokens: parsed.UsageMetadata.CachedContentTokenCount,
			OutputTokens: parsed.UsageMetadata.CandidatesTokenCount,
		},
	}
	var texts []string
	for idx, p := range parsed.Candidates[0].Content.Parts {
		if p.Text != "" {
			texts = append(texts, p.Text)
		}
		if p.FunctionCall != nil {
			out.ToolCalls = append(out.ToolCalls, ToolCall{
				ID:   fmt.Sprintf("gem_tc_%d", idx),
				Name: p.FunctionCall.Name,
				Args: p.FunctionCall.Args,
			})
		}
	}
	out.Content = strings.Join(texts, "\n")
	return out, nil
}

// FormatLiveABMarkdown produces a side-by-side comparison report across arms.
func FormatLiveABMarkdown(records []LiveRunRecord) string {
	var b strings.Builder
	b.WriteString("# code-mode-mcp Live A/B Benchmark Report\n\n")
	if len(records) == 0 {
		b.WriteString("_(No completed runs recorded yet.)_\n")
		return b.String()
	}

	type armAgg struct {
		Runs       int
		Passed     int
		Calls      int
		Errors     int
		ArgTok     int
		ResTok     int
		CumTok     int
		ExactIn    int
		ExactOut   int
		DurationMs int64
	}
	byArm := map[string]*armAgg{}
	var arms []string
	for _, r := range records {
		agg, ok := byArm[r.Arm]
		if !ok {
			agg = &armAgg{}
			byArm[r.Arm] = agg
			arms = append(arms, r.Arm)
		}
		agg.Runs++
		if r.Grade.Passed {
			agg.Passed++
		}
		agg.Calls += r.ToolCalls
		agg.Errors += r.ToolErrors
		agg.ArgTok += r.ArgEstTokens
		agg.ResTok += r.ResultEstTokens
		agg.CumTok += r.CumulativeEstTokens
		agg.ExactIn += r.ExactInputTokens
		agg.ExactOut += r.ExactOutputTokens
		agg.DurationMs += r.DurationMs
	}
	sort.Strings(arms)

	b.WriteString("## Aggregate Summary by Arm\n\n")
	b.WriteString("| Arm | Accuracy (Pass/Total) | Tool Calls | Tool Errors | Arg Est. Tok | Payload Est. Tok | Cumulative Prompt Est. Tok | Exact API In/Out Tok | Total Time |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, arm := range arms {
		a := byArm[arm]
		exactStr := "-"
		if a.ExactIn > 0 || a.ExactOut > 0 {
			exactStr = fmt.Sprintf("%d / %d", a.ExactIn, a.ExactOut)
		}
		fmt.Fprintf(&b, "| %s | %d/%d (%.0f%%) | %d | %d | %d | %d | %d | %s | %dms |\n",
			arm, a.Passed, a.Runs, math.Round(100*float64(a.Passed)/float64(a.Runs)),
			a.Calls, a.Errors, a.ArgTok, a.ResTok, a.CumTok, exactStr, a.DurationMs)
	}

	// Highlight A/B delta when native and hybrid/codemode are both present.
	if nat, ok := byArm["native"]; ok {
		for _, otherArm := range []string{"hybrid", "codemode"} {
			if oth, ok2 := byArm[otherArm]; ok2 && nat.Runs > 0 {
				b.WriteString(fmt.Sprintf("\n**%s vs. native:** Payload tokens **%+.1f%%** | Cumulative prompt tokens **%+.1f%%** | Tool calls **%d -> %d**\n",
					otherArm,
					pctSavings(nat.ResTok, oth.ResTok),
					pctSavings(nat.CumTok, oth.CumTok),
					nat.Calls, oth.Calls,
				))
			}
		}
	}

	b.WriteString("\n## Per-Task Breakdown\n\n")
	b.WriteString("| Task | Arm | Pass | Score | Calls (Nat/CM) | Errors | Payload Tok | Cumul. Prompt Tok | Time | Grader Details |\n")
	b.WriteString("|---|---|---:|---:|---:|---:|---:|---:|---:|---|\n")
	for _, r := range records {
		pass := "FAIL"
		if r.Grade.Passed {
			pass = "PASS"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %.2f | %d (%d/%d) | %d | %d | %d | %dms | %s |\n",
			r.TaskID, r.Arm, pass, r.Grade.Score,
			r.ToolCalls, r.NativeToolCalls, r.CodeModeToolCalls,
			r.ToolErrors, r.ResultEstTokens, r.CumulativeEstTokens, r.DurationMs,
			strings.ReplaceAll(r.Grade.Details, "\n", " "))
	}
	return b.String()
}
