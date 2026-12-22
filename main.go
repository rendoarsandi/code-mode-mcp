package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	serverName          = "code-mode-mcp"
	serverVersion       = "0.5.0"
	protocolVer         = "2024-11-05"
	defaultStdioWorkers = 8
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

const apiReference = `Code Mode MCP (Goja ES6; Promise.all & async functions settle synchronously; no top-level await/import/timers)

Tools:
  code_read  -> Read-only (fs read/search, git.*, zip.*, optional GET/HEAD net.fetch).
  code_exec  -> Read/write/shell with atomic cross-file staging (auto-commits on success or before sh.*).

Globals:
  print/log/console.{log,info,warn,error}(...) -> capped plain-text stdout (default 9000B, max 9600B, head+tail)
  console.debug(...) / console.{tail,buffer,dropped,clear}() -> 500-line scratch ring buffer (not printed)
  preview(val, maxChars?) / out.{used,limit,remaining,truncated}()
  session.{id,persistent,evalCount,vars,info}() -> active REPL session & bound global names/types
  vars -> raw string map; files -> {relPath:content} map (code_exec, auto-staged)

fs (jailed to cwd):
  glob(pat?, opts?) -> string[] (.truncated; opts:{maxFiles,ignore})
  stat(p) -> {exists,path,isDir,size,lines?}
  read(p, s?, e?) / readLines(p, s, e) -> string (1-based inclusive; readLines numbered)
  readMany(paths, opts?) -> [{path,exists,size?,lines?,startLine?,endLine?,text?,truncated?,error?}] (parallel; path or {path,startLine?,endLine?,numbered?}; opts:{numbered?,startLine?,endLine?,maxBytesPerFile?,optional?})
  json(p) -> parsed JSON
  readSmart(pOrArr, opts?) -> full numbered small files, outlined large files (opts:{maxLines?,maxBytes?,headLines?,tailLines?,symbols?,optional?})
  symbols(p) -> [{name,kind,receiver?,signature?,line,endLine}] (Go AST, .smali, JS/TS/Py/Rust)
  readFn(p, symOrArr, maxLines?) / readFnAt(p, line, maxLines?) -> enclosing symbol body
  grep(re, globOrDir?, opts?) -> [{file,line,text}] (parallel; .truncated; opts:{glob,maxHits,ignore})
  grepMany(pats, globOrDir?, opts?) -> [{pattern,name?,count,truncated,skippedLargeFiles?,hits}] (single-pass; str/RegExp or {pattern,name?,glob?,ignore?,maxHits?}; .totalHits/.truncated)
  grepFn(re, globOrDir?, opts?) -> deduplicated enclosing functions (default maxFns=8)
  findSymbol(name, globOrDir?, opts?) -> definitions ({includeText?})
  callers(sym, globOrDir?, opts?) -> whole-word callers grouped by function
  edit(p, target, rep, opts?) / edit(p, [{target,replacement,...}], opts?) -> {ok,changed,occurrences,file,dryRun,diff?,error?} (opts:{optional?,soft?,replaceAll?,wholeWord?,expectCount?,maxReplacements?}; aliases old/new, find/replace)
  editLines(p, s, e, rep, opts?) -> 1-based inclusive range replace (opts:{expectStart?,expectEnd?,soft?})
  write(p, content) / commit() / revert()

git (read-only): status() | diff(statOrOpts?) | log(optsOrN?) | show(rev?, opts?)
zip (read-only): list(p, globOrOpts?) | read(p, entry, startOrOpts?, end?) | grep(p, re, globOrOpts?, opts?)
net (opt-in via -allow-fetch + -fetch-allow-hosts): fetch(url, opts?) -> {ok,status,statusText,url,method,headers,body,truncated,bytes,durationMs,json()}
sh (code_exec): $(cmd) | quote(v) | tmpFile(name,src) | tmpDir() | run(cmd,opts?) | check(cmd,optsOrRe?) | parallel(cmds,opts?) | checkAll(cmds,opts?) | spawn/jobs/wait/kill

Flags & Guardrails:
  -cwd / CODE_MODE_CWD | -default-session / CODE_MODE_DEFAULT_SESSION | -audit-log / CODE_MODE_AUDIT_LOG | -allow-fetch / -fetch-allow-hosts
  Sticky cwd; atomic:true default; dryRun disables shell; diffMode: auto|stat|compact|full|none; max 40 shell/64MiB read/8 jobs; timeout 15s read/90s exec (max 300s).`

