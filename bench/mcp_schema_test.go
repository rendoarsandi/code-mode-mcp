package bench

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"code-mode-mcp/internal/mcpschema"
)

func TestBenchMCPToolSchemaParity(t *testing.T) {
	srv := NewMCPBenchServer("", "")
	defer srv.Close()

	resp := srv.HandleRPC(benchRPCReq{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "tools/list",
	})
	if resp == nil || resp.Error != nil {
		t.Fatalf("tools/list RPC failed: %+v", resp)
	}
	tools := resp.Result.(map[string]any)["tools"].([]map[string]any)
	byName := make(map[string]map[string]any, len(tools))
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		byName[name] = tool
	}

	assertMatchesCanonical := func(benchName string, canonical map[string]any, forbidden []string) {
		t.Helper()
		tool, ok := byName[benchName]
		if !ok {
			t.Fatalf("tools/list missing %s", benchName)
		}
		schema := tool["inputSchema"].(map[string]any)
		props := schema["properties"].(map[string]any)

		req, ok := schema["required"].([]string)
		if !ok || !slices.Contains(req, "runId") {
			t.Fatalf("%s must require runId, got %#v", benchName, schema["required"])
		}
		if _, exists := props["runId"]; !exists {
			t.Fatalf("%s missing runId property", benchName)
		}
		for _, bad := range forbidden {
			if _, exists := props[bad]; exists {
				t.Errorf("%s must not expose %q", benchName, bad)
			}
		}

		canonProps := canonical["properties"].(map[string]any)
		for k, v := range canonProps {
			if k == "cwd" {
				continue
			}
			got, exists := props[k]
			if !exists {
				t.Errorf("%s missing forwarded property %q", benchName, k)
				continue
			}
			if !reflect.DeepEqual(got, v) {
				t.Errorf("%s property %q drifted from canonical schema: got %#v want %#v", benchName, k, got, v)
			}
		}
		for k := range props {
			if k == "runId" {
				continue
			}
			if _, exists := canonProps[k]; !exists {
				t.Errorf("%s has unexpected extra property %q", benchName, k)
			}
		}
	}

	assertMatchesCanonical(
		"bench_code_read",
		mcpschema.CodeReadInputSchema(),
		[]string{"cwd", "readOnly", "files", "edits", "dryRun", "atomic", "diffMode", "allowShell"},
	)
	assertMatchesCanonical(
		"bench_code_exec",
		mcpschema.CodeExecInputSchema(),
		[]string{"cwd", "readOnly"},
	)

	// Explicitly verify the previously omitted parameters appear on both bench tools.
	readProps := byName["bench_code_read"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	execProps := byName["bench_code_exec"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	for _, want := range []string{"timeoutMs", "vars", "outputId", "outputOffset"} {
		if _, exists := readProps[want]; !exists {
			t.Errorf("bench_code_read missing %q", want)
		}
		if _, exists := execProps[want]; !exists {
			t.Errorf("bench_code_exec missing %q", want)
		}
	}
}
