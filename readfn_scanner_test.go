package main

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// legacyExtractSymbolsFromLines is a verbatim reference copy of the pre-optimization
// extractSymbolsFromLines + findBlockEnd + looksLikeMultilineMethod implementation
// used for differential testing against the single-pass linear scanner.
func legacyExtractSymbolsFromLines(rel string, lines []string) []symbolInfo {
	ext := strings.ToLower(filepath.Ext(rel))
	if ext == ".go" {
		if syms, ok := extractGoSymbolsAST(rel, strings.Join(lines, "\n")); ok {
			return syms
		}
	}
	if ext == ".smali" {
		return extractSmaliSymbols(lines)
	}
	isPy := ext == ".py"
	st := newBraceScanState(rel)
	var out []symbolInfo
	for i, line := range lines {
		atCode := st.atCodeLevel()
		if !isPy {
			st.scanLine(line)
		}
		if !atCode {
			continue
		}

		matched := false
		for _, spec := range symbolExtractors {
			if m := spec.re.FindStringSubmatch(line); len(m) == 2 {
				name := m[1]
				if !ignoredControlKeywords[name] {
					endIdx := legacyFindBlockEnd(rel, lines, i, isPy)
					out = append(out, symbolInfo{
						Name:    name,
						Kind:    spec.kind,
						Line:    i + 1,
						EndLine: endIdx + 1,
					})
				}
				matched = true
				break
			}
		}
		if !matched && !isPy {
			if m := multilineMethodStart.FindStringSubmatch(line); len(m) == 2 {
				name := m[1]
				if !ignoredControlKeywords[name] && legacyLooksLikeMultilineMethod(rel, lines, i) {
					endIdx := legacyFindBlockEnd(rel, lines, i, isPy)
					out = append(out, symbolInfo{
						Name:    name,
						Kind:    "method",
						Line:    i + 1,
						EndLine: endIdx + 1,
					})
				}
			}
		}
	}
	return out
}

func legacyLooksLikeMultilineMethod(rel string, lines []string, startIdx int) bool {
	st := newBraceScanState(rel)
	parenDepth := 0
	maxLook := min(startIdx+15, len(lines))
	for i := startIdx; i < maxLook; i++ {
		opened, _, pDelta := st.scanLine(lines[i])
		parenDepth += pDelta
		if parenDepth <= 0 {
			if opened > 0 {
				return true
			}
			trimmed := strings.TrimSpace(lines[i])
			if strings.HasSuffix(trimmed, ";") || strings.HasSuffix(trimmed, ",") {
				return false
			}
			if i+1 < maxLook && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "{") {
				return true
			}
			return false
		}
	}
	return false
}

func legacyFindBlockEnd(rel string, lines []string, defIdx int, isPy bool) int {
	endIdx := defIdx
	if isPy {
		baseIndent := leadingIndent(lines[defIdx])
		for i := defIdx + 1; i < len(lines); i++ {
			trimmed := strings.TrimSpace(lines[i])
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				endIdx = i
				continue
			}
			if leadingIndent(lines[i]) <= baseIndent {
				break
			}
			endIdx = i
		}
		for endIdx > defIdx && strings.TrimSpace(lines[endIdx]) == "" {
			endIdx--
		}
		return endIdx
	}

	st := newBraceScanState(rel)
	depth := 0
	parenDepth := 0
	seenBrace := false
	for i := defIdx; i < len(lines); i++ {
		opened, delta, pDelta := st.scanLine(lines[i])
		parenDepth += pDelta
		if opened > 0 {
			seenBrace = true
		}
		depth += delta
		endIdx = i
		if seenBrace && depth <= 0 {
			break
		}
		if !seenBrace {
			if i == defIdx && parenDepth <= 0 {
				trimmed := strings.TrimSpace(lines[i])
				if strings.HasSuffix(trimmed, ";") {
					return defIdx
				}
			}
			if i >= defIdx+15 || (i > defIdx && parenDepth <= 0 && i >= defIdx+2) {
				trimmed := strings.TrimSpace(lines[i])
				if !strings.HasSuffix(trimmed, "{") && !strings.HasSuffix(trimmed, "=>") && !strings.HasSuffix(trimmed, ":") {
					return defIdx
				}
			}
		}
	}
	return endIdx
}