const serverInstructions = "Goja ES6 (no top-level await/import; always use fs.*). Use fs.grepMany(pats,globOrDir,{ignore:['**/*_test.go']}) for multi-pattern searches. Stay <=9000B per call: use fs.readMany only for <=8KB or JS-side filtering; for >8KB of known files, issue parallel code_read calls in the SAME turn (avoid outputId paging). Batch edits atomically in code_exec (diffMode:'stat'). Use run_command for long builds/tests and worktree git. Keep final answers concise (group matches by pattern/file)."

func toolsList() []map[string]any {
	return []map[string]any{
		{
			"name":        "code_read",
			"description": "Read-only Goja JS (always use fs.*). Use fs.grepMany for multi-pattern search; for >8KB of files, issue parallel code_read calls in one turn (avoid truncation/paging).",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code": map[string]any{
						"type":        "string",
						"description": "JS (omit with outputId). print, log, out.{used,remaining,truncated}, session.{id,persistent,evalCount,vars,info}, fs.{glob,stat,read,readLines,readMany(paths,opts?)->[{path,exists,text,lines,truncated}],json,readSmart,symbols,readFn,readFnAt,grep->[{file,line,text}],grepMany(pats,glob?,opts?)->[{pattern,count,hits:[{file,line,text}]}],grepFn,findSymbol,callers}, git.{status,diff,log,show}, zip.{list,read,grep}.",
					},
					"cwd":            map[string]any{"type": "string", "description": "Workspace root (sticky)."},
					"sessionId":      map[string]any{"type": "string", "description": "Persistent VM ID."},
					"resetSession":   map[string]any{"type": "boolean", "description": "Reset session VM."},
					"timeoutMs":      map[string]any{"type": "integer", "description": "Default 15000, max 300000."},
					"maxOutputBytes": map[string]any{"type": "integer", "description": "Default 9000, max 9600."},
					"outputId":       map[string]any{"type": "string", "description": "Cached output chunk ID."},
					"outputOffset":   map[string]any{"type": "integer", "description": "Byte offset for outputId."},
				},
			},
		},
		{
			"name":        "code_exec",
			"description": "Goja JS with atomic cross-file edits (fs.edit/editLines/write) and shell.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code": map[string]any{
						"type":        "string",
						"description": "JS (optional if files set). Read APIs + vars, files, fs.{edit,editLines,write,commit,revert}, $, sh.{$,quote,tmpFile,tmpDir,run,check,parallel,checkAll,spawn,jobs,wait,kill}. Auto-commits before sh.*; print every sh.check .ok/.code.",
					},
					"vars":           map[string]any{"type": "object", "description": "Raw strings exposed as vars.*."},
					"files":          map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Staged path->content map."},
					"cwd":            map[string]any{"type": "string", "description": "Workspace root (sticky)."},
					"sessionId":      map[string]any{"type": "string", "description": "Persistent VM ID."},
					"resetSession":   map[string]any{"type": "boolean", "description": "Reset session VM."},
					"dryRun":         map[string]any{"type": "boolean", "description": "Preview diffs; disables shell."},
					"atomic":         map[string]any{"type": "boolean", "description": "Rollback on error (default true)."},
					"diffMode":       map[string]any{"type": "string", "enum": []string{"auto", "stat", "compact", "full", "none"}, "description": "Use stat/none for low tokens."},
					"allowShell":     map[string]any{"type": "boolean", "description": "Allow sh.* (default true)."},
					"timeoutMs":      map[string]any{"type": "integer", "description": "Default 90000, max 300000."},
					"maxOutputBytes": map[string]any{"type": "integer", "description": "Default 9000, max 9600."},
				},
			},
		},
		{
			"name":        "code_api",
			"description": "Compact JS helper reference.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
}

func marshalCompactNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprintf("%v", v)
	}
	return strings.TrimRight(buf.String(), "\n")
}

func formatOutputContinuationHint(res ExecResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "code_read({ outputId: %q, outputOffset: %d", res.OutputId, res.NextOffset)
	if res.SessionId != "" && res.SessionId != getServerDefaultSession() {
		fmt.Fprintf(&b, ", sessionId: %q", res.SessionId)
	}
	if res.resolvedCwd != "" {
		defaultReadCwd := strings.TrimSpace(getServerReadDefaultCwd())
		if defaultReadCwd == "" {
			defaultReadCwd = strings.TrimSpace(getConfiguredRoot())
		}
		if defaultReadCwd == "" {
			if wd, err := os.Getwd(); err == nil {
				defaultReadCwd = wd
			}
		}
		if canon, err := resolveCanonicalDir(defaultReadCwd); err != nil || canon != res.resolvedCwd {
			fmt.Fprintf(&b, ", cwd: %q", res.resolvedCwd)
		}
	}
	b.WriteString(" })")
	return b.String()
}

// formatExecResult renders ExecResult as compact plain text without JSON-escaping stdout/diffs.
func formatExecResult(res ExecResult) string {
	var b strings.Builder
	if res.Stdout != "" {
		b.WriteString(strings.TrimRight(res.Stdout, "\n"))
		b.WriteByte('\n')
	}
	writeExecTruncationNotice(&b, res)
	writeExecInlineResult(&b, res)
	writeExecDiagnostics(&b, res)
	writeExecError(&b, res)
	writeExecMeta(&b, res)
	return b.String()
}

func writeExecTruncationNotice(b *strings.Builder, res ExecResult) {
	if !res.Truncated {
		return
	}
	shown := res.ShownBytes
	if shown <= 0 {
		shown = len(res.Stdout)
	}
	dropped := max(res.TotalBytes-shown, 0)
	clampNote := ""
	if res.maxOutClamped {
		clampNote = fmt.Sprintf(" | maxOutputBytes capped at %d", maxOutByteLimit)
	}
	if res.OutputId != "" && res.NextOffset > 0 {
		fmt.Fprintf(b, "[truncated: showed %d/%d bytes (%d dropped)%s | outputId=%s nextOffset=%d — call %s to continue; next time split >8KB full reads into parallel code_read calls in one turn]\n",
			shown, res.TotalBytes, dropped, clampNote, res.OutputId, res.NextOffset, formatOutputContinuationHint(res))
	} else if res.OutputId != "" {
		fmt.Fprintf(b, "[truncated: showed %d/%d bytes (%d dropped) | outputId=%s — call %s to read more, or use fs.readSmart / fs.symbols / fs.readFn / fs.readLines(path, start, end)]\n",
			shown, res.TotalBytes, dropped, res.OutputId, formatOutputContinuationHint(res))
	} else {
		fmt.Fprintf(b, "[truncated: showed %d/%d bytes (%d dropped) — narrow output, or use fs.readSmart / fs.symbols / fs.readFn / fs.readLines(path, start, end)]\n",
			shown, res.TotalBytes, dropped)
	}
}

func writeExecInlineResult(b *strings.Builder, res ExecResult) {
	if res.Result == nil {
		return
	}
	if res.Truncated {
		b.WriteString("[result omitted: stdout truncated]\n")
		return
	}
	maxInline := res.maxOut
	if maxInline <= 0 {
		maxInline = defaultMaxOutByte
	}
	const (
		metaReserve   = 16  // "=> " + "\n" + "[1234ms]"
		truncOverhead = 144 // "=> " + "\n" + "[result truncated: ...]\n" + "[1234ms]"
	)
	remain := maxInline - b.Len()
	if remain <= metaReserve && len(res.Stdout) > 0 {
		b.WriteString("[result omitted: stdout filled inline budget]\n")
		return
	}
	var rendered string
	if s, ok := res.Result.(string); ok {
		rendered = s
	} else {
		rendered = marshalCompactNoEscape(res.Result)
	}
	if len(rendered) <= remain-metaReserve {
		b.WriteString("=> ")
		b.WriteString(rendered)
		b.WriteByte('\n')
		return
	}
	truncBudget := remain - truncOverhead
	if truncBudget < 32 && len(res.Stdout) > 0 {
		b.WriteString("[result omitted: stdout filled inline budget]\n")
		return
	}
	if truncBudget < 16 {
		truncBudget = 16
	}
	origLen := len(rendered)
	rendered = trimUTF8Prefix(rendered, truncBudget)
	b.WriteString("=> ")
	b.WriteString(rendered)
	b.WriteByte('\n')
	fmt.Fprintf(b, "[result truncated: showed %d/%d bytes — print filtered fields or increase maxOutputBytes]\n", len(rendered), origLen)
}

