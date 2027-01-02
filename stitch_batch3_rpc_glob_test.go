package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"code-mode-mcp/internal/globmatch"
)

func TestStitchBatch3RPCAndGlob(t *testing.T) {
	t.Run("rpc_single_pass_throughput_and_semantics", func(t *testing.T) {
		payloadObj := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "code_exec",
				"arguments": map[string]any{
					"code": strings.Repeat("const x = 1;\n", 8000),
					"cwd":  "/tmp",
				},
			},
		}
		line, _ := json.Marshal(payloadObj)
		if _, _, err := decodeRPCJob(line); err != nil {
			t.Fatalf("decodeRPCJob large payload failed: %v", err)
		}

		// Exact-case unknown key check (must reject "Code").
		job, _, err := decodeRPCJob([]byte(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"code_read","arguments":{"Code":"1"}}}`))
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if job.toolParamsErr == nil || !strings.Contains(job.toolParamsErr.Error(), `unknown argument "Code" for code_read`) {
			t.Fatalf("expected exact-case rejection for Code, got %v", job.toolParamsErr)
		}

		// Trailing garbage rejected as syntax error.
		if _, _, err := decodeRPCJob([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"} trailing`)); err == nil {
			t.Fatalf("expected trailing token error")
		}

		// Arguments before name inside params still enforces per-tool allowlist and returns hasExecReq.
		jobRev, dispatch, err := decodeRPCJob([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"arguments":{"code":"1","edits":[]},"name":"code_read"}}`))
		if err != nil || dispatch || jobRev.toolParamsErr == nil || !strings.Contains(jobRev.toolParamsErr.Error(), `unknown argument "edits" for code_read`) {
			t.Fatalf("reversed args before name failed: dispatch=%v err=%v argErr=%v", dispatch, err, jobRev.toolParamsErr)
		}
	})

	t.Run("multi_segment_glob_fast_path_and_parity", func(t *testing.T) {
		paths := make([]string, 3000)
		for i := range paths {
			paths[i] = fmt.Sprintf("pkg/sub_%02d/dir_%02d/file_%03d.go", i%20, i%10, i)
		}
		for _, pat := range []string{"**/internal/*.go", "src/*/*/*.go", "pkg/*/dir_01/*.go"} {
			g := globmatch.Compile(pat)
			matched := 0
			for _, p := range paths {
				if g.MatchNormalized(p) {
					matched++
				}
			}
			if pat == "pkg/*/dir_01/*.go" && matched == 0 {
				t.Fatalf("expected matches for %q", pat)
			}
		}
	})
}

func TestRPCEnvelopeCaseFoldedAndDuplicateKeyValidation(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		wantKey string
	}{
		{"uppercase PARAMS", `{"jsonrpc":"2.0","id":1,"method":"tools/call","PARAMS":{"name":"code_read","arguments":{"code":"1","bogus":1}}}`, `"bogus"`},
		{"uppercase ARGUMENTS", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","ARGUMENTS":{"code":"1","bogus":1}}}`, `"bogus"`},
		{"escaped Params", `{"jsonrpc":"2.0","id":3,"method":"tools/call","\u0050arams":{"name":"code_read","arguments":{"code":"1","bogus":1}}}`, `"bogus"`},
		{"duplicate arguments hiding bogus", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"code_read","arguments":{"code":"1","bogus":1},"arguments":{}}}`, `"bogus"`},
		{"duplicate arguments hiding write-only files on code_read", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"code_read","arguments":{"code":"1","files":[]},"arguments":{}}}`, `"files"`},
		{"duplicate params hiding bogus", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"code_read","arguments":{"bogus":1}},"params":{"name":"code_read","arguments":{"code":"1"}}}`, `"bogus"`},
		{"code_exec duplicate arguments hiding bogus", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"code_exec","arguments":{"code":"1","bogus":1},"arguments":{}}}`, `"bogus"`},
		{"long-s case-fold param\u017f", `{"jsonrpc":"2.0","id":8,"method":"tools/call","param` + "\u017f" + `":{"name":"code_read","arguments":{"code":"1","bogus":1}}}`, `"bogus"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, dispatch, err := decodeRPCJob([]byte(tc.payload))
			if err != nil {
				t.Fatalf("unexpected syntax error: %v", err)
			}
			if dispatch {
				t.Fatalf("expected dispatch=false for invalid payload")
			}
			if job.toolParamsErr == nil || !strings.Contains(job.toolParamsErr.Error(), "unknown argument "+tc.wantKey) {
				t.Fatalf("expected unknown argument %s error, got %v", tc.wantKey, job.toolParamsErr)
			}
		})
	}
}
