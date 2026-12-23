package bench

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxActiveBenchRuns = 8
	benchRunIdleTTL    = 30 * time.Minute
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

func (s *MCPBenchServer) getRun(id string) (*activeRun, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, ok := s.activeRuns[id]
	if !ok {
		return nil, fmt.Sprintf("unknown or already-submitted runId %q", id)
	}
	return run, ""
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