func writeExecDiagnostics(b *strings.Builder, res ExecResult) {
	if len(res.Diffs) > 0 {
		b.WriteString("--- diffs ---\n")
		for _, d := range res.Diffs {
			b.WriteString(strings.TrimRight(d, "\n"))
			b.WriteByte('\n')
		}
	}
	if len(res.SyntaxWarnings) > 0 {
		fmt.Fprintf(b, "[SYNTAX WARNINGS (%d) — fix before running tests:]\n", len(res.SyntaxWarnings))
		for _, sw := range res.SyntaxWarnings {
			b.WriteString("  - ")
			b.WriteString(sw)
			b.WriteByte('\n')
		}
	}
	if len(res.FailedChecks) > 0 {
		fmt.Fprintf(b, "[FAILED CHECKS (%d) — do NOT ignore:]\n", len(res.FailedChecks))
		for _, fc := range res.FailedChecks {
			b.WriteString("  - ")
			b.WriteString(fc)
			b.WriteByte('\n')
		}
	}
	if len(res.RunningJobs) > 0 {
		parts := make([]string, 0, len(res.RunningJobs))
		for _, j := range res.RunningJobs {
			parts = append(parts, fmt.Sprintf("#%d %q (%dms)", j.ID, j.Cmd, j.ElapsedMs))
		}
		fmt.Fprintf(b, "[running jobs: %s]\n", strings.Join(parts, ", "))
	}
}

func writeExecError(b *strings.Builder, res ExecResult) {
	if res.Error == "" {
		return
	}
	if len(res.CompletedBeforeError) > 0 {
		steps := res.CompletedBeforeError
		const maxShown = 8
		var summary string
		if len(steps) > maxShown {
			summary = strings.Join(steps[:maxShown], ", ") + fmt.Sprintf(" (+%d more)", len(steps)-maxShown)
		} else {
			summary = strings.Join(steps, ", ")
		}
		if res.RolledBack {
			fmt.Fprintf(b, "[rolled back before error (no files changed): %s]\n", summary)
		} else {
			fmt.Fprintf(b, "[completed before error: %s]\n", summary)
		}
	}
	b.WriteString("--- error ---\n")
	b.WriteString(strings.TrimRight(res.Error, "\n"))
	b.WriteByte('\n')
	if strings.Contains(res.Error, "Object has no member 'list'") {
		b.WriteString("[hint: use fs.glob(pattern, { ignore? }) to list files]\n")
	}
}

func writeExecMeta(b *strings.Builder, res ExecResult) {
	meta := []string{fmt.Sprintf("%dms", res.DurationMs)}
	if res.SessionId != "" {
		meta = append(meta, "session="+res.SessionId)
	}
	if res.DryRun {
		meta = append(meta, "dryRun=true")
	}
	if res.RolledBack {
		meta = append(meta, "rolledBack=true")
	}
	if len(res.EditedFiles) > 0 {
		meta = append(meta, "edited="+strings.Join(res.EditedFiles, ","))
	}
	b.WriteByte('[')
	b.WriteString(strings.Join(meta, " | "))
	b.WriteByte(']')
}

var (
	serverDefaultCwdMu   sync.RWMutex
	serverDefaultCwd     string
	serverReadDefaultCwd string
	serverConfiguredRoot string
	serverDefaultSession string
)

func getServerDefaultSession() string {
	serverDefaultCwdMu.RLock()
	defer serverDefaultCwdMu.RUnlock()
	return serverDefaultSession
}

