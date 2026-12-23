package bench

import (
	"fmt"
	"strings"
	"time"
)

func benchGoSymbolsAccuracy(mcp *MCPClient, gt *FixtureGroundTruth) AccuracyMetric {
	var got []string
	m, ok := runCodeReadJSONAccuracy(
		mcp,
		"fs.symbols (Go AST)",
		"symbols",
		`print(JSON.stringify(fs.symbols("internal/orders/service.go").map(s => s.name)));`,
		&got,
	)
	if !ok {
		return m
	}
	// Expected: 9 required core symbols + 24 ReportMetric01..24 = 33 symbols.
	expectedSet := map[string]bool{}
	for _, req := range gt.GoRequiredSymbols {
		expectedSet[req] = true
	}
	for i := 1; i <= 24; i++ {
		expectedSet[fmt.Sprintf("ReportMetric%02d", i)] = true
	}
	scoreStringSet(&m, expectedSet, got, true)
	m.Details = fmt.Sprintf("matched %d/%d Go AST symbols (fp=%d, fn=%d)", m.TruePos, len(expectedSet), m.FalsePos, m.FalseNeg)
	return m
}

func benchMultiLangSymbolsAccuracy(mcp *MCPClient, gt *FixtureGroundTruth) AccuracyMetric {
	var got map[string][]string
	m, ok := runCodeReadJSONAccuracy(
		mcp,
		"fs.symbols (TS/Py/Rust/Smali)",
		"symbols",
		`
const files = ["web/client.ts", "scripts/reconcile.py", "native/pricing.rs", "android/PaymentHelper.smali"];
const out = {};
for (const f of files) {
  out[f] = fs.symbols(f).map(s => s.signature ? (s.name + s.signature) : s.name);
}
print(JSON.stringify(out));
`,
		&got,
	)
	if !ok {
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
	var got struct {
		GoBatchLen    int  `json:"goBatchLen"`
		TaxFound      bool `json:"taxFound"`
		CreateFound   bool `json:"createFound"`
		SmaliFound    bool `json:"smaliFound"`
		MissSuggested bool `json:"missSuggested"`
	}
	m, ok := runCodeReadJSONAccuracy(
		mcp,
		"fs.readFn (Go receiver, batch, Smali, suggest)",
		"slicing",
		`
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
		&got,
	)
	if !ok {
		return m
	}
	checks := []bool{got.GoBatchLen == 2, got.TaxFound, got.CreateFound, got.SmaliFound, got.MissSuggested}
	scoreBoolChecks(&m, checks)
	m.Details = fmt.Sprintf("%d/%d readFn checks passed", m.TruePos, len(checks))
	return m
}

func benchReadFnAtAccuracy(mcp *MCPClient) AccuracyMetric {
	var got []string
	m, ok := runCodeReadJSONAccuracy(
		mcp,
		"fs.readFnAt (enclosing scope lookup)",
		"slicing",
		`
const hits = fs.grep("billing\\.ChargePayment", "internal/orders/service.go");
const enclosing = hits.map(h => fs.readFnAt(h.file, h.line).symbol);
print(JSON.stringify(enclosing));
`,
		&got,
	)
	if !ok {
		return m
	}
	expected := map[string]bool{"CreateOrder": true, "RetryCharge": true}
	scoreStringSet(&m, expected, got, false)
	m.Details = fmt.Sprintf("resolved enclosing functions: %v", got)
	return m
}

func benchFindSymbolAccuracy(mcp *MCPClient) AccuracyMetric {
	var defs []struct {
		File string `json:"file"`
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	m, ok := runCodeReadJSONAccuracy(
		mcp,
		"fs.findSymbol (cross-file definition)",
		"navigation",
		`
const defs = fs.findSymbol("ChargePayment", "**/*.go");
print(JSON.stringify(defs.map(d => ({ file: d.file, name: d.name, kind: d.kind }))));
`,
		&defs,
	)
	if !ok {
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
	var got []struct {
		File string `json:"file"`
		Fn   string `json:"fn"`
	}
	m, ok := runCodeReadJSONAccuracy(
		mcp,
		"fs.callers (decoy comment/string filtering)",
		"navigation",
		`
const callers = fs.callers("ChargePayment", "**/*.go");
print(JSON.stringify(callers.map(c => ({ file: c.file, fn: c.caller || "" }))));
`,
		&got,
	)
	if !ok {
		return m
	}
	wantPairs := map[string]bool{}
	for f, fns := range gt.ChargePaymentCallers {
		for _, fn := range fns {
			wantPairs[f+"::"+fn] = true
		}
	}
	gotPairs := make([]string, len(got))
	for i, c := range got {
		gotPairs[i] = c.File + "::" + c.Fn
	}
	scoreStringSet(&m, wantPairs, gotPairs, false)
	m.Details = fmt.Sprintf("tp=%d fp=%d fn=%d (precision=%.2f recall=%.2f)", m.TruePos, m.FalsePos, m.FalseNeg, m.Precision, m.Recall)
	return m
}

func benchGrepFnAccuracy(mcp *MCPClient, gt *FixtureGroundTruth) AccuracyMetric {
	var got []string
	m, ok := runCodeReadJSONAccuracy(
		mcp,
		"fs.grepFn (deduplicated enclosing hits)",
		"search",
		`
const hits = fs.grepFn("auditLog\\(", "**/*.go");
print(JSON.stringify(hits.map(h => h.symbol)));
`,
		&got,
	)
	if !ok {
		return m
	}
	want := map[string]bool{}
	for _, fn := range gt.AuditLogEnclosingFns {
		want[fn] = true
	}
	scoreStringSet(&m, want, got, false)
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
	scoreBoolChecks(&m, checks)
	m.Duration = time.Since(start).Milliseconds()
	m.Details = fmt.Sprintf("%d/%d edit safety & rollback checks passed", m.TruePos, len(checks))
	return m
}
