package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"code-mode-mcp/bench"
)

func readPolicyFile(t *testing.T, relPath string) string {
	t.Helper()
	b, err := os.ReadFile(relPath)
	if err != nil {
		t.Fatalf("read %s: %v", relPath, err)
	}
	return string(b)
}

func TestPolicyReadThresholdConsistency(t *testing.T) {
	bannedThreshold := ">" + "9kb"

	toolsJSON, err := json.Marshal(toolsList())
	if err != nil {
		t.Fatalf("marshal toolsList: %v", err)
	}

	surfaces := map[string]string{
		"AGENTS.md":                   readPolicyFile(t, "AGENTS.md"),
		"README.md":                   readPolicyFile(t, "README.md"),
		"skills/code-mode/SKILL.md":   readPolicyFile(t, "skills/code-mode/SKILL.md"),
		"serverInstructions":          serverInstructions,
		"toolsList()":                 string(toolsJSON),
		"ArmPolicyPrompt(native)":     bench.ArmPolicyPrompt("native"),
		"ArmPolicyPrompt(codemode)":   bench.ArmPolicyPrompt("codemode"),
		"WorktreeArmPrompt(native)":   bench.WorktreeArmPrompt("native", "/tmp/wt", "task"),
		"WorktreeArmPrompt(codemode)": bench.WorktreeArmPrompt("codemode", "/tmp/wt", "task"),
	}

	for name, content := range surfaces {
		lower := strings.ToLower(content)
		if strings.Contains(lower, bannedThreshold) || strings.Contains(lower, "> "+"9kb") {
			t.Errorf("%s contains banned >9KB parallel read-splitting threshold; standardize on >8KB", name)
		}
	}

	// All six policy surfaces must state both <=8KB (fs.readMany) and >8KB (parallel code_read).
	policySurfaces := map[string]string{
		"AGENTS.md":                   surfaces["AGENTS.md"],
		"README.md":                   surfaces["README.md"],
		"skills/code-mode/SKILL.md":   surfaces["skills/code-mode/SKILL.md"],
		"serverInstructions":          surfaces["serverInstructions"],
		"ArmPolicyPrompt(codemode)":   surfaces["ArmPolicyPrompt(codemode)"],
		"WorktreeArmPrompt(codemode)": surfaces["WorktreeArmPrompt(codemode)"],
	}
	for name, content := range policySurfaces {
		if !strings.Contains(content, "<=8KB") {
			t.Errorf("%s must state <=8KB threshold for fs.readMany", name)
		}
		if !strings.Contains(content, ">8KB") {
			t.Errorf("%s must state >8KB threshold for parallel code_read splitting", name)
		}
	}

	// code_read tool description in toolsList() must match >8KB.
	var codeReadDesc string
	for _, tool := range toolsList() {
		if tool["name"] == "code_read" {
			codeReadDesc, _ = tool["description"].(string)
		}
	}
	if !strings.Contains(codeReadDesc, ">8KB") {
		t.Errorf("toolsList() code_read description must mention >8KB, got %q", codeReadDesc)
	}
}