func setServerDefaultSession(id string) {
	serverDefaultCwdMu.Lock()
	serverDefaultSession = strings.TrimSpace(id)
	serverDefaultCwdMu.Unlock()
}

func resolveEffectiveSessionID(raw string) string {
	if s := strings.TrimSpace(raw); s != "" {
		return s
	}
	return getServerDefaultSession()
}

func getServerDefaultCwd() string {
	serverDefaultCwdMu.RLock()
	defer serverDefaultCwdMu.RUnlock()
	return serverDefaultCwd
}

func setServerDefaultCwd(dir string) {
	serverDefaultCwdMu.Lock()
	serverDefaultCwd = dir
	if dir == "" {
		serverReadDefaultCwd = ""
	}
	serverDefaultCwdMu.Unlock()
}

func getServerReadDefaultCwd() string {
	serverDefaultCwdMu.RLock()
	defer serverDefaultCwdMu.RUnlock()
	if serverReadDefaultCwd != "" {
		return serverReadDefaultCwd
	}
	return serverDefaultCwd
}

func setServerReadDefaultCwd(dir string) {
	serverDefaultCwdMu.Lock()
	serverReadDefaultCwd = dir
	serverDefaultCwdMu.Unlock()
}

func getConfiguredRoot() string {
	serverDefaultCwdMu.RLock()
	defer serverDefaultCwdMu.RUnlock()
	return serverConfiguredRoot
}

func setConfiguredRoot(dir string) {
	serverDefaultCwdMu.Lock()
	serverConfiguredRoot = dir
	serverDefaultCwdMu.Unlock()
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type typedToolCallParams struct {
	Name      string      `json:"name"`
	Arguments ExecRequest `json:"arguments"`
}

type rpcJob struct {
	req           rpcRequest
	toolParams    toolCallParams
	hasToolParams bool
	toolParamsErr error
	execReq       ExecRequest
	hasExecReq    bool
}

// rawSlice borrows the underlying byte slice from json.Unmarshal without copying.
// Callers must ensure it does not outlive the input buffer.
type rawSlice []byte

func (r *rawSlice) UnmarshalJSON(data []byte) error {
	if r == nil {
		return errors.New("rawSlice: UnmarshalJSON on nil pointer")
	}
	*r = data
	return nil
}

type wireRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  rawSlice        `json:"params,omitempty"`
}

type typedWireRPCRequest struct {
	JSONRPC string               `json:"jsonrpc"`
	ID      json.RawMessage      `json:"id,omitempty"`
	Method  string               `json:"method"`
	Params  *typedToolCallParams `json:"params,omitempty"`
}

func decodeRPCJob(line []byte) (rpcJob, bool, error) {
	var wire typedWireRPCRequest
	if err := json.Unmarshal(line, &wire); err != nil {
		var syntaxErr *json.SyntaxError
		if errors.As(err, &syntaxErr) {
			return rpcJob{}, false, err
		}
		return decodeRPCJobFallback(line)
	}
	job := rpcJob{
		req: rpcRequest{
			JSONRPC: wire.JSONRPC,
			ID:      wire.ID,
			Method:  wire.Method,
		},
	}
	if wire.Method == "tools/call" {
		if wire.Params == nil {
			return decodeRPCJobFallback(line)
		}
		job.toolParams.Name = wire.Params.Name
		job.hasToolParams = true
		if wire.Params.Name == "code_read" || wire.Params.Name == "code_exec" {
			job.execReq = wire.Params.Arguments
			job.hasExecReq = true
			return job, true, nil
		}
		return job, false, nil
	}
	if wire.Params != nil {
		return decodeRPCJobFallback(line)
	}
	return job, false, nil
}