func TestExtractSymbolsDifferential(t *testing.T) {
	cases := []struct {
		name string
		rel  string
		src  string
	}{
		{
			name: "TypeScript class with modifiers, generics, interfaces, and exported consts",
			rel:  "src/engine.ts",
			src: `import { Vec3 } from "./math";

export interface Renderable {
  draw(ctx: CanvasRenderingContext2D): void;
}

export const MAX_CHUNKS = 256;
export const DEFAULT_CONFIG = {
  lod: 3,
  shadows: true,
};

export const makeVec = (x: number, y: number): Vec3 => ({ x, y, z: 0 });
const square = (n: number) => n * n;
const noSemiArrow = (n: number) =>
  n + 1

export abstract class ChunkEngine implements Renderable {
  private readonly cache = new Map<string, number>();

  constructor(private seed: number) {
    if (seed < 0) {
      throw new Error("negative seed");
    }
  }

  public async buildMesh<T extends number>(
    cx: number,
    cz: number,
    options?: {
      scale: T;
    },
  ): Promise<void> {
    const helper = (v: number) => {
      return v * 2;
    };
    for (let i = 0; i < 10; i++) {
      helper(i);
    }
  }

  // Call that looks like multiline start but ends with semicolon
  private init(): void {
    this.cache.clear();
    someCall(
      1,
      2,
    );
  }

  get size(): number {
    return this.cache.size;
  }

  nextLineBrace(
    a: number,
    b: number,
  )
  {
    return a + b;
  }

  static handlers = {
    onTick: (dt: number) => {
      return dt * 1000;
    },
    onStop: function() {
      return false;
    },
  };
}

export default function bootstrap(name: string) {
  return new ChunkEngine(1);
}
`,
		},
		{
			name: "TypeScript nested closures and callbacks",
			rel:  "src/nested.ts",
			src: `export function outer(x: number) {
  const level1 = (a: number) => {
    function level2(b: number) {
      const level3 = async (c: number) => {
        return a + b + c + x;
      };
      return level3(3);
    }
    return level2(2);
  };
  return level1(1);
}
`,
		},
		{
			name: "TypeScript template literals, block comments, and JS regex literals",
			rel:  "src/lexical.ts",
			src: `/*
export function commentedOut() {
  return 1;
}
*/
export function withLexicalTraps(input: string) {
  const re1 = /function fake() { }/;
  const check = () => {
    return /\{[a-z]+\}/.test(input);
  };
  const tpl = ` + "`" + `
export function insideTemplate() {
  return "${check() ? ` + "`" + `{nested}` + "`" + ` : ` + "`" + `plain` + "`" + `}";
}
` + "`" + `;
  /* inline block comment with } */
  const escaped = ` + "`" + `\` + "`" + `still template {` + "`" + `;
  return tpl + escaped + String(re1);
}

export function afterTraps() {
  return true;
}
`,
		},
		{
			name: "Single-line arrows and expression fallbacks",
			rel:  "src/arrows.ts",
			src: `export const a = (x: number) => x + 1;
export const b = (x: number) =>
  x + 2
export const c = 123
const d = (x: number) => { return x; };
export function oneLiner() { return 42; }
export const trailingNoSemi = 99`,
		},
		{
			name: "Python indented blocks, nested defs, comments, and trailing blanks",
			rel:  "pkg/service.py",
			src: `# Module header
import os

class Worker:
    def __init__(self, name):
        self.name = name

    async def run(self, items):
        def inner(x):
            return x * 2

        # comment inside run
        return [inner(i) for i in items]

    def empty_body(self):

    def after_empty(self):
        return True

# Comment between top-level functions

def helper(a, b):
    if a > b:
        return a
    return b


`,
		},
		{
			name: "Rust functions",
			rel:  "src/lib.rs",
			src: `pub fn top_level(x: i32) -> i32 {
    x + 1
}

pub(crate) async unsafe fn complex<T>(val: T) -> T {
    fn inner() -> i32 {
        42
    }
    let _ = inner();
    val
}
`,
		},
		{
			name: "Go valid AST and malformed fallback",
			rel:  "pkg/valid.go",
			src: `package pkg

type Server struct {
	Addr string
}

func (s *Server) Start() error {
	return nil
}

func Helper[T any](v T) T {
	return v
}
`,
		},
		{
			name: "Go malformed syntax fallback",
			rel:  "pkg/broken.go",
			src: `package pkg

func BrokenFunc(a int) {
	if a > 0 {
		return
	}
}

type BrokenStruct struct {
	X int
}

@@@ syntax error
`,
		},
		{
			name: "Smali methods",
			rel:  "Billing.smali",
			src: `.class public LBilling;
.super Ljava/lang/Object;

.method public constructor <init>()V
    invoke-direct {p0}, Ljava/lang/Object;-><init>()V
    return-void
.end method

.method public isPremium()Z
    const/4 v0, 0x1
    return v0
.end method
`,
		},
		{
			name: "TypeScript arrow functions, generics, generators, and const fallbacks",
			rel:  "src/arrows_edge.ts",
			src: `const a = async => 1;
const b = async x => x + 1;
const c = async (x: number) => {
  return x;
};
const d = <T>(x: T) => x;
const e = async <T extends string>(x: T) => {
  return x;
};
const f: Foo = async <T>(x: T) => x;
const g: (x: number) => number = x => x;
const h = function(x: number) {
  return x;
};
const i = async function(x: number) {
  return x;
};
export const j = x => x * 2;
export const k: number = 42;
export let l = "hello";
export var m = { a: 1 };
export const n := () => {};
function* gen1() {
  yield 1;
}
export function * gen2() {
  yield 2;
}
export default async function* gen3() {
  yield 3;
}
export default abstract class Base {
  abstract run(): void;
}
`,
		},
		{
			name: "TypeScript modifiers, method name collisions, object methods, and control keyword rejection",
			rel:  "src/methods_edge.ts",
			src: `export class EdgeMethods {
  get(key: string) {
    return key;
  }
  public get (key: string) {
    return key;
  }
  set(key: string, val: number) {
    return val;
  }
  public static async fetch<T>(url: string): Promise<T> {
    return {} as T;
  }
  private override readonly compute<K, V>(a: K): Record<K, V> {
    return {} as any;
  }
  colonSpaceBrace(): {
    return {};
  }
  colonNoSpace():{
    return {};
  }
  nestedParenParam(cb: (x: number) => void) {
    cb(1);
  }
  export(x: number) {
    return x;
  }
  public async () {
    return 1;
  }
  public while(x: number) {
    return x;
  }
}

const handlers = {
  onClick: async () => {
    return 1;
  },
  onHover: async function() {
    return 2;
  },
  onEnd: (x: number): void => {
    return;
  },
  onEmptyColonSpace: (): => {
    return;
  },
  onEmptyColonNoSpace: ():=> {
    return;
  },
  notAFn: functionName,
  dollarFn$: function$() {
    return 3;
  },
  if: () => {
    return 0;
  },
};

export const if = () => {
  return 0;
};
export function for() {
  return 0;
}
`,
		},
		{
			name: "Multiline signatures near EOF and lexical traps",
			rel:  "src/eof_lexical.ts",
			src: `export function lexicalEdgeCases(s: string) {
  const s1 = "escaped \" { quote }";
  const s2 = 'escaped \' { quote }';
  const r1 = /[/}]/;
  const r2 = /[\]/{}]/;
  const t1 = ` + "`" + `a ${s ? { k: 1 } : { k: 2 }} b ${` + "`" + `inner ${1} end` + "`" + `} c` + "`" + `;
  const t2 = ` + "`" + `escaped \` + "`" + ` and \${notInterp { }` + "`" + `;
  /* multi
     line } comment */ const afterComment = 1;
  return s1 + s2 + t1 + t2 + String(r1) + String(r2) + afterComment;
}

class NearEOF {
  notAMethod(
    a: number,
    b: number,
  ),
  nearEOFMethod<T>(
    a: T,
    b: number,
  ): Promise<T> {
    return Promise.resolve(a);
  }
  unclosedNearEOF(
    x: number,
    y: number
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines := strings.Split(tc.src, "\n")
			want := legacyExtractSymbolsFromLines(tc.rel, lines)
			gotLines := extractSymbolsFromLines(tc.rel, lines)
			gotText := extractSymbols(tc.rel, tc.src)

			if !reflect.DeepEqual(gotLines, want) {
				t.Errorf("extractSymbolsFromLines(%s) mismatch:\ngot:  %+v\nwant: %+v", tc.rel, gotLines, want)
			}
			if !reflect.DeepEqual(gotText, want) {
				t.Errorf("extractSymbols(%s) mismatch:\ngot:  %+v\nwant: %+v", tc.rel, gotText, want)
			}
		})
	}
}