func TestPolicyCwdScopingConsistency(t *testing.T) {
	agents := readPolicyFile(t, "AGENTS.md")
	readme := readPolicyFile(t, "README.md")
	skill := readPolicyFile(t, "skills/code-mode/SKILL.md")
	wtCodemode := bench.WorktreeArmPrompt("codemode", "/tmp/wt", "task")

	toolsJSON, err := json.Marshal(toolsList())
	if err != nil {
		t.Fatalf("marshal toolsList: %v", err)
	}

	allSurfaces := map[string]string{
		"AGENTS.md":                   agents,
		"README.md":                   readme,
		"skills/code-mode/SKILL.md":   skill,
		"toolsList()":                 string(toolsJSON),
		"apiReference":                apiReference,
		"WorktreeArmPrompt(codemode)": wtCodemode,
	}

	// Reject stale first-call-only or unqualified sticky cwd phrasing that omits sessionId.
	for name, content := range allSurfaces {
		for idx, line := range strings.Split(content, "\n") {
			lower := strings.ToLower(line)
			if !strings.Contains(lower, "cwd") {
				continue
			}
			if strings.Contains(lower, "first call") && !strings.Contains(lower, "sessionid") {
				t.Errorf("%s:%d mentions cwd on first call without sessionId: %s", name, idx+1, strings.TrimSpace(line))
			}
			if strings.Contains(lower, "sticky cwd") && !strings.Contains(lower, "sessionid") {
				t.Errorf("%s:%d mentions sticky cwd without sessionId: %s", name, idx+1, strings.TrimSpace(line))
			}
		}
	}

	// Docs must require cwd on every/each call or per-sessionId sticky cwd.
	for name, content := range map[string]string{
		"AGENTS.md":                 agents,
		"README.md":                 readme,
		"skills/code-mode/SKILL.md": skill,
	} {
		lower := strings.ToLower(content)
		if !strings.Contains(lower, "on every call") && !strings.Contains(lower, "on each call") {
			t.Errorf("%s must require passing cwd on every/each call", name)
		}
		if !strings.Contains(content, "sessionId") || !strings.Contains(lower, "sticky") {
			t.Errorf("%s must document per-sessionId sticky cwd scoping", name)
		}
	}

	// toolsList() code_read and code_exec cwd schemas must state sticky per sessionId and required otherwise.
	for _, toolName := range []string{"code_read", "code_exec"} {
		var cwdDesc string
		for _, tool := range toolsList() {
			if tool["name"] != toolName {
				continue
			}
			schema, _ := tool["inputSchema"].(map[string]any)
			props, _ := schema["properties"].(map[string]any)
			cwdProp, _ := props["cwd"].(map[string]any)
			cwdDesc, _ = cwdProp["description"].(string)
		}
		lower := strings.ToLower(cwdDesc)
		if !strings.Contains(lower, "sticky") || !strings.Contains(cwdDesc, "sessionId") || !strings.Contains(lower, "required") {
			t.Errorf("toolsList() %s cwd description must state sticky per sessionId and required otherwise, got %q", toolName, cwdDesc)
		}
	}

	// apiReference must require explicit cwd unless -cwd or sessionId (sticky per sessionId).
	lowerAPI := strings.ToLower(apiReference)
	if !strings.Contains(lowerAPI, "explicit cwd required") || !strings.Contains(apiReference, "sticky per sessionId") {
		t.Errorf("apiReference must document explicit cwd requirement and sticky per sessionId rule")
	}

	// WorktreeArmPrompt(codemode) must quote cwd and require per-call cwd or reusing sessionId.
	if !strings.Contains(wtCodemode, `cwd: "/tmp/wt"`) {
		t.Errorf("WorktreeArmPrompt(codemode) must include quoted cwd path")
	}
	lowerWT := strings.ToLower(wtCodemode)
	if !strings.Contains(lowerWT, "on every call") {
		t.Errorf("WorktreeArmPrompt(codemode) must instruct passing cwd on every call")
	}
	if !strings.Contains(wtCodemode, "sessionId") || !strings.Contains(lowerWT, "sticky") {
		t.Errorf("WorktreeArmPrompt(codemode) must document reusing sessionId for sticky cwd")
	}
}

