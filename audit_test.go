package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func readAuditEntries(t *testing.T, auditPath string) []auditEntry {
	t.Helper()
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	entries := make([]auditEntry, 0, len(lines))
	for i, line := range lines {
		var e auditEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("unmarshal audit line %d (%q): %v", i, line, err)
		}
		entries = append(entries, e)
	}
	return entries
}

func TestAuditLogOutputIdContinuationAllowedAndDenied(t *testing.T) {
	prevRoot := getConfiguredRoot()
	prevCwd := getServerDefaultCwd()
	prevSess := getServerDefaultSession()
	setConfiguredRoot("")
	setServerDefaultCwd("")
	setServerDefaultSession("")
	t.Cleanup(func() {
		setConfiguredRoot(prevRoot)
		setServerDefaultCwd(prevCwd)
		setServerDefaultSession(prevSess)
	})

	parent := t.TempDir()
	allowed := filepath.Join(parent, "allowed")
	wsA := filepath.Join(allowed, "wsA")
	wsB := filepath.Join(allowed, "wsB")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{allowed, wsA, wsB, outside} {
		mustMkdirAll(t, d)
	}
	canonWsA, err := resolveCanonicalDir(wsA)
	if err != nil {
		t.Fatal(err)
	}

	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	logger, err := openAuditLogger(auditPath)
	if err != nil {
		t.Fatalf("openAuditLogger: %v", err)
	}
	prevLogger := setGlobalAuditLogger(logger)
	defer func() {
		setGlobalAuditLogger(prevLogger)
		_ = logger.Close()
	}()

	// 1. Produce truncated output in exec-sess / wsA.
	rExec := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		SessionId:      "exec-sess",
		Cwd:            wsA,
		MaxOutByte:     256,
		Code:           `console.log(Array(25).fill("CANARY_OUTPUT_MARKER").join("\n"));`,
	})
	if rExec.Error != "" || !rExec.Truncated || rExec.OutputId == "" {
		t.Fatalf("expected truncated exec output with outputId, got err=%q trunc=%v id=%q", rExec.Error, rExec.Truncated, rExec.OutputId)
	}

	// 2. Denied: outside-root cwd + different session.
	rOut := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "read-sess",
		Cwd:            outside,
		OutputId:       rExec.OutputId,
		OutputOffset:   0,
	})
	if rOut.Error == "" || !strings.Contains(rOut.Error, "escapes configured workspace root") {
		t.Fatalf("expected outside-root error, got err=%q", rOut.Error)
	}

	// 3. Denied: wrong session in same workspace.
	rWrongSess := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "read-sess",
		Cwd:            wsA,
		OutputId:       rExec.OutputId,
		OutputOffset:   0,
	})
	if rWrongSess.Error == "" {
		t.Fatalf("expected cross-session denial")
	}

	// 4. Denied: wrong workspace in same session.
	rWrongWS := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "exec-sess",
		Cwd:            wsB,
		OutputId:       rExec.OutputId,
		OutputOffset:   0,
	})
	if rWrongWS.Error == "" {
		t.Fatalf("expected cross-workspace denial")
	}

	// 5. Allowed: matching session and workspace.
	rOK := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "exec-sess",
		Cwd:            wsA,
		OutputId:       rExec.OutputId,
		OutputOffset:   10,
	})
	if rOK.Error != "" || !strings.Contains(rOK.Stdout, "CANARY_OUTPUT_MARKER") {
		t.Fatalf("expected allowed continuation read, got err=%q stdout=%q", rOK.Error, rOK.Stdout)
	}

	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	entries := readAuditEntries(t, auditPath)
	if len(entries) != 5 {
		t.Fatalf("expected 5 audit entries (1 code_exec + 4 code_read), got %d: %+v", len(entries), entries)
	}
	if entries[0].Tool != "code_exec" || entries[0].SessionID != "exec-sess" || entries[0].Error != "" {
		t.Fatalf("unexpected entry[0]: %+v", entries[0])
	}
	if entries[1].Tool != "code_read" || entries[1].SessionID != "read-sess" || entries[1].OutputID != rExec.OutputId || !strings.Contains(entries[1].Error, "escapes configured workspace root") {
		t.Fatalf("unexpected entry[1] (outside-root): %+v", entries[1])
	}
	if entries[2].Tool != "code_read" || entries[2].SessionID != "read-sess" || entries[2].OutputID != rExec.OutputId || !strings.Contains(entries[2].Error, "not found or expired") {
		t.Fatalf("unexpected entry[2] (wrong session): %+v", entries[2])
	}
	if entries[3].Tool != "code_read" || entries[3].SessionID != "exec-sess" || entries[3].OutputID != rExec.OutputId || !strings.Contains(entries[3].Error, "not found or expired") {
		t.Fatalf("unexpected entry[3] (wrong workspace): %+v", entries[3])
	}
	if entries[4].Tool != "code_read" || entries[4].SessionID != "exec-sess" || entries[4].OutputID != rExec.OutputId || entries[4].OutputOffset != 10 || entries[4].Cwd != canonWsA || entries[4].Error != "" || entries[4].StdoutBytes <= 0 {
		t.Fatalf("unexpected entry[4] (allowed): %+v", entries[4])
	}
}

