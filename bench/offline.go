package bench

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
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
		benchTokRepoDiscovery(mcp, native, gt),
		benchTokLargeFileLookup(mcp, native),
		benchTokCallerAudit(mcp, native, gt),
		benchTokGrepFnAudit(mcp, native),
		benchTokBulkRefactor12(serverBin),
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

func benchGoSymbolsAccuracy(mcp *MCPClient, gt *FixtureGroundTruth) AccuracyMetric {
	start := time.Now()
	res, err := mcp.CallTool("code_read", map[string]any{
		"code": `print(JSON.stringify(fs.symbols("internal/orders/service.go").map(s => s.name)));`,
	})
	m := AccuracyMetric{Name: "fs.symbols (Go AST)", Category: "symbols", Duration: time.Since(start).Milliseconds()}
	if err != nil || res.IsError {
		m.Details = fmt.Sprintf("tool error: %v %s", err, res.Text)
		return m
	}
	var got []string
	if err := parseJSONFromCodeOutput(res.Text, &got); err != nil {
		m.Details = "parse error: " + err.Error()
		return m
	}
	gotSet := map[string]bool{}
	for _, name := range got {
		gotSet[name] = true
	}
	// Expected: 9 required core symbols + 24 ReportMetric01..24 = 33 symbols.
	expectedSet := map[string]bool{}
	for _, req := range gt.GoRequiredSymbols {
		expectedSet[req] = true
	}
	for i := 1; i <= 24; i++ {
		expectedSet[fmt.Sprintf("ReportMetric%02d", i)] = true
	}
	for name := range expectedSet {
		if gotSet[name] {
			m.TruePos++
		} else {
			m.FalseNeg++
		}
	}
	for name := range gotSet {
		if !expectedSet[name] {
			m.FalsePos++
		}
	}
	m.Precision, m.Recall, m.F1 = computePRF1(m.TruePos, m.FalsePos, m.FalseNeg)
	m.Passed = m.FalseNeg == 0 && m.FalsePos == 0
	m.Details = fmt.Sprintf("matched %d/%d Go AST symbols (fp=%d, fn=%d)", m.TruePos, len(expectedSet), m.FalsePos, m.FalseNeg)
	return m
}

func benchMultiLangSymbolsAccuracy(mcp *MCPClient, gt *FixtureGroundTruth) AccuracyMetric {
	start := time.Now()
	res, err := mcp.CallTool("code_read", map[string]any{
		"code": `
const files = ["web/client.ts", "scripts/reconcile.py", "native/pricing.rs", "android/PaymentHelper.smali"];
const out = {};
for (const f of files) {
  out[f] = fs.symbols(f).map(s => s.signature ? (s.name + s.signature) : s.name);
}
print(JSON.stringify(out));
`,
	})
	m := AccuracyMetric{Name: "fs.symbols (TS/Py/Rust/Smali)", Category: "symbols", Duration: time.Since(start).Milliseconds()}
	if err != nil || res.IsError {
		m.Details = fmt.Sprintf("tool error: %v %s", err, res.Text)
		return m
	}
	var got map[string][]string
	if err := parseJSONFromCodeOutput(res.Text, &got); err != nil {
		m.Details = "parse error: " + err.Error()
		return m
	}
	var missing []string
	for file, wantList := range gt.LangSymbols {
		foundSet := map[string]bool{}
		for _, s := range got[file] {
			foundSet[s] = true
		}
		for _, want := range wantList {
			if foundSet[want] {
				m.TruePos++
			} else {
				m.FalseNeg++
				missing = append(missing, file+":"+want)
			}
		}
	}
	m.Precision, m.Recall, m.F1 = computePRF1(m.TruePos, 0, m.FalseNeg)
	m.Passed = m.FalseNeg == 0
	if len(missing) == 0 {
		m.Details = fmt.Sprintf("found all %d multi-language symbols across TS/Py/Rust/Smali", m.TruePos)
	} else {
		m.Details = "missing: " + strings.Join(missing, ", ")
	}
	return m
}

