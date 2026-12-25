package bench

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

const defaultBasePromptTokens = 1200

type tokenScenarioSpec struct {
	Name              string
	Category          string
	RecommendedWinner string
	Notes             string
	ToolName          string
	ToolArgs          map[string]any
	NativeTurns       [][]ToolExchange
	Verify            func(ToolCallResult) bool
}

func buildTokenScenarioMetric(name, category, recommendedWinner, notes string, verifiedAccurate bool, nativeTurns, cmTurns [][]ToolExchange) TokenScenarioMetric {
	natSum := ComputeMultiTurnTokens(defaultBasePromptTokens, nativeTurns)
	cmSum := ComputeMultiTurnTokens(defaultBasePromptTokens, cmTurns)
	return TokenScenarioMetric{
		Name:                     name,
		Category:                 category,
		VerifiedAccurate:         verifiedAccurate,
		RecommendedWinner:        recommendedWinner,
		Native:                   natSum,
		CodeMode:                 cmSum,
		PayloadTokenSavingsPct:   pctSavings(natSum.ToolResultTokens, cmSum.ToolResultTokens),
		MultiTurnTokenSavingsPct: pctSavings(natSum.CumulativeInputTokens, cmSum.CumulativeInputTokens),
		OutputTokenDelta:         cmSum.CallInputTokens - natSum.CallInputTokens,
		Notes:                    notes,
	}
}

func runTokenScenario(mcp *MCPClient, spec tokenScenarioSpec) TokenScenarioMetric {
	cmRes, _ := mcp.CallTool(spec.ToolName, spec.ToolArgs)
	cmArgs, _ := json.Marshal(spec.ToolArgs)
	cmTurns := [][]ToolExchange{
		{{ToolName: spec.ToolName, ArgsJSON: string(cmArgs), Output: cmRes.Text}},
	}
	accurate := spec.Verify != nil && spec.Verify(cmRes)
	return buildTokenScenarioMetric(spec.Name, spec.Category, spec.RecommendedWinner, spec.Notes, accurate, spec.NativeTurns, cmTurns)
}

func benchTokRepoDiscovery(mcp *MCPClient, native *NativeWorkspace) TokenScenarioMetric {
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
	return runTokenScenario(mcp, tokenScenarioSpec{
		Name:              "Repo discovery & audit (12 files)",
		Category:          "discovery",
		RecommendedWinner: "code_mode",
		Notes:             "1 code_read script vs glob + 12 read_file calls",
		ToolName:          "code_read",
		ToolArgs:          map[string]any{"code": cmCode},
		NativeTurns:       nativeTurns,
		Verify: func(cmRes ToolCallResult) bool {
			return !cmRes.IsError && strings.Contains(cmRes.Text, "webhook.go") && strings.Contains(cmRes.Text, "DefaultLegacyConfig")
		},
	})
}

func benchTokLargeFileLookup(mcp *MCPClient, native *NativeWorkspace) TokenScenarioMetric {
	// Task: Inspect ComputeTaxCents & CreateOrder in the ~550-line service.go.
	fullOut, _ := native.ReadFile("internal/orders/service.go", 0, 0)
	nativeTurns := [][]ToolExchange{
		{{ToolName: "read_file", ArgsJSON: `{"path":"internal/orders/service.go"}`, Output: fullOut}},
	}

	cmCode := `const fns = fs.readFn("internal/orders/service.go", ["ComputeTaxCents", "CreateOrder"]);
print(fns.map(f => f.text).join("\n---\n"));`
	return runTokenScenario(mcp, tokenScenarioSpec{
		Name:              "Large file targeted lookup (~550 LOC)",
		Category:          "slicing",
		RecommendedWinner: "code_mode",
		Notes:             "AST readFn batch slice vs full read_file",
		ToolName:          "code_read",
		ToolArgs:          map[string]any{"code": cmCode},
		NativeTurns:       nativeTurns,
		Verify: func(cmRes ToolCallResult) bool {
			return !cmRes.IsError && strings.Contains(cmRes.Text, "TaxBasisPoints") && strings.Contains(cmRes.Text, "billing.ChargePayment")
		},
	})
}

