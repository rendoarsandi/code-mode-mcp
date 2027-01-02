package bench

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestStitchBatch5BenchJSONRPC20Conformance(t *testing.T) {
	srv := NewMCPBenchServer("", "")
	defer srv.Close()

	// 1. Parse error includes "id": null.
	var out bytes.Buffer
	if err := srv.ServeStdio(strings.NewReader("{bad json\n"), &out); err != nil {
		t.Fatalf("ServeStdio parse error: %v", err)
	}
	var parseResp map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &parseResp); err != nil {
		t.Fatalf("unmarshal parse resp: %v (%s)", err, out.String())
	}
	if _, hasID := parseResp["id"]; !hasID || parseResp["id"] != nil {
		t.Fatalf("expected explicit id:null on parse error, got %s", out.String())
	}
	if parseResp["error"].(map[string]any)["code"].(float64) != -32700 {
		t.Fatalf("expected -32700, got %s", out.String())
	}

	// 2. Valid JSON array returns -32600 Invalid Request (not -32700) with id:null.
	out.Reset()
	if err := srv.ServeStdio(strings.NewReader("[1,2,3]\n"), &out); err != nil {
		t.Fatalf("ServeStdio array: %v", err)
	}
	var arrResp map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &arrResp); err != nil {
		t.Fatalf("unmarshal array resp: %v", err)
	}
	if _, hasID := arrResp["id"]; !hasID || arrResp["id"] != nil {
		t.Fatalf("expected id:null on array invalid request, got %s", out.String())
	}
	if arrResp["error"].(map[string]any)["code"].(float64) != -32600 {
		t.Fatalf("expected -32600 on array, got %s", out.String())
	}

	// 3. Empty object {} returns -32600 Invalid Request with id:null.
	out.Reset()
	if err := srv.ServeStdio(strings.NewReader("{}\n"), &out); err != nil {
		t.Fatalf("ServeStdio empty obj: %v", err)
	}
	if !strings.Contains(out.String(), "-32600") || !strings.Contains(out.String(), `"id":null`) {
		t.Fatalf("expected -32600 with id:null for {}, got %s", out.String())
	}

	// 4. Notification for known method produces no response.
	out.Reset()
	if err := srv.ServeStdio(strings.NewReader(`{"jsonrpc":"2.0","method":"ping"}`+"\n"), &out); err != nil {
		t.Fatalf("ServeStdio notification: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected no response to ping notification, got %s", out.String())
	}

	// 5. Unknown tool returns JSON-RPC -32601 matching main server.
	resp := srv.HandleRPC(benchRPCReq{
		JSONRPC: "2.0",
		ID:      json.RawMessage("7"),
		Method:  "tools/call",
		Params:  json.RawMessage(`{"name":"nonexistent_tool","arguments":{}}`),
	})
	if resp == nil || resp.Error == nil || resp.Error.Code != -32601 {
		t.Fatalf("expected -32601 for unknown tool, got %+v", resp)
	}
}
