# code-mode-mcp

A lightweight, pure-Go **Code Mode MCP Server** (stdio JSON-RPC 2.0) powered by an embedded JavaScript VM ([Goja](https://github.com/dop251/goja)).

Instead of making dozens of sequential tool calls (`read_file`, `grep`, `edit_file`), an AI agent sends a single JS script to `code_read` / `code_exec`, processes files and filters noise locally, and receives only the distilled output + unified diffs.

## Tools Exposed
- `code_read` — **Strictly read-only** JS sandbox (`fs.glob`, `fs.list`, `fs.exists`, `fs.stat`, `fs.read`, `fs.readLines`, `fs.readMany`, `fs.json`, `fs.readSmart`, `fs.symbols`, `fs.readFn`, `fs.readFnAt`, `fs.grep`, `fs.grepMany`, `fs.grepFn`, `fs.findSymbol`, `fs.callers`, `preview`, `console.*`, `out.*`, `session.*`, `vars`, `git.status`, `git.diff`, `git.log`, `git.show`, `zip.list`, `zip.read`, `zip.grep`, and opt-in GET/HEAD `net.fetch`) with zero write or shell access—safe to auto-approve independently. Also accepts `{ outputId, outputOffset }` to paginate through cached truncated outputs in ~1 ms without re-running scripts, and optional `{ sessionId, resetSession }` for persistent multi-turn VM state (isolated from `code_exec`).
- `code_exec` — Execute JS inside a workspace-jailed Goja VM with **cross-file atomic staging** (rolls back all staged writes automatically if any edit throws, and reports `[completed before error: ...]` partial progress when earlier steps already ran under `atomic: false` or `sh.run` auto-commit; default timeout `90000ms`), optional persistent `sessionId`, and execution guardrails (40 shell / 40 net / 64 MiB reads / 64 MiB stat scan / 8 concurrent jobs; concurrency configurable via `-workers` / `CODE_MODE_WORKERS`, default `8`), plus:
  - `print(...)` / `log(...)` / `console.{log,info,warn,error}(...)` (plain-text output, UTF-8/newline-safe cap, default 9,600 bytes, hard max 10,000 bytes to stay under host inline spillover; preserves **head + tail** on truncation, auto-compacts overflowing pretty-printed JSON losslessly, and returns a cached `outputId` cursor)
  - `console.debug(...)` + `console.{tail,buffer,dropped,clear}()` (500-line scratch ring buffer that never bloats stdout) and `preview(val, maxChars?)`
  - `out.limit()` / `out.used()` / `out.remaining()` / `out.truncated()` (budget-aware scripting)
  - `session.id()` / `session.persistent()` / `session.evalCount()` / `session.vars()` / `session.info()` (inspect active REPL session & user-defined global names/types without dumping values; configurable default via `-default-session` / `CODE_MODE_DEFAULT_SESSION`)
  - `net.fetch(url, opts?)` (opt-in only via `-allow-fetch` / `CODE_MODE_ALLOW_FETCH=1` + explicit `-fetch-allow-hosts` / `CODE_MODE_FETCH_ALLOW_HOSTS`; SSRF-hardened dial-time IP guard, redirect re-validation, `Proxy: nil`, GET/HEAD only in `code_read` / `dryRun`)
  - Optional JSONL audit log via `-audit-log` / `CODE_MODE_AUDIT_LOG` (`0600`, records tool, `cwd`, script hash/source, edited files, shell commands, `net.fetch` events, duration, and errors)
  - `fs.glob(patternOrDir?, optsOrMaxFiles?)` (supports `**`, `{a,b}`, dir paths like `"."`/`"pkg"`, `{ maxFiles/max/limit, maxDepth/depth, ignore }`, and `.truncated` flag)
  - `fs.list(dir?, optsOrMaxFiles?)` (shallow immediate entries with trailing `/` on subdirs, `{ recursive?, maxFiles/max/limit?, maxDepth/depth?, ignore? }`, and `.truncated` flag)
  - `fs.exists(path)` / `fs.stat(path)`
  - `fs.read(path, startLine?, endLine?)` / `fs.readLines(path, startLine?, endLine?)` (whole file numbered when `startLine`/`endLine` are omitted) / `fs.readMany(paths, opts?)` (parallel wave-backed batch reads returning structured per-file objects; accepts strings or `{ path, startLine?, endLine?, numbered? }`) / `fs.json(path)` / `fs.readSmart(pathOrArr, opts?)` (auto-reads small files in full numbered lines & auto-outlines large files within inline budget; `optional` defaults to `true` for path arrays so missing files emit `[not found]` instead of aborting)
  - `fs.symbols(path)` (real `go/parser` AST for `.go` including receivers/types/consts/vars; `.method ... .end method` blocks with signatures for `.smali`; JS/TS exported consts/classes/functions/methods, Python, and Rust)
  - `fs.readFn(path, symbolOrArray, maxLines?)` (extracts full function/method/class/type body with 1-based line numbers, ±2 context lines, Go receiver-qualified names like `"(*Client).Start"`, `.smali` overload signatures like `"a(I)V"` / `"<init>"`, batch symbol arrays like `["foo", "bar"]` parsed in one pass, duplicate-definition `matches`, and closest-symbol `suggestions` on miss)
  - `fs.readFnAt(path, line, maxLines?)` (extracts innermost enclosing function/method/class around a 1-based line with ±15-line fallback on top-level lines)
  - `fs.grep(regex, globOrOpts?, optsOrMaxHits?)` (parallel worker pool; accepts string or JS `/RegExp/i`, glob string OR `{ glob, maxHits, ignore, ignoreCase, flags }`, `.truncated` / `.skippedLargeFiles`, validates swapped arguments)
  - `fs.grepMany(patterns, globOrDir?, opts?)` (single-pass parallel multi-pattern search sharing directory walks & file reads; accepts strings, `/RegExp/i`, or `{ pattern, name?, glob?, ignore?, ignoreCase?, flags?, maxHits? }`; `.totalHits` / `.truncated`)
  - `fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)` (parallel grep + deduplicated enclosing functions with `hitLines`, `receiver?`, and `signature?`; accepts glob string OR `{ glob, maxFns, maxLines, ignore, ignoreCase, flags }`)
  - `fs.findSymbol(name, globOrOpts?, opts?)` (fast parallel cross-file definition finder; supports Go receiver-qualified names, `.smali` methods, and `{ includeText: true }`)
  - `fs.callers(symbol, globOrOpts?, opts?)` (parallel whole-word caller lookup skipping definitions & comments, grouped by enclosing function with `hitLines` and `snippets`; omits empty `receiver`/`text` fields in JS objects)
  - `fs.edit(path, target, replacement, opts?)` / `fs.edit(path, { target, replacement }, opts?)` / `fs.edit(path, [{ target, replacement }], opts?)` (strict unique match by default with closest-match line hints on miss; `{ optional, soft, replaceAll, all, wholeWord, expectCount, maxReplacements }` — `{ soft: true }` returns `{ ok: false, changed: false, occurrences, file, error }` without throwing; atomic multi-edit, consolidated net-per-file Myers diff with `diffMode: "auto" | "stat" | "compact" | "full" | "none"`, and `dryRun`)
  - `fs.replaceAll(pathOrPaths, target, replacement, opts?)` (single path: same as `fs.edit` with `replaceAll: true` default; path array: defaults `{ replaceAll: true, optional: true }` so non-matching files are skipped and returns `{ ok, changed, dryRun, filesScanned, filesChanged, totalOccurrences, files, errors? }`; combine with `wholeWord: true` for identifier renames)
  - `fs.editLines(path, startLine, endLine, replacement, opts?)` (1-indexed inclusive line-range replacement with `{ expectStart, expectEnd, soft, optional }` guards)
  - `fs.write(path, content)` / `fs.append(path, content)` / `fs.commit()` / `fs.revert()` (restores all touched files back to pre-script disk state even after `sh.run()` auto-commit)
  - `git.status()` / `git.diff(statOrOpts?)` (`{ stat, staged/cached, rev/ref, maxLines, path/paths }`) / `git.log(optsOrN?)` (`{ n/maxCount/limit/count/max, stat, patch, oneline, rev/ref, path/paths, grep, author, since, maxLines }`) / `git.show(rev?, opts?)` (`{ rev/ref, stat, patch, path/paths, maxLines }`) — defaults to `--stat` unless `path`/`paths`, `patch: true`, or `rev:file` is given
  - `zip.list(path, globOrOpts?)` / `zip.read(path, entry, startOrOpts?, endLine?)` / `zip.grep(path, regex, globOrOpts?, opts?)` (Go-native read-only APK/JAR/ZIP inspection; `zip.grep` supports `{ glob, maxHits, ignore, ignoreCase, flags, includeBinary }`)
  - `sh.$` / global `$` tagged template (`$`cmd ${arg}`` auto single-quotes `${arg}`, `{raw: s}` unquoted) & `sh.quote(val)`
  - `sh.tmpFile(name, content)` & `sh.tmpDir()` (auto-cleaned per-invocation temp dir honoring `$TMPDIR` for Termux/Linux compatibility)
  - `sh.run(command, opts?)` / `sh.$(cmd)` (`{ stdin, head, tail, grep, print, detachAfterMs, timeoutMs, timeout }`; returns `{ ok, code, stdout, stderr, timedOut, durationMs, text(), lines(), json() }` plus lazy non-enumerable `.output` / `.out` accessors)
  - `sh.check(command, optsOrFilterRegex?)` (takes a single shell command string, never an args array; `{ stdin, filter, maxMatches, tailLines, contextLines, detachAfterMs, timeoutMs, timeout }`; exposes non-enumerable `.stdout`, `.stderr`, and lazy `.output` / `.out`; failed checks are recorded in an invocation ledger and always surfaced even if later lines pass; caches raw output as `outputId` + `bytes` on failure or `>2048B` for follow-up `code_read({ outputId })`)
  - `sh.parallel(cmds, opts?)` (`{ stdin, head, tail, grep, print, timeoutMs, timeout }`; each result exposes lazy non-enumerable `.output` / `.out`) & `sh.checkAll(cmds, opts?)` (`{ stdin, filter, maxMatches, tailLines, contextLines, timeoutMs, timeout }`) (concurrent goroutine execution up to 8 workers, returning results in order with `outputId` caching on failure or `>2048B`; `sh.checkAll` results also expose non-enumerable `.stdout`, `.stderr`, and lazy `.output` / `.out`)
  - `sh.spawn(cmd, opts?)` / `sh.jobs()` / `sh.wait(jobId, waitMs?)` / `sh.kill(jobId)` (background shell job management + `detachAfterMs` auto-detach; `sh.wait` results expose lazy non-enumerable `.output` / `.out`)
  - **Strict option validation:** host helpers (`fs.*`, `git.*`, `zip.*`, `net.fetch`, `sh.*`) reject unknown option keys in `opts` objects with a `TypeError` listing the valid keys.
- `code_api` — Returns the concise JS helper reference.

## Build & Test
```bash
go test -v ./...
go build -o bin/code-mode-mcp .
```

## Antigravity MCP Config (`~/.gemini/config/mcp_config.json`)
```json
{
  "mcpServers": {
    "code-mode": {
      "command": "/data/data/com.termux/files/home/code-mode-mcp/bin/code-mode-mcp",
      "args": []
    }
  }
}
```
> **`cwd` scoping & CLI flags:** Pass `cwd` on each call (or pass a per-conversation `sessionId`, where `cwd` is sticky across `code_read` and `code_exec` without global cross-conversation state), or pre-configure a default workspace root via `-cwd /path/to/repo` (`CODE_MODE_CWD`). Other server flags (configurable in `"args"` or via env vars): `-workers` / `CODE_MODE_WORKERS` (max concurrent stdio tool workers, default `8`), `-default-session` / `CODE_MODE_DEFAULT_SESSION`, `-audit-log` / `CODE_MODE_AUDIT_LOG`, `-allow-fetch` / `CODE_MODE_ALLOW_FETCH`, and `-fetch-allow-hosts` / `CODE_MODE_FETCH_ALLOW_HOSTS`.

## Quick Start, Global Skill & Agent Rules Setup

This repo ships the ready-to-install global skill at `skills/code-mode/SKILL.md` plus the benchmark-tested **Full Code Mode Policy** for your global rules file.

### Option A — Let Your AI Configure Everything Automatically
Paste this prompt into your AI coding assistant right after cloning:

> Set up `code-mode-mcp` from `<path-to-cloned-repo>`:
> 1. Run `go test ./... && go build -o bin/code-mode-mcp .` inside the repo.
> 2. Register `code-mode` in my MCP client config pointing to `<path-to-cloned-repo>/bin/code-mode-mcp`.
> 3. Copy `<path-to-cloned-repo>/skills/code-mode/SKILL.md` into my global skills directory (`~/.gemini/skills/code-mode/SKILL.md` for Antigravity, or `~/.agents/skills/code-mode/SKILL.md` for other skill-compatible agents).
> 4. Add the `Code Mode (code-mode MCP) — Full Code Mode Policy` block from `README.md` ("Option B") to my global rules file (`~/.gemini/GEMINI.md`, `~/.claude/CLAUDE.md`, or `.cursorrules`).

### Option B — Manual Setup (Global Skill + Global Rules)
1. **Install the global skill** (`skills/code-mode/SKILL.md`):
```bash
# Antigravity:
mkdir -p ~/.gemini/skills/code-mode && cp skills/code-mode/SKILL.md ~/.gemini/skills/code-mode/SKILL.md
# Cross-agent (~/.agents/skills):
mkdir -p ~/.agents/skills/code-mode && cp skills/code-mode/SKILL.md ~/.agents/skills/code-mode/SKILL.md
```

2. **Add the global rules block** to `~/.gemini/GEMINI.md` (Antigravity), `~/.claude/CLAUDE.md`, or your editor's rules file:

````markdown
- **Code Mode (`code-mode` MCP) — Full Code Mode Policy:**
  - **Default to `code_read({ code?, vars?, cwd?, sessionId?, resetSession?, maxOutputBytes?, timeoutMs?, outputId?, outputOffset? })`** for **all text-file reading, repo discovery/audits, search (`grep`/`grepFn`/`findSymbol`/`callers`), large files (`fs.readSmart`/`fs.symbols`/`fs.readFn`/`fs.readFnAt`), read-only `git.*`, and `zip.*`**:
    - **Batch aggressively into 1–2 `code_read` scripts** — never issue sequential 1-file-per-turn `code_read` calls (each extra LLM step re-reads cached prompt context).
    - Pass `cwd` on every call (or pass a per-conversation `sessionId` with `cwd` on the first call — `cwd` is sticky per `sessionId` across `code_read`/`code_exec`, or pin a default via `-cwd`/`CODE_MODE_CWD`). Stay within `<=9600B` per call (`10000B` hard cap): return objects directly (avoid `JSON.stringify(..., null, 2)`), use `fs.readLines(path, start?, end?)` instead of hand-numbered loops, use `fs.callers` without duplicating via `fs.grepMany`, never call `fs.read` blindly on a single file `>8KB` — use `fs.grep` / `fs.symbols` / `fs.readFn` / `fs.readLines` / `fs.readSmart` or JS-side filtering instead; use `fs.readMany` for `<=8KB`, and split `>8KB` combined reads of small files (`<=8KB` each) into parallel `code_read` calls in the same turn (paginate via `{ outputId, outputOffset }` only when needed).
  - **Default to `code_exec({ code?, vars?, files?, edits?, cwd?, sessionId?, resetSession?, dryRun?, atomic?, diffMode?, allowShell?, maxOutputBytes?, timeoutMs?, outputId?, outputOffset? })`** for **all text-file edits and file creation** (`fs.edit`, `fs.replaceAll`, `fs.editLines`, `fs.write`, `fs.append`):
    - **Batch related edits across files into a single atomic `code_exec` call** with `diffMode: "stat"` (or `"none"`) to minimize LLM steps and avoid context bloat.
    - `fs.edit` supports `(path, target, replacement, opts?)`, `(path, { target, replacement }, opts?)`, and `(path, [{ target, replacement }], opts?)` (with `old`/`new` and `find`/`replace` aliases). Pass Go, backtick, or multiline files via top-level `files: [{path,content}]` or `vars` with `fs.write` (never JS template literals/`String.raw`), use `fs.editLines(path, start, end, replacement, { expectStart, expectEnd })` or array `.join("\n")` for blocks with backticks/nested quotes, `dryRun: true` before risky bulk refactors, and `sh.check(cmdString, optsOrRe?)` (single command string, never an args array) only for short, filtered verification scripts or fast edit-and-verify loops where output stays compact.
  - **Use native tools only where Code Mode is not suitable:**
    - **Default to native `run_command`** for builds, linters, full test suites, dev servers, and worktree git commands so long-running processes run visibly/asynchronously without blocking inside an MCP call; scope `code_exec` `sh.run` / `sh.check` to short, filtered verification scripts or single-turn edit-and-verify loops where output stays compact.
    - **Use native `read_file` only for binary/media files** (images, PDFs, audio, video), MCP tool schema files, out-of-jail files/logs (e.g., `~/.gemini/...`), or when `code-mode` MCP is unavailable.
    - **Fallback to native `edit_file` / `write_file`** only if `code-mode` MCP is unavailable, the file is outside the workspace jail, or a `code_exec` edit hits escaping friction.
````

### Why Full Code Mode Works
Live apples-to-apples detached `git worktree` A/B benchmarks on `Poly-Bot` (`ef24edff`, 418 Go files / ~204K LOC, `gemini-helium-high`, `high`) — see full per-task tables and methodology in **[BENCHMARKS.md](BENCHMARKS.md)** — showed **100% pass quality (6/6)** across small, cross-package audit, and 13-file refactor workloads with **−37.7% total prompt tokens**, **−16.8% uncached input**, **−14.1% billed (1:0:1)**, **−19.6% weighted (1:0.1:1)**, **−25.0% weighted (1:0.25:1)**, **3.75× fewer tool calls (`30 → 8`)**, and **−10.5% wall time (`163.6s → 146.4s`)**.

## Benchmarks (Offline & Zero-API Live A/B via MCP)

`code-mode-mcp` includes a pure-Go benchmark suite (`bench/` + `cmd/bench`) with **zero external dependencies**:

```bash
go build -o bin/code-mode-mcp .
go build -o bin/code-mode-bench ./cmd/bench
```

### 1. Deterministic Offline Benchmark (Accuracy + Token Payload)
Measures ground-truth precision/recall/F1 across `fs.symbols` (Go AST, TS, Python, Rust, Smali), `fs.readFn`, `fs.readFnAt`, `fs.findSymbol`, `fs.callers`, `fs.grepFn`, and `fs.edit` atomic rollback, plus native-vs-code-mode payload and multi-turn prompt token savings:

```bash
./bin/code-mode-bench offline
./bin/code-mode-bench offline -json bench-offline.json
```

### 2. Live A/B Benchmark via MCP (No LLM API Keys Needed)
Instead of calling an external LLM API, run `code-mode-bench mcp` as an MCP server so your active AI coding assistant (Antigravity, Claude Code, Cursor, etc.) **is** the live model under test:

```json
{
  "mcpServers": {
    "code-mode-bench": {
      "command": "/data/data/com.termux/files/home/code-mode-mcp/bin/code-mode-bench",
      "args": ["mcp", "-results", "/data/data/com.termux/files/home/code-mode-mcp/.bench-results.json"]
    }
  }
}
```

**Exposed MCP tools:**
- `bench_offline` — Run the deterministic offline accuracy + token suite.
- `bench_list_tasks` — List graded A/B tasks (`audit-callers`, `bugfix-large-file`, `bulk-refactor-12`, `multi-lang-trace`) and arms (`native`, `codemode`).
- `bench_start` — Create an isolated temp fixture repo for `(taskId, arm)` and return `runId` + task prompt.
- `bench_native` — Instrumented native baseline tools (`read_file`, `glob`, `grep`, `edit_file`, `write_file`, `run_command`); blocked in `codemode` arm.
- `bench_code_read` / `bench_code_exec` — Instrumented proxies to the real `code-mode-mcp` binary jailed to `runId`'s workspace; blocked in `native` arm.
- `bench_submit` — Run automated ground-truth / `go test ./...` grading, persist telemetry (calls, errors/retries, arg/payload/cumulative tokens, latency), and clean up.
- `bench_report` — Render a side-by-side Markdown or JSON A/B comparison across all submitted runs.

> **Fairness tip:** To prevent cross-arm memory contamination, run Arm A (`native`) and Arm B (`codemode`) in separate fresh subagents, then call `bench_report` from the coordinator.

### 3. Automated Git Worktree Live A/B Runner (Real Repos via `agy` CLI)
Creates a fresh detached temporary `git worktree` at the exact same pinned commit SHA for every arm, runs `agy --output-format stream-json` with the exact same `--model` and `--effort`, parses exact model-billed tokens (`input`, `cache_read`, `output`, `thinking`, `total`) and arm compliance, runs `-verify`, and removes/prunes every temp worktree automatically:

```bash
./bin/code-mode-bench worktree \
  -repo /path/to/repo \
  -ref HEAD \
  -model gemini-4-neon-low \
  -effort low \
  -arms native,codemode \
  -prompt "Audit callers and add helper + unit tests" \
  -verify "go test ./..." \
  -json worktree-ab.json
```

*(MCP `bench_start` also accepts optional `repoPath`, `gitRef`, `prompt`, `verifyCmd`, and `expectSubstrings` to run detached git worktree tasks via MCP.)*

### 4. Headless CLI Dry-Run Runner (Optional)
Deterministic mock dry-run of the live A/B loop:

```bash
./bin/code-mode-bench live -provider mock -arms native,codemode
```
