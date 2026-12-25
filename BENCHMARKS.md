# code-mode-mcp Benchmarks

Live apples-to-apples detached `git worktree` A/B benchmarks executed with `code-mode-bench worktree` on **`Poly-Bot`** (`ef24edff`, 418 `.go` files / ~204K LOC) using `agy` (`--output-format stream-json`) for exact model-billed token telemetry.

Every arm runs on a fresh detached git worktree pinned to the exact same commit SHA, model, effort, and task prompt, with automated `-verify` grading and arm-compliance checks. All temporary worktrees are cleaned up after each arm.

## 1. Deterministic Offline Accuracy Suite (`./bin/code-mode-bench offline`)

- **Tool Accuracy:** **10/10 PASS** (`avg F1 = 1.000`)
  - `fs.symbols` (Go AST: 33/33, TS/Py/Rust/Smali: 13/13)
  - `fs.readFn`, `fs.readFnAt`, `fs.findSymbol`, `fs.callers` (decoy/comment filtering: tp=4, fp=0, fn=0), `fs.grepFn`, `fs.edit` atomic rollback, high-fanout (`grepMany>=70`, `callers>=35`, `replaceAll[]`), and envelope compaction (pretty-JSON + `<=10KB` hard cap)
- **Simulated Target Scenarios:** **91.3%** payload token savings (`30,469 -> 2,660` est. tokens) | **80.8%** cumulative multi-turn prompt savings (`116,477 -> 22,365` est. tokens)

## 2. Live A/B Results — `gemini-helium-medium` (`medium`, Low → High Refactor Suite)

Executed on **`Poly-Bot`** (`c0bd11e6`) comparing `native` vs. `codemode` **before** (`46cea38`) and **after** compact `<n>: ` line prefixes, unescaped plain-text multiline map rendering, default `diffMode: "stat"`, `fs.list`/`fs.glob` `maxDepth`, deduplicated truncation footers, and slimmed `SKILL.md` (16.5 KB -> 3.4 KB).

**9/9 PASS** (`score = 1.00`, `100%` arm compliant, zero tool errors).

| Task | Arm | Steps | Calls | Uncached In | Cache Read | Total Prompt | Out (Think) | Billed (1:0:1) | W(1:0.1:1) | W(1:0.25:1) | Time |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| **T1 Low** (`polybot-low-levels`: `levels.go` helpers + tests) | `native` | 5 | 6 | 29,469 | 89,313 | 118,782 | **3,295** (487) | **32,764** | 41,695 | 55,092 | **50.2s** |
| **T1 Low** (`polybot-low-levels`) | `codemode` (before) | 4 | **3** | **28,503** | 66,836 | **95,339** | 4,711 (777) | 33,214 | **39,898** | **49,923** | 52.2s |
| **T1 Low** (`polybot-low-levels`) | `codemode` (after) | 4 | **3** | 29,814 | **66,192** | 96,006 | 7,380 (1,333) | 37,194 | 43,813 | 53,742 | 52.6s |
| **T2 Med** (`polybot-med-redemption-mode`: 9-file rename + test) | `native` | 7 | 15 | 36,719 | 115,553 | 152,272 | 3,269 (666) | 39,988 | 51,543 | 68,876 | 63.4s |
| **T2 Med** (`polybot-med-redemption-mode`) | `codemode` (before) | 5 | 4 | **28,894** | 81,694 | 110,588 | 2,802 (687) | 31,696 | 39,865 | 52,120 | 62.4s |
| **T2 Med** (`polybot-med-redemption-mode`) | **`codemode` (after)** | **4** | **3** | 28,982 | **60,614** | **89,596 (-41.2%)** | **2,504** (558) | **31,486 (-21.3%)** | **37,547 (-27.2%)** | **46,640 (-32.3%)** | **50.5s (-20.3%)** |
| **T3 High** (`polybot-high-exchange-rename`: 29-file rename + build/test) | `native` | 6 | 4 | 31,037 | 97,808 | 128,845 | 2,828 (563) | 33,865 | 43,646 | 58,317 | 69.1s |
| **T3 High** (`polybot-high-exchange-rename`) | `codemode` (before) | **3** | **2** | **25,637** | **39,647** | **65,284 (-49.3%)** | **2,767** (520) | **28,404 (-16.1%)** | **32,369 (-25.8%)** | **38,316 (-34.3%)** | 65.2s |
| **T3 High** (`polybot-high-exchange-rename`) | **`codemode` (after)** | **3** | **2** | 26,628 | 40,234 | 66,862 (-48.1%) | 3,526 (805) | 30,154 (-11.0%) | 34,177 (-21.7%) | 40,212 (-31.0%) | **55.5s (-19.7%)** |
| **TOTAL (3 tasks)** | `native` | 18 | 25 | 97,225 | 302,674 | 399,899 | **9,392** | 106,617 | 136,884 | 182,286 | 182.8s |
| **TOTAL (3 tasks)** | `codemode` (before) | 12 | 9 | **83,034 (-14.6%)** | 188,177 (-37.8%) | 271,211 (-32.2%) | 10,280 | **93,314 (-12.5%)** | **112,132 (-18.1%)** | **140,358 (-23.0%)** | 179.8s (-1.6%) |
| **TOTAL (3 tasks)** | **`codemode` (after)** | **11** | **8** | 85,424 (-12.1%) | **167,040 (-44.8%)** | **252,464 (-36.9%)** | 13,410 | 98,834 (-7.3%) | 115,538 (-15.6%) | 140,594 (-22.9%) | **158.6s (-13.2%)** |

