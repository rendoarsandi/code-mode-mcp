package bench

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// AccuracyMetric captures precision, recall, F1, and pass/fail for one tool accuracy check.
type AccuracyMetric struct {
	Name      string  `json:"name"`
	Category  string  `json:"category"`
	Passed    bool    `json:"passed"`
	TruePos   int     `json:"truePos"`
	FalsePos  int     `json:"falsePos"`
	FalseNeg  int     `json:"falseNeg"`
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	F1        float64 `json:"f1"`
	Details   string  `json:"details"`
	Duration  int64   `json:"durationMs"`
}

// TokenScenarioMetric compares native baseline vs code-mode on one workflow.
type TokenScenarioMetric struct {
	Name                     string           `json:"name"`
	Category                 string           `json:"category"`
	VerifiedAccurate         bool             `json:"verifiedAccurate"`
	RecommendedWinner        string           `json:"recommendedWinner"` // "code_mode" or "native"
	Native                   TurnTokenSummary `json:"native"`
	CodeMode                 TurnTokenSummary `json:"codeMode"`
	PayloadTokenSavingsPct   float64          `json:"payloadTokenSavingsPct"`
	MultiTurnTokenSavingsPct float64          `json:"multiTurnTokenSavingsPct"`
	OutputTokenDelta         int              `json:"outputTokenDelta"` // codeMode - native call args tokens
	Notes                    string           `json:"notes"`
}

// OfflineReport is the complete deterministic offline benchmark output.
type OfflineReport struct {
	GeneratedAt              string                `json:"generatedAt"`
	Accuracy                 []AccuracyMetric      `json:"accuracy"`
	TokenScenarios           []TokenScenarioMetric `json:"tokenScenarios"`
	AccuracyPassed           int                   `json:"accuracyPassed"`
	AccuracyTotal            int                   `json:"accuracyTotal"`
	AvgF1                    float64               `json:"avgF1"`
	AvgPayloadSavingsPct     float64               `json:"avgPayloadSavingsPct"`     // across code_mode-targeted scenarios
	AvgMultiTurnSavingsPct   float64               `json:"avgMultiTurnSavingsPct"`   // across code_mode-targeted scenarios
	TotalNativePayloadTok    int                   `json:"totalNativePayloadTok"`    // across code_mode-targeted scenarios
	TotalCodeModePayloadTok  int                   `json:"totalCodeModePayloadTok"`  // across code_mode-targeted scenarios
	TotalNativeMultiTurnTok  int                   `json:"totalNativeMultiTurnTok"`  // across code_mode-targeted scenarios
	TotalCodeModeMultiTurnTk int                   `json:"totalCodeModeMultiTurnTk"` // across code_mode-targeted scenarios
}

func computePRF1(tp, fp, fn int) (p, r, f1 float64) {
	if tp+fp > 0 {
		p = float64(tp) / float64(tp+fp)
	}
	if tp+fn > 0 {
		r = float64(tp) / float64(tp+fn)
	}
	if p+r > 0 {
		f1 = 2 * p * r / (p + r)
	}
	return p, r, f1
}

func pctSavings(baseline, optimized int) float64 {
	if baseline <= 0 {
		return 0
	}
	return math.Round((1.0-float64(optimized)/float64(baseline))*1000) / 10
}

