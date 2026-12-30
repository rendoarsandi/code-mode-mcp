package main

import (
	"bytes"
	"encoding/json"
	"errors"

	"code-mode-mcp/internal/mcpschema"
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
  vars -> JSON value map; files -> [{path,content}] (new/raw files); edits -> [{path,target,replacement,...} | {path,startLine,endLine,replacement,...}] (declarative atomic edits, no JS escaping)

fs (jailed to cwd):
  glob(patOrDir?, opts?) -> string[] (.truncated; opts:{maxFiles/max/limit,maxDepth/depth,ignore}) | list(dir?, opts?) -> immediate entries (.truncated; trailing / on dirs; opts:{recursive?,maxFiles/max/limit?,maxDepth/depth?,ignore?})
  exists(p) -> boolean | stat(p) -> {exists,path,isDir,size,lines?}
  read(p, sOrOpts?, e?) / readLines(p, sOrOpts?, e?) -> string (1-based inclusive; sOrOpts: startLine or {startLine/start, endLine/end}; readLines numbered, whole file if range omitted)
  readMany(paths, opts?) -> [{path,exists,size?,lines?,startLine?,endLine?,text?,truncated?,error?}] (parallel; path or {path,startLine?,endLine?,numbered?}; opts:{numbered?,startLine?,endLine?,maxBytesPerFile?,optional?})
  json(p) -> parsed JSON
  readSmart(pOrArr, opts?) -> full numbered small files, outlined large files (opts:{maxLines?,maxBytes?,headLines?,tailLines?,symbols?,optional?})
  symbols(p) -> [{name,kind,receiver?,signature?,line,endLine}] (Go AST, .smali, JS/TS/Py/Rust)
  readFn(p, symOrArr, maxLines?) / readFnAt(p, line, maxLines?) -> enclosing symbol body
  grep(re, globOrDir?, opts?) -> [{file,line,text}] (parallel; .truncated; opts:{glob,maxHits,ignore,ignoreCase?,flags?})
  grepMany(pats, globOrDir?, opts?) -> [{pattern,name?,count,truncated,skippedLargeFiles?,hits}] (single-pass; default maxHits=200; str/RegExp or {pattern,name?,glob?,ignore?,ignoreCase?,flags?,maxHits?}; opts:{glob?,pattern?,maxHitsPerPattern?,maxHits?,max?,ignore?,ignoreCase?,flags?}; .totalHits/.truncated)
  grepFn(re, globOrDir?, opts?) -> deduplicated enclosing functions (default maxFns=8; opts:{glob,maxFns,maxLines,ignore,ignoreCase?,flags?})
  findSymbol(name, globOrDir?, opts?) -> definitions (default maxResults=20, cap 100; opts:{glob?,pattern?,maxResults?,max?,maxLines?,includeText?,ignore?})
  callers(sym, globOrDir?, opts?) -> whole-word callers grouped by function (default maxCallers=60, cap 100; opts:{glob?,pattern?,maxCallers?,max?,maxLines?,includeText?,ignore?})
  edit(p, target, rep, opts?) / edit(p, {target,replacement} | [{target,replacement,...}], opts?) -> {ok,changed,occurrences,editsApplied?,file,dryRun,diff?,error?} (opts:{optional?,soft?,replaceAll?,all?,wholeWord?,expectCount?,maxReplacements?}; aliases old/new, find/replace)
  replaceAll(pathOrPaths, target, rep, opts?) -> single path: same as edit (replaceAll:true); path array: defaults {replaceAll:true,optional:true} -> {ok,changed,dryRun,filesScanned,filesChanged,totalOccurrences,files,errors?} (combine w/ wholeWord:true for renames)
  editLines(p, s, e, rep, opts?) -> {ok,changed,file,dryRun,startLine?,endLine?,diff?,error?} (1-based inclusive range replace; opts:{expectStart?,expectEnd?,soft?,optional?})
  write(p, content) / append(p, content) / commit() / revert()

git (read-only): status() | diff(statOrOpts?) ({stat,staged/cached,rev/ref,maxLines,path/paths}) | log(optsOrN?) ({n/maxCount/limit/count/max,stat,patch,oneline,rev/ref,grep,author,since,maxLines,path/paths}) | show(rev?, opts?) ({rev/ref,stat,patch,maxLines,path/paths}; defaults --stat unless path/paths, patch:true, or rev:file)
zip (read-only): list(p, globOrOpts?) (opts:{glob?,pattern?,maxEntries?,max?,ignore?}) | read(p, entry, startOrOpts?, end?) (opts:{startLine?,start?,endLine?,end?,maxBytes?,encoding?}) | grep(p, re, globOrOpts?, opts?) (opts:{glob,maxHits,ignore,ignoreCase?,flags?,includeBinary?})
net (opt-in via -allow-fetch + -fetch-allow-hosts): fetch(url, opts?) -> {ok,status,statusText,url,method,headers,body,truncated,bytes,durationMs,json()} (opts:{method?,headers?,body?,timeoutMs?,timeout?,maxBytes?,encoding?}; read-only allows GET/HEAD)
sh (code_exec): $(cmd) | quote(v) | tmpFile(name,src) | tmpDir() | run(cmd,opts?) (opts:{stdin?,head?,tail?,grep?,print?,detachAfterMs?,timeoutMs?,timeout?}; $/run/parallel/wait expose lazy non-enumerable .output/.out; detached -> {detached,running,ok,jobId,code,stdout,stderr,timedOut,durationMs,elapsedMs}) | check(cmd,optsOrRe?) (opts:{stdin?,filter?,maxMatches?,tailLines?,contextLines?,detachAfterMs?,timeoutMs?,timeout?}) | parallel(cmds,opts?) (opts:{stdin?,head?,tail?,grep?,print?,timeoutMs?,timeout?}) | checkAll(cmds,opts?) (opts:{stdin?,filter?,maxMatches?,tailLines?,contextLines?,timeoutMs?,timeout?}; check/checkAll expose non-enumerable .stdout/.stderr and lazy .output/.out) | spawn/jobs/wait/kill

Flags & Guardrails:
  -cwd / CODE_MODE_CWD | -workers / CODE_MODE_WORKERS (default 8) | -default-session / CODE_MODE_DEFAULT_SESSION | -audit-log / CODE_MODE_AUDIT_LOG | -allow-fetch / CODE_MODE_ALLOW_FETCH | -fetch-allow-hosts / CODE_MODE_FETCH_ALLOW_HOSTS
  Explicit cwd required unless -cwd or sessionId (sticky per sessionId across code_read/code_exec); atomic:true default; dryRun disables shell; diffMode: auto|stat|compact|full|none (default stat, dryRun: compact); strict opts validation (unknown option keys throw TypeError listing valid keys); max 40 shell / 40 net / 64MiB read / 64MiB stat scan / 8 jobs; timeout 15s read/90s exec (max 300s).`

const serverInstructions = "Goja ES6 (no await/import; use fs.*). Search: fs.grepMany. Stay <=9600B/call: return objects (no JSON.stringify null,2), fs.symbols/readFn/readLines/readSmart for >8KB files, fs.readMany <=8KB, parallel code_read for multiple <=8KB files. code_exec (diffMode:'stat'): prefer flat code with fs.edit/editLines/append/replaceAll + sh.run/sh.check; use files:[{path,content}] or vars+fs.write for Go/backtick/multiline files (or short edits:[]). Default to run_command for builds/linters/full tests/dev servers/worktree git. Keep answers concise."

func toolsList() []map[string]any {
	return []map[string]any{
		mcpschema.CodeReadTool(),
		mcpschema.CodeExecTool(),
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
	execReq.ReadOnly = readOnly
	execReq.RequireCwd = true
	if readOnly {
		allowFalse := false
		execReq.DryRun = false
		execReq.AllowShell = &allowFalse
	}
	execRes := runCodeExec(execReq)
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