func benchTokCallerAudit(mcp *MCPClient, native *NativeWorkspace) TokenScenarioMetric {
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
	return runTokenScenario(mcp, tokenScenarioSpec{
		Name:              "Cross-file caller & impact audit",
		Category:          "navigation",
		RecommendedWinner: "code_mode",
		Notes:             "findSymbol + callers filters out comment/string decoys in 1 turn",
		ToolName:          "code_read",
		ToolArgs:          map[string]any{"code": cmCode},
		NativeTurns:       nativeTurns,
		Verify: func(cmRes ToolCallResult) bool {
			return !cmRes.IsError &&
				strings.Contains(cmRes.Text, "CreateOrder") &&
				strings.Contains(cmRes.Text, "RetryCharge") &&
				strings.Contains(cmRes.Text, "RenewMonthly") &&
				strings.Contains(cmRes.Text, "HandleManualCapture") &&
				!strings.Contains(cmRes.Text, "DescribeChargeFlow")
		},
	})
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
	return runTokenScenario(mcp, tokenScenarioSpec{
		Name:              "Pattern-to-function audit (grepFn)",
		Category:          "search",
		RecommendedWinner: "code_mode",
		Notes:             "grepFn returns deduplicated enclosing scopes in 1 call",
		ToolName:          "code_read",
		ToolArgs:          map[string]any{"code": cmCode},
		NativeTurns:       nativeTurns,
		Verify: func(cmRes ToolCallResult) bool {
			return !cmRes.IsError && strings.Contains(cmRes.Text, "CancelOrder") && strings.Contains(cmRes.Text, "CreateOrder")
		},
	})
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
	return runTokenScenario(mcp, tokenScenarioSpec{
		Name:              "14-file mechanical bulk refactor",
		Category:          "refactor",
		RecommendedWinner: "code_mode",
		Notes:             "1 atomic code_exec (diffMode=stat) vs 14 read + 14 edit calls",
		ToolName:          "code_exec",
		ToolArgs:          map[string]any{"code": cmCode, "diffMode": "stat"},
		NativeTurns:       nativeTurns,
		Verify: func(cmRes ToolCallResult) bool {
			// Verify code_exec refactor still compiles & passes go test!
			cmWS, _ := NewNativeWorkspace(gtCM.RootDir)
			testOut, _ := cmWS.RunCommand("go test ./...", 45*time.Second)
			remOut, _ := cmWS.Grep("LegacyConfig", "**/*.go", 10)
			return !cmRes.IsError && strings.HasPrefix(testOut, "exit 0") && remOut == "(no matches)"
		},
	})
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
	return runTokenScenario(mcp, tokenScenarioSpec{
		Name:              "Noisy test/command output filtering",
		Category:          "shell",
		RecommendedWinner: "code_mode",
		Notes:             "sh.check distills 200+ verbose lines down to status + tail",
		ToolName:          "code_exec",
		ToolArgs:          map[string]any{"code": cmCode},
		NativeTurns:       nativeTurns,
		Verify: func(cmRes ToolCallResult) bool {
			return !cmRes.IsError && strings.Contains(cmRes.Text, `"ok":true`)
		},
	})
}

func benchTokSingleSmallFileControl(mcp *MCPClient, native *NativeWorkspace) TokenScenarioMetric {
	// Control case: reading 1 known tiny file (config.go). Native should win or tie on output tokens,
	// validating the Hybrid Threshold Policy ("use native read_file for 1-2 known small files").
	natOut, _ := native.ReadFile("internal/config/config.go", 0, 0)
	nativeTurns := [][]ToolExchange{
		{{ToolName: "read_file", ArgsJSON: `{"path":"internal/config/config.go"}`, Output: natOut}},
	}

	cmCode := `print(fs.read("internal/config/config.go"));`
	return runTokenScenario(mcp, tokenScenarioSpec{
		Name:              "Control: 1 known tiny file (18 LOC)",
		Category:          "control",
		RecommendedWinner: "native",
		Notes:             "Control case validating Hybrid Policy (native is simpler/cheaper for 1 tiny file)",
		ToolName:          "code_read",
		ToolArgs:          map[string]any{"code": cmCode},
		NativeTurns:       nativeTurns,
		Verify: func(cmRes ToolCallResult) bool {
			return !cmRes.IsError && strings.Contains(cmRes.Text, "LegacyConfig")
		},
	})
}

type multiTurnTokenScenarioSpec struct {
	Name              string
	Category          string
	RecommendedWinner string
	Notes             string
	CMCalls           []struct {
		ToolName string
		ToolArgs map[string]any
	}
	NativeTurns [][]ToolExchange
	Verify      func([]ToolCallResult) bool
}

func runMultiTurnTokenScenario(mcp *MCPClient, spec multiTurnTokenScenarioSpec) TokenScenarioMetric {
	results := make([]ToolCallResult, 0, len(spec.CMCalls))
	cmTurns := make([][]ToolExchange, 0, len(spec.CMCalls))
	for _, c := range spec.CMCalls {
		res, _ := mcp.CallTool(c.ToolName, c.ToolArgs)
		argsJSON, _ := json.Marshal(c.ToolArgs)
		results = append(results, res)
		cmTurns = append(cmTurns, []ToolExchange{
			{ToolName: c.ToolName, ArgsJSON: string(argsJSON), Output: res.Text},
		})
	}
	accurate := spec.Verify != nil && spec.Verify(results)
	return buildTokenScenarioMetric(spec.Name, spec.Category, spec.RecommendedWinner, spec.Notes, accurate, spec.NativeTurns, cmTurns)
}

