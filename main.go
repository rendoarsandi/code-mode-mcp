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

const apiReference = `Code Mode MCP — JavaScript Host API (runs in sandboxed Goja JS VM):

Tools:
  code_read  -> STRICTLY READ-ONLY (fs.glob/stat/read/readLines/json/readSmart/symbols/readFn/readFnAt/grep/grepFn/findSymbol/callers,
                git.status/diff/log/show, zip.list/read/grep). Safe to auto-approve; zero write or shell blast radius.
  code_exec  -> Full read/write/shell with cross-file atomic staging (commits to disk only if
                the script completes without error, or before sh.run / explicit fs.commit()).

Globals:
  print(...args) / log(...args)        -> append to capped plain-text stdout (head+tail preserved) & scratch console
  preview(val, maxChars?)                -> bounded preview string (default 200 chars; formats shell outputs cleanly)
  console.log/info/warn/error(...)       -> append to stdout & scratch; console.debug(...) writes ONLY to scratch ring buffer
  console.tail(n?) / buffer() / dropped() / clear() -> inspect/clear scratch ring buffer (500 lines)
  out.{used,limit,remaining,truncated}() -> inspect remaining stdout byte budget in JS
  vars                                   -> object populated from optional top-level vars parameter (pass raw Go/MD/TS text here to avoid JS backtick/${...} escaping)
  files                                  -> (code_exec) optional top-level { path: rawText } map auto-staged atomically before code runs (rejects literal '"' or control chars; use vars + fs.write to avoid '/' in map keys)

fs (workspace-jailed to cwd):
  fs.glob(pattern?, optsOrMaxFiles?)     -> string[] (supports ** and {a,b}; opts: { maxFiles, ignore }; .truncated flag)
  fs.stat(path)                          -> { exists, path, isDir, size, lines? }
  fs.read(path, startLine?, endLine?)    -> string (1-indexed inclusive line slice)
  fs.readLines(path, startLine?, end?)   -> string (1-indexed numbered lines "  12: ...")
  fs.json(path)                          -> parsed JSON value (throws clear parse error with path on invalid JSON)
  fs.readSmart(pathOrArr, opts?)         -> auto-read small files in full (numbered) & auto-outline large files within inline budget (opts: { maxLines?, maxBytes?, headLines?, tailLines?, symbols?, optional? }; optional defaults to true for arrays, false for single strings)
  fs.symbols(path)                       -> [{ name, kind, receiver?, signature?, line, endLine }]
                                            Go AST for .go; .method ... .end method for .smali; JS/TS/Py/Rust declarations
  fs.readFn(path, symbolOrArr, maxLines?)-> { found, file, symbol, receiver?, signature?, startLine, endLine, text, matches?, suggestions? }
                                            Accepts a single symbol string OR an array of symbol names (parsed in one pass).
                                            Supports Go receiver names ("(*Client).Start") and .smali overload signatures ("a(I)V", "<init>").
  fs.readFnAt(path, line, maxLines?)     -> { found, file, symbol, receiver?, signature?, startLine, endLine, text }
                                            Returns innermost enclosing function/method/class around 1-based line
                                            (or ±15 lines fallback context in text with found:false if top-level).
  fs.grep(regex, globOrDir?, opts?)      -> [{ file, line, text }] (parallel; accepts glob/dir string OR { glob, maxHits, ignore }; .truncated)
  fs.grepFn(regex, globOrDir?, opts?)    -> [{ found, file, symbol, receiver?, signature?, startLine, endLine, hitLines, text }]
                                            Parallel grep + deduplicated enclosing functions (default maxFns=8; accepts glob/dir string OR { glob, maxFns, maxLines, ignore })
  fs.findSymbol(name, globOrDir?, opts?) -> [{ file, name, kind, receiver?, signature?, line, endLine, text? }]
                                            Fast cross-file symbol definition lookup (supports Go "(*Type).Method" & .smali; accepts glob/dir string; pass { includeText: true } for bodies)
  fs.callers(symbol, globOrDir?, opts?)  -> [{ file, caller, receiver?, startLine, endLine, hitLines, snippets, text? }]
                                            Whole-word caller lookup across files, skipping definitions & comments, grouped by enclosing function (accepts glob/dir string)
  fs.edit(path, target, replacement, opts?)
                                         -> { ok, changed, occurrences, file, dryRun, diff?, error? }
                                            opts: { optional?, soft?, replaceAll?, wholeWord?, expectCount?, maxReplacements? }
                                            (soft: true returns { ok: false, changed: false, error } with line hint instead of throwing)
  fs.edit(path, [{ target, replacement, ... }], opts?)
                                         -> atomic multi-edit (also accepts old/new and find/replace aliases; supports { soft: true })
  fs.editLines(path, startLine, endLine, replacement, opts?)
                                         -> replace 1-indexed inclusive line range -> { ok, changed, file, dryRun, diff?, error? }
                                            opts: { expectStart?, expectEnd?, soft? }
  fs.write(path, content)                -> { written, dryRun, file, bytes }
  fs.commit()                            -> flush staged atomic edits to disk immediately (auto-called on clean exit & before sh.run)
  fs.revert()                            -> restore all files touched in this script back to their pre-script disk state

git (strictly read-only):
  git.status()                           -> string (git status --short)
  git.diff(statOrOpts?)                  -> string (bool statOnly OR { stat?, staged?, path?, maxLines? })
  git.log(optsOrN?)                      -> string (n OR { n?, stat?, patch?, oneline?, rev?, path?, grep?, author?, since?, maxLines? })
  git.show(rev?, opts?)                  -> string (default rev="HEAD"; opts: { stat?, patch?, path?, maxLines? })

zip (strictly read-only, workspace-jailed — great for APK/JAR/archive inspection):
  zip.list(path, globOrOpts?)            -> [{ name, size, compressedSize, isDir }] (.truncated, .totalEntries)
  zip.read(path, entry, startOrOpts?, end?)
                                         -> string (1-indexed line slice OR { startLine?, endLine?, maxBytes?, encoding?: "utf8"|"base64"|"hex" })
  zip.grep(path, regex, globOrOpts?, opts?)
                                         -> [{ entry, line, text }] (.truncated, .skippedLargeEntries?, .skippedBinaryEntries?)

sh (code_exec only, when allowShell !== false and dryRun !== true; global $ also bound as sh.$):
  sh.$(strings, ...vals) / $('cmd')      -> tagged template or string call; auto single-quotes ${val} ({raw:s} unquoted, arrays joined)
  sh.quote(val)                          -> POSIX single-quote a string or array
  sh.tmpFile(name, content)              -> string (writes file into an auto-cleaned $TMPDIR temp dir; returns absolute path)
  sh.tmpDir()                            -> string (returns the auto-cleaned temp dir path for this invocation)
  sh.run(command, opts?)                 -> { ok, code, stdout, stderr, timedOut, durationMs, output, text(), lines(), json() }
                                            opts: { stdin?, head?, tail?, grep?, print?, detachAfterMs? }
  sh.check(command, optsOrFilterRegex?)  -> { ok, code, timedOut, totalLines, matchCount, matches, tail, durationMs, outputId?, bytes? }
                                            opts: { stdin?, filter?, maxMatches?, tailLines?, contextLines? (default 3), detachAfterMs? }
                                            Failed checks are tracked in the invocation ledger and surfaced even if later lines pass.
                                            Raw output is cached as outputId on failure or >2048B (inspect via code_read({ outputId })).
  sh.parallel(cmds, opts?)               -> run shell commands concurrently (up to 8 workers), returning results in order
  sh.checkAll(cmds, opts?)               -> run checks concurrently -> { ok, total, passedCount, failedCount, results } (each result caches outputId on failure or >2048B)
  sh.spawn(cmd, opts?) / sh.jobs() / sh.wait(jobId, waitMs?) / sh.kill(jobId) -> background shell job management

Sessions & Guardrails:
  - Pass sessionId (optional) to reuse a persistent Goja VM & scratch console across turns (isolated per read-only vs read-write). Pass resetSession: true to clear.
  - Sticky cwd: once cwd is passed (or configured via -cwd / CODE_MODE_CWD), subsequent calls in the same session or server process inherit it automatically when cwd is omitted (code_read sticky cwd is isolated from code_exec). When -cwd or CODE_MODE_CWD is set, all calls are confined to that workspace root.
  - Per-invocation guardrails: max 40 shell calls, 64 MiB file reads, 8 concurrent background jobs.
  - Cross-file edits are ATOMIC by default (atomic: true): if file #2 throws, file #1 is rolled back and disk stays untouched.
  - Truncated outputs preserve head+tail and return an outputId; pass { outputId, outputOffset } to code_read to page through the dropped bytes without re-running the script.
  - Set dryRun: true to preview fs.edit / fs.editLines / fs.write diffs without modifying disk; dryRun: true also disables shell execution ($ and sh.*).
  - diffMode: "auto" (default: compact ±3-line unified diff for small edits within inline budget, auto-falling back to stat), "stat", "compact", "full", or "none".
  - Set allowShell: false for pure read/edit sandboxing with zero shell execution (also automatically disabled when dryRun: true).
  - Timeout defaults to 15000ms for code_read / 90000ms for code_exec (max 300000ms); stdout defaults to 9000 bytes (hard max 9600) in plain text so outputs always stay inline without MCP spillover.`

