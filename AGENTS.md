# code-mode-mcp — Agent Instructions

## Full Code Mode Policy
- **Default to `code_read({ code?, vars?, cwd?, sessionId?, resetSession?, maxOutputBytes?, timeoutMs?, outputId?, outputOffset? })`** for all text-file reading, repo discovery/audits, cross-file search (`fs.grep`, `fs.grepMany`, `fs.grepFn`, `fs.findSymbol`, `fs.callers`), large files (`fs.readSmart`, `fs.symbols`, `fs.readFn`, `fs.readFnAt`), read-only `git.*`, and `zip.*`:
  - Batch discovery and reads aggressively into **1–2 `code_read` scripts** — never issue sequential 1-file-per-turn `code_read` calls (each extra LLM step re-reads cached prompt context).
  - Pass `cwd` on every call (or pass a per-conversation `sessionId` with `cwd` on the first call — `cwd` is sticky per `sessionId` across `code_read`/`code_exec`, or pin a default via `-cwd`/`CODE_MODE_CWD`). Never call `fs.read` blindly on a single file `>8KB` — use `fs.grep` / `fs.symbols` / `fs.readFn` / `fs.readLines` / `fs.readSmart` or JS-side filtering instead; use `fs.readMany` for `<=8KB`, and split `>8KB` combined reads of small files (`<=8KB` each) into parallel `code_read` calls in the same turn (paginate truncated outputs via `{ outputId, outputOffset }` only when needed).
- **Default to `code_exec({ code?, vars?, files?, edits?, cwd?, sessionId?, resetSession?, dryRun?, atomic?, diffMode?, allowShell?, maxOutputBytes?, timeoutMs?, outputId?, outputOffset? })`** for all text-file edits and file creation (`fs.edit`, `fs.replaceAll`, `fs.editLines`, `fs.write`, `fs.append`, or optional top-level `edits`):
  - Batch related edits across files into a **single atomic `code_exec` call** with `diffMode: "stat"` (or `"none"`) to minimize LLM turns and avoid context bloat.
  - Avoid JS escaping retries by passing Go, backtick, or multiline files via top-level `files: [{path,content}]` or `vars` with `fs.write` (never JS template literals/`String.raw`), using `fs.editLines(path, start, end, replacement, { expectStart, expectEnd })` or array `.join("\n")` when editing blocks with backticks or nested quotes, and using `dryRun: true` before risky bulk refactors.
- **Native tools only where Code Mode is not suitable:**
  - Default to native `run_command` for builds, linters, full test suites, dev servers, and worktree git commands so long-running processes run visibly/asynchronously without blocking inside an MCP call; scope `code_exec` `sh.run` / `sh.check` to short, filtered verification scripts or single-turn edit-and-verify loops where output stays compact.
  - Use native `read_file` only for binary/media files (images, PDFs, audio, video), MCP tool schema files, out-of-jail files/logs (e.g., `~/.gemini/...`), or when `code-mode` MCP is unavailable.
  - Fallback to native `edit_file` / `write_file` only when `code-mode` MCP is unavailable, the file is outside the workspace jail, or a `code_exec` edit hits escaping friction.

## Repository Structure
- Root (`package main`):
  - MCP server & stdio RPC (`main.go`, `mcp_rpc.go`, `stdio_transport.go`, `exec_format.go`, `audit.go`).
  - Goja JS sandbox & host APIs (`sandbox.go`, `sandbox_*.go` — FS read/search/write/batch/walk/stat/edit/diff, git containment/guards, net, shell, console, output, Goja helpers).
  - Symbol/function/smart-read & search engines (`readfn.go`, `readsmart_exec.go`, `readsmart_format.go`, `symbols_*.go`, `grep_matcher.go`, `glob.go`, `scan_reader.go`, `diff.go`).
  - Runtime infrastructure (`sessions.go`, `jobs.go`, `wave.go`, `zip.go`, `zip_cache.go`, `zip_io.go`).
- `internal/globmatch/`: Pure-Go compiled glob matcher shared by server and bench harness.
- `internal/safepath/`: Workspace jail & symlink/FIFO containment helpers.
- `internal/mcpschema/`: Canonical MCP tool schemas shared by server and bench harness.
- `bench/`: Offline accuracy/token benchmarks (`offline.go`, `offline_accuracy.go`, `offline_tokens.go`, `offline_report.go`, `fixtures.go`, `tokens.go`), native baseline executor (`native_tools.go`), MCP live A/B harness (`mcp_harness.go`, `mcp_rpc.go`, `mcp_handlers.go`, `tasks.go`, `live.go`, `mcpclient.go`), and automated detached `git worktree` A/B runner (`worktree.go`, `worktree_runner.go`).
- `cmd/bench/`: CLI entrypoint (`offline`, `mcp`, `live`, `worktree`).
- `skills/code-mode/SKILL.md`: Bundled global agent skill shipped with the repo (copy to `~/.gemini/skills/code-mode/SKILL.md` or `~/.agents/skills/code-mode/SKILL.md` on install).

## Build, Test & Benchmark
- Run tests: `go test ./...`
- Build binaries: `go build -o bin/code-mode-mcp . && go build -o bin/code-mode-bench ./cmd/bench`
- Offline suite: `./bin/code-mode-bench offline`
- Automated apples-to-apples git worktree A/B run (via `agy` CLI):
  `./bin/code-mode-bench worktree -repo /path/to/repo -ref HEAD -model gemini-4-neon-low -effort low -arms native,codemode -prompt "..." -verify "go test ./..."`

## Working Safeguards
- Preserve strict workspace containment in `sandbox.go` and `internal/safepath/` — never weaken symlink, FIFO, or path-escape guards.
- Keep `code_read` strictly read-only (zero write or shell bindings).
- Always run `go test ./...` and rebuild affected binaries under `bin/` after code changes.
