package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

const (
	serverName    = "code-mode-mcp"
	serverVersion = "0.5.0"
	protocolVer   = "2024-11-05"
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
  print/log/console.{log,info,warn,error}(...) -> capped plain-text stdout (default 9600B, max 10000B, head+tail)
  console.debug(...) / console.{tail,buffer,dropped,clear}() -> 500-line scratch ring buffer (not printed)
  preview(val, maxChars?) / out.{used,limit,remaining,truncated}()
  session.{id,persistent,evalCount,vars,info}() -> active REPL session & bound global names/types
  vars -> raw string map; files -> {relPath:content} map (code_exec, auto-staged)

fs (jailed to cwd):
  glob(pat?, opts?) -> string[] (.truncated; opts:{maxFiles,ignore})
  stat(p) -> {exists,path,isDir,size,lines?}
  read(p, s?, e?) / readLines(p, s?, e?) -> string (1-based inclusive; readLines numbered, whole file if s/e omitted)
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
  edit(p, target, rep, opts?) / edit(p, {target,replacement} | [{target,replacement,...}], opts?) -> {ok,changed,occurrences,file,dryRun,diff?,error?} (opts:{optional?,soft?,replaceAll?,wholeWord?,expectCount?,maxReplacements?}; aliases old/new, find/replace)
  editLines(p, s, e, rep, opts?) -> 1-based inclusive range replace (opts:{expectStart?,expectEnd?,soft?})
  write(p, content) / commit() / revert()

git (read-only): status() | diff(statOrOpts?) | log(optsOrN?) | show(rev?, opts?)
zip (read-only): list(p, globOrOpts?) | read(p, entry, startOrOpts?, end?) | grep(p, re, globOrOpts?, opts?)
net (opt-in via -allow-fetch + -fetch-allow-hosts): fetch(url, opts?) -> {ok,status,statusText,url,method,headers,body,truncated,bytes,durationMs,json()}
sh (code_exec): $(cmd) | quote(v) | tmpFile(name,src) | tmpDir() | run(cmd,opts?) | check(cmd,optsOrRe?) | parallel(cmds,opts?) | checkAll(cmds,opts?) | spawn/jobs/wait/kill

Flags & Guardrails:
  -cwd / CODE_MODE_CWD | -workers / CODE_MODE_WORKERS | -default-session / CODE_MODE_DEFAULT_SESSION | -audit-log / CODE_MODE_AUDIT_LOG | -allow-fetch / CODE_MODE_ALLOW_FETCH | -fetch-allow-hosts / CODE_MODE_FETCH_ALLOW_HOSTS
  Sticky cwd; atomic:true default; dryRun disables shell; diffMode: auto|stat|compact|full|none; max 40 shell/64MiB read/8 jobs; timeout 15s read/90s exec (max 300s).`

const serverInstructions = "Goja ES6 (no top-level await/import; always use fs.*). Use fs.grepMany(pats,globOrDir,{ignore:['**/*_test.go']}) for multi-pattern searches. Stay <=9600B per call: return objects directly (no JSON.stringify null,2), use fs.readLines(p) instead of manual numbering, use fs.readMany only for <=8KB or JS-side filtering; for >9KB of known files, issue parallel code_read calls in the SAME turn (avoid outputId paging). Batch edits atomically in code_exec (diffMode:'stat'). Use run_command for long builds/tests and worktree git. Keep final answers concise (group matches by pattern/file)."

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
						"description": "JS (omit with outputId). Return objects directly (avoid JSON.stringify null,2). print, log, preview, console.{log,info,warn,error,debug,tail,buffer,dropped,clear}, out.{limit,used,remaining,truncated}, session.{id,persistent,evalCount,vars,info}, fs.{glob,stat,read,readLines(p,s?,e?),readMany(paths,opts?)->[{path,exists,text,lines,truncated}],json,readSmart,symbols,readFn,readFnAt,grep->[{file,line,text}],grepMany(pats,glob?,opts?)->[{pattern,count,hits:[{file,line,text}]}],grepFn,findSymbol,callers}, git.{status,diff,log,show}, zip.{list,read,grep}, net.fetch (opt-in).",
					},
					"cwd":            map[string]any{"type": "string", "description": "Workspace root (sticky)."},
					"sessionId":      map[string]any{"type": "string", "description": "Persistent VM ID."},
					"resetSession":   map[string]any{"type": "boolean", "description": "Reset session VM."},
					"timeoutMs":      map[string]any{"type": "integer", "description": "Default 15000, max 300000."},
					"maxOutputBytes": map[string]any{"type": "integer", "description": "Default 9600, max 10000."},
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
						"description": "JS (optional if files set). Read APIs + vars, files, fs.{edit,editLines,write,commit,revert}, $, sh.{$,quote,tmpFile,tmpDir,run(cmd,opts?),check(cmd,optsOrRe?),parallel,checkAll,spawn,jobs,wait,kill}. Auto-commits before sh.*; print every sh.check .ok/.code.",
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
					"maxOutputBytes": map[string]any{"type": "integer", "description": "Default 9600, max 10000."},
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
