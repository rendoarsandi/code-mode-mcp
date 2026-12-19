---
name: code-mode
description: >-
  Default Code Mode workflow for multi-step tasks (coding, debugging,
  refactoring, audits, multi-file search, and builds/tests) powered by the
  `code-mode` MCP (`code_read` / `code_exec`) for batching multi-file searches,
  audits, reads, and noisy test/build runs into a single sandboxed JS call,
  and executing atomic edits, large line-range replacements, and edit+verify
  loops in a single turn (with `diffMode: 'stat'` or `'none'`) to minimize
  LLM round-trips and tokens.
---

# Code Mode

Use this workflow **by default for multi-step tasks** (coding, debugging, refactoring, codebase audits, multi-file discovery, and test/build verification). It replaces sequential, turn-by-turn search/read/test loops with **script-first orchestration** via the `code-mode` MCP server (`code_read` / `code_exec`), including atomic edits and single-turn edit+verify loops via `code_exec`.

## Tool Split

| Task | Tool to Use | Why |
| :--- | :--- | :--- |
| Multi-file discovery, `glob`, `grep`, audits, dependency tracing | **`code-mode` MCP (`code_read`)** | Strictly read-only (zero write/shell blast radius); parallel scanning in 1 call (~1–40 ms). |
| Git history, commit diffs, & working-tree checks | **`code_read` (`git.status`, `git.diff`, `git.log`, `git.show`)** | Strictly read-only & auto-approvable; avoids spawning `code_exec` + `sh.run("git ...")`. |
| Inspecting APK / JAR / ZIP archives | **`code_read` (`zip.list`, `zip.read`, `zip.grep`)** | Go-native read-only archive inspection in milliseconds—no throwaway Python/Java scripts needed. |
| Finding definitions & callers across a whole repo | **`code_read` (`fs.findSymbol`, `fs.callers`)** | Uses Go AST for `.go` (supports `"(*Type).Method"`), `.method` blocks for `.smali`; `fs.callers` groups references by enclosing function & skips definitions/comments. |
| Jumping from grep hits to enclosing functions / slicing huge `.smali` or generated files | **`code_read` (`fs.grepFn`, `fs.symbols`, `fs.readFn`, `fs.readFnAt`)** | `fs.grepFn` deduplicates hits into full enclosing functions; `fs.readFn(path, ["foo", "bar"])` extracts a batch of methods in 1 parse pass (saves 5–10× tokens on huge read-only files). |
| Reading dropped bytes after truncation | **`code_read({ outputId, outputOffset })`** | Streams the next chunk from in-memory cache in ~1 ms without re-running the script. |
| **All text files (1 or many), mixed unknown-size files, or repo exploration** | **`code_read` (`fs.readSmart(pathOrArr)` / `fs.readLines`)** | Auto-reads small files in full (numbered) and auto-outlines large files within inline budget in 1–2 batched calls; `cwd` is sticky after first use. |
| **Large files** or huge `.smali`/generated reference files | **`code_read` (`fs.readSmart`, `fs.symbols`, `fs.readFn`, `fs.grepFn`)** | Outlines or slices only target functions instead of dumping 800-line chunks. |
| **All text-file edits and file creation (1 or many files)** | **`code_exec` (`fs.edit` / `fs.editLines` / `fs.write`, `diffMode: "stat"` or `"none"`)** | Batches related cross-file edits into 1 atomic turn with rollback on mismatch + `{ wholeWord, expectCount, maxReplacements }` guards + `dryRun: true` previews. |
| **Builds, linters, test suites, dev servers, and shell commands** | **Native `run_command`** | Runs visibly/asynchronously without blocking inside an MCP call. |
| Binary/media attachments (images, PDFs, audio, video) or MCP tool schema files | **Native `read_file`** | `code_read` is text-only; use native `read_file` for non-text media, MCP schemas, or when `code-mode` MCP is unavailable. |
| Out-of-jail edits, unavailable MCP, or escaping fallback | **Native `edit_file` / `write_file`** | Clean fallback when `code-mode` MCP is unavailable, target is outside workspace jail, or a `code_exec` edit hits escaping friction. |
| Multi-agent fan-out requiring LLM judgment per item | **`run_workflow`** | See the `run-workflow` skill. |

