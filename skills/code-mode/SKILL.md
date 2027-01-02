---
name: code-mode
description: >-
  Default Code Mode workflow for multi-step tasks (coding, debugging,
  refactoring, audits, and multi-file search) powered by the `code-mode` MCP
  (`code_read` / `code_exec`) for batching multi-file searches, audits, reads,
  atomic edits, large line-range replacements, and optional fast, bounded
  edit+verify checks to minimize LLM round-trips and tokens, while defaulting
  to native `run_command` for builds, linters, full test suites, dev servers,
  and worktree git commands.
---

# Code Mode

Batch discovery, reads, and atomic cross-file edits via `code-mode` MCP (`code_read` / `code_exec`, Goja ES6, strictly jailed to `cwd`; call `code_api` for the full API reference).

## Tool Split

- **`code_read` (default for all text reads/search/git/zip):** `fs.glob(pat?, {maxFiles?,maxDepth?,ignore?})`, `fs.list(dir?, {recursive?,maxDepth?,maxFiles?,ignore?})`, `fs.exists(path)`, `fs.stat(p)`, `fs.read(p,s?,e?)`, `fs.readLines(p,s?,e?)` (returns a numbered string, not an array), `fs.readMany(paths,opts?)` (`<=8KB` or JS filtering), `fs.readSmart(pOrArr,opts?)`, `fs.symbols(p)`, `fs.readFn(p,symOrArr,maxLines?)`, `fs.readFnAt(p,line,maxLines?)`, `fs.grep(re,globOrDir?,opts?)` (regex first; use `**/*.ext` for recursive globs or `{ paths: [...] }`), `fs.grepMany(pats,globOrDir?,opts?)`, `fs.grepFn`, `fs.findSymbol`, `fs.callers`, `git.{status,diff(stat|{path,paths,rev,base,head,staged}),log,show}` (`git.show` defaults to `--stat`; pass `{ path }` or `{ patch: true }` for diffs), `zip.{list,read,grep}`.
- **`code_exec` (default for all text edits/writes):** prefer flat JS `code` (`fs.edit`, `fs.editLines`, `fs.append` for adding tests/code at EOF, `fs.replaceAll(pathOrPaths, target, rep, opts?)`, `fs.write`; defaults to `diffMode: "stat"`, `dryRun: true` previews `"compact"` diffs). Use `files: [{path,content}]` or flat string `vars` (`vars.t1`/`vars.r1`) + `fs.edit`/`fs.write` for Go/backtick/multiline files (never JS template literals/`String.raw` or nested object arrays inside `vars`), or top-level `edits: [{path,target,replacement,...}]` for declarative exact/line-range edits.
- **Tiered shell:** default to native `run_command` for long builds, linters, full test suites, dev servers, and worktree git commands; use `code_exec` `sh.run` / `sh.check` for short, bounded verification or single-turn edit+verify loops.
- **Native fallback:** `read_file` only for binary/media, MCP schemas, out-of-jail files/logs (e.g., `~/.gemini/...`), or if MCP is unavailable; `edit_file`/`write_file` only if MCP is unavailable, out-of-jail, or a `code_exec` edit hits escaping friction.

## Core Rules

1. **Batch aggressively:** combine discovery + targeted reads into 1–2 `code_read` turns (never 1 file per turn). Pass `cwd` on every call (or pass a per-conversation `sessionId`, where `cwd` is sticky across `code_read`/`code_exec`).
2. **Stay `<=9600B` per call (10KB host cap):** return objects directly (no `JSON.stringify(..., null, 2)` — multiline maps auto-render as plain sections) and avoid bundling multiple large files into `{a, b, c}`. Never call `fs.read` blindly on a single file `>8KB` (use `fs.grep` / `fs.symbols` / `fs.readFn` / `fs.readLines` / `fs.readSmart` or JS-side filtering instead). Use `fs.readMany` for `<=8KB`; for `>8KB` combined reads of small files (`<=8KB` each), split into parallel `code_read` calls in the **same turn** (~120–180 lines/call, ~120–150 for dense HTML/JS; if truncated, continue via `code_read({ outputId, outputOffset })` rather than re-reading overlapping line ranges).
3. **Goja ES6 & strict options:** no top-level `await`/`import`/timers; always call `fs.*`. In persistent sessions, top-level `let`/`const`/`class` are rebindable across turns. Unknown option keys throw a `TypeError` listing valid keys. `sh.check(cmdString, optsOrRe?)` takes a single command string (not an args array); `sh.check`/`sh.checkAll` expose non-enumerable `.stdout`/`.stderr`/`.output`/`.out` and `sh.run`/`sh.parallel`/`sh.wait` expose lazy non-enumerable `.output`/`.out`.
4. **Batch renames:** `fs.replaceAll(files, old, new, { wholeWord: true })` accepts a path array (defaults `optional:true`), returning `{ ok, changed, dryRun, filesScanned, filesChanged, totalOccurrences, files, errors? }`.

## Compact Patterns

- **Optional Fast Check — Temp Script:** `var f = sh.tmpFile("Check.java", src); sh.run(\`javac "${f}"\`, { tail: 20, print: true });`
- **Optional Fast Check — Distilled Verify:** `var t = sh.check("go test ./pkg/..."); print("ok=" + t.ok + " code=" + t.code);`
- **Optional Fast Check — Edit + Verify:** `var files = [...new Set(fs.grep("\\bOld\\b", ".", {maxHits:1000}).map(h => h.file))]; var r = fs.replaceAll(files, "Old", "New", { wholeWord: true }); var t = sh.check("go test ./..."); return { n: r.filesChanged, occ: r.totalOccurrences, ok: t.ok, code: t.code };`
