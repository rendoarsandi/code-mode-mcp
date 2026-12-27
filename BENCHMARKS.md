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

## 3. Live 3-Arm A/B Results — `gemini-helium-medium` (`medium`, Native vs. Code Mode vs. Hybrid)

Fresh Low → High refactor suite on **`Poly-Bot`** (`c0bd11e6`) using `code-mode-mcp` (`da486d7`).

**9/9 PASS** (`score = 1.00`, `100%` arm compliant).

| Task | Arm | Steps | Calls (Nat/CM) | Uncached In | Cache Read | Total Prompt | Out (Think) | Billed (1:0:1) | W(1:0.1:1) | W(1:0.25:1) | Time |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| **T1 Low** (`polybot-low-slug-helpers`: 2 files, helper extraction + tests) | `native` | 6 | 7 (7/0) | 58,657* | 85,978* | 144,635 | 5,696 (1,577) | 64,353* | 72,951* | 85,848* | 47.3s |
| **T1 Low** (`polybot-low-slug-helpers`) | **`codemode`** | **4** | **4 (0/4)** | **32,693** | **68,116** | **100,809** | **5,067** (2,012) | **37,760** | **44,572** | **54,789** | **31.9s** |
| **T1 Low** (`polybot-low-slug-helpers`) | `hybrid` | 6 | 6 (5/1) | 34,444 | 111,700 | 146,144 | 5,204 (2,000) | 39,648 | 50,818 | 67,573 | 48.0s |
| **T2 Med** (`polybot-med-timeframe-rename`: 9 files / 4 pkgs + tests) | `native` | 6 | 20 (20/0) | 34,490 | 111,629 | 146,119 | 4,390 (790) | 38,880 | 50,043 | 66,787 | 69.1s |
| **T2 Med** (`polybot-med-timeframe-rename`) | **`codemode`** | **3** | **2 (0/2)** | **25,638** | **39,095** | **64,733** | **3,052** (1,271) | **28,690** | **32,600** | **38,464** | **61.1s** |
| **T2 Med** (`polybot-med-timeframe-rename`) | `hybrid` | 7 | 15 (12/3) | 33,672 | 135,898 | 169,570 | 4,759 (1,289) | 38,431 | 52,021 | 72,406 | 79.2s |
| **T3 High** (`polybot-high-lockdatadir`: 16 files / 6 pkgs + build tags + `cmd/AGENTS.md`) | `native` | 6 | 19 (19/0) | 31,488 | 103,768 | 135,256 | 3,994 (1,301) | 35,482 | 45,859 | 61,424 | 84.9s |
| **T3 High** (`polybot-high-lockdatadir`) | **`codemode`** | **4** | **3 (0/3)** | **25,922** | **60,011** | **85,933** | **3,143** (1,272) | **29,065** | **35,066** | **44,068** | **65.3s** |
| **T3 High** (`polybot-high-lockdatadir`) | `hybrid` | 7 | 6 (3/3) | 34,798 | 121,726 | 156,524 | 3,413 (1,104) | 38,211 | 50,384 | 68,642 | 69.8s |
| **TOTAL (3 tasks)** | `native` (raw) | 18 | 46 (46/0) | 124,635 | 301,375 | 426,010 | 14,080 (3,668) | 138,715 | 168,852 | 214,059 | 201.4s |
| **TOTAL (3 tasks)** | `native` (cache-norm†) | 18 | 46 (46/0) | 98,463 | 327,547 | 426,010 | 14,080 (3,668) | 112,543 | 145,298 | 194,430 | 201.4s |
| **TOTAL (3 tasks)** | **`codemode`** | **11 (-38.9%)** | **9 (0/9)** | **84,253 (-14.4%†)** | **167,222 (-48.9%†)** | **251,475 (-41.0%)** | **11,262 (-20.0%)** | **95,515 (-15.1%†)** | **112,237 (-22.8%†)** | **137,320 (-29.4%†)** | **158.3s (-21.4%)** |
| **TOTAL (3 tasks)** | `hybrid` | 20 (+11.1%) | 27 (20/7) | 102,914 (+4.5%†) | 369,324 (+12.8%†) | 472,238 (+10.9%) | 13,376 (-5.0%) | 116,290 (+3.3%†) | 153,222 (+5.5%†) | 208,621 (+7.3%†) | 197.0s (-2.2%) |
| **T2 + T3 only** *(no cache miss)* | `native` | 12 | 39 (39/0) | 65,978 | 215,397 | 281,375 | 8,384 | 74,362 | 95,902 | 128,211 | 154.1s |
| **T2 + T3 only** *(no cache miss)* | **`codemode`** | **7** | **5 (0/5)** | **51,560 (-21.9%)** | **99,106 (-54.0%)** | **150,666 (-46.5%)** | **6,195 (-26.1%)** | **57,755 (-22.3%)** | **67,666 (-29.4%)** | **82,532 (-35.6%)** | **126.4s (-18.0%)** |
| **T2 + T3 only** *(no cache miss)* | `hybrid` | 14 | 21 (15/6) | 68,470 (+3.8%) | 257,624 (+19.6%) | 326,094 (+15.9%) | 8,172 (-2.5%) | 76,642 (+3.1%) | 102,404 (+6.8%) | 141,048 (+10.0%) | 149.0s (-3.3%) |