func decodeRPCJobFallback(line []byte) (rpcJob, bool, error) {
	var wire wireRPCRequest
	if err := json.Unmarshal(line, &wire); err != nil {
		return rpcJob{}, false, err
	}
	job := rpcJob{
		req: rpcRequest{
			JSONRPC: wire.JSONRPC,
			ID:      wire.ID,
			Method:  wire.Method,
		},
	}
	if wire.Method == "tools/call" {
		if err := json.Unmarshal(wire.Params, &job.toolParams); err != nil {
			job.toolParamsErr = err
			return job, false, nil
		}
		job.hasToolParams = true
		dispatch := job.toolParams.Name == "code_read" || job.toolParams.Name == "code_exec"
		return job, dispatch, nil
	}
	if len(wire.Params) > 0 {
		job.req.Params = bytes.Clone(wire.Params)
	}
	return job, false, nil
}

func handleRPCJob(job rpcJob) *rpcResponse {
	req := job.req
	switch req.Method {
	case "initialize":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protocolVer,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    serverName,
					"version": serverVersion,
				},
				"instructions": serverInstructions,
			},
		}
	case "notifications/initialized":
		return nil
	case "ping":
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": toolsList()},
		}
	case "tools/call":
		if job.toolParamsErr != nil {
			return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "invalid params: " + job.toolParamsErr.Error()}}
		}
		params := job.toolParams
		if !job.hasToolParams {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "invalid params: " + err.Error()}}
			}
		}
		switch params.Name {
		case "code_api":
			return &rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"content": []map[string]any{{"type": "text", "text": apiReference}},
				},
			}
		case "code_read":
			if job.hasExecReq {
				return handleDecodedCodeToolCall(req.ID, job.execReq, true)
			}
			return handleCodeToolCall(req.ID, params.Arguments, true)
		case "code_exec":
			if job.hasExecReq {
				return handleDecodedCodeToolCall(req.ID, job.execReq, false)
			}
			return handleCodeToolCall(req.ID, params.Arguments, false)
		default:
			return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "unknown tool: " + params.Name}}
		}
	default:
		if len(req.ID) == 0 || string(req.ID) == "null" {
			return nil // ignore unknown notifications
		}
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "method not found: " + req.Method}}
	}
}

func handleCodeToolCall(reqID json.RawMessage, rawArgs json.RawMessage, readOnly bool) *rpcResponse {
	var execReq ExecRequest
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &execReq); err != nil {
			return &rpcResponse{JSONRPC: "2.0", ID: reqID, Error: &rpcError{Code: -32602, Message: "invalid arguments: " + err.Error()}}
		}
	}
	return handleDecodedCodeToolCall(reqID, execReq, readOnly)
}

func handleDecodedCodeToolCall(reqID json.RawMessage, execReq ExecRequest, readOnly bool) *rpcResponse {
	execReq.ConfiguredRoot = getConfiguredRoot()
	if readOnly {
		allowFalse := false
		execReq.ReadOnly = true
		execReq.DryRun = false
		execReq.AllowShell = &allowFalse
		execReq.FallbackCwd = getServerReadDefaultCwd()
	} else {
		execReq.FallbackCwd = getServerDefaultCwd()
	}
	execRes := runCodeExec(execReq)
	if strings.TrimSpace(execReq.Cwd) != "" && execRes.resolvedCwd != "" {
		if readOnly {
			setServerReadDefaultCwd(execRes.resolvedCwd)
		} else {
			setServerDefaultCwd(execRes.resolvedCwd)
		}
	}
	isErr := execRes.Error != ""
	return &rpcResponse{
		JSONRPC: "2.0",
		ID:      reqID,
		Result: map[string]any{
			"content": []map[string]any{{"type": "text", "text": formatExecResult(execRes)}},
			"isError": isErr,
		},
	}
}

type syncResponseWriter struct {
	mu      sync.Mutex
	w       io.Writer
	errPtr  atomic.Pointer[error]
	onError func()
}

func newSyncResponseWriter(w io.Writer) *syncResponseWriter {
	return &syncResponseWriter{w: w}
}

func (sw *syncResponseWriter) Write(v any) error {
	if err := sw.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return sw.recordError(err)
	}
	data = append(data, '\n')

	sw.mu.Lock()
	if existing := sw.Err(); existing != nil {
		sw.mu.Unlock()
		return existing
	}
	_, writeErr := sw.w.Write(data)
	if writeErr == nil {
		sw.mu.Unlock()
		return nil
	}
	recorded, first := sw.recordErrorLocked(writeErr)
	onError := sw.onError
	sw.mu.Unlock()
	if first && onError != nil {
		onError()
	}
	return recorded
}