func benchReadFnAndSmaliAccuracy(mcp *MCPClient) AccuracyMetric {
	start := time.Now()
	res, err := mcp.CallTool("code_read", map[string]any{
		"code": `
const goBatch = fs.readFn("internal/orders/service.go", ["(*OrderService).ComputeTaxCents", "(*OrderService).CreateOrder"]);
const smaliHit = fs.readFn("android/PaymentHelper.smali", "compute(I)I");
const missHit = fs.readFn("internal/orders/service.go", "ComputTaxCent");
print(JSON.stringify({
  goBatchLen: goBatch.length,
  taxFound: goBatch[0].found && goBatch[0].text.includes("TaxBasisPoints"),
  createFound: goBatch[1].found && goBatch[1].text.includes("billing.ChargePayment"),
  smaliFound: smaliHit.found && smaliHit.signature === "(I)I" && smaliHit.text.includes("mul-int/lit8"),
  missSuggested: !missHit.found && Array.isArray(missHit.suggestions) && missHit.suggestions.some(s => s.includes("ComputeTaxCents"))
}));
`,
	})
	m := AccuracyMetric{Name: "fs.readFn (Go receiver, batch, Smali, suggest)", Category: "slicing", Duration: time.Since(start).Milliseconds()}
	if err != nil || res.IsError {
		m.Details = fmt.Sprintf("tool error: %v %s", err, res.Text)
		return m
	}
	var got struct {
		GoBatchLen    int  `json:"goBatchLen"`
		TaxFound      bool `json:"taxFound"`
		CreateFound   bool `json:"createFound"`
		SmaliFound    bool `json:"smaliFound"`
		MissSuggested bool `json:"missSuggested"`
	}
	if err := parseJSONFromCodeOutput(res.Text, &got); err != nil {
		m.Details = "parse error: " + err.Error()
		return m
	}
	checks := []bool{got.GoBatchLen == 2, got.TaxFound, got.CreateFound, got.SmaliFound, got.MissSuggested}
	for _, ok := range checks {
		if ok {
			m.TruePos++
		} else {
			m.FalseNeg++
		}
	}
	m.Precision, m.Recall, m.F1 = computePRF1(m.TruePos, 0, m.FalseNeg)
	m.Passed = m.FalseNeg == 0
	m.Details = fmt.Sprintf("%d/%d readFn checks passed", m.TruePos, len(checks))
	return m
}