*(Fallback: if the `code-mode` MCP server is unavailable in the current session, use `python3 - <<'EOF'` via `run_command` with the same filter-locally principles.)*

## Core Rules

1. **Full Code Mode Policy: `code_read` for Reads, Atomic `code_exec` for Edits, Native `run_command` for Shell/Tests**
   - Default to `code_read` for all text-file reading, discovery, cross-file `grep`/`grepFn`/`findSymbol`/`callers`, large files (`fs.readSmart`, `fs.symbols`, `fs.readFn`, `fs.readFnAt`), read-only `git.*`, and `zip.*`. `cwd` is sticky per `sessionId` and across calls after the first use.
   - **Batch discovery and reads into 1–2 `code_read` scripts — never issue sequential 1-file-per-turn `code_read` calls** (each extra LLM step re-reads cached prompt context). Use `fs.glob` (not `fs.list`).
   - Default to `code_exec` (`fs.edit`, `fs.editLines`, `fs.write`, `diffMode: "stat"` or `"none"`) for all text-file edits and file creation, batching related cross-file edits into an atomic call. Use unique surrounding context, `fs.editLines(..., { expectStart, expectEnd })`, or array `.join("\n")` to avoid duplicate-match rollbacks or escaping retries — and split huge production + test edits into separate smaller `code_exec` calls (or preview with `dryRun: true`) so one mismatch never forces re-emitting a 50 KB script.
   - Always use native `run_command` for builds, linters, test suites, dev servers, and shell commands so long-running commands run visibly/asynchronously without blocking inside an MCP call.
   - Use native `read_file` only for binary/media files (images, PDFs, audio, video), MCP tool schema files, or when `code-mode` MCP is unavailable; fallback to native `edit_file` / `write_file` only when `code-mode` MCP is unavailable, outside the workspace jail, or after an escaping retry.

2. **Stay Under ~9.2 KB Plain-Text Stdout (Avoid MCP Spillover)**
   - Keep raw file contents, full search hits, and verbose command logs in JS variables.
   - Print only concise, structured signal (`file:line`, counts, symbols, matched functions, failing test names) so the MCP response stays inline.
   - Prefer `fs.readSmart(pathOrArr)` over concatenating multiple raw `fs.read(path, 1, 200)` dumps (which overflow 9 KB and drop middle sections/methods); if truncation reports missed sections/symbols, paginate via `code_read({ outputId, outputOffset })` or target them with `fs.readFn` before editing.
   - For **huge read-only reference, disassembled (`.smali`), or generated files**, outline with `fs.readSmart(path)` / `fs.symbols(path)` and extract only target methods via `fs.readFn(path, ["foo", "bar"])` or `fs.grepFn(...)` (saves 5–10× tokens).
   - Use `diffMode: "stat"` or `"none"` when running scripted edits.

3. **Write Clean Sync Goja JS (Template Literals, `sh.tmpFile`, & Built-In Filters)**
   - **Sync Goja ES6 only:** no `async`/`await`, `Promise`, or `import`/`export`. Always call `fs.*` (no bare `grep`/`read` globals). `fs.grep(re, globOrDir?, { ignore: ['**/*_test.go'], maxHits? })` accepts bare directory paths (e.g. `"cmd/realbot"`, `"."`) and returns `[{file,line,text}]` (use `h.file`, not `h.path`). `fs.readLines(p, s, e)` returns a **numbered string** (not an array). `fs.edit(p, [{target, replacement}])` also accepts `old`/`new` and `find`/`replace` aliases. In linked/detached git worktrees, use `run_command` for `git status`/`git diff` (`.git` metadata lives outside the worktree).
   - For Go files (full of `` `json:"..."` `` struct tags), Markdown, or TS/JS blocks with backticks/`${...}`, pass raw text via `code_exec`'s top-level `vars: { a: "..." }` + `fs.write("path/to/file.go", vars.a)` (avoids `/` in JSON map keys) or `files: { "path.go": "..." }` (auto-staged atomically with `dryRun`/`diffMode` support; rejects paths with literal `"` or control chars) instead of escaping template literals.
   - Goja also supports ES6 **template literals** (`` `...` ``) and `String.raw` (`` String.raw`...` ``) for inline snippets.
   - When running a temporary Python/Java/shell script in `code_exec`, pass it via `sh.run("python3 -", { stdin: src, head: 30, print: true })` or `var f = sh.tmpFile("Check.java", src)` (auto-cleaned `$TMPDIR` dir—works on Termux without `/tmp` permission errors) instead of escaping quotes in bash.

