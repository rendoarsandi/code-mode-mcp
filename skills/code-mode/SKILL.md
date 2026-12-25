---
name: code-mode
description: >-
  Default Code Mode workflow for multi-step tasks (coding, debugging,
  refactoring, audits, and multi-file search) powered by the `code-mode` MCP
  (`code_read` / `code_exec`) for batching multi-file searches, audits, reads,
  atomic edits, large line-range replacements, and optional fast, bounded
  edit+verify checks (with `diffMode: 'stat'` or `'none'`) to minimize LLM
  round-trips and tokens, while defaulting to native `run_command` for builds,
  linters, full test suites, dev servers, and worktree git commands.
---

# Code Mode

Use this workflow **by default for multi-step tasks** (coding, debugging, refactoring, codebase audits, and multi-file discovery). It replaces sequential, turn-by-turn search/read/edit loops with **script-first orchestration** via the `code-mode` MCP server (`code_read` / `code_exec`) for discovery, reads, and atomic edits. For shell execution, follow the **tiered shell policy**: default to native `run_command` for builds, linters, full test suites, dev servers, and worktree git commands, and scope `code_exec` `sh.run` / `sh.check` to short, filtered verification scripts or optional single-turn edit-and-verify loops where output stays compact.

## Tool Split

| Task | Tool to Use | Why |
| :--- | :--- | :--- |
| Multi-file discovery, `glob`, `grep`, audits, dependency tracing | **`code-mode` MCP (`code_read`)** | Strictly read-only (zero write/shell blast radius); parallel scanning in 1 call (~1–40 ms). |
| Git history, commit diffs, & working-tree checks | **`code_read` (`git.status`, `git.diff`, `git.log`, `git.show`)** | Strictly read-only & auto-approvable; avoids spawning `code_exec` + `sh.run("git ...")`. |
| Inspecting APK / JAR / ZIP archives | **`code_read` (`zip.list`, `zip.read`, `zip.grep`)** | Go-native read-only archive inspection in milliseconds—no throwaway Python/Java scripts needed. |
| Finding definitions & callers across a whole repo | **`code_read` (`fs.findSymbol`, `fs.callers`)** | Uses Go AST for `.go` (supports `"(*Type).Method"`), `.method` blocks for `.smali`; `fs.callers` groups references by enclosing function & skips definitions/comments. |
| Jumping from grep hits to enclosing functions / slicing huge `.smali` or generated files | **`code_read` (`fs.grepFn`, `fs.symbols`, `fs.readFn`, `fs.readFnAt`)** | `fs.grepFn` deduplicates hits into full enclosing functions; `fs.readFn(path, ["foo", "bar"])` extracts a batch of methods in 1 parse pass (saves 5–10× tokens on huge read-only files). |
| Reading dropped bytes after truncation | **`code_read({ outputId, outputOffset })`** | Streams the next chunk from in-memory cache in ~1 ms without re-running the script. |
| **All text files (1 or many), mixed unknown-size files, or repo exploration** | **`code_read` (`fs.readSmart` / `fs.readMany` / parallel `code_read`)** | Use `fs.readMany` for `<=8KB` or JS-side filtering; for `>8KB` of full files, split into parallel `code_read` calls in the **same turn** (each gets ~9.6 KB; avoids `outputId` paging). |
| **Multi-pattern cross-repo audits (2+ regexes)** | **`code_read` (`fs.grepMany(patterns, globOrDir?, opts?)`)** | Single-pass parallel walk & file scan across all patterns at once (`{ ignoreCase, flags }`, `.totalHits`, `.truncated`). |
| **Inspecting persistent REPL variables** | **`code_read` / `code_exec` (`session.vars()`, `session.info()`)** | Lists bound user variable names/types without dumping values (enable default persistence with `-default-session` / `CODE_MODE_DEFAULT_SESSION`). |
| **Large files** or huge `.smali`/generated reference files | **`code_read` (`fs.readSmart`, `fs.symbols`, `fs.readFn`, `fs.grepFn`)** | Outlines or slices only target functions instead of dumping 800-line chunks. |
| **All text-file edits and file creation (1 or many files)** | **`code_exec` (`fs.edit` / `fs.replaceAll` / `fs.editLines` / `fs.write`, `diffMode: "stat"` or `"none"`)** | Batches related cross-file edits into 1 atomic turn with rollback on mismatch + `{ wholeWord, all, expectCount, maxReplacements }` guards + `dryRun: true` previews. |
| **Builds, linters, full test suites, dev servers, and worktree git commands** | **Native `run_command` (default)** | Runs visibly/asynchronously without blocking inside an MCP call. |
| **Short, filtered verification scripts or fast single-turn edit+verify checks** | **`code_exec` (`sh.run` / `sh.check`, optional)** | Keeps compact, bounded verification output in one turn; never use for long builds, full test suites, or dev servers. |
| Binary/media attachments (images, PDFs, audio, video) or MCP tool schema files | **Native `read_file`** | `code_read` is text-only; use native `read_file` for non-text media, MCP schemas, or when `code-mode` MCP is unavailable. |
| Out-of-jail edits, unavailable MCP, or escaping fallback | **Native `edit_file` / `write_file`** | Clean fallback when `code-mode` MCP is unavailable, target is outside workspace jail, or a `code_exec` edit hits escaping friction. |
| Multi-agent fan-out requiring LLM judgment per item | **`run_workflow`** | See the `run-workflow` skill. |