func benchTokHighFanoutRename35(serverBin string) TokenScenarioMetric {
	// Realistic Native baseline (4 turns, mirroring real Helium XHigh native runs):
	// Turn 1: run_command grep across repo
	// Turn 2: read_file on core definition + 1 sample caller
	// Turn 3: run_command shell bulk rename + remaining-reference grep
	// Turn 4: run_command go test ./...
	gtNat, cleanNat, _ := CreateHighFanoutFixtureRepo()
	defer cleanNat()
	natWS, _ := NewNativeWorkspace(gtNat.RootDir)

	grepCmd := `grep -rn "\bNormalizeVenue\b" . --include="*.go"`
	grepOut, _ := natWS.RunCommand(grepCmd, 15*time.Second)
	defOut, _ := natWS.ReadFile("internal/core/venue.go", 0, 0)
	sampleOut, _ := natWS.ReadFile("internal/svc/svc_01.go", 0, 0)
	sedCmd := `python3 -c 'import glob, re
for p in glob.glob("**/*.go", recursive=True):
    s = open(p).read()
    n = re.sub(r"\bNormalizeVenue\b", "CanonicalizeVenue", s)
    if n != s: open(p, "w").write(n)
' && ! grep -rn "\bNormalizeVenue\b" . --include="*.go"`
	sedOut, _ := natWS.RunCommand(sedCmd, 15*time.Second)
	testOut, _ := natWS.RunCommand("go test ./...", 45*time.Second)

	nativeTurns := [][]ToolExchange{
		{{ToolName: "run_command", ArgsJSON: fmt.Sprintf(`{"command":%q}`, grepCmd), Output: grepOut}},
		{
			{ToolName: "read_file", ArgsJSON: `{"path":"internal/core/venue.go"}`, Output: defOut},
			{ToolName: "read_file", ArgsJSON: `{"path":"internal/svc/svc_01.go"}`, Output: sampleOut},
		},
		{{ToolName: "run_command", ArgsJSON: fmt.Sprintf(`{"command":%q}`, sedCmd), Output: sedOut}},
		{{ToolName: "run_command", ArgsJSON: `{"command":"go test ./..."}`, Output: testOut}},
	}

	// Code Mode: realistic 2-turn workflow (1 code_read discovery + 1 code_exec replaceAll + sh.check).
	gtCM, cleanCM, _ := CreateHighFanoutFixtureRepo()
	defer cleanCM()
	mcp, _ := StartMCPClient(serverBin, gtCM.RootDir)
	defer mcp.Close()

	readCode := `const gm = fs.grepMany(["\\bNormalizeVenue\\b", "\\bCanonicalizeVenue\\b"], "**/*.go");
const files = [...new Set(gm[0].hits.map(h => h.file))].sort();
return { hits: gm[0].count, truncated: !!gm[0].truncated, files, def: fs.readLines("internal/core/venue.go") };`

	execCode := `const hits = fs.grep("\\bNormalizeVenue\\b", "**/*.go");
const files = [...new Set(hits.map(h => h.file))].sort();
const rep = fs.replaceAll(files, "NormalizeVenue", "CanonicalizeVenue", { wholeWord: true });
const chk = sh.check("go test ./...");
return { changed: rep.filesChanged, occ: rep.totalOccurrences, ok: chk.ok, code: chk.code };`

	return runMultiTurnTokenScenario(mcp, multiTurnTokenScenarioSpec{
		Name:              "High-fanout 35-file rename (vs native shell)",
		Category:          "refactor-high",
		RecommendedWinner: "code_mode",
		Notes:             "2-turn CM (grepMany + multi-file replaceAll + sh.check) vs realistic 4-turn native shell rename",
		CMCalls: []struct {
			ToolName string
			ToolArgs map[string]any
		}{
			{ToolName: "code_read", ToolArgs: map[string]any{"code": readCode}},
			{ToolName: "code_exec", ToolArgs: map[string]any{"code": execCode, "diffMode": "stat"}},
		},
		NativeTurns: nativeTurns,
		Verify: func(results []ToolCallResult) bool {
			if len(results) != 2 {
				return false
			}
			for _, r := range results {
				if r.IsError || len(r.Text) > 10000 {
					return false
				}
			}
			cmWS, _ := NewNativeWorkspace(gtCM.RootDir)
			tOut, _ := cmWS.RunCommand("go test ./...", 45*time.Second)
			remOut, _ := cmWS.Grep(`\bNormalizeVenue\b`, "**/*.go", 10)
			decoyOut, _ := cmWS.Grep(`\bNormalizeVenueExtra\b`, "**/*.go", 50)
			return strings.HasPrefix(tOut, "exit 0") && remOut == "(no matches)" && strings.Contains(decoyOut, "venue.go")
		},
	})
}