*(After vs. Before: `-6.9%` total prompt, `-11.2%` cache read, `12 -> 11` steps, `9 -> 8` calls, `-11.8%` wall time; interactive sessions loading `SKILL.md` additionally save ~3,300 tokens on Turn 1.)*

## 3. Live A/B Results — `gemini-helium-high` (`high`, v3)

Latest run after `sh.check` args-array guard, lossless `json.Compact` overflow compaction, `fs.callers` empty-field omission, single-object `fs.edit(path, { target, replacement }, opts?)`, `readLines(p, s?, e?)` docs, and the `9600/10000` B output cap.

**6/6 PASS** (`score = 1.00`, `100%` arm compliant, zero tool errors).

| Task | Arm | Steps | Calls | Uncached In | Cache Read | Total Prompt | Out (Think) | Billed (1:0:1) | W(1:0.1:1) | W(1:0.25:1) | Time |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| **Task 1** (`polybot-fee-small`: 1-file test + 2-symbol audit) | `native` | 4 | 5 | **31,813** | **68,579** | **100,392** | 12,030 (5,605) | **43,843** | **50,701** | **60,988** | 57.8s |
| **Task 1** (`polybot-fee-small`) | `codemode` | 4 | **4** | 32,909 | 69,946 | 102,855 (+2.5%) | **11,476** (5,904) | 44,385 (+1.2%) | 51,380 (+1.3%) | 61,872 (+1.4%) | **55.7s** |
| **Task 2** (`polybot-audit-5syms`: 5-symbol cross-package audit) | `native` | 5 | 8 | 36,468 | 92,549 | 129,017 | 8,345 (4,287) | 44,813 | 54,068 | 67,950 | 48.6s |
| **Task 2** (`polybot-audit-5syms`) | **`codemode`** | **3** | **2** | **24,813** | **35,752** | **60,565 (-53.1%)** | **6,875** (3,396) | **31,688 (-29.3%)** | **35,263 (-34.8%)** | **40,626 (-40.2%)** | **33.1s** |
| **Task 3** (`polybot-rename-13files`: 13-file / 24-hit rename + build/test) | `native` | 6 | 17 | 30,729 | 97,219 | 127,948 | **3,304** (888) | 34,033 | 43,755 | 58,338 | **57.3s** |
| **Task 3** (`polybot-rename-13files`) | **`codemode`** | **3** | **2** | **24,634** | **34,499** | **59,133 (-53.8%)** | 4,684 (3,113) | **29,318 (-13.9%)** | **32,768 (-25.1%)** | **37,943 (-35.0%)** | 57.7s |
| **TOTAL (3 tasks)** | `native` | 15 | 30 | 99,010 | 258,347 | 357,357 | 23,679 | 122,689 | 148,524 | 187,276 | 163.6s |
| **TOTAL (3 tasks)** | **`codemode`** | **10** | **8** | **82,356 (-16.8%)** | **140,197 (-45.7%)** | **222,553 (-37.7%)** | **23,035 (-2.7%)** | **105,391 (-14.1%)** | **119,411 (-19.6%)** | **140,440 (-25.0%)** | **146.4s (-10.5%)** |