// buildTSClassSource generates a realistic TypeScript class file of targetLines (~1023 lines).
func buildTSClassSource(methodCount int) string {
	var b strings.Builder
	b.WriteString("import { Logger } from './logger';\n\n")
	b.WriteString("export interface ServiceConfig {\n  retries: number;\n  timeoutMs: number;\n}\n\n")
	b.WriteString("export const DEFAULT_TIMEOUT = 15000;\n\n")
	b.WriteString("export class DataService {\n")
	b.WriteString("  private readonly logger: Logger;\n\n")
	for i := range methodCount {
		fmt.Fprintf(&b, "  // Process batch item %d\n", i)
		fmt.Fprintf(&b, "  public async handleItem%d(\n", i)
		fmt.Fprintf(&b, "    id: string,\n")
		fmt.Fprintf(&b, "    payload: Record<string, unknown>,\n")
		fmt.Fprintf(&b, "  ): Promise<number> {\n")
		fmt.Fprintf(&b, "    const start = Date.now();\n")
		fmt.Fprintf(&b, "    let total = 0;\n")
		fmt.Fprintf(&b, "    if (!id || id.length === 0) {\n")
		fmt.Fprintf(&b, "      throw new Error('empty id');\n")
		fmt.Fprintf(&b, "    }\n")
		fmt.Fprintf(&b, "    for (let k = 0; k < 10; k++) {\n")
		fmt.Fprintf(&b, "      total += k * %d;\n", i+1)
		fmt.Fprintf(&b, "    }\n")
		fmt.Fprintf(&b, "    const label = `item-${id}-${total}`;\n")
		fmt.Fprintf(&b, "    this.logger.info(label, payload);\n")
		fmt.Fprintf(&b, "    return Date.now() - start + total;\n")
		fmt.Fprintf(&b, "  }\n\n")
	}
	b.WriteString("}\n")
	return b.String()
}

