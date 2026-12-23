package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func execRequestJSONFields(t *testing.T) map[string]bool {
	t.Helper()
	rt := reflect.TypeOf(ExecRequest{})
	fields := make(map[string]bool, rt.NumField())
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		fields[name] = true
	}
	return fields
}

func toolsByNameFromRPC(t *testing.T) map[string]map[string]any {
	t.Helper()
	resp := handleRPCJob(rpcJob{
		req: rpcRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage(`1`),
			Method:  "tools/list",
		},
	})
	if resp == nil || resp.Error != nil {
		t.Fatalf("tools/list RPC failed: %+v", resp)
	}
	resMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected tools/list result type %T", resp.Result)
	}
	tools, ok := resMap["tools"].([]map[string]any)
	if !ok {
		t.Fatalf("unexpected tools slice type %T", resMap["tools"])
	}
	byName := make(map[string]map[string]any, len(tools))
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		byName[name] = tool
	}
	return byName
}

func TestExecRequestSchemaParity(t *testing.T) {
	reqFields := execRequestJSONFields(t)
	tools := toolsByNameFromRPC(t)

	// Internal-only fields set by the server based on the tool name, never exposed in schemas.
	internalOnly := map[string]bool{
		"readOnly": true,
	}
	// Write/shell-only fields exposed on code_exec but excluded from code_read.
	writeOnly := map[string]bool{
		"files":      true,
		"dryRun":     true,
		"atomic":     true,
		"diffMode":   true,
		"allowShell": true,
	}

	readTool, ok := tools["code_read"]
	if !ok {
		t.Fatalf("tools/list missing code_read")
	}
	execTool, ok := tools["code_exec"]
	if !ok {
		t.Fatalf("tools/list missing code_exec")
	}

	readProps := readTool["inputSchema"].(map[string]any)["properties"].(map[string]any)
	execProps := execTool["inputSchema"].(map[string]any)["properties"].(map[string]any)

	// Every exported JSON field on ExecRequest must be accounted for in code_exec (or internalOnly)
	// and in code_read (or internalOnly + writeOnly).
	for field := range reqFields {
		if internalOnly[field] {
			if _, exists := execProps[field]; exists {
				t.Errorf("code_exec schema must not expose internal field %q", field)
			}
			if _, exists := readProps[field]; exists {
				t.Errorf("code_read schema must not expose internal field %q", field)
			}
			continue
		}
		if _, exists := execProps[field]; !exists {
			t.Errorf("ExecRequest JSON field %q is missing from code_exec schema (add to internal/mcpschema or explicit exclusion list)", field)
		}
		if writeOnly[field] {
			if _, exists := readProps[field]; exists {
				t.Errorf("code_read schema must not expose write-only field %q", field)
			}
		} else {
			if _, exists := readProps[field]; !exists {
				t.Errorf("ExecRequest JSON field %q is missing from code_read schema (add to internal/mcpschema or explicit exclusion list)", field)
			}
		}
	}

	// Ensure neither schema advertises properties that ExecRequest does not accept.
	for prop := range readProps {
		if !reqFields[prop] {
			t.Errorf("code_read schema advertises unknown property %q not present on ExecRequest", prop)
		}
	}
	for prop := range execProps {
		if !reqFields[prop] {
			t.Errorf("code_exec schema advertises unknown property %q not present on ExecRequest", prop)
		}
	}

	// Verify previously omitted parameters and description entries are present.
	for _, want := range []string{"vars", "timeoutMs", "outputId", "outputOffset"} {
		if _, exists := readProps[want]; !exists {
			t.Errorf("code_read schema missing %q", want)
		}
		if _, exists := execProps[want]; !exists {
			t.Errorf("code_exec schema missing %q", want)
		}
	}

	readCodeDesc, _ := readProps["code"].(map[string]any)["description"].(string)
	for _, tok := range []string{"net.fetch", "out.{limit,", "console.*", "preview"} {
		if !strings.Contains(readCodeDesc, tok) {
			t.Errorf("code_read code description missing %q: %s", tok, readCodeDesc)
		}
	}

	execCodeDesc, _ := execProps["code"].(map[string]any)["description"].(string)
	for _, tok := range []string{"net.fetch", "outputId"} {
		if !strings.Contains(execCodeDesc, tok) {
			t.Errorf("code_exec code description missing %q: %s", tok, execCodeDesc)
		}
	}
}

func TestCodeAPIReferenceContract(t *testing.T) {
	resp := handleRPCJob(rpcJob{
		req: rpcRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage(`2`),
			Method:  "tools/call",
			Params:  json.RawMessage(`{"name":"code_api","arguments":{}}`),
		},
	})
	if resp == nil || resp.Error != nil {
		t.Fatalf("code_api RPC failed: %+v", resp)
	}
	content := resp.Result.(map[string]any)["content"].([]map[string]any)
	doc, _ := content[0]["text"].(string)

	requiredTokens := []string{
		// Worker concurrency flag & default
		"-workers",
		"CODE_MODE_WORKERS",
		fmt.Sprintf("default %d", defaultStdioWorkers),
		// Guardrail quotas matched against active constants
		fmt.Sprintf("%d shell", maxShellCallsPerExec),
		fmt.Sprintf("%d net", maxNetCallsPerExec),
		fmt.Sprintf("%dMiB read", maxReadBytesPerExec>>20),
		fmt.Sprintf("%dMiB stat scan", maxStatScanBytesPerExec>>20),
		fmt.Sprintf("%d jobs", maxConcurrentJobs),
		// net.fetch options
		"method?",
		"headers?",
		"body?",
		"timeoutMs?",
		"maxBytes?",
		"encoding?",
		// fs.edit editsApplied
		"editsApplied?",
		// fs.editLines return shape
		"editLines(p, s, e, rep, opts?) -> {ok,changed,file,dryRun,startLine?,endLine?,diff?,error?}",
		// detached sh.run return shape
		"{detached,running,ok,jobId,code,stdout,stderr,timedOut,elapsedMs}",
	}

	for _, tok := range requiredTokens {
		if !strings.Contains(doc, tok) {
			t.Errorf("code_api reference missing %q", tok)
		}
	}
}
