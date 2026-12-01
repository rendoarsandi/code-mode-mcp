# code-mode-mcp

A lightweight, pure-Go **Code Mode MCP Server** (stdio JSON-RPC 2.0) powered by an embedded JavaScript VM ([Goja](https://github.com/dop251/goja)).

Instead of making dozens of sequential tool calls (`read_file`, `grep`, `edit_file`), an AI agent sends a single JS script to `code_read` / `code_exec`, processes files and filters noise locally, and receives only the distilled output + unified diffs.

## Tools Exposed
- `code_read` — **Strictly read-only** JS sandbox (`fs.glob`, `fs.stat`, `fs.read`, `fs.readLines`, `fs.symbols`, `fs.readFn`, `fs.readFnAt`, `fs.grep`, `fs.grepFn`, `fs.findSymbol`, `fs.callers`, `out.*`, `git.status`, `git.diff`, `git.log`, `git.show`, `zip.list`, `zip.read`, `zip.grep`) with zero write or shell access—safe to auto-approve independently. Also accepts `{ outputId, outputOffset }` to paginate through cached truncated outputs in ~1 ms without re-running scripts, and optional `{ sessionId, resetSession }` for persistent multi-turn VM state (isolated from `code_exec`).
- `code_exec` — Execute JS inside a workspace-jailed Goja VM with **cross-file atomic staging** (rolls back all staged writes automatically if any edit throws; default timeout `90000ms`), optional persistent `sessionId`, and execution guardrails (40 shell calls / 64 MiB reads / 8 concurrent jobs), plus:
  - `print(...)` / `log(...)` / `console.log(...)` (plain-text output, UTF-8/newline-safe cap, default 9,000 bytes; preserves **head + tail** on truncation and returns a cached `outputId` cursor)
  - `console.debug(...)` + `console.{tail,buffer,dropped,clear}()` (500-line scratch ring buffer that never bloats stdout) and `preview(val, maxChars?)`
  - `out.limit()` / `out.used()` / `out.remaining()` / `out.truncated()` (budget-aware scripting)
  - `fs.glob(pattern?, optsOrMaxFiles?)` (supports `**`, `{a,b}`, `{ maxFiles, ignore }`, and `.truncated` flag)
  - `fs.stat(path)`
  - `fs.read(path, startLine?, endLine?)` / `fs.readLines(path, startLine?, endLine?)`
  - `fs.symbols(path)` (real `go/parser` AST for `.go` including receivers/types/consts/vars; `.method ... .end method` blocks with signatures for `.smali`; JS/TS exported consts/classes/functions/methods, Python, and Rust)
  - `fs.readFn(path, symbolOrArray, maxLines?)` (extracts full function/method/class/type body with 1-based line numbers, ±2 context lines, Go receiver-qualified names like `"(*Client).Start"`, `.smali` overload signatures like `"a(I)V"` / `"<init>"`, batch symbol arrays like `["foo", "bar"]` parsed in one pass, duplicate-definition `matches`, and closest-symbol `suggestions` on miss)
  - `fs.readFnAt(path, line, maxLines?)` (extracts innermost enclosing function/method/class around a 1-based line with ±15-line fallback on top-level lines)
  - `fs.grep(regex, globOrOpts?, optsOrMaxHits?)` (parallel worker pool; accepts string or JS `/RegExp/i`, glob string OR `{ glob, maxHits, ignore }`, `.truncated` / `.skippedLargeFiles`, validates swapped arguments)
  - `fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)` (parallel grep + deduplicated enclosing functions with `hitLines`, `receiver?`, and `signature?`; accepts glob string OR `{ glob, maxFns, maxLines, ignore }`)
  - `fs.findSymbol(name, globOrOpts?, opts?)` (fast parallel cross-file definition finder; supports Go receiver-qualified names, `.smali` methods, and `{ includeText: true }`)
  - `fs.callers(symbol, globOrOpts?, opts?)` (parallel whole-word caller lookup skipping definitions & comments, grouped by enclosing function with `hitLines` and `snippets`)
  - `fs.edit(path, target, replacement, opts?)` / `fs.edit(path, [{ target, replacement }], opts?)` (strict unique match by default with closest-match line hints on miss; `{ optional, replaceAll, wholeWord, expectCount, maxReplacements }`, atomic multi-edit, consolidated net-per-file Myers diff with `diffMode: "auto" | "stat" | "compact" | "full" | "none"`, and `dryRun`)
  - `fs.editLines(path, startLine, endLine, replacement, opts?)` (1-indexed inclusive line-range replacement with `{ expectStart, expectEnd }` guards)
  - `fs.write(path, content)` / `fs.commit()` / `fs.revert()` (restores all touched files back to pre-script disk state even after `sh.run()` auto-commit)
  - `git.status()` / `git.diff(statOrOpts?)` / `git.log(optsOrN?)` (`{ n, stat, patch, oneline, rev, path, grep, author, since, maxLines }`) / `git.show(rev?, opts?)` (`{ stat, patch, path, maxLines }`)
  - `zip.list(path, globOrOpts?)` / `zip.read(path, entry, startOrOpts?, endLine?)` / `zip.grep(path, regex, globOrOpts?, opts?)` (Go-native read-only APK/JAR/ZIP inspection)
  - `sh.$` / global `$` tagged template (`$`cmd ${arg}`` auto single-quotes `${arg}`, `{raw: s}` unquoted) & `sh.quote(val)`
  - `sh.tmpFile(name, content)` & `sh.tmpDir()` (auto-cleaned per-invocation temp dir honoring `$TMPDIR` for Termux/Linux compatibility)
  - `sh.run(command, opts?)` (`{ stdin, head, tail, grep, print, detachAfterMs }`; returns `{ ok, code, stdout, stderr, timedOut, durationMs, output, text(), lines(), json() }`)
  - `sh.check(command, optsOrFilterRegex?)` (`{ stdin, filter, maxMatches, tailLines, contextLines, detachAfterMs }`; failed checks are recorded in an invocation ledger and always surfaced even if later lines pass)
  - `sh.parallel(cmds, opts?)` & `sh.checkAll(cmds, opts?)` (concurrent goroutine execution up to 8 workers, returning results in order)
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