// buildNestedTSSource generates a nested TypeScript file of exactly 2*depth + 2 lines
// (depth=150 -> 302 lines, depth=300 -> 602 lines, depth=600 -> 1202 lines).
func buildNestedTSSource(depth int) string {
	var b strings.Builder
	b.WriteString("export function root() {\n")
	for i := range depth {
		fmt.Fprintf(&b, "  const fn%d = () => {\n", i)
	}
	for range depth {
		b.WriteString("  };\n")
	}
	b.WriteString("}")
	return b.String()
}

// buildPyClassSource generates a realistic Python class file.
func buildPyClassSource(methodCount int) string {
	var b strings.Builder
	b.WriteString("# Auto-generated Python service fixture\n")
	b.WriteString("import asyncio\n\n")
	b.WriteString("class DataProcessor:\n")
	for i := range methodCount {
		fmt.Fprintf(&b, "    # Handle step %d\n", i)
		fmt.Fprintf(&b, "    async def process_step_%d(self, items):\n", i)
		fmt.Fprintf(&b, "        total = 0\n")
		fmt.Fprintf(&b, "        for idx, item in enumerate(items):\n")
		fmt.Fprintf(&b, "            if item is not None:\n")
		fmt.Fprintf(&b, "                total += idx\n")
		fmt.Fprintf(&b, "        return total\n\n")
	}
	return b.String()
}