`* / †` Only `T1 native` step 11 experienced a provider prompt-cache eviction (`in=28,221, cache=0`); shifting `26,172` tokens (matching step 13's `cache=26,172`) to cache read yields the `†` comparison. All T2 and T3 runs had zero cache misses.

### Real Gemini 4 / Gemini Helium Pricing Re-Score

Global standard paid rates (`ai.google.dev` / Vertex AI) share a **`1 : 0.05 : 5`** ratio across Gemini 4 tiers (Hydrogen/Helium `$1.50 / $0.075 / $7.50` per 1M, Neon `$3.00 / $0.15 / $15.00`, Carbon `$4.00 / $0.20 / $20.00`) — implicit caching only, **95% cache-read discount (`0.05x`)**, and output/thinking at **`5x`** input. Starting **January 12, 2027**, cache writes move to **`1.25x`** base input (default 5-minute TTL, opt-out via `cache_control`) while cache reads stay `0.05x`.

| Slice | Pricing (`In/Write : CacheRead : Out`) | `native` | `codemode` | `hybrid` |
|---|---|---:|---:|---:|
| **All 3 tasks (raw)** | Current `1 : 0.05 : 5` | $0.3152 | **$0.2234 (-29.1%)** | $0.2824 (-10.4%) |
| **All 3 tasks (T1 cache-norm†)** | Current `1 : 0.05 : 5` | $0.2779 | **$0.2234 (-19.6%)** | $0.2824 (+1.6%) |
| **T2 + T3 only** *(no cache miss)* | Current `1 : 0.05 : 5` | $0.1780 | **$0.1312 (-26.3%)** | $0.1833 (+3.0%) |
| **All 3 tasks (T1 cache-norm†)** | Jan 12, 2027 `1.25 : 0.05 : 5`‡ | $0.3148 | **$0.2550 (-19.0%)** | $0.3210 (+2.0%) |
| **T2 + T3 only** *(no cache miss)* | Jan 12, 2027 `1.25 : 0.05 : 5`‡ | $0.2027 | **$0.1506 (-25.7%)** | $0.2090 (+3.1%) |

`‡` Upper bound treating all uncached input as cache writes, since `agy` stream-json does not separate cache-write vs. non-cached input tokens.

### Tool-Call & Diff Audit
- **`codemode`:** **0/9** failed calls, errors, truncations, or retries. On T3, `fs.replaceAll(..., { wholeWord: true })` preserved `TestLockDataDirTightensPermissiveDirectory` (14 changed lines in `lock_unix_test.go`), while `native` and `hybrid` also renamed the test function (16 lines).
- **`hybrid`:** 1 failed `code_read` call on T1 (`script:` instead of `code:`, retried on the next step); T2 and T3 also spent Turn 1 reading `code_read.json` / `code_exec.json` schemas, and T2 followed the 1–9 file `edit_file` cutoff instead of batching in `code_exec`.
- **`native`:** 1 `run_command` exit code `1` (empty output) on T1.

## 4. Live A/B Results — `gemini-helium-high` (`high`, v3)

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

## 5. Iteration Progression Across Runs (3-Task Combined `codemode` vs `native`)

| Run | Model / Effort | Changes Tested | Steps (Nat -> CM) | Calls (Nat -> CM) | Total Prompt Delta | Uncached In Delta | Billed (1:0:1) Delta | W(1:0.1:1) Delta | W(1:0.25:1) Delta | Time Delta |
|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| **Baseline (pre-fix)** | `gemini-helium-xhigh` (`xhigh`) | Before `sh.check` / compaction / `9600`B / single-object `fs.edit` | `14 -> 11` | `32 -> 13` | `-24.4%` | `-10.4%` | `-8.0%` | `-11.5%` | `-15.1%` | `-6.1%` |
| **v1 (post-`sh.check`)** | `gemini-helium-high` (`high`) | Clear args-array guard in `sh.check`/`sh.run` + schema doc | `17 -> 11` | `49 -> 11` | `-46.5%` | `-30.0%` | `-25.0%` | `-30.3%` | `-35.2%` | `-20.2%` |
| **v2 (post-compaction)** | `gemini-helium-high` (`high`) | Lossless `json.Compact` + `fs.callers` omit empty + `readLines(p,s?,e?)` *(hit 2-arg `fs.edit` error on Task 1)* | `18 -> 13` | `33 -> 12` | `-32.0%` | `-14.2%` | `-10.8%` | `-16.3%` | `-21.3%` | `-8.7%` |
| **v3 (current `main`)** | `gemini-helium-high` (`high`) | Single-object `fs.edit` + `9600/10000` B cap | **`15 -> 10`** | **`30 -> 8`** | **`-37.7%`** | **`-16.8%`** | **`-14.1%`** | **`-19.6%`** | **`-25.0%`** | **`-10.5%`** |

### Hybrid Arm Note (v1 `gemini-helium-high` & XHigh)
- Before adding the compact API hint to `hybrid` in `bench/worktree_runner.go`, `hybrid` spent Step 1 reading `SKILL.md` and MCP tool schemas (`+20.4%` prompt / `+2.2%` billed vs `native` on XHigh).
- With the API hint added (v1 `gemini-helium-high`), `hybrid` flipped to **`-14.7%` prompt / `-16.2%` billed / `-15.7%` W(1:0.1:1) / `-12.7%` time** across the 3 tasks (`18` steps vs `17`, `15` calls vs `49`).

## 6. Key Empirical Findings

1. **Host (`agy`) `call_mcp_tool` inline cap is ~10 KB:** Probing `echo_size` via a temporary stdio MCP server showed `10,000 B` arrives inline while `11,000 B` (and `12K / 13.5K / 15K / 16K / 24K / 32K / 46K`) spill to disk (`output.txt`), unlike native `read_file` (46,080 B). Setting `defaultMaxOutByte = 9600` / `maxOutByteLimit = 10000` maximizes inline capacity while reserving 400 B for truncation/meta footers.
2. **Task-size crossover:** On tiny 1-file tasks (`Task 1`), `native` and `codemode` are effectively tied (`+1.2%` billed / `-3.6%` wall time in v3) once pretty-JSON overflow, empty caller fields, and 2-arg `fs.edit` retries are eliminated. On cross-package audits (`Task 2`) and 10+ file refactors (`Task 3`), `codemode` cuts total prompt tokens by **53–75%** and tool calls by **4–8.5x**.
3. **Cache hit % vs total cost:** Headline cache hit % can look lower on `codemode` (e.g., `59%` vs `72%` on Task 2) purely because Step 1 is always uncached (~16–16.5 KB cold prefix); Step 2+ consistently hits ~99–100% of the prior turn's prefix. Fewer turns beat a higher cache hit % on every cost metric.
4. **Hardcoded sensitivity weights vs. Gemini 4 pricing:** Historical Sections 2–5 used `Billed (1:0:1)`, `W(1:0.1:1)`, and `W(1:0.25:1)`. Starting with Section 7, `code-mode-bench` reports `Raw (1:0:1)`, `Billed (1:0.05:1)` (95% cache-read discount), and `Gemini 4 (1:0.05:5)` (95% cache-read discount + `5x` output) directly.

## 7. Live `n=3` A/B Results — `gemini-helium-medium` (`medium`, Pure `native` vs. `codemode`)

Executed on **`Poly-Bot`** (`7bf46efe11`) after removing the `hybrid` arm, adding atomic `fs.append`, keeping declarative `edits[]` optional while steering `code_exec` back to flat JS `code` (eliminating silent `2x` tool-call regeneration on untyped `call_mcp_tool.Arguments`), inlining `code_read`/`code_exec` signatures in `WorktreeArmPrompt`, returning compact bulk-rename summaries, and updating `code-mode-bench` pricing columns to **`Raw (1:0:1)`**, **`Billed (1:0.05:1)`** (95% cache-read discount), and **`Gemini 4 (1:0.05:5)`** (95% cache-read discount + `5x` output). Also tracks `Agy Time (Agent/Tool)` and `Harness` time separately.

**18/18 PASS** (`score = 1.00`, `100%` arm compliant, zero tool errors, 3/3 trios won on every headline metric).

### Per-Task Means & Spread (`n=3` runs per task)

| Task | Arm | Steps | Calls | Uncached In | Cache Read | Total Prompt | Out (Think) | Raw (1:0:1) | Billed (1:0.05:1) | Gemini 4 (1:0.05:5) | Agy Time (Agent/Tool) | Total |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| **Low** (`polybot-low-fee-guard`) | `native` | 4 | 6 | 30,844 | 69,394 | 100,237 | 5,247 (1,670) | 36,090 | 39,560 | 60,547 | 38.3s (26.0/11.8) | 41.4s |
| **Low** (`polybot-low-fee-guard`) | **`codemode`** | **3 (-25.0%)** | **3 (-47.1%)** | **28,694 (-7.0%)** | **43,755 (-36.9%)** | **72,449 (-27.7%)** | **4,982 (-5.0%)** (1,751) | **33,677 (-6.7%)** | **35,864 (-9.3%)** | **55,794 (-7.9%)** | **32.8s (-14.3%)** (21.6/4.5) | **35.9s (-13.4%)** |
| **Med** (`polybot-med-taker-fee-rename`, 12 files / 4 pkgs) | `native` | 5 | 6 | 29,406 | 67,310 | 96,716 | 2,697 (728) | 32,103 | 35,469 | 46,257 | 48.4s (17.6/36.3) | 55.6s |
| **Med** (`polybot-med-taker-fee-rename`) | **`codemode`** | **2 (-57.1%)** | **1 (-84.2%)** | **22,009 (-25.2%)** | **16,992 (-74.8%)** | **39,001 (-59.7%)** | **787 (-70.8%)** (441) | **22,796 (-29.0%)** | **23,646 (-33.3%)** | **26,795 (-42.1%)** | **41.1s (-15.1%)** (9.8/24.1) | **49.0s (-11.9%)** |
| **High** (`polybot-high-fee-curve-rename`, 27 files / 6 pkgs) | `native` | 6 | 4 | 31,963 | 96,942 | 128,905 | 2,368 (729) | 34,330 | 39,177 | 48,648 | 48.3s (19.3/23.6) | 55.5s |
| **High** (`polybot-high-fee-curve-rename`) | **`codemode`** | **2 (-64.7%)** | **1 (-72.7%)** | **21,515 (-32.7%)** | **17,688 (-81.8%)** | **39,204 (-69.6%)** | **833 (-64.8%)** (469) | **22,348 (-34.9%)** | **23,233 (-40.7%)** | **26,565 (-45.4%)** | **38.4s (-20.5%)** (6.6/24.4) | **47.6s (-14.3%)** |

### Combined 3-Task Suite (`n=3` trios, Mean / Median / Range)

| Metric | `native` (mean/trio) | `codemode` (mean/trio) | Mean Delta | Median Delta | Range (3 trios) |
|---|---:|---:|---:|---:|---:|
| **LLM Steps** | 14 | 7 | **-51.2%** | -53.3% | `-53.3% .. -46.2%` |
| **Tool Calls** | 16 | 5 | **-68.1%** | -58.3% | `-79.2% .. -54.5%` |
| **Total Prompt** | 325,858 | 150,654 | **-53.8%** | -56.1% | `-56.3% .. -48.0%` |
| **Uncached In** | 92,213 | 72,218 | **-21.7%** | -23.3% | `-23.9% .. -17.6%` |
| **Cache Read** | 233,646 | 78,435 | **-66.4%** | -68.3% | `-68.6% .. -61.4%` |
| **Output (incl. think)** | 10,311 | 6,603 | **-36.0%** | -32.9% | `-44.9% .. -28.3%` |
| **Raw (`1:0:1`)** | 102,524 | 78,821 | **-23.1%** | -24.2% | `-26.3% .. -18.7%` |
| **Billed (`1:0.05:1`)** | 114,206 | 82,743 | **-27.5%** | **-29.0%** | `-30.7% .. -22.6%` |
| **Gemini 4 (`1:0.05:5`)** | 155,452 | 109,153 | **-29.8%** | **-29.9%** | `-34.7% .. -24.1%` |
| **Est. USD/trio** *(Helium `$1.50/$0.075/$7.50`)* | $0.2332 | $0.1637 | **-29.8%** | **-29.9%** | `-34.7% .. -24.1%` |
| **Agy Wall Time** | 135.1s | 112.4s | **-16.8%** | -14.2% | `-25.6% .. -9.9%` |
| *— Agent / Tool* | 62.9s / 71.7s | 37.9s / 53.0s | **-39.6% / -26.1%** | -38.6% / -13.9% | — |
| **Total (incl. harness)** | 152.6s | 132.5s | **-13.2%** | -10.2% | `-21.6% .. -7.1%` |

*(Only two single-run outliers across all 18 runs: `low-1` `Gemini 4` `+3.5%` from `+19.4%` output variance, and `med-1` `Agy Time` `+3.1%` from a `13.3s` final step vs. `~2.6s` on runs 2–3. Per-run ranges for `Billed (1:0.05:1)`: Low `-4.2%..-13.3%`, Med `-27.4%..-39.2%`, High `-37.3%..-43.9%`. Per-run ranges for `Gemini 4 (1:0.05:5)`: Low `+3.5%..-14.8%`, Med `-35.6%..-51.5%`, High `-42.7%..-47.2%`.)*

## 8. Reproduce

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
