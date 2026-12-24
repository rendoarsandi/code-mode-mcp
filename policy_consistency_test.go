package main

import (
	"encoding/json"
	"os"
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
		"ArmPolicyPrompt(hybrid)":     bench.ArmPolicyPrompt("hybrid"),
		"ArmPolicyPrompt(codemode)":   bench.ArmPolicyPrompt("codemode"),
		"WorktreeArmPrompt(native)":   bench.WorktreeArmPrompt("native", "/tmp/wt", "task"),
		"WorktreeArmPrompt(hybrid)":   bench.WorktreeArmPrompt("hybrid", "/tmp/wt", "task"),
		"WorktreeArmPrompt(codemode)": bench.WorktreeArmPrompt("codemode", "/tmp/wt", "task"),
	}

	for name, content := range surfaces {
		lower := strings.ToLower(content)
		if strings.Contains(lower, bannedThreshold) || strings.Contains(lower, "> "+"9kb") {
			t.Errorf("%s contains banned >9KB parallel read-splitting threshold; standardize on >8KB", name)
		}
	}

	// All seven policy surfaces must state both <=8KB (fs.readMany) and >8KB (parallel code_read).
	sixSurfaces := map[string]string{
		"AGENTS.md":                   surfaces["AGENTS.md"],
		"README.md":                   surfaces["README.md"],
		"skills/code-mode/SKILL.md":   surfaces["skills/code-mode/SKILL.md"],
		"serverInstructions":          surfaces["serverInstructions"],
		"ArmPolicyPrompt(hybrid)":     surfaces["ArmPolicyPrompt(hybrid)"],
		"WorktreeArmPrompt(hybrid)":   surfaces["WorktreeArmPrompt(hybrid)"],
		"WorktreeArmPrompt(codemode)": surfaces["WorktreeArmPrompt(codemode)"],
	}
	for name, content := range sixSurfaces {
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

	// Docs and bundled skill must stay synced on fs.replaceAll and must not repeat the false sh.check silent-masking claim.
	for name, content := range map[string]string{
		"README.md":                 readme,
		"AGENTS.md":                 agents,
		"skills/code-mode/SKILL.md": skill,
	} {
		if !strings.Contains(content, "fs.replaceAll") {
			t.Errorf("%s must mention fs.replaceAll", name)
		}
	}
	if strings.Contains(strings.ToLower(skill), "silently masks earlier failures") {
		t.Errorf("skills/code-mode/SKILL.md must not falsely claim bare sh.check calls silently mask earlier failures; failed checks are surfaced via the failed-check ledger")
	}
}

func TestBenchmarkHybridArmShellParity(t *testing.T) {
	armHybrid := bench.ArmPolicyPrompt("hybrid")
	wtHybrid := bench.WorktreeArmPrompt("hybrid", "/tmp/wt", "sample task")

	for name, prompt := range map[string]string{
		"ArmPolicyPrompt(hybrid)":   armHybrid,
		"WorktreeArmPrompt(hybrid)": wtHybrid,
	} {
		if !strings.Contains(prompt, "run_command") {
			t.Errorf("%s must mandate native run_command for builds/tests", name)
		}
		if strings.Contains(prompt, "sh.check") {
			t.Errorf("%s must not reference sh.check; hybrid arm assigns builds/tests to native run_command", name)
		}
		for _, want := range []string{"read_file", "1-2", "edit_file", "1-9", "code_exec", "10+"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("%s missing expected hybrid rule token %q", name, want)
			}
		}
	}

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