const serverInstructions = "Sync Goja ES6 only (no async/await, Promise, or import). Always call fs.* (no bare grep/read globals; use fs.glob, not fs.list). Batch discovery/reads into 1-2 code_read calls; print compact file:line: text or filtered functions (stay <=9000B stdout to avoid truncation). Use fs.grep(re, globOrDir?, {ignore:['**/*_test.go'], maxHits?}), fs.readLines(p, s, e), fs.readSmart([p]), fs.readFn(p, symOrArr). Batch related cross-file edits with atomic code_exec (diffMode:'stat'), using unique context or fs.editLines (and split huge prod+test edits so a single mismatch never forces re-emitting a 50KB script). Use native run_command for long-running builds/tests (when using sh.check in code_exec, print every check's .ok/.code). In linked/detached git worktrees, use run_command for git status/diff. cwd is sticky after first call."

func toolsList() []map[string]any {
	return []map[string]any{
		{
			"name":        "code_read",
			"description": "Read-only sync Goja ES6 JS (no async/await/Promise; always use fs.*). Batch discovery/reads in 1-2 scripts and print compact text (f:line: text).",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code": map[string]any{
						"type":        "string",
						"description": "Sync JS (omit with outputId). API: print, log, out.{used,remaining,truncated}, fs.{glob(pat,{ignore?}),stat(p),read(p,s?,e?),readLines(p,s,e),json(p),readSmart(pOrArr),symbols(p),readFn(p,symOrArr),readFnAt(p,line),grep(re,globOrDir?,{ignore?,maxHits?})->[{file,line,text}],grepFn(re,globOrDir?,{ignore?,maxFns?}),findSymbol(name,globOrDir?,{ignore?}),callers(sym,globOrDir?,{ignore?})}, git.{status,diff,log,show}, zip.{list,read,grep}.",
					},
					"cwd":            map[string]any{"type": "string", "description": "Workspace root (sticky after first call)."},
					"sessionId":      map[string]any{"type": "string", "description": "Optional persistent VM ID."},
					"resetSession":   map[string]any{"type": "boolean", "description": "Reset VM for sessionId."},
					"timeoutMs":      map[string]any{"type": "integer", "description": "Timeout ms (default 15000, max 300000)."},
					"maxOutputBytes": map[string]any{"type": "integer", "description": "Stdout limit (default 9000, max 9600)."},
					"outputId":       map[string]any{"type": "string", "description": "Cached outputId for next chunk."},
					"outputOffset":   map[string]any{"type": "integer", "description": "Byte offset for outputId."},
				},
			},
		},
		{
			"name":        "code_exec",
			"description": "Sync Goja ES6 JS (no async/await/Promise; always use fs.*). Batch atomic cross-file edits (fs.edit/editLines/write) in 1 call.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code": map[string]any{
						"type":        "string",
						"description": "Sync JS (optional if files set). Read APIs + vars, files, fs.{edit(p,old,new,opts?)|edit(p,[{target,replacement}],opts?),editLines(p,s,e,rep,opts?),write(p,s),commit(),revert()}, $, sh.{$,quote,tmpFile,tmpDir,run,check,parallel,checkAll,spawn,jobs,wait,kill}. Use unique context or fs.editLines (and split huge prod+test edits) to avoid rollback re-emits; edits auto-commit before sh.*; when calling sh.check, print every check's .ok/.code.",
					},
					"vars":           map[string]any{"type": "object", "description": "Raw string map exposed as vars.* (avoids template escaping)."},
					"files":          map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Rel path -> UTF-8 content map staged before code runs."},
					"cwd":            map[string]any{"type": "string", "description": "Workspace root (sticky after first call)."},
					"sessionId":      map[string]any{"type": "string", "description": "Optional persistent VM ID."},
					"resetSession":   map[string]any{"type": "boolean", "description": "Reset VM for sessionId."},
					"dryRun":         map[string]any{"type": "boolean", "description": "Preview diffs without writing; disables shell."},
					"atomic":         map[string]any{"type": "boolean", "description": "Commit all edits only on success (default true)."},
					"diffMode":       map[string]any{"type": "string", "enum": []string{"auto", "stat", "compact", "full", "none"}, "description": "Diff verbosity (use 'stat' or 'none' for low tokens)."},
					"allowShell":     map[string]any{"type": "boolean", "description": "Allow sh.* (default true)."},
					"timeoutMs":      map[string]any{"type": "integer", "description": "Timeout ms (default 90000, max 300000)."},
					"maxOutputBytes": map[string]any{"type": "integer", "description": "Stdout limit (default 9000, max 9600)."},
				},
			},
		},
		{
			"name":        "code_api",
			"description": "Return concise JS helper reference for code_read and code_exec.",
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

// formatExecResult renders ExecResult as compact plain text without JSON-escaping stdout/diffs.
func formatExecResult(res ExecResult) string {
	var b strings.Builder
	if res.Stdout != "" {
		b.WriteString(strings.TrimRight(res.Stdout, "\n"))
		b.WriteByte('\n')
	}
	if res.Truncated {
		shown := res.ShownBytes
		if shown <= 0 {
			shown = len(res.Stdout)
		}
		dropped := max(res.TotalBytes-shown, 0)
		if res.OutputId != "" && res.NextOffset > 0 {
			fmt.Fprintf(&b, "[truncated: showed %d/%d bytes (%d dropped) | outputId=%s nextOffset=%d — call code_read({ outputId: %q, outputOffset: %d }) to continue; do not assume omitted sections/symbols]\n",
				shown, res.TotalBytes, dropped, res.OutputId, res.NextOffset, res.OutputId, res.NextOffset)
		} else if res.OutputId != "" {
			fmt.Fprintf(&b, "[truncated: showed %d/%d bytes (%d dropped) | outputId=%s — call code_read({ outputId: %q, outputOffset: %d }) to read more, or use fs.readSmart / fs.symbols / fs.readFn / fs.readLines(path, start, end)]\n",
				shown, res.TotalBytes, dropped, res.OutputId, res.OutputId, res.NextOffset)
		} else {
			fmt.Fprintf(&b, "[truncated: showed %d/%d bytes (%d dropped) — narrow output, or use fs.readSmart / fs.symbols / fs.readFn / fs.readLines(path, start, end)]\n",
				shown, res.TotalBytes, dropped)
		}
	}
	if res.Result != nil {
		if res.Truncated {
			b.WriteString("[result omitted: stdout truncated]\n")
		} else {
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
			} else {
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
				} else {
					truncBudget := remain - truncOverhead
					if truncBudget < 32 && len(res.Stdout) > 0 {
						b.WriteString("[result omitted: stdout filled inline budget]\n")
					} else {
						if truncBudget < 16 {
							truncBudget = 16
						}
						origLen := len(rendered)
						rendered = trimUTF8Prefix(rendered, truncBudget)
						b.WriteString("=> ")
						b.WriteString(rendered)
						b.WriteByte('\n')
						fmt.Fprintf(&b, "[result truncated: showed %d/%d bytes — print filtered fields or increase maxOutputBytes]\n", len(rendered), origLen)
					}
				}
			}
		}
	}
	if len(res.Diffs) > 0 {
		b.WriteString("--- diffs ---\n")
		for _, d := range res.Diffs {
			b.WriteString(strings.TrimRight(d, "\n"))
			b.WriteByte('\n')
		}
	}
	if len(res.SyntaxWarnings) > 0 {
		fmt.Fprintf(&b, "[SYNTAX WARNINGS (%d) — fix before running tests:]\n", len(res.SyntaxWarnings))
		for _, sw := range res.SyntaxWarnings {
			b.WriteString("  - ")
			b.WriteString(sw)
			b.WriteByte('\n')
		}
	}
	if len(res.FailedChecks) > 0 {
		fmt.Fprintf(&b, "[FAILED CHECKS (%d) — do NOT ignore:]\n", len(res.FailedChecks))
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
		fmt.Fprintf(&b, "[running jobs: %s]\n", strings.Join(parts, ", "))
	}
	if res.Error != "" {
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
				fmt.Fprintf(&b, "[rolled back before error (no files changed): %s]\n", summary)
			} else {
				fmt.Fprintf(&b, "[completed before error: %s]\n", summary)
			}
		}
		b.WriteString("--- error ---\n")
		b.WriteString(strings.TrimRight(res.Error, "\n"))
		b.WriteByte('\n')
		if strings.Contains(res.Error, "Object has no member 'list'") {
			b.WriteString("[hint: use fs.glob(pattern, { ignore? }) to list files]\n")
		}
	}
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
	return b.String()
}