func TestExtractSymbolsNestedLinearScaling(t *testing.T) {
	depths := []int{150, 300, 600} // 302, 602, 1202 lines
	allocs := make([]float64, len(depths))

	for idx, d := range depths {
		src := buildNestedTSSource(d)
		lines := strings.Split(src, "\n")
		wantLines := 2*d + 2
		if len(lines) != wantLines {
			t.Fatalf("depth %d: expected %d lines, got %d", d, wantLines, len(lines))
		}

		// Verify exact parity with legacy output on nested structure.
		got := extractSymbolsFromLines("nested.ts", lines)
		want := legacyExtractSymbolsFromLines("nested.ts", lines)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("depth %d: nested symbols mismatch (got %d, want %d)", d, len(got), len(want))
		}

		// Measure allocations per run; linear O(L) keeps allocs O(log L) or O(1),
		// whereas quadratic rescanning with strings.Builder allocates O(L^2).
		allocs[idx] = testing.AllocsPerRun(5, func() {
			_ = extractSymbolsFromLines("nested.ts", lines)
		})
	}

	// Verify allocations scale linearly from 302 -> 602 -> 1202 lines (2x and 4x input).
	// Under quadratic rescanning, 4x lines produces ~16x allocations (~363k allocs/run).
	// Under single-pass linear scanning, allocations stay O(L) (~1 alloc per matched symbol
	// from FindStringSubmatch, < 2 allocs/line) and grow ~2x per doubling (~4x total).
	if allocs[2] > 2400 {
		t.Errorf("expected linear allocations at 1202 lines (<= 2/line), got %.0f allocs/run (302=%.0f, 602=%.0f, 1202=%.0f)",
			allocs[2], allocs[0], allocs[1], allocs[2])
	}
	if allocs[0] > 0 && allocs[2]/allocs[0] > 5.0 {
		t.Errorf("allocations scaled super-linearly from 302 to 1202 lines: %.0f -> %.0f (ratio %.2fx)",
			allocs[0], allocs[2], allocs[2]/allocs[0])
	}
	if allocs[1] > 0 && allocs[2]/allocs[1] > 2.5 {
		t.Errorf("allocations scaled super-linearly from 602 to 1202 lines: %.0f -> %.0f (ratio %.2fx)",
			allocs[1], allocs[2], allocs[2]/allocs[1])
	}
}

func TestBraceScanStateScanLineZeroAllocs(t *testing.T) {
	lines := []string{
		`  public async handleItem(id: string, payload: Record<string, unknown>): Promise<number> {`,
		`    const re = return /\{[a-z]+\}/;`,
		`    if (id && payload) { return id.length / 2; }`,
		`  }`,
	}
	st := newBraceScanState("src/test.ts")
	allocs := testing.AllocsPerRun(50, func() {
		for _, line := range lines {
			st.scanLine(line)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/run in braceScanState.scanLine, got %.1f", allocs)
	}
}

func BenchmarkExtractSymbols_TSClass(b *testing.B) {
	src := buildTSClassSource(60) // ~1023 lines
	lines := strings.Split(src, "\n")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = extractSymbolsFromLines("src/data_service.ts", lines)
	}
}

func BenchmarkExtractSymbols_TSNested(b *testing.B) {
	for _, depth := range []int{150, 300, 600} {
		src := buildNestedTSSource(depth)
		lines := strings.Split(src, "\n")
		b.Run(fmt.Sprintf("%d_lines", len(lines)), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = extractSymbolsFromLines("src/nested.ts", lines)
			}
		})
	}
}

func BenchmarkExtractSymbols_PyClass(b *testing.B) {
	src := buildPyClassSource(120) // ~960 lines
	lines := strings.Split(src, "\n")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = extractSymbolsFromLines("pkg/processor.py", lines)
	}
}

func BenchmarkExtractSymbols_TS200Files(b *testing.B) {
	src := buildTSClassSource(60) // ~1023 lines
	files := make([][]string, 200)
	for i := range files {
		files[i] = strings.Split(src, "\n")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j, lines := range files {
			_ = extractSymbolsFromLines(fmt.Sprintf("src/service_%d.ts", j), lines)
		}
	}
}