func (sw *syncResponseWriter) recordError(err error) error {
	sw.mu.Lock()
	recorded, first := sw.recordErrorLocked(err)
	onError := sw.onError
	sw.mu.Unlock()
	if first && onError != nil {
		onError()
	}
	return recorded
}

func (sw *syncResponseWriter) recordErrorLocked(err error) (error, bool) {
	if existing := sw.Err(); existing != nil {
		return existing, false
	}
	e := err
	sw.errPtr.Store(&e)
	return err, true
}

func (sw *syncResponseWriter) Err() error {
	if p := sw.errPtr.Load(); p != nil {
		return *p
	}
	return nil
}

type rpcJobQueue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	buf     []rpcJob
	head    int
	count   int
	closed  bool
	aborted bool
}

func stdioQueueCapacity(workers int) int {
	if workers < 1 {
		workers = defaultStdioWorkers
	}
	return max(64, workers*8)
}

func newRPCJobQueue(capacity int) *rpcJobQueue {
	if capacity < 1 {
		capacity = 64
	}
	q := &rpcJobQueue{
		buf: make([]rpcJob, capacity),
	}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *rpcJobQueue) TryPush(job rpcJob) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.aborted || q.count == len(q.buf) {
		return false
	}
	tail := (q.head + q.count) % len(q.buf)
	q.buf[tail] = job
	q.count++
	q.cond.Signal()
	return true
}

func (q *rpcJobQueue) Pop() (rpcJob, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.count == 0 && !q.closed && !q.aborted {
		q.cond.Wait()
	}
	if q.aborted || q.count == 0 {
		return rpcJob{}, false
	}
	job := q.buf[q.head]
	q.buf[q.head] = rpcJob{}
	q.head = (q.head + 1) % len(q.buf)
	q.count--
	return job, true
}

func (q *rpcJobQueue) Close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *rpcJobQueue) Abort() {
	q.mu.Lock()
	if !q.aborted {
		q.aborted = true
		clear(q.buf)
		q.head = 0
		q.count = 0
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

func resolveStdioWorkers(flagVal int, flagSet bool, envVal string) (int, error) {
	if flagSet {
		if flagVal < 1 {
			return 0, fmt.Errorf("invalid -workers: must be >= 1, got %d", flagVal)
		}
		return flagVal, nil
	}
	envTrim := strings.TrimSpace(envVal)
	if envTrim != "" {
		n, err := strconv.Atoi(envTrim)
		if err != nil || n < 1 {
			return 0, fmt.Errorf("invalid CODE_MODE_WORKERS: must be an integer >= 1, got %q", envTrim)
		}
		return n, nil
	}
	return defaultStdioWorkers, nil
}

func serveStdio(r io.Reader, w io.Writer) error {
	return serveStdioWithWorkers(r, w, defaultStdioWorkers)
}

func serveStdioWithWorkers(r io.Reader, w io.Writer, workers int) error {
	if workers < 1 {
		workers = defaultStdioWorkers
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	queue := newRPCJobQueue(stdioQueueCapacity(workers))
	sw := newSyncResponseWriter(w)
	sw.onError = queue.Abort

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				job, ok := queue.Pop()
				if !ok {
					return
				}
				if sw.Err() != nil {
					queue.Abort()
					return
				}
				if resp := handleRPCJob(job); resp != nil {
					if err := sw.Write(resp); err != nil {
						return
					}
				}
			}
		}()
	}

	for sw.Err() == nil && scanner.Scan() {
		if sw.Err() != nil {
			break
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		job, dispatch, err := decodeRPCJob(line)
		if err != nil {
			if writeErr := sw.Write(&rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			}); writeErr != nil {
				break
			}
			continue
		}
		if dispatch {
			if !queue.TryPush(job) {
				if sw.Err() != nil {
					break
				}
				if writeErr := sw.Write(&rpcResponse{
					JSONRPC: "2.0",
					ID:      job.req.ID,
					Error:   &rpcError{Code: -32000, Message: "server busy: worker queue full"},
				}); writeErr != nil {
					break
				}
			}
			continue
		}
		if resp := handleRPCJob(job); resp != nil {
			if err := sw.Write(resp); err != nil {
				break
			}
		}
	}

	if sw.Err() != nil {
		queue.Abort()
	} else {
		queue.Close()
	}
	wg.Wait()
	if err := sw.Err(); err != nil {
		return err
	}
	return scanner.Err()
}