var (
	serverDefaultCwdMu   sync.RWMutex
	serverDefaultCwd     string
	serverReadDefaultCwd string
	serverConfiguredRoot string
)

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

type rpcJob struct {
	req           rpcRequest
	toolParams    toolCallParams
	hasToolParams bool
	toolParamsErr error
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

func decodeRPCJob(line []byte) (rpcJob, bool, error) {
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

func handleRPC(req rpcRequest) *rpcResponse {
	return handleRPCJob(rpcJob{req: req})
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
			var execReq ExecRequest
			if len(params.Arguments) > 0 {
				if err := json.Unmarshal(params.Arguments, &execReq); err != nil {
					return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "invalid arguments: " + err.Error()}}
				}
			}
			allowFalse := false
			execReq.ReadOnly = true
			execReq.DryRun = false
			execReq.AllowShell = &allowFalse
			execReq.ConfiguredRoot = getConfiguredRoot()
			execReq.FallbackCwd = getServerReadDefaultCwd()
			execRes := runCodeExec(execReq)
			if strings.TrimSpace(execReq.Cwd) != "" && execRes.resolvedCwd != "" {
				setServerReadDefaultCwd(execRes.resolvedCwd)
			}
			isErr := execRes.Error != ""
			return &rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"content": []map[string]any{{"type": "text", "text": formatExecResult(execRes)}},
					"isError": isErr,
				},
			}
		case "code_exec":
			var execReq ExecRequest
			if len(params.Arguments) > 0 {
				if err := json.Unmarshal(params.Arguments, &execReq); err != nil {
					return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "invalid arguments: " + err.Error()}}
				}
			}
			execReq.ConfiguredRoot = getConfiguredRoot()
			execReq.FallbackCwd = getServerDefaultCwd()
			execRes := runCodeExec(execReq)
			if strings.TrimSpace(execReq.Cwd) != "" && execRes.resolvedCwd != "" {
				setServerDefaultCwd(execRes.resolvedCwd)
			}
			isErr := execRes.Error != ""
			return &rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"content": []map[string]any{{"type": "text", "text": formatExecResult(execRes)}},
					"isError": isErr,
				},
			}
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
	if err := serveStdioWithWorkers(os.Stdin, os.Stdout, workers); err != nil {
		fmt.Fprintf(os.Stderr, "code-mode-mcp fatal: %v\n", err)
		os.Exit(1)
	}
}