func TestPolicyTieredShellConsistency(t *testing.T) {
	skill := readPolicyFile(t, "skills/code-mode/SKILL.md")
	readme := readPolicyFile(t, "README.md")
	agents := readPolicyFile(t, "AGENTS.md")

	docs := map[string]string{
		"skills/code-mode/SKILL.md": skill,
		"README.md":                 readme,
		"AGENTS.md":                 agents,
		"serverInstructions":        serverInstructions,
	}

	for name, content := range docs {
		lower := strings.ToLower(content)
		if strings.Contains(lower, "always use native `run_command`") || strings.Contains(lower, "always use native run_command") {
			t.Errorf("%s contains contradictory unconditional 'Always use native run_command'; use the tiered shell policy", name)
		}
		if !strings.Contains(lower, "default to") || !strings.Contains(lower, "run_command") {
			t.Errorf("%s must specify defaulting to run_command for builds/linters/full tests/dev servers/worktree git", name)
		}
		if !strings.Contains(lower, "sh.run") || !strings.Contains(lower, "sh.check") {
			t.Errorf("%s must explicitly scope code_exec sh.run and sh.check", name)
		}
		if !strings.Contains(lower, "worktree git") {
			t.Errorf("%s must include worktree git commands in the run_command default", name)
		}
	}

	// Keep serverInstructions concise so MCP initialization overhead stays flat.
	const maxServerInstructionsBytes = 620
	if len(serverInstructions) > maxServerInstructionsBytes {
		t.Errorf("serverInstructions length %d exceeds budget %d bytes", len(serverInstructions), maxServerInstructionsBytes)
	}

	// SKILL.md Quick Patterns 4-6 must label optional fast-check workflows.
	if strings.Count(skill, "Optional Fast Check") < 3 {
		t.Errorf("skills/code-mode/SKILL.md must label all 3 optional fast-check patterns")
	}

	// Docs and bundled skill must stay synced on fs.replaceAll and fs.append and must not repeat the false sh.check silent-masking claim.
	for name, content := range map[string]string{
		"README.md":                 readme,
		"AGENTS.md":                 agents,
		"skills/code-mode/SKILL.md": skill,
	} {
		for _, helper := range []string{"fs.replaceAll", "fs.append"} {
			if !strings.Contains(content, helper) {
				t.Errorf("%s must mention %s", name, helper)
			}
		}
	}
	if strings.Contains(strings.ToLower(skill), "silently masks earlier failures") {
		t.Errorf("skills/code-mode/SKILL.md must not falsely claim bare sh.check calls silently mask earlier failures; failed checks are surfaced via the failed-check ledger")
	}
}

func TestBenchmarkCodemodeArmParity(t *testing.T) {
	// Pure codemode arm in worktree_runner.go must continue using sh.check.
	wtCodemode := bench.WorktreeArmPrompt("codemode", "/tmp/wt", "sample task")
	if !strings.Contains(wtCodemode, "sh.check") {
		t.Errorf("WorktreeArmPrompt(codemode) must keep using sh.check for pure Code Mode verification")
	}

	// Pure codemode arm in tasks.go must continue using code_read and code_exec without native tools.
	armCodemode := bench.ArmPolicyPrompt("codemode")
	if !strings.Contains(armCodemode, "code_read") || !strings.Contains(armCodemode, "code_exec") {
		t.Errorf("ArmPolicyPrompt(codemode) must instruct using code_read and code_exec")
	}
}