func main() {
	cwdFlag := flag.String("cwd", "", "workspace root directory (enforces containment when set)")
	workersFlag := flag.Int("workers", defaultStdioWorkers, "maximum concurrent stdio tool workers (env CODE_MODE_WORKERS)")
	defaultSessionFlag := flag.String("default-session", "", "default persistent sessionId when omitted (env CODE_MODE_DEFAULT_SESSION)")
	auditLogFlag := flag.String("audit-log", "", "optional JSONL audit log file path (env CODE_MODE_AUDIT_LOG)")
	allowFetchFlag := flag.Bool("allow-fetch", false, "enable opt-in SSRF-hardened net.fetch (env CODE_MODE_ALLOW_FETCH=1)")
	fetchHostsFlag := flag.String("fetch-allow-hosts", "", "comma-separated allowlist for net.fetch (env CODE_MODE_FETCH_ALLOW_HOSTS)")
	flag.Parse()

	workersFlagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "workers" {
			workersFlagSet = true
		}
	})
	workers, err := resolveStdioWorkers(*workersFlag, workersFlagSet, os.Getenv("CODE_MODE_WORKERS"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "code-mode-mcp %v\n", err)
		os.Exit(1)
	}

	configuredCwd := strings.TrimSpace(*cwdFlag)
	cwdSource := "-cwd"
	if configuredCwd == "" {
		configuredCwd = strings.TrimSpace(os.Getenv("CODE_MODE_CWD"))
		cwdSource = "CODE_MODE_CWD"
	}
	if configuredCwd != "" {
		resolved, err := resolveCanonicalDir(configuredCwd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "code-mode-mcp invalid %s: %v\n", cwdSource, err)
			os.Exit(1)
		}
		setConfiguredRoot(resolved)
		setServerDefaultCwd(resolved)
	}
	defaultSession := strings.TrimSpace(*defaultSessionFlag)
	if defaultSession == "" {
		defaultSession = strings.TrimSpace(os.Getenv("CODE_MODE_DEFAULT_SESSION"))
	}
	if defaultSession != "" {
		setServerDefaultSession(defaultSession)
	}

	auditPath := strings.TrimSpace(*auditLogFlag)
	if auditPath == "" {
		auditPath = strings.TrimSpace(os.Getenv("CODE_MODE_AUDIT_LOG"))
	}
	if auditPath != "" {
		l, err := openAuditLogger(auditPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "code-mode-mcp %v\n", err)
			os.Exit(1)
		}
		setGlobalAuditLogger(l)
		defer closeGlobalAuditLogger()
	}

	allowFetch := *allowFetchFlag
	if !allowFetch {
		envFetch := strings.ToLower(strings.TrimSpace(os.Getenv("CODE_MODE_ALLOW_FETCH")))
		allowFetch = envFetch == "1" || envFetch == "true" || envFetch == "yes"
	}
	if allowFetch {
		rawHosts := strings.TrimSpace(*fetchHostsFlag)
		if rawHosts == "" {
			rawHosts = strings.TrimSpace(os.Getenv("CODE_MODE_FETCH_ALLOW_HOSTS"))
		}
		setGlobalNetPolicy(&netPolicy{
			Enabled:    true,
			AllowHosts: parseFetchAllowHosts(rawHosts),
		})
		defer closeGlobalNetPolicy()
	}

	defer globalSessionPool.closeAll()
	if err := serveStdioWithWorkers(os.Stdin, os.Stdout, workers); err != nil {
		fmt.Fprintf(os.Stderr, "code-mode-mcp fatal: %v\n", err)
		os.Exit(1)
	}
}