4. **Avoid Filter Blind Spots & Keyhole Reading**
   - When auditing a feature (e.g., multiplayer, performance, auth), scan callers and UI/renderer/state consumers—not just files matching narrow filename keywords.
   - Before editing a function, use `fs.readSmart(path)` (for small files), `fs.readFn(path, symbol)` / `fs.readFnAt(path, line)` (returns the entire enclosing function body with 1-based line numbers + ±2 lines of context), or `fs.readLines(path, start, end)`—never keyhole-slice just 10 lines around a grep hit, which can hide nearby declarations/TDZ or hardcoded constants.

5. **Strict Verification After Edits**
   - Prefer native `run_command` to run builds, linters, and test suites after edits so long-running processes stay visible/async (include a live smoke test if syntax-only checks like `node --check` can miss `no-undef` bugs).
   - **If using `sh.check()` inside `code_exec`, never drop return values:** when running multiple checks in one `code_exec` call, always store and print every result (`var b = sh.check(...); var t = sh.check(...); print("build:", b.ok, b.code, "test:", t.ok, t.code)`). Bare `sh.check('npm run build'); sh.check('npm test');` only returns the last expression and silently masks earlier failures.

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

### 4. Filtered Shell Execution & Auto-Cleaned Temp Scripts (`code_exec`)
```javascript
var f = sh.tmpFile("Check.java", `
public class Check {
  public static void main(String[] args) {
    System.out.println("ok");
  }
}
`);
var r = sh.run(`javac "${f}" && java -cp "${sh.tmpDir()}" Check`, { tail: 20, print: true });
```

### 5. Distilled Test & Build Verification
```javascript
var b = sh.check("npm run build");
var t = sh.check("npm test");
print("build ok=" + b.ok + " code=" + b.code + " | test ok=" + t.ok + " code=" + t.code + " fails=" + t.matchCount);
t.matches.slice(0, 20).forEach(function(l) { print("  " + l); });
if (!b.ok) print("build tail:\n" + b.tail.join("\n"));
```

### 6. Single-Turn Edit + Verify (`code_exec` with `diffMode: "stat"`)
```javascript
fs.edit("src/config.ts", "timeout: 5000", "timeout: 15000");
fs.editLines("src/handler.ts", 42, 68, replacementBlock, {
  expectStart: "export function handle(",
  expectEnd: "}"
});
// Staged edits auto-commit before sh.check runs:
var t = sh.check("npm test");
print("test ok=" + t.ok + " code=" + t.code + " fails=" + t.matchCount);
if (!t.ok) t.matches.slice(0, 20).forEach(l => print("  " + l));
```

### 7. Dry-Run Bulk Refactor Preview
```javascript
var files = fs.glob("src/**/*.ts", { ignore: ["**/*.d.ts"] });
var touched = 0;
files.forEach(function(f) {
  var r = fs.edit(f, "oldSymbol", "newSymbol", { optional: true, replaceAll: true, wholeWord: true, maxReplacements: 20 });
  if (r.changed) touched++;
});
print("would modify " + touched + " files");
```

### 8. Smart Read (Small Files in Full, Large Files Auto-Outlined)
```javascript
// Small files print with full 1-based line numbers; large files auto-outline within budget:
print(fs.readSmart(["src/a.ts", "src/b.ts", "src/large.ts"]));
```