*(Weighted cost columns apply cache-read weights of `0.1x` and `0.25x` relative to uncached input and output tokens; `Billed (1:0:1)` is `Uncached In + Out`.)*

## 4. Iteration Progression Across Runs (3-Task Combined `codemode` vs `native`)

| Run | Model / Effort | Changes Tested | Steps (Nat -> CM) | Calls (Nat -> CM) | Total Prompt Delta | Uncached In Delta | Billed (1:0:1) Delta | W(1:0.1:1) Delta | W(1:0.25:1) Delta | Time Delta |
|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| **Baseline (pre-fix)** | `gemini-helium-xhigh` (`xhigh`) | Before `sh.check` / compaction / `9600`B / single-object `fs.edit` | `14 -> 11` | `32 -> 13` | `-24.4%` | `-10.4%` | `-8.0%` | `-11.5%` | `-15.1%` | `-6.1%` |
| **v1 (post-`sh.check`)** | `gemini-helium-high` (`high`) | Clear args-array guard in `sh.check`/`sh.run` + schema doc | `17 -> 11` | `49 -> 11` | `-46.5%` | `-30.0%` | `-25.0%` | `-30.3%` | `-35.2%` | `-20.2%` |
| **v2 (post-compaction)** | `gemini-helium-high` (`high`) | Lossless `json.Compact` + `fs.callers` omit empty + `readLines(p,s?,e?)` *(hit 2-arg `fs.edit` error on Task 1)* | `18 -> 13` | `33 -> 12` | `-32.0%` | `-14.2%` | `-10.8%` | `-16.3%` | `-21.3%` | `-8.7%` |
| **v3 (current `main`)** | `gemini-helium-high` (`high`) | Single-object `fs.edit` + `9600/10000` B cap | **`15 -> 10`** | **`30 -> 8`** | **`-37.7%`** | **`-16.8%`** | **`-14.1%`** | **`-19.6%`** | **`-25.0%`** | **`-10.5%`** |

### Hybrid Arm Note (v1 `gemini-helium-high` & XHigh)
- Before adding the compact API hint to `hybrid` in `bench/worktree_runner.go`, `hybrid` spent Step 1 reading `SKILL.md` and MCP tool schemas (`+20.4%` prompt / `+2.2%` billed vs `native` on XHigh).
- With the API hint added (v1 `gemini-helium-high`), `hybrid` flipped to **`-14.7%` prompt / `-16.2%` billed / `-15.7%` W(1:0.1:1) / `-12.7%` time** across the 3 tasks (`18` steps vs `17`, `15` calls vs `49`).

## 5. Key Empirical Findings

1. **Host (`agy`) `call_mcp_tool` inline cap is ~10 KB:** Probing `echo_size` via a temporary stdio MCP server showed `10,000 B` arrives inline while `11,000 B` (and `12K / 13.5K / 15K / 16K / 24K / 32K / 46K`) spill to disk (`output.txt`), unlike native `read_file` (46,080 B). Setting `defaultMaxOutByte = 9600` / `maxOutByteLimit = 10000` maximizes inline capacity while reserving 400 B for truncation/meta footers.
2. **Task-size crossover:** On tiny 1-file tasks (`Task 1`), `native` and `codemode` are effectively tied (`+1.2%` billed / `-3.6%` wall time in v3) once pretty-JSON overflow, empty caller fields, and 2-arg `fs.edit` retries are eliminated. On cross-package audits (`Task 2`) and 10+ file refactors (`Task 3`), `codemode` cuts total prompt tokens by **53–75%** and tool calls by **4–8.5x**.
3. **Cache hit % vs total cost:** Headline cache hit % can look lower on `codemode` (e.g., `59%` vs `72%` on Task 2) purely because Step 1 is always uncached (~16–16.5 KB cold prefix); Step 2+ consistently hits ~99–100% of the prior turn's prefix. Fewer turns beat a higher cache hit % on every cost metric.

## 6. Reproduce

```bash
go build -o bin/code-mode-mcp .
go build -o bin/code-mode-bench ./cmd/bench

# Offline accuracy suite
./bin/code-mode-bench offline

# Live worktree A/B (replace /path/to/repo with your target repo)
./bin/code-mode-bench worktree \
  -repo /path/to/repo \
  -ref HEAD \
  -model gemini-helium-high \
  -effort high \
  -arms native,codemode \
  -prompt "Audit all production callers of ..." \
  -verify "go test ./..."
```
