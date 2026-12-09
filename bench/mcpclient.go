package bench

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// MCPClient communicates with a real code-mode-mcp binary over stdio JSON-RPC 2.0.
type MCPClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr bytes.Buffer
	mu     sync.Mutex
	nextID atomic.Int64
}

type rpcReq struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// ToolCallResult represents the decoded text output of an MCP tools/call response.
type ToolCallResult struct {
	Text    string
	IsError bool
}

// BuildOrFindServer builds code-mode-mcp into a temporary directory if serverBin
// is empty, returning the binary path and an optional cleanup function.
func BuildOrFindServer(repoRoot, serverBin string) (string, func(), error) {
	if serverBin != "" {
		abs, err := filepath.Abs(serverBin)
		if err != nil {
			return "", nil, err
		}
		if _, err := os.Stat(abs); err != nil {
			return "", nil, fmt.Errorf("server binary not found at %s: %w", abs, err)
		}
		return abs, func() {}, nil
	}

	// Fast path: check for sibling bin/code-mode-mcp next to the running binary.
	if exe, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(exe), "code-mode-mcp")
		if info, statErr := os.Stat(sibling); statErr == nil && !info.IsDir() {
			return sibling, func() {}, nil
		}
	}

	tmpDir, err := os.MkdirTemp("", "code-mode-mcp-bench-bin-*")
	if err != nil {
		return "", nil, err
	}
	binPath := filepath.Join(tmpDir, "code-mode-mcp")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	cmd.Dir = repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", nil, fmt.Errorf("failed to build code-mode-mcp: %w\n%s", err, string(out))
	}
	return binPath, func() { _ = os.RemoveAll(tmpDir) }, nil
}

// StartMCPClient launches the MCP server binary and completes the MCP handshake.
func StartMCPClient(serverBin, defaultCwd string) (*MCPClient, error) {
	args := []string{}
	if defaultCwd != "" {
		args = append(args, "-cwd", defaultCwd)
	}
	cmd := exec.Command(serverBin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	c := &MCPClient{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(stdoutPipe, 512*1024),
	}
	cmd.Stderr = &c.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	// MCP initialize handshake
	if _, err := c.call("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"clientInfo":      map[string]any{"name": "code-mode-bench", "version": "1.0.0"},
		"capabilities":    map[string]any{},
	}); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mcp initialize failed: %w (stderr: %s)", err, c.stderr.String())
	}
	if err := c.notify("notifications/initialized", map[string]any{}); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *MCPClient) notify(method string, params any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, err := json.Marshal(rpcReq{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

func (c *MCPClient) call(method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.nextID.Add(1)
	b, err := json.Marshal(rpcReq{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	if _, err := c.stdin.Write(append(b, '\n')); err != nil {
		return nil, err
	}
	line, err := c.stdout.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("read mcp response for %s: %w (stderr: %s)", method, err, c.stderr.String())
	}
	var resp rpcResp
	if err := json.Unmarshal(bytes.TrimSpace(line), &resp); err != nil {
		return nil, fmt.Errorf("decode mcp response: %w (raw: %s)", err, string(line))
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("mcp rpc error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	return resp.Result, nil
}

// ListTools fetches the raw tool definitions advertised by code-mode-mcp.
func (c *MCPClient) ListTools() ([]map[string]any, error) {
	raw, err := c.call("tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var res struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return res.Tools, nil
}

// CallTool invokes an MCP tool (code_read, code_exec, code_api) with JSON arguments.
func (c *MCPClient) CallTool(name string, args map[string]any) (ToolCallResult, error) {
	raw, err := c.call("tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		return ToolCallResult{}, err
	}
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return ToolCallResult{}, err
	}
	var buf bytes.Buffer
	for i, item := range res.Content {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(item.Text)
	}
	return ToolCallResult{Text: buf.String(), IsError: res.IsError}, nil
}

// Close shuts down the MCP server subprocess.
func (c *MCPClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stdin != nil {
		_ = c.stdin.Close()
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Wait()
	}
	return nil
}