// RunOfflineBenchmark executes the full deterministic offline accuracy + token suite
// against the real code-mode-mcp binary.
func RunOfflineBenchmark(serverBin string) (*OfflineReport, error) {
	gt, cleanup, err := CreateFixtureRepo(false)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	mcp, err := StartMCPClient(serverBin, gt.RootDir)
	if err != nil {
		return nil, err
	}
	defer mcp.Close()

	native, err := NewNativeWorkspace(gt.RootDir)
	if err != nil {
		return nil, err
	}

	report := &OfflineReport{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
	}

	// --- PART A: TOOL ACCURACY BENCHMARKS ---
	report.Accuracy = append(report.Accuracy,
		benchGoSymbolsAccuracy(mcp, gt),
		benchMultiLangSymbolsAccuracy(mcp, gt),
		benchReadFnAndSmaliAccuracy(mcp),
		benchReadFnAtAccuracy(mcp),
		benchFindSymbolAccuracy(mcp),
		benchCallersAccuracy(mcp, gt),
		benchGrepFnAccuracy(mcp, gt),
		benchAtomicEditAndGuardsAccuracy(mcp, native),
		benchHighFanoutSearchAndReplaceAccuracy(serverBin),
		benchEnvelopeAndCompactionAccuracy(mcp),
	)

	var sumF1 float64
	for _, m := range report.Accuracy {
		report.AccuracyTotal++
		if m.Passed {
			report.AccuracyPassed++
		}
		sumF1 += m.F1
	}
	if report.AccuracyTotal > 0 {
		report.AvgF1 = math.Round((sumF1/float64(report.AccuracyTotal))*1000) / 1000
	}

	// --- PART B: TOKEN EFFICIENCY & MULTI-TURN BENCHMARKS ---
	// Each scenario uses a clean copy if it mutates files.
	report.TokenScenarios = append(report.TokenScenarios,
		benchTokRepoDiscovery(mcp, native),
		benchTokLargeFileLookup(mcp, native),
		benchTokCallerAudit(mcp, native),
		benchTokGrepFnAudit(mcp, native),
		benchTokBulkRefactor12(serverBin),
		benchTokHighFanoutRename35(serverBin),
		benchTokNoisyTestCheck(mcp, native),
		benchTokSingleSmallFileControl(mcp, native),
	)

	for _, sc := range report.TokenScenarios {
		if sc.RecommendedWinner != "code_mode" {
			continue
		}
		report.TotalNativePayloadTok += sc.Native.ToolResultTokens
		report.TotalCodeModePayloadTok += sc.CodeMode.ToolResultTokens
		report.TotalNativeMultiTurnTok += sc.Native.CumulativeInputTokens
		report.TotalCodeModeMultiTurnTk += sc.CodeMode.CumulativeInputTokens
	}
	report.AvgPayloadSavingsPct = pctSavings(report.TotalNativePayloadTok, report.TotalCodeModePayloadTok)
	report.AvgMultiTurnSavingsPct = pctSavings(report.TotalNativeMultiTurnTok, report.TotalCodeModeMultiTurnTk)

	return report, nil
}

func parseJSONFromCodeOutput(text string, dst any) error {
	// code-mode-mcp appends a trailing metadata footer like `[12ms]`.
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[len(lines)-1]), "[") && strings.HasSuffix(strings.TrimSpace(lines[len(lines)-1]), "]") {
		// Only strip metadata footer if it is not a valid JSON array.
		last := strings.TrimSpace(lines[len(lines)-1])
		var tmp []any
		if json.Unmarshal([]byte(last), &tmp) == nil {
			break
		}
		lines = lines[:len(lines)-1]
	}
	body := strings.TrimSpace(strings.Join(lines, "\n"))
	return json.Unmarshal([]byte(body), dst)
}

func runCodeReadJSONAccuracy(mcp *MCPClient, name, category, code string, dst any) (AccuracyMetric, bool) {
	start := time.Now()
	res, err := mcp.CallTool("code_read", map[string]any{"code": code})
	m := AccuracyMetric{Name: name, Category: category, Duration: time.Since(start).Milliseconds()}
	if err != nil || res.IsError {
		m.Details = fmt.Sprintf("tool error: %v %s", err, res.Text)
		return m, false
	}
	if err := parseJSONFromCodeOutput(res.Text, dst); err != nil {
		m.Details = "parse error: " + err.Error()
		return m, false
	}
	return m, true
}

func scoreStringSet(m *AccuracyMetric, expected map[string]bool, got []string, dedupeGot bool) {
	seen := make(map[string]bool, len(got))
	for _, item := range got {
		if dedupeGot && seen[item] {
			continue
		}
		seen[item] = true
		if expected[item] {
			m.TruePos++
		} else {
			m.FalsePos++
		}
	}
	for want := range expected {
		if !seen[want] {
			m.FalseNeg++
		}
	}
	m.Precision, m.Recall, m.F1 = computePRF1(m.TruePos, m.FalsePos, m.FalseNeg)
	m.Passed = m.FalseNeg == 0 && m.FalsePos == 0
}

func scoreBoolChecks(m *AccuracyMetric, checks []bool) {
	for _, ok := range checks {
		if ok {
			m.TruePos++
		} else {
			m.FalseNeg++
		}
	}
	m.Precision, m.Recall, m.F1 = computePRF1(m.TruePos, 0, m.FalseNeg)
	m.Passed = m.FalseNeg == 0
}