*(Fallback: if the `code-mode` MCP server is unavailable in the current session, use `python3 - <<'EOF'` via `run_command` with the same filter-locally principles.)*

## Core Rules

1. **Full Code Mode Policy: `code_read` for Reads, Atomic `code_exec` for Edits, Tiered Shell (`run_command` Default)**
   - Default to `code_read` for all text-file reading, discovery, cross-file `grep`/`grepFn`/`findSymbol`/`callers`, large files (`fs.readSmart`, `fs.symbols`, `fs.readFn`, `fs.readFnAt`), read-only `git.*`, and `zip.*`. `cwd` is sticky per `sessionId` and across calls after the first use.
   - **Batch discovery and reads into 1–2 `code_read` scripts — never issue sequential 1-file-per-turn `code_read` calls** (each extra LLM step re-reads cached prompt context). Use `fs.glob` (not `fs.list`).
   - Default to `code_exec` (`fs.edit`, `fs.replaceAll`, `fs.editLines`, `fs.write`, `diffMode: "stat"` or `"none"`) for all text-file edits and file creation, batching related cross-file edits into an atomic call. Use unique surrounding context, `fs.editLines(..., { expectStart, expectEnd })`, or array `.join("\n")` to avoid duplicate-match rollbacks or escaping retries — and split huge production + test edits into separate smaller `code_exec` calls (or preview with `dryRun: true`) so one mismatch never forces re-emitting a 50 KB script.
   - **Tiered shell policy:** default to native `run_command` for builds, linters, full test suites, dev servers, and worktree git commands so long-running processes run visibly/asynchronously without blocking inside an MCP call; scope `code_exec` `sh.run` / `sh.check` to short, filtered verification scripts or single-turn edit-and-verify loops where output stays compact.
   - Use native `read_file` only for binary/media files (images, PDFs, audio, video), MCP tool schema files, or when `code-mode` MCP is unavailable; fallback to native `edit_file` / `write_file` only when `code-mode` MCP is unavailable, outside the workspace jail, or after an escaping retry.

2. **Stay Under ~9.6 KB Plain-Text Stdout (Hard Cap 10,000 B — Avoid Host Spillover)**
   - Keep raw file contents, full search hits, and verbose command logs in JS variables.
   - Print only concise, structured signal (`file:line`, counts, symbols, matched functions, failing test names) so the MCP response stays inline.
   - Return objects directly (avoid `JSON.stringify(..., null, 2)`), use `fs.readLines(path)` for whole numbered files instead of hand-numbered loops, and prefer `fs.readSmart(pathOrArr)` over concatenating multiple raw `fs.read(path, 1, 200)` dumps (which overflow 9.6 KB and drop middle sections/methods); if truncation reports missed sections/symbols, paginate via `code_read({ outputId, outputOffset })` or target them with `fs.readFn` before editing.
   - For **huge read-only reference, disassembled (`.smali`), or generated files**, outline with `fs.readSmart(path)` / `fs.symbols(path)` and extract only target methods via `fs.readFn(path, ["foo", "bar"])` or `fs.grepFn(...)` (saves 5–10× tokens).
   - Use `diffMode: "stat"` or `"none"` when running scripted edits.