func TestStdioOutputIdCrossSessionAndAuditProof(t *testing.T) {
	prevRoot := getConfiguredRoot()
	prevCwd := getServerDefaultCwd()
	prevSess := getServerDefaultSession()
	t.Cleanup(func() {
		setConfiguredRoot(prevRoot)
		setServerDefaultCwd(prevCwd)
		setServerDefaultSession(prevSess)
	})

	parent := t.TempDir()
	allowed := filepath.Join(parent, "allowed")
	wsA := filepath.Join(allowed, "wsA")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{allowed, wsA, outside} {
		mustMkdirAll(t, d)
	}
	canonAllowed, err := resolveCanonicalDir(allowed)
	if err != nil {
		t.Fatal(err)
	}
	setConfiguredRoot(canonAllowed)
	setServerDefaultCwd(canonAllowed)
	setServerDefaultSession("")

	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	logger, err := openAuditLogger(auditPath)
	if err != nil {
		t.Fatalf("openAuditLogger: %v", err)
	}
	prevLogger := setGlobalAuditLogger(logger)
	defer func() {
		setGlobalAuditLogger(prevLogger)
		_ = logger.Close()
	}()

	// 1. tools/call code_exec in exec-sess / allowed/wsA
	req1 := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"sessionId":"exec-sess","cwd":` + mustJSON(wsA) + `,"maxOutputBytes":256,"code":"console.log(Array(25).fill(\"CANARY_OUTPUT_MARKER\").join(\"\\n\"));"}}}` + "\n"
	var out1 bytes.Buffer
	if err := serveStdio(strings.NewReader(req1), &out1); err != nil {
		t.Fatal(err)
	}
	idRe := regexp.MustCompile(`outputId:\s*\\?"(out_[0-9a-f]{32})\\?"`)
	m := idRe.FindStringSubmatch(out1.String())
	if len(m) != 2 {
		t.Fatalf("expected opaque outputId in code_exec response, got: %s", out1.String())
	}
	outID := m[1]

	// 2. tools/call code_read in read-sess with outside-root cwd
	req2 := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","arguments":{"sessionId":"read-sess","cwd":` + mustJSON(outside) + `,"outputId":` + mustJSON(outID) + `,"outputOffset":0}}}` + "\n"
	var out2 bytes.Buffer
	if err := serveStdio(strings.NewReader(req2), &out2); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2.String(), `"isError":true`) || strings.Contains(out2.String(), "CANARY_OUTPUT_MARKER") {
		t.Fatalf("expected denied code_read without canary, got: %s", out2.String())
	}

	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	entries := readAuditEntries(t, auditPath)
	if len(entries) != 2 {
		t.Fatalf("expected 2 audit entries (code_exec and code_read), got %d: %+v", len(entries), entries)
	}
	if entries[0].Tool != "code_exec" || entries[1].Tool != "code_read" || entries[1].OutputID != outID || entries[1].Error == "" {
		t.Fatalf("unexpected stdio audit entries: %+v", entries)
	}
}

func TestCloseGlobalAuditLogger(t *testing.T) {
	prevLogger := setGlobalAuditLogger(nil)
	t.Cleanup(func() {
		closeGlobalAuditLogger()
		setGlobalAuditLogger(prevLogger)
	})

	// Closing when no global logger is set should be a safe no-op.
	closeGlobalAuditLogger()
	if getGlobalAuditLogger() != nil {
		t.Fatalf("expected nil globalAuditLogger after no-op close")
	}

	auditPath := filepath.Join(t.TempDir(), "close-test.jsonl")
	logger, err := openAuditLogger(auditPath)
	if err != nil {
		t.Fatalf("openAuditLogger: %v", err)
	}
	setGlobalAuditLogger(logger)
	if getGlobalAuditLogger() != logger {
		t.Fatalf("expected globalAuditLogger to be installed")
	}

	// Write one entry, then close via closeGlobalAuditLogger.
	if err := logger.Write(auditEntry{Tool: "code_read", CodeBytes: 4}); err != nil {
		t.Fatalf("logger.Write: %v", err)
	}
	closeGlobalAuditLogger()
	if getGlobalAuditLogger() != nil {
		t.Fatalf("expected globalAuditLogger to be nil after closeGlobalAuditLogger")
	}
	// Repeated close should remain idempotent and safe.
	closeGlobalAuditLogger()

	// Underlying file should have been closed and flushed.
	entries := readAuditEntries(t, auditPath)
	if len(entries) != 1 || entries[0].Tool != "code_read" {
		t.Fatalf("unexpected audit entries after closeGlobalAuditLogger: %+v", entries)
	}
	// Writing after close is a safe no-op because Close clears l.file.
	if err := logger.Write(auditEntry{Tool: "code_exec"}); err != nil {
		t.Fatalf("Write after close should be no-op, got: %v", err)
	}
	entriesAfter := readAuditEntries(t, auditPath)
	if len(entriesAfter) != 1 {
		t.Fatalf("expected no additional entries written after close, got %d", len(entriesAfter))
	}
}