func findLineWithPrefix(content, prefix string) string {
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

func TestDocsCLIFlagsAndHelperCoverage(t *testing.T) {
	readme := readPolicyFile(t, "README.md")
	agents := readPolicyFile(t, "AGENTS.md")

	// Every CLI flag and CODE_MODE_* env var defined in main.go must be documented in README.md.
	flags, envVars := extractMainFlagsAndEnvVars(t)
	if len(flags) == 0 || len(envVars) == 0 {
		t.Fatalf("failed to extract CLI flags (%v) or env vars (%v) from main.go", flags, envVars)
	}
	for _, f := range flags {
		if !strings.Contains(readme, f) {
			t.Errorf("README.md is missing CLI flag %q defined in main.go", f)
		}
	}
	for _, e := range envVars {
		if !strings.Contains(readme, e) {
			t.Errorf("README.md is missing environment variable %q defined in main.go", e)
		}
	}

	// README.md code_read summary line must cover all read-only helpers and globals.
	codeReadLine := findLineWithPrefix(readme, "- `code_read`")
	if codeReadLine == "" {
		t.Fatal("README.md missing '- `code_read`' summary bullet")
	}
	for _, tok := range []string{
		"fs.readMany",
		"fs.grepMany",
		"net.fetch",
		"GET/HEAD",
		"preview",
		"console.*",
		"session.*",
		"vars",
	} {
		if !strings.Contains(codeReadLine, tok) {
			t.Errorf("README.md code_read summary missing %q", tok)
		}
	}

	// README.md code_exec summary line must document all active guardrails and -workers.
	codeExecLine := findLineWithPrefix(readme, "- `code_exec`")
	if codeExecLine == "" {
		t.Fatal("README.md missing '- `code_exec`' summary bullet")
	}
	for _, tok := range []string{
		fmt.Sprintf("%d shell", maxShellCallsPerExec),
		fmt.Sprintf("%d net", maxNetCallsPerExec),
		fmt.Sprintf("%d MiB reads", maxReadBytesPerExec>>20),
		fmt.Sprintf("%d MiB stat scan", maxStatScanBytesPerExec>>20),
		fmt.Sprintf("%d concurrent jobs", maxConcurrentJobs),
		"-workers",
		"CODE_MODE_WORKERS",
	} {
		if !strings.Contains(codeExecLine, tok) {
			t.Errorf("README.md code_exec summary missing guardrail/flag %q", tok)
		}
	}

	// Key helpers must be documented in both AGENTS.md and README.md.
	for _, helper := range []string{"fs.grepMany", "fs.replaceAll"} {
		if !strings.Contains(agents, helper) {
			t.Errorf("AGENTS.md missing key helper %q", helper)
		}
		if !strings.Contains(readme, helper) {
			t.Errorf("README.md missing key helper %q", helper)
		}
	}
}

func TestAgentsPackageAndModuleInventory(t *testing.T) {
	agents := readPolicyFile(t, "AGENTS.md")

	// Every internal/* and cmd/* package directory must be listed in AGENTS.md.
	for _, parent := range []string{"internal", "cmd"} {
		entries, err := os.ReadDir(parent)
		if err != nil {
			t.Fatalf("read dir %s: %v", parent, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			pkgPath := filepath.ToSlash(filepath.Join(parent, entry.Name())) + "/"
			if !strings.Contains(agents, pkgPath) {
				t.Errorf("AGENTS.md package inventory missing %q", pkgPath)
			}
		}
	}

	// Core root subsystem files and split bench/ modules must remain documented.
	for _, mod := range []string{
		"main.go",
		"mcp_rpc.go",
		"stdio_transport.go",
		"exec_format.go",
		"audit.go",
		"glob.go",
		"sandbox_*.go",
		"zip_cache.go",
		"zip_io.go",
		"offline_accuracy.go",
		"offline_tokens.go",
		"offline_report.go",
		"mcp_handlers.go",
		"tasks.go",
		"live.go",
		"mcpclient.go",
	} {
		if !strings.Contains(agents, mod) {
			t.Errorf("AGENTS.md module inventory missing %q", mod)
		}
	}
}

func TestWorktreeArmPromptSignaturesAndHelpers(t *testing.T) {
	codemode := bench.WorktreeArmPrompt("codemode", "/tmp/wt", "sample task")

	// Codemode prompt must show fs.glob, fs.list, fs.exists, and optional '?' markers on search and read helpers.
	optionalSigs := []string{
		"fs.glob(pat?, opts?)",
		"fs.list(dir?, opts?)",
		"fs.exists(path)",
		"fs.callers(sym, glob?, opts?)",
		"fs.grepMany(pats, globOrDir?, opts?)",
		"fs.readFn(path, symOrArr, maxLines?)",
		"fs.readFnAt(path, line, maxLines?)",
		"fs.readSmart(pathOrArr, opts?)",
		"fs.read(path, start?, end?)",
	}
	for name, prompt := range map[string]string{
		"WorktreeArmPrompt(codemode)": codemode,
	} {
		if strings.Contains(prompt, "not fs.list") {
			t.Errorf("%s must not tell agents to avoid fs.list", name)
		}
		for _, sig := range optionalSigs {
			if !strings.Contains(prompt, sig) {
				t.Errorf("%s missing optional-parameter signature %q", name, sig)
			}
		}
	}

	// Codemode prompt must include fs.callers text?, fs.replaceAll, grep flags, and sh.check non-enumerable outputs.
	for _, tok := range []string{
		"text?",
		"fs.replaceAll",
		"ignoreCase:true",
		"flags",
		"non-enumerable",
		".stdout",
		".stderr",
		".output",
		".out",
	} {
		if !strings.Contains(codemode, tok) {
			t.Errorf("WorktreeArmPrompt(codemode) missing expected helper detail %q", tok)
		}
	}
}

func TestDocSurfacesRuntimeParity(t *testing.T) {
	readme := readPolicyFile(t, "README.md")
	skill := readPolicyFile(t, "skills/code-mode/SKILL.md")
	codemode := bench.WorktreeArmPrompt("codemode", "/tmp/wt", "sample task")

	// Multi-file fs.replaceAll signature, array optional:true default, and batch return shape.
	for name, content := range map[string]string{
		"apiReference":              apiReference,
		"README.md":                 readme,
		"skills/code-mode/SKILL.md": skill,
	} {
		for _, tok := range []string{
			"replaceAll(pathOrPaths,",
			"filesScanned",
			"filesChanged",
			"totalOccurrences",
			"TypeError",
			".out",
		} {
			if !strings.Contains(content, tok) {
				t.Errorf("%s missing runtime-parity token %q", name, tok)
			}
		}
		if !strings.Contains(content, "optional: true") && !strings.Contains(content, "optional:true") {
			t.Errorf("%s missing array-mode optional:true default for fs.replaceAll", name)
		}
	}

	// SKILL.md Quick Pattern 7 must use single-call batch fs.replaceAll(files, ...) instead of a per-file loop.
	if !strings.Contains(skill, "fs.replaceAll(files,") {
		t.Errorf("skills/code-mode/SKILL.md Quick Pattern 7 must use batch fs.replaceAll(files, ...)")
	}
	if strings.Contains(skill, "fs.replaceAll(f,") {
		t.Errorf("skills/code-mode/SKILL.md must not teach per-file loop fs.replaceAll(f, ...) in Quick Pattern 7")
	}

	// fs.exists must be documented across all helper/prompt surfaces.
	for name, content := range map[string]string{
		"README.md":                   readme,
		"skills/code-mode/SKILL.md":   skill,
		"WorktreeArmPrompt(codemode)": codemode,
	} {
		if !strings.Contains(content, "fs.exists(path)") {
			t.Errorf("%s missing fs.exists(path)", name)
		}
	}

	// README.md git.show must include rev/ref and path/paths options.
	gitShowLine := findLineWithPrefix(readme, "  - `git.status()`")
	if gitShowLine == "" {
		t.Fatal("README.md missing git helper bullet")
	}
	if !strings.Contains(gitShowLine, "`git.show(rev?, opts?)` (`{ rev/ref, stat, patch, path/paths, maxLines }`)") {
		t.Errorf("README.md git.show options out of sync with sandbox_git.go: %s", gitShowLine)
	}
}

func TestPolicyStagingAndAPIContractConsistency(t *testing.T) {
	agents := readPolicyFile(t, "AGENTS.md")
	readme := readPolicyFile(t, "README.md")
	skill := readPolicyFile(t, "skills/code-mode/SKILL.md")
	armCodemode := bench.ArmPolicyPrompt("codemode")
	wtCodemode := bench.WorktreeArmPrompt("codemode", "/tmp/wt", "sample task")

	// All Code Mode policy surfaces must document files:[{path,content}] and vars + fs.write staging
	// for Go, backtick, and multiline files.
	stagingSurfaces := map[string]string{
		"AGENTS.md":                   agents,
		"README.md":                   readme,
		"skills/code-mode/SKILL.md":   skill,
		"serverInstructions":          serverInstructions,
		"ArmPolicyPrompt(codemode)":   armCodemode,
		"WorktreeArmPrompt(codemode)": wtCodemode,
	}
	for name, content := range stagingSurfaces {
		if !strings.Contains(content, "files: [{path,content}]") && !strings.Contains(content, "files:[{path,content}]") {
			t.Errorf("%s must document files: [{path,content}] staging", name)
		}
		if !strings.Contains(content, "vars") || !strings.Contains(content, "fs.write") {
			t.Errorf("%s must document vars with fs.write staging", name)
		}
		lower := strings.ToLower(content)
		for _, kind := range []string{"go", "backtick", "multiline"} {
			if !strings.Contains(lower, kind) {
				t.Errorf("%s staging guidance must mention %q files", name, kind)
			}
		}
	}

	// ArmPolicyPrompt("codemode") must stay aligned with core Code Mode helpers and diffMode default.
	for _, tok := range []string{
		"fs.readMany",
		"fs.grepMany",
		"fs.replaceAll",
		`diffMode: "stat"`,
	} {
		if !strings.Contains(armCodemode, tok) {
			t.Errorf("ArmPolicyPrompt(codemode) missing required policy token %q", tok)
		}
	}

	// README.md must document maxDepth/depth on fs.glob and fs.list, with fs.list nested under code_exec.
	globLine := findLineWithPrefix(readme, "  - `fs.glob(")
	if globLine == "" {
		t.Fatal("README.md missing nested '  - `fs.glob(' bullet")
	}
	if !strings.Contains(globLine, "maxDepth/depth") {
		t.Errorf("README.md fs.glob bullet missing maxDepth/depth option: %s", globLine)
	}
	if topLevelList := findLineWithPrefix(readme, "- `fs.list("); topLevelList != "" {
		t.Errorf("README.md fs.list bullet must be indented with two leading spaces under code_exec, got top-level: %s", topLevelList)
	}
	listLine := findLineWithPrefix(readme, "  - `fs.list(")
	if listLine == "" {
		t.Fatal("README.md missing nested '  - `fs.list(' bullet")
	}
	if !strings.Contains(listLine, "maxDepth/depth") {
		t.Errorf("README.md fs.list bullet missing maxDepth/depth option: %s", listLine)
	}

	// apiReference must document {startLine/start, endLine/end} object-range reads and diffMode stat default.
	readLine := findLineWithPrefix(apiReference, "  read(")
	if readLine == "" {
		t.Fatal("apiReference missing '  read(' line")
	}
	if !strings.Contains(readLine, "readLines(") || !strings.Contains(readLine, "{startLine/start, endLine/end}") {
		t.Errorf("apiReference read/readLines line must document {startLine/start, endLine/end} object-range arguments: %s", readLine)
	}
	guardrailsLine := findLineWithPrefix(apiReference, "  Explicit cwd required unless -cwd or sessionId")
	if guardrailsLine == "" {
		t.Fatal("apiReference missing Flags & Guardrails summary line")
	}
	if !strings.Contains(guardrailsLine, "default stat") || !strings.Contains(guardrailsLine, "dryRun: compact") {
		t.Errorf("apiReference Flags & Guardrails must state diffMode default stat and dryRun: compact: %s", guardrailsLine)
	}
}

func TestPolicyNativeFallbackConsistency(t *testing.T) {
	docs := map[string]string{
		"README.md":                 readPolicyFile(t, "README.md"),
		"AGENTS.md":                 readPolicyFile(t, "AGENTS.md"),
		"skills/code-mode/SKILL.md": readPolicyFile(t, "skills/code-mode/SKILL.md"),
	}

	for name, content := range docs {
		lower := strings.ToLower(content)

		for _, banned := range []string{"all text-file reading", "all text-file edits"} {
			if strings.Contains(lower, banned) {
				t.Errorf("%s contains unconditional %q wording; scope Code Mode defaults to match native fallback rules", name, banned)
			}
		}

		var allowsNativeReadOver8KB bool
		var allowsNativeQuickEdit bool
		for idx, line := range strings.Split(content, "\n") {
			ll := strings.ToLower(line)
			if strings.Contains(ll, "read_file") && strings.Contains(ll, "full") && strings.Contains(ll, ">8kb") {
				allowsNativeReadOver8KB = true
			}
			if strings.Contains(ll, "edit_file") && strings.Contains(ll, "write_file") && strings.Contains(ll, "quick single-file edits") {
				allowsNativeQuickEdit = true
			}
			if (strings.Contains(ll, "edit_file") || strings.Contains(ll, "write_file")) && strings.Contains(ll, "only if") {
				t.Errorf("%s:%d restricts native edit_file/write_file with 'only if': %s", name, idx+1, strings.TrimSpace(line))
			}
		}

		if !allowsNativeReadOver8KB {
			t.Errorf("%s must permit native read_file for full >8KB files", name)
		}
		if !allowsNativeQuickEdit {
			t.Errorf("%s must permit native edit_file/write_file for quick single-file edits", name)
		}
	}
}