3. **Write Clean Sync Goja JS (Template Literals, `sh.tmpFile`, & Built-In Filters)**
   - **Goja ES6:** supports `Promise`/`Promise.all` and `async`/`await` inside `async` functions (settling synchronously with no event loop/timers), but no top-level `await` or `import`/`export`; prefer Go-parallel `fs.readMany`, `fs.grepMany`, `sh.parallel`, and `sh.checkAll`. Always call `fs.*` (no bare `grep`/`read` globals). Use `fs.exists(path)` to check file/dir existence. `fs.grep(re, globOrDir?, { ignore: ['**/*_test.go'], ignoreCase?, flags?, maxHits? })` accepts bare directory paths (e.g. `"cmd/realbot"`, `"."`) and returns `[{file,line,text}]` (use `h.file`, not `h.path`). `fs.readLines(p, s?, e?)` returns a **numbered string** (whole file when `s`/`e` are omitted). `fs.edit` supports `(p, target, rep, opts?)`, `(p, { target, replacement }, opts?)`, and `(p, [{ target, replacement }], opts?)` (with `old`/`new` and `find`/`replace` aliases, plus `{ all: true }` as an alias for `replaceAll: true`; or use `fs.replaceAll(pathOrPaths, target, rep, opts?)`, which accepts a single path or path array, defaulting `{ replaceAll: true, optional: true }` for arrays and returning `{ ok, changed, dryRun, filesScanned, filesChanged, totalOccurrences, files, errors? }`). `sh.check(cmdString, optsOrRe?)` takes a single shell command string, never an args array. Host helpers validate `opts` objects strictly and throw a `TypeError` on unknown option keys (listing valid keys). In linked/detached git worktrees, use `run_command` for `git status`/`git diff` (`.git` metadata lives outside the worktree).
   - For Go files (full of `` `json:"..."` `` struct tags), Markdown, or TS/JS blocks with backticks/`${...}`, pass raw text via `code_exec`'s top-level `vars: { a: "..." }` + `fs.write("path/to/file.go", vars.a)` (avoids `/` in JSON map keys) or `files: { "path.go": "..." }` (auto-staged atomically with `dryRun`/`diffMode` support; rejects paths with literal `"` or control chars) instead of escaping template literals.
   - Goja also supports ES6 **template literals** (`` `...` ``) and `String.raw` (`` String.raw`...` ``) for inline snippets.
   - When running a temporary Python/Java/shell script in `code_exec`, pass it via `sh.run("python3 -", { stdin: src, head: 30, print: true })` or `var f = sh.tmpFile("Check.java", src)` (auto-cleaned `$TMPDIR` dir—works on Termux without `/tmp` permission errors) instead of escaping quotes in bash.

4. **Avoid Filter Blind Spots & Keyhole Reading**
   - When auditing a feature (e.g., multiplayer, performance, auth), scan callers and UI/renderer/state consumers—not just files matching narrow filename keywords.
   - Before editing a function, use `fs.readSmart(path)` (for small files), `fs.readFn(path, symbol)` / `fs.readFnAt(path, line)` (returns the entire enclosing function body with 1-based line numbers + ±2 lines of context), or `fs.readLines(path, start, end)`—never keyhole-slice just 10 lines around a grep hit, which can hide nearby declarations/TDZ or hardcoded constants.

5. **Strict Verification After Edits**
   - Default to native `run_command` for builds, linters, full test suites, dev servers, and worktree git commands after edits so long-running processes stay visible/async (include a live smoke test if syntax-only checks like `node --check` can miss `no-undef` bugs).
   - **When using optional fast, bounded `sh.check()` checks inside `code_exec`, store and print every result to keep summaries clear** (`var b = sh.check(...); var t = sh.check(...); print("build:", b.ok, b.code, "test:", t.ok, t.code)`). Failed checks are automatically recorded in the failed-check ledger and always surfaced in annotations, `sh.check`/`sh.checkAll` results also expose non-enumerable `.stdout`, `.stderr`, and lazy `.output`/`.out`, and `sh.run` results expose non-enumerable `.out` as an alias for `.output`.

## `code_read` / `code_exec` Quick Patterns

### 1. Grep + Enclosing Functions in One Line (Zero Follow-Up Read)
```javascript
var fns = fs.grepFn(/syncLobby|buildMesh/, "**/*.{js,mjs,ts}", { maxFns: 6 });
fns.forEach(function(fn) {
  if (out.remaining() < 600) return;
  print("=== " + fn.file + " :: " + (fn.symbol || "top-level") + " (" + fn.startLine + "-" + fn.endLine + ", hits=" + fn.hitLines.join(",") + ") ===");
  print(fn.text);
});
```

