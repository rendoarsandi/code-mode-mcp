# code-mode-mcp

A lightweight, pure-Go **Code Mode MCP Server** (stdio JSON-RPC 2.0) powered by an embedded JavaScript VM ([Goja](https://github.com/dop251/goja)).

Instead of making dozens of sequential tool calls (`read_file`, `grep`, `edit_file`), an AI agent sends a single JS script to `code_read` / `code_exec`, processes files and filters noise locally, and receives only the distilled output + unified diffs.

## Tools Exposed
- `code_read` — **Strictly read-only** JS sandbox (`fs.glob`, `fs.stat`, `fs.read`, `fs.readLines`, `fs.json`, `fs.readSmart`, `fs.symbols`, `fs.readFn`, `fs.readFnAt`, `fs.grep`, `fs.grepFn`, `fs.findSymbol`, `fs.callers`, `out.*`, `git.status`, `git.diff`, `git.log`, `git.show`, `zip.list`, `zip.read`, `zip.grep`) with zero write or shell access—safe to auto-approve independently. Also accepts `{ outputId, outputOffset }` to paginate through cached truncated outputs in ~1 ms without re-running scripts, and optional `{ sessionId, resetSession }` for persistent multi-turn VM state (isolated from `code_exec`).
- `code_exec` — Execute JS inside a workspace-jailed Goja VM with **cross-file atomic staging** (rolls back all staged writes automatically if any edit throws, and reports `[completed before error: ...]` partial progress when earlier steps already ran under `atomic: false` or `sh.run` auto-commit; default timeout `90000ms`), optional persistent `sessionId`, and execution guardrails (40 shell calls / 64 MiB reads / 8 concurrent jobs), plus:
  - `print(...)` / `log(...)` / `console.log(...)` (plain-text output, UTF-8/newline-safe cap, default 9,000 bytes; preserves **head + tail** on truncation and returns a cached `outputId` cursor)
  - `console.debug(...)` + `console.{tail,buffer,dropped,clear}()` (500-line scratch ring buffer that never bloats stdout) and `preview(val, maxChars?)`
  - `out.limit()` / `out.used()` / `out.remaining()` / `out.truncated()` (budget-aware scripting)
  - `fs.glob(pattern?, optsOrMaxFiles?)` (supports `**`, `{a,b}`, `{ maxFiles, ignore }`, and `.truncated` flag)
  - `fs.stat(path)`
  - `fs.read(path, startLine?, endLine?)` / `fs.readLines(path, startLine?, endLine?)` / `fs.json(path)` / `fs.readSmart(pathOrArr, opts?)` (auto-reads small files in full numbered lines & auto-outlines large files within inline budget; `optional` defaults to `true` for path arrays so missing files emit `[not found]` instead of aborting)
  - `fs.symbols(path)` (real `go/parser` AST for `.go` including receivers/types/consts/vars; `.method ... .end method` blocks with signatures for `.smali`; JS/TS exported consts/classes/functions/methods, Python, and Rust)
  - `fs.readFn(path, symbolOrArray, maxLines?)` (extracts full function/method/class/type body with 1-based line numbers, ±2 context lines, Go receiver-qualified names like `"(*Client).Start"`, `.smali` overload signatures like `"a(I)V"` / `"<init>"`, batch symbol arrays like `["foo", "bar"]` parsed in one pass, duplicate-definition `matches`, and closest-symbol `suggestions` on miss)
  - `fs.readFnAt(path, line, maxLines?)` (extracts innermost enclosing function/method/class around a 1-based line with ±15-line fallback on top-level lines)
  - `fs.grep(regex, globOrOpts?, optsOrMaxHits?)` (parallel worker pool; accepts string or JS `/RegExp/i`, glob string OR `{ glob, maxHits, ignore }`, `.truncated` / `.skippedLargeFiles`, validates swapped arguments)
  - `fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)` (parallel grep + deduplicated enclosing functions with `hitLines`, `receiver?`, and `signature?`; accepts glob string OR `{ glob, maxFns, maxLines, ignore }`)
  - `fs.findSymbol(name, globOrOpts?, opts?)` (fast parallel cross-file definition finder; supports Go receiver-qualified names, `.smali` methods, and `{ includeText: true }`)
  - `fs.callers(symbol, globOrOpts?, opts?)` (parallel whole-word caller lookup skipping definitions & comments, grouped by enclosing function with `hitLines` and `snippets`)
  - `fs.edit(path, target, replacement, opts?)` / `fs.edit(path, [{ target, replacement }], opts?)` (strict unique match by default with closest-match line hints on miss; `{ optional, soft, replaceAll, wholeWord, expectCount, maxReplacements }` — `{ soft: true }` returns `{ ok: false, changed: false, occurrences, file, error }` without throwing; atomic multi-edit, consolidated net-per-file Myers diff with `diffMode: "auto" | "stat" | "compact" | "full" | "none"`, and `dryRun`)
  - `fs.editLines(path, startLine, endLine, replacement, opts?)` (1-indexed inclusive line-range replacement with `{ expectStart, expectEnd, soft }` guards)
  - `fs.write(path, content)` / `fs.commit()` / `fs.revert()` (restores all touched files back to pre-script disk state even after `sh.run()` auto-commit)
  - `git.status()` / `git.diff(statOrOpts?)` / `git.log(optsOrN?)` (`{ n, stat, patch, oneline, rev, path, grep, author, since, maxLines }`) / `git.show(rev?, opts?)` (`{ stat, patch, path, maxLines }`)
  - `zip.list(path, globOrOpts?)` / `zip.read(path, entry, startOrOpts?, endLine?)` / `zip.grep(path, regex, globOrOpts?, opts?)` (Go-native read-only APK/JAR/ZIP inspection)
  - `sh.$` / global `$` tagged template (`$`cmd ${arg}`` auto single-quotes `${arg}`, `{raw: s}` unquoted) & `sh.quote(val)`
  - `sh.tmpFile(name, content)` & `sh.tmpDir()` (auto-cleaned per-invocation temp dir honoring `$TMPDIR` for Termux/Linux compatibility)
  - `sh.run(command, opts?)` (`{ stdin, head, tail, grep, print, detachAfterMs }`; returns `{ ok, code, stdout, stderr, timedOut, durationMs, output, text(), lines(), json() }`)
  - `sh.check(command, optsOrFilterRegex?)` (`{ stdin, filter, maxMatches, tailLines, contextLines, detachAfterMs }`; failed checks are recorded in an invocation ledger and always surfaced even if later lines pass; caches raw output as `outputId` + `bytes` on failure or `>2048B` for follow-up `code_read({ outputId })`)
  - `sh.parallel(cmds, opts?)` & `sh.checkAll(cmds, opts?)` (concurrent goroutine execution up to 8 workers, returning results in order with `outputId` caching on failure or `>2048B`)
  - `sh.spawn(cmd, opts?)` / `sh.jobs()` / `sh.wait(jobId, waitMs?)` / `sh.kill(jobId)` (background shell job management + `detachAfterMs` auto-detach)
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
> **Sticky `cwd`:** `cwd` is remembered per `sessionId` and across MCP calls after the first use, or you can pre-configure a default workspace root via `-cwd /path/to/repo` in `"args"` or `CODE_MODE_CWD`.

## Quick Start & Agent Rules Setup

After cloning and building (`go build -o bin/code-mode-mcp .`), agents get the best results when your global rules tell them **when to use `code_read`, when to use native edits, and when to use `code_exec`**.

### Option A — Let Your AI Configure Everything Automatically
Paste this prompt into your AI coding assistant right after cloning:

> Set up `code-mode-mcp` from `<path-to-cloned-repo>`:
> 1. Run `go test ./... && go build -o bin/code-mode-mcp .` inside the repo.
> 2. Register `code-mode` in my MCP client config pointing to `<path-to-cloned-repo>/bin/code-mode-mcp`.
> 3. Add the benchmark-tested `Code Mode (code-mode MCP)` global rule from `README.md` ("Option B") to my global rules file (`~/.gemini/GEMINI.md`, `~/.claude/CLAUDE.md`, or `.cursorrules`).

### Option B — Manual Global Rules (Copy-Paste)
Add this block to `~/.gemini/GEMINI.md` (Antigravity), `~/.claude/CLAUDE.md`, or your editor's rules file:

````markdown
- **Code Mode (`code-mode` MCP) — Hybrid Threshold Policy:**
  - **Native `read_file` / `run_command` for quick 1-off lookups:** use native `read_file` for 1–2 known files, binary/media files (images, PDFs, audio, video), MCP tool schema files, or when `code-mode` MCP is unavailable; use native `run_command` for single tiny commands (<20 lines output).
  - **Use `code_read({ code, cwd?, maxOutputBytes?, timeoutMs?, outputId?, outputOffset? })`** for **3+ files, repo discovery/audits, cross-file `grep`/`grepFn`/`findSymbol`/`callers`, large files (`fs.readSmart`/`fs.symbols`/`fs.readFn`), read-only `git.*`, and `zip.*`**:
    - `fs.readSmart(pathOrArr)` reads small files in full and auto-outlines large files within the inline budget (soft-failing missing entries with `[not found]` by default on arrays). `cwd` is sticky per `sessionId` and across calls after the first use.
    - **Batch discovery into 1–3 `code_read` scripts** — never issue sequential 1-file-per-turn `code_read` calls.
  - **Use parallel native `edit_file` / `write_file`** by default for **normal edits (1–9 files)** — preserves native diffs, avoids JS template-literal escaping friction, and emits fewer output tokens.
  - **Use `code_exec({ code, cwd?, dryRun?, atomic?, diffMode?, allowShell?, maxOutputBytes?, timeoutMs? })`** by default for **builds, linters, and test suites** (`sh.{check,checkAll,parallel,$,run,tmpFile}`) and for **10+ file mechanical bulk refactors** or `dryRun: true` previews (`fs.{edit,editLines,write}` with `diffMode: "stat"` or `"none"`).
    - **Always store and print every `sh.check()` result (`ok`, `code`)** — never run bare sequential `sh.check(...); sh.check(...);`, because `code_exec` only returns the last expression and silently masks earlier failures.
````

### Why This Split Works
Controlled A/B benchmarks showed that **`code_read` (`fs.readSmart` + AST/symbol slicing)** cuts prompt tokens by **~40–50%** and avoids context bloat, while **parallel native `edit_file` / `write_file`** for 1–9 file edits generates **fewer output tokens** (the priciest token type) and avoids JS string/backtick escaping errors, with `code_exec` handling **builds, tests, and 10+ file atomic refactors**.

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
- `bench_list_tasks` — List graded A/B tasks (`audit-callers`, `bugfix-large-file`, `bulk-refactor-12`, `multi-lang-trace`) and arms (`native`, `hybrid`, `codemode`).
- `bench_start` — Create an isolated temp fixture repo for `(taskId, arm)` and return `runId` + task prompt.
- `bench_native` — Instrumented native baseline tools (`read_file`, `glob`, `grep`, `edit_file`, `write_file`, `run_command`); blocked in `codemode` arm.
- `bench_code_read` / `bench_code_exec` — Instrumented proxies to the real `code-mode-mcp` binary jailed to `runId`'s workspace; blocked in `native` arm.
- `bench_submit` — Run automated ground-truth / `go test ./...` grading, persist telemetry (calls, errors/retries, arg/payload/cumulative tokens, latency), and clean up.
- `bench_report` — Render a side-by-side Markdown or JSON A/B comparison across all submitted runs.

> **Fairness tip:** To prevent cross-arm memory contamination, run Arm A (`native`) and Arm B (`hybrid`) in separate fresh subagents, then call `bench_report` from the coordinator.

### 3. Headless CLI Live Runner (Optional)
Also supports deterministic offline dry-runs (`-provider mock`) or direct HTTP API runs (`openai`, `anthropic`, `gemini`):

```bash
./bin/code-mode-bench live -provider mock -arms native,hybrid
```