func benchReadFnAtAccuracy(mcp *MCPClient) AccuracyMetric {
	start := time.Now()
	res, err := mcp.CallTool("code_read", map[string]any{
		"code": `
const hits = fs.grep("billing\\.ChargePayment", "internal/orders/service.go");
const enclosing = hits.map(h => fs.readFnAt(h.file, h.line).symbol);
print(JSON.stringify(enclosing));
`,
	})
	m := AccuracyMetric{Name: "fs.readFnAt (enclosing scope lookup)", Category: "slicing", Duration: time.Since(start).Milliseconds()}
	if err != nil || res.IsError {
		m.Details = fmt.Sprintf("tool error: %v %s", err, res.Text)
		return m
	}
	var got []string
	if err := parseJSONFromCodeOutput(res.Text, &got); err != nil {
		m.Details = "parse error: " + err.Error()
		return m
	}
	expected := map[string]bool{"CreateOrder": true, "RetryCharge": true}
	seen := map[string]bool{}
	for _, s := range got {
		seen[s] = true
		if expected[s] {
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
	m.Details = fmt.Sprintf("resolved enclosing functions: %v", got)
	return m
}

func benchFindSymbolAccuracy(mcp *MCPClient) AccuracyMetric {
	start := time.Now()
	res, err := mcp.CallTool("code_read", map[string]any{
		"code": `
const defs = fs.findSymbol("ChargePayment", "**/*.go");
print(JSON.stringify(defs.map(d => ({ file: d.file, name: d.name, kind: d.kind }))));
`,
	})
	m := AccuracyMetric{Name: "fs.findSymbol (cross-file definition)", Category: "navigation", Duration: time.Since(start).Milliseconds()}
	if err != nil || res.IsError {
		m.Details = fmt.Sprintf("tool error: %v %s", err, res.Text)
		return m
	}
	var defs []struct {
		File string `json:"file"`
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	if err := parseJSONFromCodeOutput(res.Text, &defs); err != nil {
		m.Details = "parse error: " + err.Error()
		return m
	}
	foundExact := false
	for _, d := range defs {
		if d.File == "internal/billing/gateway.go" && d.Name == "ChargePayment" {
			foundExact = true
			m.TruePos++
		} else {
			m.FalsePos++
		}
	}
	if !foundExact {
		m.FalseNeg = 1
	}
	m.Precision, m.Recall, m.F1 = computePRF1(m.TruePos, m.FalsePos, m.FalseNeg)
	m.Passed = foundExact && m.FalsePos == 0
	m.Details = fmt.Sprintf("found %d def(s), exact=%v, falsePos=%d", len(defs), foundExact, m.FalsePos)
	return m
}

func benchCallersAccuracy(mcp *MCPClient, gt *FixtureGroundTruth) AccuracyMetric {
	start := time.Now()
	res, err := mcp.CallTool("code_read", map[string]any{
		"code": `
const callers = fs.callers("ChargePayment", "**/*.go");
print(JSON.stringify(callers.map(c => ({ file: c.file, fn: c.caller || "" }))));
`,
	})
	m := AccuracyMetric{Name: "fs.callers (decoy comment/string filtering)", Category: "navigation", Duration: time.Since(start).Milliseconds()}
	if err != nil || res.IsError {
		m.Details = fmt.Sprintf("tool error: %v %s", err, res.Text)
		return m
	}
	var got []struct {
		File string `json:"file"`
		Fn   string `json:"fn"`
	}
	if err := parseJSONFromCodeOutput(res.Text, &got); err != nil {
		m.Details = "parse error: " + err.Error()
		return m
	}
	wantPairs := map[string]bool{}
	for f, fns := range gt.ChargePaymentCallers {
		for _, fn := range fns {
			wantPairs[f+"::"+fn] = true
		}
	}
	gotPairs := map[string]bool{}
	for _, c := range got {
		key := c.File + "::" + c.Fn
		gotPairs[key] = true
		if wantPairs[key] {
			m.TruePos++
		} else {
			m.FalsePos++
		}
	}
	for k := range wantPairs {
		if !gotPairs[k] {
			m.FalseNeg++
		}
	}
	m.Precision, m.Recall, m.F1 = computePRF1(m.TruePos, m.FalsePos, m.FalseNeg)
	m.Passed = m.FalseNeg == 0 && m.FalsePos == 0
	m.Details = fmt.Sprintf("tp=%d fp=%d fn=%d (precision=%.2f recall=%.2f)", m.TruePos, m.FalsePos, m.FalseNeg, m.Precision, m.Recall)
	return m
}

func benchGrepFnAccuracy(mcp *MCPClient, gt *FixtureGroundTruth) AccuracyMetric {
	start := time.Now()
	res, err := mcp.CallTool("code_read", map[string]any{
		"code": `
const hits = fs.grepFn("auditLog\\(", "**/*.go");
print(JSON.stringify(hits.map(h => h.symbol)));
`,
	})
	m := AccuracyMetric{Name: "fs.grepFn (deduplicated enclosing hits)", Category: "search", Duration: time.Since(start).Milliseconds()}
	if err != nil || res.IsError {
		m.Details = fmt.Sprintf("tool error: %v %s", err, res.Text)
		return m
	}
	var got []string
	if err := parseJSONFromCodeOutput(res.Text, &got); err != nil {
		m.Details = "parse error: " + err.Error()
		return m
	}
	want := map[string]bool{}
	for _, fn := range gt.AuditLogEnclosingFns {
		want[fn] = true
	}
	seen := map[string]bool{}
	for _, fn := range got {
		seen[fn] = true
		if want[fn] {
			m.TruePos++
		} else {
			m.FalsePos++
		}
	}
	for fn := range want {
		if !seen[fn] {
			m.FalseNeg++
		}
	}
	m.Precision, m.Recall, m.F1 = computePRF1(m.TruePos, m.FalsePos, m.FalseNeg)
	m.Passed = m.FalseNeg == 0 && m.FalsePos == 0
	m.Details = fmt.Sprintf("found %v (tp=%d fp=%d fn=%d)", got, m.TruePos, m.FalsePos, m.FalseNeg)
	return m
}

func benchAtomicEditAndGuardsAccuracy(mcp *MCPClient, native *NativeWorkspace) AccuracyMetric {
	start := time.Now()
	m := AccuracyMetric{Name: "fs.edit (atomic rollback, dryRun, soft guard)", Category: "editing", Duration: 0}

	beforeCfg, _ := native.ReadFile("internal/config/config.go", 1, 50)
	// 1) Intentional failure after first staged edit must roll back completely
	resFail, err := mcp.CallTool("code_exec", map[string]any{
		"code": `
fs.edit("internal/config/config.go", 'Env:            "prod",', 'Env:            "staging",');
fs.edit("internal/config/config.go", "NON_EXISTENT_TARGET", "x");
`,
	})
	afterRollback, _ := native.ReadFile("internal/config/config.go", 1, 50)

	// 2) soft: true should not throw and should return ok=false
	resSoft, err2 := mcp.CallTool("code_exec", map[string]any{
		"code": `
const r = fs.edit("internal/config/config.go", "DOES_NOT_EXIST", "x", { soft: true });
print(JSON.stringify({ ok: r.ok, changed: r.changed }));
`,
	})
	var softObj struct {
		OK      bool `json:"ok"`
		Changed bool `json:"changed"`
	}
	softParsed := err2 == nil && !resSoft.IsError && parseJSONFromCodeOutput(resSoft.Text, &softObj) == nil && !softObj.OK && !softObj.Changed

	// 3) dryRun should return diff without touching disk
	resDry, err3 := mcp.CallTool("code_exec", map[string]any{
		"dryRun": true,
		"code":   `fs.edit("internal/config/config.go", 'Env:            "prod",', 'Env:            "canary",');`,
	})
	afterDry, _ := native.ReadFile("internal/config/config.go", 1, 50)

	checks := []bool{
		err == nil && resFail.IsError && strings.Contains(resFail.Text, "rolledBack=true"),
		beforeCfg == afterRollback,
		softParsed,
		err3 == nil && !resDry.IsError && strings.Contains(resDry.Text, "dryRun=true") && beforeCfg == afterDry,
	}
	for _, ok := range checks {
		if ok {
			m.TruePos++
		} else {
			m.FalseNeg++
		}
	}
	m.Precision, m.Recall, m.F1 = computePRF1(m.TruePos, 0, m.FalseNeg)
	m.Passed = m.FalseNeg == 0
	m.Duration = time.Since(start).Milliseconds()
	m.Details = fmt.Sprintf("%d/%d edit safety & rollback checks passed", m.TruePos, len(checks))
	return m
}

// --- PART B: TOKEN EFFICIENCY SCENARIOS ---

const defaultBasePromptTokens = 1200

func benchTokRepoDiscovery(mcp *MCPClient, native *NativeWorkspace, gt *FixtureGroundTruth) TokenScenarioMetric {
	// Task: Inspect all 10 module files + config + billing (12 files) to audit LegacyConfig usage.
	files := []string{
		"internal/config/config.go",
		"internal/billing/gateway.go",
		"internal/modules/auth.go",
		"internal/modules/cache.go",
		"internal/modules/catalog.go",
		"internal/modules/dispatch.go",
		"internal/modules/inventory.go",
		"internal/modules/metrics.go",
		"internal/modules/notify.go",
		"internal/modules/pricing.go",
		"internal/modules/shipping.go",
		"internal/modules/webhook.go",
	}

	// Native baseline: Turn 1 = glob; Turns 2-4 = read_file in batches of 4 files per turn (realistic parallel agent).
	globOut, _ := native.Glob("**/*.go")
	nativeTurns := [][]ToolExchange{
		{{ToolName: "glob", ArgsJSON: `{"pattern":"**/*.go"}`, Output: globOut}},
	}
	for i := 0; i < len(files); i += 4 {
		var batch []ToolExchange
		for j := i; j < i+4 && j < len(files); j++ {
			txt, _ := native.ReadFile(files[j], 0, 0)
			batch = append(batch, ToolExchange{
				ToolName: "read_file",
				ArgsJSON: fmt.Sprintf(`{"path":%q}`, files[j]),
				Output:   txt,
			})
		}
		nativeTurns = append(nativeTurns, batch)
	}

	// Code Mode: single code_read script summarizing exported types/funcs + LegacyConfig usage.
	cmCode := `const files = fs.glob("internal/{config,billing,modules}/**/*.go");
const summary = files.map(f => {
  const syms = fs.symbols(f).map(s => s.name);
  const refs = fs.grep("LegacyConfig", f).length;
  return f + " | syms=" + syms.join(",") + " | legacyRefs=" + refs;
});
print(summary.join("\n"));`
	cmRes, _ := mcp.CallTool("code_read", map[string]any{"code": cmCode})
	cmArgs, _ := json.Marshal(map[string]any{"code": cmCode})
	cmTurns := [][]ToolExchange{
		{{ToolName: "code_read", ArgsJSON: string(cmArgs), Output: cmRes.Text}},
	}

	natSum := ComputeMultiTurnTokens(defaultBasePromptTokens, nativeTurns)
	cmSum := ComputeMultiTurnTokens(defaultBasePromptTokens, cmTurns)
	accurate := !cmRes.IsError && strings.Contains(cmRes.Text, "webhook.go") && strings.Contains(cmRes.Text, "DefaultLegacyConfig")
	return TokenScenarioMetric{
		Name:                     "Repo discovery & audit (12 files)",
		Category:                 "discovery",
		VerifiedAccurate:         accurate,
		RecommendedWinner:        "code_mode",
		Native:                   natSum,
		CodeMode:                 cmSum,
		PayloadTokenSavingsPct:   pctSavings(natSum.ToolResultTokens, cmSum.ToolResultTokens),
		MultiTurnTokenSavingsPct: pctSavings(natSum.CumulativeInputTokens, cmSum.CumulativeInputTokens),
		OutputTokenDelta:         cmSum.CallInputTokens - natSum.CallInputTokens,
		Notes:                    "1 code_read script vs glob + 12 read_file calls",
	}
}

func benchTokLargeFileLookup(mcp *MCPClient, native *NativeWorkspace) TokenScenarioMetric {
	// Task: Inspect ComputeTaxCents & CreateOrder in the ~550-line service.go.
	fullOut, _ := native.ReadFile("internal/orders/service.go", 0, 0)
	nativeTurns := [][]ToolExchange{
		{{ToolName: "read_file", ArgsJSON: `{"path":"internal/orders/service.go"}`, Output: fullOut}},
	}

	cmCode := `const fns = fs.readFn("internal/orders/service.go", ["ComputeTaxCents", "CreateOrder"]);
print(fns.map(f => f.text).join("\n---\n"));`
	cmRes, _ := mcp.CallTool("code_read", map[string]any{"code": cmCode})
	cmArgs, _ := json.Marshal(map[string]any{"code": cmCode})
	cmTurns := [][]ToolExchange{
		{{ToolName: "code_read", ArgsJSON: string(cmArgs), Output: cmRes.Text}},
	}

	natSum := ComputeMultiTurnTokens(defaultBasePromptTokens, nativeTurns)
	cmSum := ComputeMultiTurnTokens(defaultBasePromptTokens, cmTurns)
	accurate := !cmRes.IsError && strings.Contains(cmRes.Text, "TaxBasisPoints") && strings.Contains(cmRes.Text, "billing.ChargePayment")
	return TokenScenarioMetric{
		Name:                     "Large file targeted lookup (~550 LOC)",
		Category:                 "slicing",
		VerifiedAccurate:         accurate,
		RecommendedWinner:        "code_mode",
		Native:                   natSum,
		CodeMode:                 cmSum,
		PayloadTokenSavingsPct:   pctSavings(natSum.ToolResultTokens, cmSum.ToolResultTokens),
		MultiTurnTokenSavingsPct: pctSavings(natSum.CumulativeInputTokens, cmSum.CumulativeInputTokens),
		OutputTokenDelta:         cmSum.CallInputTokens - natSum.CallInputTokens,
		Notes:                    "AST readFn batch slice vs full read_file",
	}
}

func benchTokCallerAudit(mcp *MCPClient, native *NativeWorkspace, gt *FixtureGroundTruth) TokenScenarioMetric {
	// Task: Find all real callers of ChargePayment (skipping comments/strings) and inspect them.
	grepOut, _ := native.Grep("ChargePayment", "**/*.go", 100)
	f1, _ := native.ReadFile("internal/orders/service.go", 1, 130)
	f2, _ := native.ReadFile("internal/subscriptions/renew.go", 0, 0)
	f3, _ := native.ReadFile("internal/modules/webhook.go", 0, 0)
	f4, _ := native.ReadFile("internal/billing/gateway.go", 0, 0)

	nativeTurns := [][]ToolExchange{
		{{ToolName: "grep", ArgsJSON: `{"pattern":"ChargePayment","glob":"**/*.go"}`, Output: grepOut}},
		{
			{ToolName: "read_file", ArgsJSON: `{"path":"internal/orders/service.go","startLine":1,"endLine":130}`, Output: f1},
			{ToolName: "read_file", ArgsJSON: `{"path":"internal/subscriptions/renew.go"}`, Output: f2},
			{ToolName: "read_file", ArgsJSON: `{"path":"internal/modules/webhook.go"}`, Output: f3},
			{ToolName: "read_file", ArgsJSON: `{"path":"internal/billing/gateway.go"}`, Output: f4},
		},
	}

	cmCode := `const def = fs.findSymbol("ChargePayment", "**/*.go");
const callers = fs.callers("ChargePayment", "**/*.go");
print("DEF:", JSON.stringify(def.map(d => d.file + ":" + d.startLine)));
print("CALLERS:", JSON.stringify(callers.map(c => ({ file: c.file, fn: c.caller, lines: c.hitLines }))));`
	cmRes, _ := mcp.CallTool("code_read", map[string]any{"code": cmCode})
	cmArgs, _ := json.Marshal(map[string]any{"code": cmCode})
	cmTurns := [][]ToolExchange{
		{{ToolName: "code_read", ArgsJSON: string(cmArgs), Output: cmRes.Text}},
	}

	natSum := ComputeMultiTurnTokens(defaultBasePromptTokens, nativeTurns)
	cmSum := ComputeMultiTurnTokens(defaultBasePromptTokens, cmTurns)
	accurate := !cmRes.IsError &&
		strings.Contains(cmRes.Text, "CreateOrder") &&
		strings.Contains(cmRes.Text, "RetryCharge") &&
		strings.Contains(cmRes.Text, "RenewMonthly") &&
		strings.Contains(cmRes.Text, "HandleManualCapture") &&
		!strings.Contains(cmRes.Text, "DescribeChargeFlow")
	return TokenScenarioMetric{
		Name:                     "Cross-file caller & impact audit",
		Category:                 "navigation",
		VerifiedAccurate:         accurate,
		RecommendedWinner:        "code_mode",
		Native:                   natSum,
		CodeMode:                 cmSum,
		PayloadTokenSavingsPct:   pctSavings(natSum.ToolResultTokens, cmSum.ToolResultTokens),
		MultiTurnTokenSavingsPct: pctSavings(natSum.CumulativeInputTokens, cmSum.CumulativeInputTokens),
		OutputTokenDelta:         cmSum.CallInputTokens - natSum.CallInputTokens,
		Notes:                    "findSymbol + callers filters out comment/string decoys in 1 turn",
	}
}

func benchTokGrepFnAudit(mcp *MCPClient, native *NativeWorkspace) TokenScenarioMetric {
	grepOut, _ := native.Grep(`auditLog\(`, "**/*.go", 100)
	svcOut, _ := native.ReadFile("internal/orders/service.go", 1, 160)
	nativeTurns := [][]ToolExchange{
		{{ToolName: "grep", ArgsJSON: `{"pattern":"auditLog\\(","glob":"**/*.go"}`, Output: grepOut}},
		{{ToolName: "read_file", ArgsJSON: `{"path":"internal/orders/service.go","startLine":1,"endLine":160}`, Output: svcOut}},
	}

	cmCode := `const hits = fs.grepFn("auditLog\\(", "**/*.go");
print(hits.map(h => h.file + ":" + h.symbol + " hits=" + JSON.stringify(h.hitLines)).join("\n"));`
	cmRes, _ := mcp.CallTool("code_read", map[string]any{"code": cmCode})
	cmArgs, _ := json.Marshal(map[string]any{"code": cmCode})
	cmTurns := [][]ToolExchange{
		{{ToolName: "code_read", ArgsJSON: string(cmArgs), Output: cmRes.Text}},
	}

	natSum := ComputeMultiTurnTokens(defaultBasePromptTokens, nativeTurns)
	cmSum := ComputeMultiTurnTokens(defaultBasePromptTokens, cmTurns)
	accurate := !cmRes.IsError && strings.Contains(cmRes.Text, "CancelOrder") && strings.Contains(cmRes.Text, "CreateOrder")
	return TokenScenarioMetric{
		Name:                     "Pattern-to-function audit (grepFn)",
		Category:                 "search",
		VerifiedAccurate:         accurate,
		RecommendedWinner:        "code_mode",
		Native:                   natSum,
		CodeMode:                 cmSum,
		PayloadTokenSavingsPct:   pctSavings(natSum.ToolResultTokens, cmSum.ToolResultTokens),
		MultiTurnTokenSavingsPct: pctSavings(natSum.CumulativeInputTokens, cmSum.CumulativeInputTokens),
		OutputTokenDelta:         cmSum.CallInputTokens - natSum.CallInputTokens,
		Notes:                    "grepFn returns deduplicated enclosing scopes in 1 call",
	}
}

func benchTokBulkRefactor12(serverBin string) TokenScenarioMetric {
	// Run native and code-mode each in their own clean temp repo!
	gtNat, cleanNat, _ := CreateFixtureRepo(false)
	defer cleanNat()
	natWS, _ := NewNativeWorkspace(gtNat.RootDir)

	grepOut, _ := natWS.Grep("LegacyConfig", "**/*.go", 200)
	nativeTurns := [][]ToolExchange{
		{{ToolName: "grep", ArgsJSON: `{"pattern":"LegacyConfig","glob":"**/*.go"}`, Output: grepOut}},
	}
	// Native edits in 3 batches of ~5 files (after reading or direct replaceAll).
	sortedFiles := append([]string(nil), gtNat.LegacyConfigFiles...)
	slices.Sort(sortedFiles)
	for i := 0; i < len(sortedFiles); i += 5 {
		var batch []ToolExchange
		for j := i; j < i+5 && j < len(sortedFiles); j++ {
			f := sortedFiles[j]
			readOut, _ := natWS.ReadFile(f, 0, 0)
			batch = append(batch, ToolExchange{ToolName: "read_file", ArgsJSON: fmt.Sprintf(`{"path":%q}`, f), Output: readOut})
		}
		nativeTurns = append(nativeTurns, batch)
	}
	for i := 0; i < len(sortedFiles); i += 5 {
		var batch []ToolExchange
		for j := i; j < i+5 && j < len(sortedFiles); j++ {
			f := sortedFiles[j]
			editOut, _ := natWS.EditFile(f, "LegacyConfig", "RuntimeConfig", true)
			batch = append(batch, ToolExchange{
				ToolName: "edit_file",
				ArgsJSON: fmt.Sprintf(`{"path":%q,"target":"LegacyConfig","replacement":"RuntimeConfig","replaceAll":true}`, f),
				Output:   editOut,
			})
		}
		nativeTurns = append(nativeTurns, batch)
	}

	// Code Mode: 1 atomic code_exec refactor with diffMode="stat"
	gtCM, cleanCM, _ := CreateFixtureRepo(false)
	defer cleanCM()
	mcp, _ := StartMCPClient(serverBin, gtCM.RootDir)
	defer mcp.Close()

	cmCode := `const hits = fs.grep("LegacyConfig", "**/*.go");
const files = [...new Set(hits.map(h => h.file))];
for (const f of files) {
  fs.edit(f, "LegacyConfig", "RuntimeConfig", { replaceAll: true });
}
print("Updated " + files.length + " files");`
	cmRes, _ := mcp.CallTool("code_exec", map[string]any{"code": cmCode, "diffMode": "stat"})
	cmArgs, _ := json.Marshal(map[string]any{"code": cmCode, "diffMode": "stat"})
	cmTurns := [][]ToolExchange{
		{{ToolName: "code_exec", ArgsJSON: string(cmArgs), Output: cmRes.Text}},
	}

	// Verify code_exec refactor still compiles & passes go test!
	cmWS, _ := NewNativeWorkspace(gtCM.RootDir)
	testOut, _ := cmWS.RunCommand("go test ./...", 45*time.Second)
	remOut, _ := cmWS.Grep("LegacyConfig", "**/*.go", 10)
	accurate := !cmRes.IsError && strings.HasPrefix(testOut, "exit 0") && remOut == "(no matches)"

	natSum := ComputeMultiTurnTokens(defaultBasePromptTokens, nativeTurns)
	cmSum := ComputeMultiTurnTokens(defaultBasePromptTokens, cmTurns)
	return TokenScenarioMetric{
		Name:                     "14-file mechanical bulk refactor",
		Category:                 "refactor",
		VerifiedAccurate:         accurate,
		RecommendedWinner:        "code_mode",
		Native:                   natSum,
		CodeMode:                 cmSum,
		PayloadTokenSavingsPct:   pctSavings(natSum.ToolResultTokens, cmSum.ToolResultTokens),
		MultiTurnTokenSavingsPct: pctSavings(natSum.CumulativeInputTokens, cmSum.CumulativeInputTokens),
		OutputTokenDelta:         cmSum.CallInputTokens - natSum.CallInputTokens,
		Notes:                    "1 atomic code_exec (diffMode=stat) vs 14 read + 14 edit calls",
	}
}

func benchTokNoisyTestCheck(mcp *MCPClient, native *NativeWorkspace) TokenScenarioMetric {
	// Native: verbose go test -v ./... (simulated noisy test output + real test run).
	noisyCmd := `go test -v ./... && awk 'BEGIN{for(i=1;i<=180;i++) printf "debug line %03d: subsystem=worker status=ok latency=%dms\n", i, i%17}'`
	natOut, _ := native.RunCommand(noisyCmd, 45*time.Second)
	nativeTurns := [][]ToolExchange{
		{{ToolName: "run_command", ArgsJSON: fmt.Sprintf(`{"command":%q}`, noisyCmd), Output: natOut}},
	}

	cmCode := fmt.Sprintf(`const r = sh.check(%q);
print(JSON.stringify({ ok: r.ok, code: r.code, tail: r.tail }));`, noisyCmd)
	cmRes, _ := mcp.CallTool("code_exec", map[string]any{"code": cmCode})
	cmArgs, _ := json.Marshal(map[string]any{"code": cmCode})
	cmTurns := [][]ToolExchange{
		{{ToolName: "code_exec", ArgsJSON: string(cmArgs), Output: cmRes.Text}},
	}

	natSum := ComputeMultiTurnTokens(defaultBasePromptTokens, nativeTurns)
	cmSum := ComputeMultiTurnTokens(defaultBasePromptTokens, cmTurns)
	accurate := !cmRes.IsError && strings.Contains(cmRes.Text, `"ok":true`)
	return TokenScenarioMetric{
		Name:                     "Noisy test/command output filtering",
		Category:                 "shell",
		VerifiedAccurate:         accurate,
		RecommendedWinner:        "code_mode",
		Native:                   natSum,
		CodeMode:                 cmSum,
		PayloadTokenSavingsPct:   pctSavings(natSum.ToolResultTokens, cmSum.ToolResultTokens),
		MultiTurnTokenSavingsPct: pctSavings(natSum.CumulativeInputTokens, cmSum.CumulativeInputTokens),
		OutputTokenDelta:         cmSum.CallInputTokens - natSum.CallInputTokens,
		Notes:                    "sh.check distills 200+ verbose lines down to status + tail",
	}
}

func benchTokSingleSmallFileControl(mcp *MCPClient, native *NativeWorkspace) TokenScenarioMetric {
	// Control case: reading 1 known tiny file (config.go). Native should win or tie on output tokens,
	// validating the Hybrid Threshold Policy ("use native read_file for 1-2 known small files").
	natOut, _ := native.ReadFile("internal/config/config.go", 0, 0)
	nativeTurns := [][]ToolExchange{
		{{ToolName: "read_file", ArgsJSON: `{"path":"internal/config/config.go"}`, Output: natOut}},
	}

	cmCode := `print(fs.read("internal/config/config.go"));`
	cmRes, _ := mcp.CallTool("code_read", map[string]any{"code": cmCode})
	cmArgs, _ := json.Marshal(map[string]any{"code": cmCode})
	cmTurns := [][]ToolExchange{
		{{ToolName: "code_read", ArgsJSON: string(cmArgs), Output: cmRes.Text}},
	}

	natSum := ComputeMultiTurnTokens(defaultBasePromptTokens, nativeTurns)
	cmSum := ComputeMultiTurnTokens(defaultBasePromptTokens, cmTurns)
	accurate := !cmRes.IsError && strings.Contains(cmRes.Text, "LegacyConfig")
	return TokenScenarioMetric{
		Name:                     "Control: 1 known tiny file (18 LOC)",
		Category:                 "control",
		VerifiedAccurate:         accurate,
		RecommendedWinner:        "native",
		Native:                   natSum,
		CodeMode:                 cmSum,
		PayloadTokenSavingsPct:   pctSavings(natSum.ToolResultTokens, cmSum.ToolResultTokens),
		MultiTurnTokenSavingsPct: pctSavings(natSum.CumulativeInputTokens, cmSum.CumulativeInputTokens),
		OutputTokenDelta:         cmSum.CallInputTokens - natSum.CallInputTokens,
		Notes:                    "Control case validating Hybrid Policy (native is simpler/cheaper for 1 tiny file)",
	}
}

// FormatOfflineMarkdown renders the OfflineReport as clean GitHub-flavored Markdown.
func FormatOfflineMarkdown(r *OfflineReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# code-mode-mcp Offline Benchmark Report\n\n")
	fmt.Fprintf(&b, "- **Generated:** %s\n", r.GeneratedAt)
	fmt.Fprintf(&b, "- **Tool Accuracy:** %d/%d passed (avg F1 = %.3f)\n", r.AccuracyPassed, r.AccuracyTotal, r.AvgF1)
	fmt.Fprintf(&b, "- **Code Mode Target Scenarios Savings:** **%.1f%%** payload tokens (%d -> %d est. tokens) | **%.1f%%** cumulative multi-turn prompt tokens (%d -> %d est. tokens)\n\n",
		r.AvgPayloadSavingsPct, r.TotalNativePayloadTok, r.TotalCodeModePayloadTok,
		r.AvgMultiTurnSavingsPct, r.TotalNativeMultiTurnTok, r.TotalCodeModeMultiTurnTk)

	b.WriteString("## 1. Tool Accuracy (Deterministic Ground Truth)\n\n")
	b.WriteString("| Check | Status | Precision | Recall | F1 | Time | Details |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---|\n")
	for _, m := range r.Accuracy {
		status := "PASS"
		if !m.Passed {
			status = "FAIL"
		}
		fmt.Fprintf(&b, "| %s | %s | %.2f | %.2f | %.2f | %dms | %s |\n",
			m.Name, status, m.Precision, m.Recall, m.F1, m.Duration, m.Details)
	}

	b.WriteString("\n## 2. Token Efficiency (Native Baseline vs. Code Mode)\n\n")
	b.WriteString("| Scenario | Accurate | Calls (Nat -> CM) | Payload Est. Tokens (Nat -> CM) | Payload Saved | Multi-Turn Prompt Est. Tokens (Nat -> CM) | Multi-Turn Saved | Policy Winner |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---|\n")
	for _, sc := range r.TokenScenarios {
		acc := "PASS"
		if !sc.VerifiedAccurate {
			acc = "FAIL"
		}
		fmt.Fprintf(&b, "| %s | %s | %d -> %d | %d -> %d | %+.1f%% | %d -> %d | %+.1f%% | %s |\n",
			sc.Name, acc,
			sc.Native.ToolCalls, sc.CodeMode.ToolCalls,
			sc.Native.ToolResultTokens, sc.CodeMode.ToolResultTokens, sc.PayloadTokenSavingsPct,
			sc.Native.CumulativeInputTokens, sc.CodeMode.CumulativeInputTokens, sc.MultiTurnTokenSavingsPct,
			sc.RecommendedWinner)
	}
	b.WriteString("\n> *Note: Offline token counts use a deterministic BPE-like code estimator (`est. tokens`). For exact model-billed input/cached/output tokens and real agent retries, run the Live A/B benchmark via MCP (`code-mode-bench mcp`) or CLI (`code-mode-bench live`).*\n")
	return b.String()
}