### 2. Outline & Batch-Slice a Huge File (e.g. `.smali` or Large Module)
```javascript
var syms = fs.symbols("smali/com/app/Billing.smali");
print(syms.map(s => `${s.name}${s.signature || ""} (${s.line}-${s.endLine})`).join("\n"));

// Batch-extract only the target methods in a single parse pass:
var fns = fs.readFn("smali/com/app/Billing.smali", ["<init>", "isPremium", "verify(Ljava/lang/String;)Z"]);
fns.forEach(fn => print(`=== ${fn.symbol}${fn.signature || ""} ===\n${fn.text}`));
```

### 3. Read-Only Git History & APK/JAR Archive Inspection
```javascript
print(git.log({ n: 5, stat: true }));
print(git.show("HEAD", { stat: true, maxLines: 40 }));

var xmls = zip.list("app.apk", "**/*.xml");
print("xml entries:", xmls.length);
print(zip.grep("app.jar", /Main-Class|Version/, "META-INF/**"));
```

### 4. Optional Fast Check: Filtered Shell Execution & Auto-Cleaned Temp Scripts (`code_exec`)
```javascript
// Optional fast-check workflow for short, bounded scripts (default to native run_command for long builds/full test suites):
var f = sh.tmpFile("Check.java", `
public class Check {
  public static void main(String[] args) {
    System.out.println("ok");
  }
}
`);
var r = sh.run(`javac "${f}" && java -cp "${sh.tmpDir()}" Check`, { tail: 20, print: true });
```

### 5. Optional Fast Check: Distilled Verification (`code_exec`, compact checks only)
```javascript
// Optional fast-check workflow for short, targeted checks (default to native run_command for full builds/test suites):
// Note: sh.check/sh.checkAll results also expose non-enumerable .stdout, .stderr, and lazy .output/.out (and sh.run exposes non-enumerable .out) when raw streams are needed.
var b = sh.check("npm run typecheck");
var t = sh.check("npm test -- src/config.test.ts");
print("build ok=" + b.ok + " code=" + b.code + " | test ok=" + t.ok + " code=" + t.code + " fails=" + t.matchCount);
t.matches.slice(0, 20).forEach(function(l) { print("  " + l); });
if (!b.ok) print("build tail:\n" + b.tail.join("\n"));
```

### 6. Optional Fast Check: Single-Turn Edit + Verify (`code_exec` with `diffMode: "stat"`)
```javascript
// Optional fast-check workflow when verification is quick and output stays compact (default to native run_command for full test suites):
fs.edit("src/config.ts", "timeout: 5000", "timeout: 15000");
fs.editLines("src/handler.ts", 42, 68, replacementBlock, {
  expectStart: "export function handle(",
  expectEnd: "}"
});
// Staged edits auto-commit before sh.check runs:
var t = sh.check("npm test -- src/handler.test.ts");
print("test ok=" + t.ok + " code=" + t.code + " fails=" + t.matchCount);
if (!t.ok) t.matches.slice(0, 20).forEach(l => print("  " + l));
```

### 7. Dry-Run Bulk Refactor Preview
```javascript
var files = fs.glob("src/**/*.ts", { ignore: ["**/*.d.ts"] });
// Array mode defaults optional:true (skips non-matching files) and returns a batch summary:
var r = fs.replaceAll(files, "oldSymbol", "newSymbol", { wholeWord: true, maxReplacements: 20 });
print("would modify " + r.filesChanged + "/" + r.filesScanned + " files (" + r.totalOccurrences + " occurrences)");
```

### 8. Smart Read & Single-Pass Batch Search/Read
```javascript
// Small files print with full 1-based line numbers; large files auto-outline within budget:
print(fs.readSmart(["src/a.ts", "src/b.ts", "src/large.ts"]));

// Single-pass multi-pattern grep (supports { ignoreCase, flags }) -> [{ pattern, count, truncated, hits: [{ file, line, text }] }]
var g = fs.grepMany([/foo/, "bar"], "{cmd,internal}/**/*.go", { ignore: ["**/*_test.go"], ignoreCase: true });
g.forEach(p => { print(`[${p.pattern}] (${p.count})`); p.hits.forEach(h => print(`${h.file}:${h.line}: ${h.text}`)); });

// Parallel multi-file read for <=8KB total or JS-side filtering (for >8KB full files, issue parallel code_read calls in the same turn):
var rf = fs.readMany(["a.go", { path: "b.go", startLine: 1, endLine: 60, numbered: true }]);
```
