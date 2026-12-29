package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

type symbolSpec struct {
	re   *regexp.Regexp
	kind string
}

const (
	symSpecJSFunc = iota
	symSpecJSArrowOrFnVar
	symSpecGoFunc
	symSpecPyDef
	symSpecClass
	symSpecGoType
	symSpecInterface
	symSpecRustFn
	symSpecExportConst
	symSpecClassMethod
	symSpecObjMethod
)

var symbolExtractors = []symbolSpec{
	symSpecJSFunc:         {regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s*\*?\s*([A-Za-z_$][\w$]*)`), "function"},
	symSpecJSArrowOrFnVar: {regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=\s*(?:async\s*)?(?:<[^>]*>\s*)?(?:\(|function\b|[A-Za-z_$][\w$]*\s*=>)`), "function"},
	symSpecGoFunc:         {regexp.MustCompile(`^\s*func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)(?:\[[^\]]*\])?\s*\(`), "func"},
	symSpecPyDef:          {regexp.MustCompile(`^\s*(?:async\s+)?def\s+([A-Za-z_]\w*)\s*\(`), "def"},
	symSpecClass:          {regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)`), "class"},
	symSpecGoType:         {regexp.MustCompile(`^\s*type\s+([A-Za-z_]\w*)(?:\[[^\]]*\])?\s+(?:struct|interface)\b`), "type"},
	symSpecInterface:      {regexp.MustCompile(`^\s*(?:export\s+)?interface\s+([A-Za-z_$][\w$]*)`), "interface"},
	symSpecRustFn:         {regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:unsafe\s+)?fn\s+([A-Za-z_]\w*)(?:<[^>]*>)?\s*\(`), "fn"},
	symSpecExportConst:    {regexp.MustCompile(`^\s*export\s+(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=`), "const"},
	symSpecClassMethod:    {regexp.MustCompile(`^\s*(?:(?:public|private|protected|static|readonly|override|abstract|async|get|set)\s+)*([A-Za-z_$][\w$]*)(?:<[^>]*>)?\s*\([^)]*\)\s*(?::\s*[^={;]+)?\{`), "method"},
	symSpecObjMethod:      {regexp.MustCompile(`^\s*([A-Za-z_$][\w$]*)\s*:\s*(?:async\s*)?(?:function\b|\([^)]*\)\s*(?::\s*[^=]+)?=>)`), "method"},
}

// multilineMethodStart catches method declarations whose parameter list spans multiple lines, e.g.:
//
//	public async buildMesh(
//	  cx: number,
//	  cz: number,
//	): Promise<void> {
var multilineMethodStart = regexp.MustCompile(`^\s*(?:(?:public|private|protected|static|readonly|override|abstract|async|get|set)\s+)*([A-Za-z_$][\w$]*)(?:<[^>]*>)?\s*\([^)]*$`)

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
	st := braceScanState{isGo: ext == ".go", isJS: isJSOrTSExt(ext)}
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
	ext := strings.ToLower(filepath.Ext(rel))
	st := braceScanState{isGo: ext == ".go", isJS: isJSOrTSExt(ext)}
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

func leadingIndent(s string) int {
	n := 0
	for i := range len(s) {
		if s[i] == ' ' {
			n++
		} else if s[i] == '\t' {
			n += 4
		} else {
			break
		}
	}
	return n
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

	ext := strings.ToLower(filepath.Ext(rel))
	st := braceScanState{isGo: ext == ".go", isJS: isJSOrTSExt(ext)}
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
			gotLines := extractSymbolsWithText(tc.rel, "", lines)
			gotText := extractSymbols(tc.rel, tc.src)

			if !reflect.DeepEqual(gotLines, want) {
				t.Errorf("extractSymbolsWithText(%s) mismatch:\ngot:  %+v\nwant: %+v", tc.rel, gotLines, want)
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
		got := extractSymbolsWithText("nested.ts", "", lines)
		want := legacyExtractSymbolsFromLines("nested.ts", lines)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("depth %d: nested symbols mismatch (got %d, want %d)", d, len(got), len(want))
		}

		// Measure allocations per run; linear O(L) keeps allocs O(log L) or O(1),
		// whereas quadratic rescanning with strings.Builder allocates O(L^2).
		allocs[idx] = testing.AllocsPerRun(5, func() {
			_ = extractSymbolsWithText("nested.ts", "", lines)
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
	st := braceScanState{isJS: true}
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
		_ = extractSymbolsWithText("src/data_service.ts", "", lines)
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
				_ = extractSymbolsWithText("src/nested.ts", "", lines)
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
		_ = extractSymbolsWithText("pkg/processor.py", "", lines)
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
			_ = extractSymbolsWithText(fmt.Sprintf("src/service_%d.ts", j), "", lines)
		}
	}
}

func TestExtractGoSymbolsScan_RepoFilesDifferential(t *testing.T) {
	count := 0
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "bin" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".go" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		src := string(data)
		want, wantOK := extractGoSymbolsAST(path, src)
		if !wantOK {
			return nil
		}
		got, gotOK := extractGoSymbolsScan(src)
		if !gotOK {
			t.Errorf("extractGoSymbolsScan(%s) returned ok=false, want ok=true", path)
			return nil
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("extractGoSymbolsScan(%s) mismatch:\ngot:  %+v\nwant: %+v", path, got, want)
		}
		count++
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	if count == 0 {
		t.Fatal("expected to test at least one .go file in repository")
	}
}

func TestExtractGoSymbolsScan_SyntheticDifferential(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "empty package",
			src:  "package empty\n",
		},
		{
			name: "empty package no trailing newline",
			src:  "package empty",
		},
		{
			name: "generic and qualified receivers",
			src: `package recv

type Box[T any] struct{ V T }
type Pair[K comparable, V any] struct {
	Key K
	Val V
}

func (b Box[T]) Get() T { return b.V }
func (b *Box[T]) Set(v T) {
	b.V = v
}
func (Box[T]) UnnamedVal() {}
func (*Box[T]) UnnamedPtr() {}
func (p *Pair[K, V]) Swap() Pair[V, K] {
	return Pair[V, K]{Key: p.Val, Val: p.Key}
}
func (p *Pair[K, V,]) TrailingComma() {}
func (Pair[K, V]) UnnamedGeneric() {}
func (r *pkg.Qualified) Qual() {}
func (r *Box[*pkg.Item]) NestedGeneric() {}
func Map[T any, U comparable](in []T, fn func(T) U) []U {
	out := make([]U, len(in))
	for i, v := range in {
		out[i] = fn(v)
	}
	return out
}
`,
		},
		{
			name: "grouped type const var blocks and blank identifiers",
			src: `package grouped

import (
	"fmt"
	_ "io"
	. "strings"
)

type ()
const ()
var ()

type (
	Alias = int
	_     struct{}
	Node[T any] struct {
		Val  T
		Next *Node[T]
	}
	Reader interface {
		Read(p []byte) (int, error)
	}
	Handler func(
		a int,
		b string,
	) error
)

const (
	First = iota
	Second
	_
	Third, Fourth = 3, 4
	_, Fifth      = 5, 6
)

var (
	Single int
	_      = fmt.Sprint
	A, B   = 1, 2
	Multi,
	LineVar string
	Closure = func(x int) int {
		if x > 0 {
			return x
		}
		return -x
	}
	MapLit = map[string]int{
		"one": 1,
		"two": 2,
	}
)

const SingleConst = "hello"
var SingleVar = 42
var _ = TrimSpace

func _() {
	_ = SingleVar
}
`,
		},
		{
			name: "struct interface and func literals in signatures",
			src: `package sigs

func ParamStruct(x struct {
	A int
	B string
}, y interface {
	M() error
}) int {
	return x.A
}

func ReturnStruct() struct {
	A int
} {
	return struct {
		A int
	}{A: 1}
}

func ReturnInterface() interface {
	Close() error
} {
	return nil
}

func ReturnFunc() func(a int) struct {
	OK bool
} {
	return func(a int) struct{ OK bool } {
		return struct{ OK bool }{OK: a > 0}
	}
}

func ReturnParenStruct() (res struct {
	X int
}, err error) {
	return
}

func GenericConstraint[T interface{ ~int | ~string }](v T) T {
	return v
}
`,
		},
		{
			name: "raw strings interpreted strings runes and comments with braces",
			src: "package strings\n\n" +
				"const Raw = `\nfunc Fake() {\n\t}\n`\n\n" +
				"const Interp = \"{\\\"a\\\": \\\"}\\\"}\"\n\n" +
				"const RuneOpen = '{'\n" +
				"const RuneClose = '}'\n\n" +
				"/*\nfunc CommentedOut() {\n\t}}\n*/\n" +
				"// func LineComment() {\n" +
				"func Real() string {\n" +
				"\ts := `{{{` + \"}}}\" + string('}')\n" +
				"\t/* }}} */\n" +
				"\treturn s\n" +
				"}\n",
		},
		{
			name: "bodyless declarations",
			src: `package stubs

func SimpleStub(x int) int

func MultilineStub(
	a int,
	b string,
) (
	c int,
	err error,
)

func StructReturnStub() struct {
	X int
	Y int
}

func InterfaceReturnStub() interface {
	Do()
}

type T struct{}
func (t *T) MethodStub(x int)
`,
		},
		{
			name: "automatic semicolon insertion comments and BOM",
			src: "\xef\xbb\xbfpackage asi\n\n" +
				"var A = 1 /*\n*/ var B = 2\n" +
				"func /* inline comment */ InlineFunc() {} // trailing comment\n" +
				"type Arr [4]int\n" +
				"var Indexed = Arr{1, 2, 3, 4}[0]\n" +
				"func ControlFlow(x int) int {\n" +
				"\tx++\n" +
				"\tx--\n" +
				"\tswitch x {\n" +
				"\tcase 1:\n" +
				"\t\tfallthrough\n" +
				"\tcase 2:\n" +
				"\t\tbreak\n" +
				"\t}\n" +
				"\tfor i := 0; i < x; i++ {\n" +
				"\t\tcontinue\n" +
				"\t}\n" +
				"\treturn x\n" +
				"}\n" +
				"var NoTrailingNewline = 99",
		},
		{
			name: "multiline raw strings runes and numeric literals",
			src: "package literals\n\n" +
				"const MultiRaw = `line1\nline2\n{not a block\nline4`\n" +
				"var (\n" +
				"\tHexFloat = 0x1.fp+2\n" +
				"\tBinInt   = 0b_1010_0101\n" +
				"\tOctInt   = 0o_755\n" +
				"\tLegOct   = 0755\n" +
				"\tDotFloat = .5 + 08.5 + 1_000.25e-2\n" +
				"\tImagLit  = 1.5i + 0x1p2i\n" +
				"\tRunes    = []rune{'\\'', '\\n', '\\x41', '\\u0041', '\\U00000041', '\\101', 'λ'}\n" +
				"\tRawVar   = `a\r\nb\nc`\n" +
				")\n",
		},
		{
			name: "utf8 identifiers",
			src: `package unicodeid

type 構造体 struct {
	値 int
}

const Π = 3.14159
var Δ1 = 42

func (s *構造体) 計算(α, β int) int {
	return s.値 + α + β
}

func Σ(xs []int) int {
	total := 0
	for _, x := range xs {
		total += x
	}
	return total
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := "fixture.go"
			want, wantOK := extractGoSymbolsAST(rel, tc.src)
			if !wantOK {
				t.Fatalf("fixture %q failed to parse with extractGoSymbolsAST", tc.name)
			}
			got, gotOK := extractGoSymbolsScan(tc.src)
			if !gotOK {
				t.Fatalf("extractGoSymbolsScan(%q) returned ok=false, want ok=true", tc.name)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("extractGoSymbolsScan(%q) mismatch:\ngot:  %+v\nwant: %+v", tc.name, got, want)
			}
			// Verify routed entrypoints match as well.
			if gotText := extractSymbols(rel, tc.src); !reflect.DeepEqual(gotText, want) {
				t.Errorf("extractSymbols(%q) mismatch:\ngot:  %+v\nwant: %+v", tc.name, gotText, want)
			}
			lines := strings.Split(tc.src, "\n")
			if gotLines := extractSymbolsWithText(rel, "", lines); !reflect.DeepEqual(gotLines, want) {
				t.Errorf("extractSymbolsWithText(%q) mismatch:\ngot:  %+v\nwant: %+v", tc.name, gotLines, want)
			}
		})
	}
}

func TestExtractGoSymbolsScan_MalformedFallback(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "missing package",
			src:  "func Orphan() {\n\treturn\n}\n",
		},
		{
			name: "unclosed brace",
			src:  "package bad\nfunc Broken() {\n\tif true {\n\t}\n",
		},
		{
			name: "unbalanced paren in body",
			src:  "package bad\nfunc Broken() {\n\tfoo(\n}\n",
		},
		{
			name: "unclosed raw string",
			src:  "package bad\nconst s = `unterminated\nfunc After() {}\n",
		},
		{
			name: "unclosed interpreted string",
			src:  "package bad\nconst s = \"unterminated\nfunc After() {}\n",
		},
		{
			name: "unclosed rune literal",
			src:  "package bad\nconst r = 'a\nfunc After() {}\n",
		},
		{
			name: "invalid escape sequence",
			src:  "package bad\nconst s = \"\\q\"\nfunc After() {}\n",
		},
		{
			name: "illegal character",
			src:  "package bad\nconst x = @\nfunc After() {}\n",
		},
		{
			name: "unclosed block comment",
			src:  "package bad\n/* unterminated\nfunc After() {}\n",
		},
		{
			name: "import after func",
			src:  "package bad\nfunc A() {}\nimport \"fmt\"\n",
		},
		{
			name: "stray top-level token",
			src:  "package bad\n}\nfunc After() {}\n",
		},
		{
			name: "incomplete var assignment",
			src:  "package bad\nvar x =\nfunc After() {}\n",
		},
		{
			name: "line directive top-level",
			src:  "package linedir\n//line virtual.go:100\nfunc Remapped() {}\n",
		},
		{
			name: "block line directive top-level",
			src:  "package linedir\n/*line virtual.go:200*/\nfunc RemappedBlock() {}\n",
		},
		{
			name: "line directive inside func body",
			src:  "package linedir\nfunc WithDirective() {\n//line virtual.go:300\n}\nfunc AfterDirective() {}\n",
		},
		{
			name: "block line directive inside func body",
			src:  "package linedir\nfunc WithBlockDirective() {\n/*line virtual.go:400*/\n}\nfunc AfterBlockDirective() {}\n",
		},
		{
			name: "invalid binary literal digit",
			src:  "package bad\nconst x = 0b12\nfunc After() {}\n",
		},
		{
			name: "invalid octal literal digit",
			src:  "package bad\nconst x = 0o78\nfunc After() {}\n",
		},
		{
			name: "invalid binary float literal",
			src:  "package bad\nconst x = 0b12.3\nfunc After() {}\n",
		},
		{
			name: "hex float missing exponent",
			src:  "package bad\nconst x = 0x1.2\nfunc After() {}\n",
		},
		{
			name: "invalid legacy octal digit",
			src:  "package bad\nconst x = 09\nfunc After() {}\n",
		},
		{
			name: "octal escape overflow",
			src:  "package bad\nconst s = \"\\400\"\nfunc After() {}\n",
		},
		{
			name: "surrogate unicode escape",
			src:  "package bad\nconst s = \"\\uD800\"\nfunc After() {}\n",
		},
		{
			name: "unclosed slash-star-slash comment",
			src:  "package bad\n/*/\nfunc After() {}\n",
		},
		{
			name: "invalid utf8 in line comment",
			src:  "package bad\n// \xff\nfunc After() {}\n",
		},
		{
			name: "invalid utf8 in block comment",
			src:  "package bad\n/* \xff */\nfunc After() {}\n",
		},
		{
			name: "mid-file BOM in string",
			src:  "package bad\nconst s = \"\xef\xbb\xbf\"\nfunc After() {}\n",
		},
		{
			name: "mid-file BOM in line comment",
			src:  "package bad\n// \xef\xbb\xbf\nfunc After() {}\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := "broken.go"
			if _, ok := extractGoSymbolsScan(tc.src); ok {
				t.Errorf("extractGoSymbolsScan(%q) returned ok=true, want ok=false", tc.name)
			}
			// Verify fallback path matches extractGoSymbolsAST when valid (e.g. //line directives),
			// or legacyExtractSymbolsFromLines when invalid Go syntax.
			want, astOK := extractGoSymbolsAST(rel, tc.src)
			if !astOK {
				lines := strings.Split(tc.src, "\n")
				want = legacyExtractSymbolsFromLines(rel, lines)
			}
			got := extractSymbols(rel, tc.src)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("fallback extractSymbols(%q) mismatch:\ngot:  %+v\nwant: %+v", tc.name, got, want)
			}
		})
	}
}

func TestSymbolScanOptimizationEdgeCases(t *testing.T) {
	t.Run("isIgnoredControlKeyword matches map", func(t *testing.T) {
		for kw, want := range ignoredControlKeywords {
			if got := isIgnoredControlKeyword(kw); got != want {
				t.Errorf("isIgnoredControlKeyword(%q) = %v, want %v", kw, got, want)
			}
		}
		for _, nonKW := range []string{"", "def", "class", "async", "export", "public", "get", "set", "foo", "ifx", "returns"} {
			if got := isIgnoredControlKeyword(nonKW); got != ignoredControlKeywords[nonKW] {
				t.Errorf("isIgnoredControlKeyword(%q) = %v, want %v", nonKW, got, ignoredControlKeywords[nonKW])
			}
		}
	})

	t.Run("zero-symbol files return nil", func(t *testing.T) {
		if got := extractSymbols("src/empty.ts", "import { x } from './x';\nconst a = 1;\n"); got != nil {
			t.Errorf("expected nil for zero-symbol TS file, got %+v", got)
		}
		if got := extractSymbols("pkg/empty.py", "# header\nimport os\nx = 1\n"); got != nil {
			t.Errorf("expected nil for zero-symbol Python file, got %+v", got)
		}
	})

	t.Run("JS regex after comment and template expression", func(t *testing.T) {
		src := "export function regexEdge(x: string) {\n" +
			"  const a = /* block } */ /\\}/;\n" +
			"  const b = `tpl ${x ? /\\{/ : /\\}/}`;\n" +
			"  const c = `multi\n" +
			"end` && /\\}/;\n" +
			"  return a && b && c;\n" +
			"}\n" +
			"const modObj = {\n" +
			"  get: () => {\n" +
			"    return 1;\n" +
			"  },\n" +
			"  async: (x: number) => {\n" +
			"    return x;\n" +
			"  },\n" +
			"};\n"
		lines := strings.Split(src, "\n")
		want := legacyExtractSymbolsFromLines("src/regex_edge.ts", lines)
		got := extractSymbolsWithText("src/regex_edge.ts", "", lines)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
	})

	t.Run("deep Python nesting spills cleanly and handles CRLF", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("# header\r\n   \r\n")
		for i := range 24 {
			indent := strings.Repeat("    ", i)
			fmt.Fprintf(&b, "%sdef fn_%d():\r\n", indent, i)
			fmt.Fprintf(&b, "%s    # comment %d\r\n", indent, i)
		}
		b.WriteString(strings.Repeat("    ", 24) + "return 1\r\n")
		src := b.String()
		lines := strings.Split(src, "\n")
		want := legacyExtractSymbolsFromLines("pkg/deep.py", lines)
		got := extractSymbolsWithText("pkg/deep.py", "", lines)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("deep Python mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
		if len(got) != 24 {
			t.Errorf("expected 24 nested Python symbols, got %d", len(got))
		}
	})
}

func TestExtractGoSymbolsScan_Allocs(t *testing.T) {
	var gb strings.Builder
	gb.WriteString("package allocpkg\n\n// Generated fixture with 40 functions.\n")
	for f := range 40 {
		fmt.Fprintf(&gb, "func ModFn%02d(a, b int) int {\n\tx := a + %d\n\ty := b + %d\n\tif x > y {\n\t\treturn x - y\n\t}\n\treturn y - x\n}\n\n", f, f, f*2)
	}
	src := gb.String()

	syms, ok := extractGoSymbolsScan(src)
	if !ok || len(syms) != 40 {
		t.Fatalf("extractGoSymbolsScan returned ok=%v len=%d, want ok=true len=40", ok, len(syms))
	}

	allocs := testing.AllocsPerRun(100, func() {
		got, ok := extractGoSymbolsScan(src)
		if !ok || len(got) != 40 {
			t.Fatalf("unexpected result: ok=%v len=%d", ok, len(got))
		}
	})
	if allocs > 2 {
		t.Fatalf("extractGoSymbolsScan allocated %.1f objects/run, want <= 2", allocs)
	}
}

func TestExtractGoSymbolsScan_SkipBracesAndCommentEdgeCases(t *testing.T) {
	t.Run("valid bodies with raw strings escaped quotes runes struct fields and receiver methods", func(t *testing.T) {
		src := "package edge\n\n" +
			"// Valid UTF-8 comment: 日本語テスト and ASCII padding past 8 bytes\n" +
			"/* Multiline UTF-8 block comment: αβγδ\n" +
			"   with ASCII padding past 8 bytes */\n" +
			"type Record struct {\n" +
			"\tTargetField string\n" +
			"\tNested      struct {\n" +
			"\t\tInner int\n" +
			"\t}\n" +
			"}\n\n" +
			"func (r *Record) MethodWithLiterals(x int) string {\n" +
			"\traw := `\n//line fake.go:999\n/*line fake.go:888*/\n{{{ }}}\n`\n" +
			"\tquoted := \"escaped \\\"quote\\\" and \\\\\\\" and } } }\"\n" +
			"\tr1 := '{'\n" +
			"\tr2 := '}'\n" +
			"\tr3 := '\\''\n" +
			"\tr4 := '\\\\'\n" +
			"\t/* block comment\n" +
			"\t   with } and ( and [ inside */\n" +
			"\t// line comment with } and ) and ]\n" +
			"\t_ = x / 2\n" +
			"\treturn raw + quoted + string([]rune{r1, r2, r3, r4})\n" +
			"}\n\n" +
			"func (r Record) ValueRecv() int {\n" +
			"\treturn len(r.TargetField)\n" +
			"}\n"

		want, wantOK := extractGoSymbolsAST("edge.go", src)
		if !wantOK {
			t.Fatal("extractGoSymbolsAST failed on valid fixture")
		}
		got, gotOK := extractGoSymbolsScan(src)
		if !gotOK {
			t.Fatal("extractGoSymbolsScan returned ok=false on valid fixture")
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("extractGoSymbolsScan mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
	})

	t.Run("line directives across 8-byte chunk offsets bail out to AST", func(t *testing.T) {
		for pad := range 9 {
			prefix := strings.Repeat(" ", pad)
			for _, dir := range []string{"//line virtual.go:500\n", "//line\tvirtual.go:500\n", "/*line virtual.go:600*/\n"} {
				src := "package linedir\nfunc F() {\n" + prefix + dir + "}\nfunc After() {}\n"
				if _, ok := extractGoSymbolsScan(src); ok {
					t.Errorf("pad=%d dir=%q: expected ok=false bailout, got ok=true", pad, dir)
				}
				want, astOK := extractGoSymbolsAST("linedir.go", src)
				if !astOK {
					t.Fatalf("pad=%d dir=%q: AST parse failed", pad, dir)
				}
				if got := extractSymbols("linedir.go", src); !reflect.DeepEqual(got, want) {
					t.Errorf("pad=%d dir=%q: fallback mismatch:\ngot:  %+v\nwant: %+v", pad, dir, got, want)
				}
			}
		}
	})

	t.Run("NUL bytes in top-level comments bail out across 8-byte boundaries", func(t *testing.T) {
		for pad := range 10 {
			p := strings.Repeat("a", pad)
			lineSrc := "package nul\n// " + p + "\x00tail\nfunc After() {}\n"
			if _, ok := extractGoSymbolsScan(lineSrc); ok {
				t.Errorf("line comment pad=%d: expected ok=false for NUL byte", pad)
			}
			blockSrc := "package nul\n/* " + p + "\x00tail */\nfunc After() {}\n"
			if _, ok := extractGoSymbolsScan(blockSrc); ok {
				t.Errorf("block comment pad=%d: expected ok=false for NUL byte", pad)
			}
		}
	})

	t.Run("escaped newline in quoted string inside skipBraces bails out", func(t *testing.T) {
		src := "package bad\nfunc F() {\n\ts := \"\\\n\"\n}\n"
		if _, ok := extractGoSymbolsScan(src); ok {
			t.Fatal("expected ok=false for escaped newline in interpreted string")
		}
	})
}

func TestBraceScanStateJSRegexBackwardDetection(t *testing.T) {
	cases := []struct {
		name      string
		lines     []string
		wantOpen  int
		wantDelta int
	}{
		{
			name:      "regex after keywords hides braces",
			lines:     []string{`return /}/; case /}/: throw /}/; typeof /}/; await /}/; else /}/;`},
			wantOpen:  0,
			wantDelta: 0,
		},
		{
			name:      "regex after punctuation hides braces",
			lines:     []string{`const a = /}/, b = (/}/), c = [/{/], d = x ? /}/ : /{/;`},
			wantOpen:  0,
			wantDelta: 0,
		},
		{
			name:      "regex at start of line hides braces",
			lines:     []string{`  /\{[a-z]+\}/.test(s);`},
			wantOpen:  0,
			wantDelta: 0,
		},
		{
			name:      "regex after single and multiple inline block comments",
			lines:     []string{`return /* c1 */ /}/; const x = /* c2 */ /* c3 */ /{/ ;`},
			wantOpen:  0,
			wantDelta: 0,
		},
		{
			name:      "division after identifier and inline block comment does not start regex",
			lines:     []string{`const x = foo /* c */ / 2; if (x) {`},
			wantOpen:  1,
			wantDelta: 1,
		},
		{
			name:      "regex after multi-line block comment end stops at segment start",
			lines:     []string{`/* multi`, `   end */ /}/; if (ok) {`},
			wantOpen:  1,
			wantDelta: 1,
		},
		{
			name:      "division after multi-line template close does not start regex",
			lines:     []string{"const s = `multi", "end` / 2; if (s) {"},
			wantOpen:  1,
			wantDelta: 1,
		},
		{
			name:      "regex inside template interpolation hides closing brace",
			lines:     []string{"const s = `multi", "${ /}/ }`; if (s) {"},
			wantOpen:  1,
			wantDelta: 1,
		},
		{
			name:      "quoted string ending with star-slash before division",
			lines:     []string{`const s = "foo*/" / 2; if (s) {`},
			wantOpen:  1,
			wantDelta: 1,
		},
		{
			name:      "regex ending with star-slash before division",
			lines:     []string{`const r = /a*/ / 2; if (r) {`},
			wantOpen:  1,
			wantDelta: 1,
		},
		{
			name:      "division after paren and bracket does not start regex",
			lines:     []string{`const v = (a + b) / arr[0] / 2; if (v) {`},
			wantOpen:  1,
			wantDelta: 1,
		},
		{
			name:      "nested block comment open before regex hides closing brace",
			lines:     []string{`return /* a /* b */ /}/;`},
			wantOpen:  0,
			wantDelta: 0,
		},
		{
			name:      "nested block comment open before division does not start regex",
			lines:     []string{`const y = foo /* /* */ / 2; if (y) {`},
			wantOpen:  1,
			wantDelta: 1,
		},
		{
			name:      "nested block comment containing return before division",
			lines:     []string{`const y = foo /* /* return */ / 2; if (y) {`},
			wantOpen:  1,
			wantDelta: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := braceScanState{isJS: true}
			var opened, delta int
			for _, line := range tc.lines {
				o, d, _ := st.scanLine(line)
				opened += o
				delta += d
			}
			if opened != tc.wantOpen || delta != tc.wantDelta {
				t.Errorf("scanLine(%q) = (opened=%d, delta=%d), want (opened=%d, delta=%d)",
					tc.lines, opened, delta, tc.wantOpen, tc.wantDelta)
			}
		})
	}

	// Verify differential parity on a full TS file combining all regex/comment/template traps.
	src := `export function regexTraps(input: string, n: number) {
  const a = /* c1 */ /* c2 */ /\{fake\}/;
  const b = "foo*/" / 2;
  const c = /a*/ / 2;
  /* multi
     line */ /\{alsoFake\}/.test(input);
  const d = ` + "`" + `start
${/}/} end` + "`" + ` / 2;
  if (n > 0) {
    return /* c3 */ /\{ret\}/.test(input) ? a : b;
  }
  return c + d;
}

export function afterRegexTraps() {
  return 1;
}
`
	lines := strings.Split(src, "\n")
	want := legacyExtractSymbolsFromLines("src/regex_traps.ts", lines)
	got := extractSymbolsWithText("src/regex_traps.ts", "", lines)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("extractSymbolsWithText mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestLineScanRingLookaheadAndBraceClosure(t *testing.T) {
	t.Run("consecutive multiline lookaheads stay synchronized with ring", func(t *testing.T) {
		src := `export class Pipeline {
  // Overlapping/consecutive multiline method and non-method calls
  public async stepOne(
    a: number,
    b: number,
  ): Promise<number> {
    helperCall(
      a,
      b,
    );
    anotherCall(
      a,
      b,
    ),
    return a + b;
  }

  protected stepTwo(
    x: string,
    y: string,
  )
  {
    return x + y;
  }
}
`
		lines := strings.Split(src, "\n")
		want := legacyExtractSymbolsFromLines("src/pipeline.ts", lines)
		got := extractSymbolsWithText("src/pipeline.ts", "", lines)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("multiline lookahead mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}

		// Directly exercise ring.at with interleaved lookahead to confirm sequential
		// and lookahead paths return identical scans without desynchronizing r.scanned.
		var ring lineScanRing
		ring.init(lines, false, true)
		var ref lineScanRing
		ref.init(lines, false, true)
		for i := range lines {
			gotScan := ring.at(i)
			wantScan := ref.at(i)
			if gotScan != wantScan {
				t.Fatalf("line %d: ring.at=%+v, ref.at=%+v", i, gotScan, wantScan)
			}
			// Trigger lookahead on multiline start lines.
			if strings.Contains(lines[i], "(") && !strings.Contains(lines[i], ")") {
				for k := i + 1; k < min(i+4, len(lines)); k++ {
					_ = ring.at(k)
				}
			}
		}
		if ring.scanned != len(lines) {
			t.Fatalf("ring.scanned = %d, want %d", ring.scanned, len(lines))
		}
	})

	t.Run("brace closure handles positive zero and multi-close negative deltas", func(t *testing.T) {
		src := `export function oneLiner() { return 1; }
export function outer() {
  const mid = () => {
    const inner = () => { return 42; };
    const deep = () => {
      const x = 1;
      return x; }; };
  return mid();
}
export function afterClose() {
  return 2;
}
`
		lines := strings.Split(src, "\n")
		want := legacyExtractSymbolsFromLines("src/closure.ts", lines)
		got := extractSymbolsWithText("src/closure.ts", "", lines)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("brace closure mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
		if len(got) != 6 {
			t.Fatalf("expected 6 symbols, got %d: %+v", len(got), got)
		}
		// Verify multi-close line 7 closes both deep (line 5) and mid (line 3), while outer closes at line 9.
		wantEnds := map[string]int{
			"oneLiner":   1,
			"outer":      9,
			"mid":        7,
			"inner":      4,
			"deep":       7,
			"afterClose": 12,
		}
		for _, sym := range got {
			if we, ok := wantEnds[sym.Name]; ok && sym.EndLine != we {
				t.Errorf("symbol %s EndLine = %d, want %d", sym.Name, sym.EndLine, we)
			}
		}
	})
}

func TestExtractSymbolsInto_MatchesUnpooledAndReusesScratch(t *testing.T) {
	scratch := make([]symbolInfo, 0, 128)

	// 1. Go scan + bytes
	goSrc := "package p\n\ntype S struct{}\n\nfunc (s *S) Run() {\n\treturn\n}\n"
	wantGo, wantOK := extractGoSymbolsScan(goSrc)
	gotGo, gotOK := extractGoSymbolsScanInto(goSrc, scratch)
	if !wantOK || !gotOK || !reflect.DeepEqual(gotGo, wantGo) {
		t.Fatalf("extractGoSymbolsScanInto mismatch: ok=%v/%v got=%+v want=%+v", gotOK, wantOK, gotGo, wantGo)
	}
	if cap(gotGo) != 128 {
		t.Fatalf("expected extractGoSymbolsScanInto to reuse scratch cap 128, got %d", cap(gotGo))
	}

	gotBytes, bytesOK := extractGoSymbolsFromBytesInto("p.go", []byte(goSrc), scratch)
	if !bytesOK || !reflect.DeepEqual(gotBytes, wantGo) || cap(gotBytes) != 128 {
		t.Fatalf("extractGoSymbolsFromBytesInto mismatch: ok=%v cap=%d got=%+v", bytesOK, cap(gotBytes), gotBytes)
	}
	clear(gotBytes)

	// Failure path clears partially written elements in scratch.
	badGo := "package p\nfunc Good() {}\nfunc Broken( {\n"
	if res, ok := extractGoSymbolsScanInto(badGo, scratch); ok || res != nil {
		t.Fatalf("expected malformed Go to fail, got ok=%v res=%+v", ok, res)
	}
	for i, s := range scratch[:cap(scratch)] {
		if s.Name != "" || s.Kind != "" || s.Receiver != "" || s.Signature != "" {
			t.Fatalf("scratch[%d] retained stale header after failed Go scan: %+v", i, s)
		}
	}

	// 2. Brace (TypeScript)
	tsSrc := buildTSClassSource(10)
	tsLines := strings.Split(tsSrc, "\n")
	wantTS := extractSymbolsWithText("svc.ts", "", tsLines)
	gotTS := extractSymbolsWithTextInto("svc.ts", "", tsLines, scratch)
	if !reflect.DeepEqual(gotTS, wantTS) || cap(gotTS) != 128 {
		t.Fatalf("extractSymbolsWithTextInto TS mismatch: cap=%d len=%d/%d", cap(gotTS), len(gotTS), len(wantTS))
	}

	// 3. Python
	pyLines := []string{"class Worker:", "    def run(self):", "        return 1"}
	wantPy := extractSymbolsFromLinesNonAST("w.py", ".py", pyLines)
	gotPy := extractSymbolsFromLinesNonASTInto("w.py", ".py", pyLines, scratch)
	if !reflect.DeepEqual(gotPy, wantPy) || cap(gotPy) != 128 {
		t.Fatalf("extractSymbolsFromLinesNonASTInto Python mismatch: cap=%d got=%+v want=%+v", cap(gotPy), gotPy, wantPy)
	}
}

func BenchmarkExtractSymbols_TS200Files_Scratch(b *testing.B) {
	src := buildTSClassSource(60) // ~1023 lines
	files := make([][]string, 200)
	for i := range files {
		files[i] = strings.Split(src, "\n")
	}
	var scratch []symbolInfo
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j, lines := range files {
			scratch = extractSymbolsWithTextInto(fmt.Sprintf("src/service_%d.ts", j), "", lines, scratch)
			clear(scratch)
		}
	}
}

func TestExtractSymbolsFromBytesInto_ParityAcrossLanguagesAndEdges(t *testing.T) {
	smaliSrc := strings.Join([]string{
		".class public Lcom/example/Foo;",
		".super Ljava/lang/Object;",
		".method public constructor <init>()V",
		"    invoke-direct {p0}, Ljava/lang/Object;-><init>()V",
		"    return-void",
		".end method",
		".method private static helper(I)Ljava/lang/String; # trailing comment",
		"    const-string v0, \"ok\"",
		"    return-object v0",
		".method public unclosedFollowup(II)I",
		"    add-int v0, p1, p2",
		"    return v0",
	}, "\n")

	rustSrc := strings.Join([]string{
		"pub struct Engine {",
		"    count: usize,",
		"}",
		"",
		"impl Engine {",
		"    pub fn new(count: usize) -> Self {",
		"        Self { count }",
		"    }",
		"    pub async fn run(&self) -> usize {",
		"        self.count",
		"    }",
		"}",
		"",
		"pub trait Runner {",
		"    fn step(&mut self);",
		"}",
	}, "\n")

	tsMultiline := strings.Join([]string{
		"export class Service {",
		"  async compute(",
		"    a: number,",
		"    b: number",
		"  ): Promise<number> {",
		"    const re = /foo\\{bar\\}/g;",
		"    const tpl = `value ${a + b}`;",
		"    return a + b;",
		"  }",
		"  nextLineBrace(",
		"    x: string",
		"  )",
		"  {",
		"    return x;",
		"  }",
		"  callOnly(",
		"    y: string",
		"  );",
		"}",
		"const arrowOne = (x: number) => x + 1;",
		"export function unclosedAtEOF(z: number) {",
		"  return z;",
	}, "\n")

	cases := []struct {
		name string
		rel  string
		src  string
	}{
		{"ts_class", "src/service.ts", buildTSClassSource(12)},
		{"ts_multiline_unclosed_no_nl", "src/multi.ts", tsMultiline},
		{"ts_multiline_unclosed_with_nl", "src/multi.ts", tsMultiline + "\n"},
		{"ts_crlf", "src/crlf.ts", strings.ReplaceAll(tsMultiline, "\n", "\r\n") + "\r\n"},
		{"js_mjs", "src/mod.mjs", "export function alpha(a) {\n  return a;\n}\nconst beta = (x) => {\n  return x * 2;\n};\n"},
		{"py_class", "pkg/proc.py", buildPyClassSource(20)},
		{"pyi_stub_no_nl", "pkg/stub.pyi", "class Api:\n    def fetch(self, url: str) -> bytes:\n        ...\n\nasync def run() -> None:\n    pass"},
		{"py_crlf", "pkg/crlf.py", "class C:\r\n    def m(self):\r\n        return 1\r\n"},
		{"rust", "src/lib.rs", rustSrc},
		{"smali_no_nl", "app/Foo.smali", smaliSrc},
		{"smali_with_nl", "app/Foo.smali", smaliSrc + "\n"},
		{"go_valid", "pkg/p.go", "package p\n\ntype S struct{}\n\nfunc (s *S) Run() {\n\t_ = 1\n}\n"},
		{"go_malformed_fallback", "pkg/bad.go", "package p\nfunc Good() {\n\treturn\n}\nfunc Broken( {\n"},
		{"empty_ts", "src/empty.ts", ""},
		{"empty_py", "pkg/empty.py", ""},
		{"empty_smali", "app/empty.smali", ""},
		{"single_nl_ts", "src/nl.ts", "\n"},
		{"unsupported_json", "data/config.json", `{"a": 1}`},
	}

	var scratch []symbolInfo
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines := strings.Split(tc.src, "\n")
			want := extractSymbolsWithText(tc.rel, tc.src, lines)
			got := extractSymbolsFromBytesInto(tc.rel, []byte(tc.src), nil)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("extractSymbolsFromBytesInto(%s) mismatch:\ngot:  %+v\nwant: %+v", tc.rel, got, want)
			}
			scratch = extractSymbolsFromBytesInto(tc.rel, []byte(tc.src), scratch)
			if len(scratch) != len(want) || (len(want) > 0 && !reflect.DeepEqual(scratch, want)) {
				t.Fatalf("extractSymbolsFromBytesInto(%s, scratch) mismatch:\ngot:  %+v\nwant: %+v", tc.rel, scratch, want)
			}
			clear(scratch)
		})
	}
}

func TestExtractBraceSymbols_FusedBytesVsLinesParity(t *testing.T) {
	fixtures := []struct {
		name string
		ext  string
		src  string
	}{
		{
			name: "js_regex_templates_inline_comments",
			ext:  ".js",
			src: "/* header */\n" +
				"const handler = /* c1 */ /* c2 */ /* c3 */ /* c4 */ /* c5 */ /foo\\{bar\\}/;\n" +
				"export function render(x) {\n" +
				"  const tpl = `hello ${(() => {\n" +
				"    return x + 1;\n" +
				"  })()}`;\n" +
				"  const s = \"escaped \\\nnot a decl\";\n" +
				"  const r = /unclosed \\\n  const obj = {\n" +
				"    onClick: async (e) => {\n" +
				"      return e;\n" +
				"    },\n" +
				"    onHover: function(ev) {\n" +
				"      return ev;\n" +
				"    }\n" +
				"  };\n" +
				"  return tpl;\n" +
				"}\n",
		},
		{
			name: "ts_methods_arrow_multiline_crlf",
			ext:  ".ts",
			src: "export interface Config {\r\n" +
				"  port: number;\r\n" +
				"}\r\n" +
				"export abstract class Service {\r\n" +
				"  public async fetchItems<T>(\r\n" +
				"    id: string,\r\n" +
				"    limit: number,\r\n" +
				"  ): Promise<T[]> {\r\n" +
				"    const helper = (v: number) => v * 2;\r\n" +
				"    const fnVar = function\r\n" +
				"      () { return 1; };\r\n" +
				"    if (limit > 0) {\r\n" +
				"      return [];\r\n" +
				"    }\r\n" +
				"    return helper(limit) as unknown as T[];\r\n" +
				"  }\r\n" +
				"}\r\n",
		},
		{
			name: "tsx_component",
			ext:  ".tsx",
			src: "export const Widget = ({ title }: Props) => {\n" +
				"  const onPress = () => {\n" +
				"    return title;\n" +
				"  };\n" +
				"  return <button onClick={onPress}>{title}</button>;\n" +
				"};\n",
		},
		{
			name: "rust_impl_and_fns",
			ext:  ".rs",
			src: "pub async unsafe fn boot<T>(cfg: T) -> Result<(), Error> {\n" +
				"    let x = 1;\n" +
				"    Ok(())\n" +
				"}\n" +
				"impl Server {\n" +
				"    pub(crate) fn handle_req(&self, id: u64) -> bool {\n" +
				"        id > 0\n" +
				"    }\n" +
				"}\n",
		},
		{
			name: "java_class_methods",
			ext:  ".java",
			src: "public class OrderService {\n" +
				"    public static void main(String[] args) {\n" +
				"        System.out.println(\"hi\");\n" +
				"    }\n" +
				"    private processOrder(int id) {\n" +
				"        if (id > 0) {\n" +
				"            return;\n" +
				"        }\n" +
				"    }\n" +
				"}\n",
		},
		{
			name: "c_functions",
			ext:  ".c",
			src: "/* block\ncomment */\n" +
				"compute(int a, int b) {\n" +
				"    return a + b;\n" +
				"}\n",
		},
		{
			name: "cpp_class_and_methods",
			ext:  ".cpp",
			src: "class Engine {\n" +
				"public:\n" +
				"    run(int steps) {\n" +
				"        for (int i = 0; i < steps; i++) {\n" +
				"            step(i);\n" +
				"        }\n" +
				"    }\n" +
				"};\n",
		},
		{
			name: "csharp_class",
			ext:  ".cs",
			src: "public class Repo {\n" +
				"    public async Task Save(\n" +
				"        string key,\n" +
				"        string val\n" +
				"    ) {\n" +
				"        await Write(key, val);\n" +
				"    }\n" +
				"}\n",
		},
		{
			name: "kotlin_class",
			ext:  ".kt",
			src: "class Worker {\n" +
				"    execute(job: String) {\n" +
				"        println(job)\n" +
				"    }\n" +
				"}\n",
		},
		{
			name: "swift_func",
			ext:  ".swift",
			src: "class Coordinator {\n" +
				"    func start() {\n" +
				"        print(\"go\")\n" +
				"    }\n" +
				"}\n",
		},
		{
			name: "php_class",
			ext:  ".php",
			src: "<?php\n" +
				"class Controller {\n" +
				"    public function index($req) {\n" +
				"        return $req;\n" +
				"    }\n" +
				"}\n",
		},
		{
			name: "scala_class",
			ext:  ".scala",
			src: "class Pipeline {\n" +
				"  def transform(x: Int) = {\n" +
				"    x + 1\n" +
				"  }\n" +
				"}\n",
		},
		{
			name: "go_fallback_brace_scanner",
			ext:  ".go",
			src: "package broken\n\n" +
				"type Svc struct {\n" +
				"\tName string\n" +
				"}\n\n" +
				"func (s *Svc) Run(x int) int {\n" +
				"\traw := `line1\n" +
				"func fake() {}\n" +
				"`\n" +
				"\t_ = raw\n" +
				"\treturn x + 1\n" +
				"}\n",
		},
		{
			name: "empty_file",
			ext:  ".ts",
			src:  "",
		},
		{
			name: "no_trailing_newline",
			ext:  ".ts",
			src:  "export function tail() { return 1; }",
		},
	}

	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			lines := strings.Split(tc.src, "\n")
			want := extractBraceSymbolsInto(tc.ext, lines, nil)
			got := extractBraceSymbolsFromBytesInto(tc.ext, []byte(tc.src), nil)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("extractBraceSymbolsFromBytesInto(%s) mismatch:\ngot:  %+v\nwant: %+v", tc.ext, got, want)
			}

			// Also verify field-for-field lineScanRing parity between byte and line modes.
			isGo := tc.ext == ".go"
			isJS := isJSOrTSExt(tc.ext)
			var byteRing, lineRing lineScanRing
			byteRing.initBytes([]byte(tc.src), isGo, isJS)
			lineRing.init(lines, isGo, isJS)
			for i := 0; ; i++ {
				bEnt, bOK := byteRing.entryAt(i)
				lEnt, lOK := lineRing.entryAt(i)
				if bOK != lOK {
					t.Fatalf("line %d: eof mismatch byteOK=%v lineOK=%v", i, bOK, lOK)
				}
				if !bOK {
					break
				}
				if bEnt != lEnt {
					t.Fatalf("line %d: ring entry mismatch:\nbyte: %+v\nline: %+v", i, bEnt, lEnt)
				}
			}
		})
	}
}

func TestExtractSymbolsFromBytesInto_ZeroAllocsSteadyState(t *testing.T) {
	tsData := []byte(buildTSClassSource(60))
	pyData := []byte(buildPyClassSource(120))
	var smaliSB strings.Builder
	for i := range 60 {
		fmt.Fprintf(&smaliSB, ".method public static fn%03d(I)I\n    return p0\n.end method\n\n", i)
	}
	smaliData := []byte(smaliSB.String())

	cases := []struct {
		name string
		rel  string
		data []byte
	}{
		{"ts", "src/service.ts", tsData},
		{"py", "pkg/processor.py", pyData},
		{"smali", "app/Service.smali", smaliData},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scratch := make([]symbolInfo, 0, 512)
			// Warm up once to verify non-empty extraction.
			scratch = extractSymbolsFromBytesInto(tc.rel, tc.data, scratch)
			if len(scratch) == 0 {
				t.Fatalf("expected non-empty symbols for %s", tc.rel)
			}
			clear(scratch)
			allocs := testing.AllocsPerRun(50, func() {
				scratch = extractSymbolsFromBytesInto(tc.rel, tc.data, scratch)
				clear(scratch)
			})
			if allocs != 0 {
				t.Fatalf("extractSymbolsFromBytesInto(%s) allocated %.1f times/run, want 0", tc.rel, allocs)
			}
		})
	}
}

func TestByteSymbolHelpers_DoNotAliasMutableBuffers(t *testing.T) {
	// Direct readfn.go byte helpers must clone Name, Receiver, Signature, Suggestions, and Text.
	tsBuf := []byte("export class Alpha {\n  computeTotal(x: number) {\n    return x + 1;\n  }\n}\n")
	fnRes := extractFunctionBytes("src/a.ts", tsBuf, "computeTotal", 50)
	atRes := extractFunctionAtBytes("src/a.ts", tsBuf, 3, 50)
	missRes := extractFunctionBytes("src/a.ts", tsBuf, "computeTotl", 50)
	batchRes := extractFunctionsBatchBytes("src/a.ts", tsBuf, []string{"Alpha", "computeTotal"}, 50)

	smaliBuf := []byte(".method public calcSum(II)I\n    add-int v0, p1, p2\n    return v0\n.end method\n")
	smaliRes := extractFunctionBytes("app/A.smali", smaliBuf, "calcSum", 50)

	goBuf := []byte("package p\n\ntype Svc struct{}\n\nfunc (s *Svc) Handle() int {\n\treturn 42\n}\n")
	goRes := extractFunctionBytes("pkg/p.go", goBuf, "Handle", 50)

	// Overwrite every source buffer with 'X' to prove no returned string aliases them.
	for i := range tsBuf {
		tsBuf[i] = 'X'
	}
	for i := range smaliBuf {
		smaliBuf[i] = 'X'
	}
	for i := range goBuf {
		goBuf[i] = 'X'
	}

	if !fnRes.Found || fnRes.Symbol != "computeTotal" || !strings.Contains(fnRes.Text, "computeTotal") {
		t.Fatalf("extractFunctionBytes aliased source buffer: %+v", fnRes)
	}
	if !atRes.Found || atRes.Symbol != "computeTotal" || !strings.Contains(atRes.Text, "return x + 1;") {
		t.Fatalf("extractFunctionAtBytes aliased source buffer: %+v", atRes)
	}
	if missRes.Found || len(missRes.Suggestions) == 0 || missRes.Suggestions[0] != "computeTotal" {
		t.Fatalf("extractFunctionBytes suggestions aliased source buffer: %+v", missRes)
	}
	if len(batchRes) != 2 || batchRes[0].Symbol != "Alpha" || batchRes[1].Symbol != "computeTotal" {
		t.Fatalf("extractFunctionsBatchBytes aliased source buffer: %+v", batchRes)
	}
	if !smaliRes.Found || smaliRes.Symbol != "calcSum" || smaliRes.Signature != "(II)I" {
		t.Fatalf("extractFunctionBytes(smali) aliased source buffer: %+v", smaliRes)
	}
	if !goRes.Found || goRes.Symbol != "Handle" || goRes.Receiver != "*Svc" {
		t.Fatalf("extractFunctionBytes(go) aliased source buffer: %+v", goRes)
	}

	// End-to-end sandbox mutation check: staged file edited after fs.symbols / fs.readFn / fs.readFnAt / fs.findSymbol / fs.grepFn / fs.callers.
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "svc.ts"), "export function targetFn(x: number) {\n  return x + 1;\n}\nexport function callerFn() {\n  return targetFn(5);\n}\n")
	res := execNoShell(dir, `
		const syms = fs.symbols("svc.ts");
		const found = fs.findSymbol("targetFn", { includeText: true });
		const gfn = fs.grepFn("return x", "**/*.ts");
		const callers = fs.callers("targetFn", "**/*.ts");
		const rfn = fs.readFn("svc.ts", "targetFn");
		const rfnAt = fs.readFnAt("svc.ts", 2);
		fs.write("svc.ts", "export function overwritten() { return 0; }\n");
		console.log(JSON.stringify({
			sym0: syms[0].name,
			found0: found[0].name,
			foundText: found[0].text.includes("targetFn"),
			gfn0: gfn[0].symbol,
			caller0: callers[0].caller,
			rfnSym: rfn.symbol,
			rfnAtSym: rfnAt.symbol,
		}));
	`)
	if res.Error != "" {
		t.Fatalf("sandbox test failed: %s", res.Error)
	}
	wantSub := `"sym0":"targetFn","found0":"targetFn","foundText":true,"gfn0":"targetFn","caller0":"callerFn","rfnSym":"targetFn","rfnAtSym":"targetFn"`
	if !strings.Contains(res.Stdout, wantSub) {
		t.Fatalf("unexpected sandbox output:\ngot:  %s\nwant substring: %s", res.Stdout, wantSub)
	}
}

func build48KiBSource(lang string) []byte {
	var sb strings.Builder
	switch lang {
	case "go":
		sb.WriteString("package benchpkg\n\n")
		for i := 0; sb.Len() < 48*1024; i++ {
			fmt.Fprintf(&sb, "func ProcessItem%03d(a, b int) int {\n\tx := a + b + %d\n\tif x > 100 {\n\t\treturn targetHelper(x)\n\t}\n\treturn x * 2\n}\n\n", i, i)
		}
	case "ts":
		sb.WriteString("export class BenchmarkService {\n")
		for i := 0; sb.Len() < 48*1024; i++ {
			fmt.Fprintf(&sb, "  processItem%03d(a: number, b: number): number {\n    const x = a + b + %d;\n    if (x > 100) {\n      return targetHelper(x);\n    }\n    return x * 2;\n  }\n\n", i, i)
		}
		sb.WriteString("}\n")
	case "py":
		sb.WriteString("class BenchmarkService:\n")
		for i := 0; sb.Len() < 48*1024; i++ {
			fmt.Fprintf(&sb, "    def process_item_%03d(self, a: int, b: int) -> int:\n        x = a + b + %d\n        if x > 100:\n            return target_helper(x)\n        return x * 2\n\n", i, i)
		}
	}
	return []byte(sb.String())
}

func BenchmarkExtractSymbolsFromBytes_48KiB(b *testing.B) {
	cases := []struct {
		name string
		rel  string
		data []byte
	}{
		{"Go", "bench.go", build48KiBSource("go")},
		{"TS", "bench.ts", build48KiBSource("ts")},
		{"Py", "bench.py", build48KiBSource("py")},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			var scratch []symbolInfo
			scratch = extractSymbolsFromBytesInto(tc.rel, tc.data, scratch)
			clear(scratch)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				scratch = extractSymbolsFromBytesInto(tc.rel, tc.data, scratch)
				clear(scratch)
			}
		})
	}
}

func BenchmarkEndToEnd_20x48KiB_ReadSmartAndCallers(b *testing.B) {
	for _, lang := range []struct {
		name string
		ext  string
		call string
	}{
		{"Go", ".go", "targetHelper"},
		{"TS", ".ts", "targetHelper"},
	} {
		dir := b.TempDir()
		src := build48KiBSource(strings.ToLower(lang.name))
		paths := make([]string, 20)
		for i := range 20 {
			rel := fmt.Sprintf("file_%02d%s", i, lang.ext)
			paths[i] = rel
			mustWriteBytes(b, filepath.Join(dir, rel), src)
		}

		b.Run("ReadSmart_"+lang.name, func(b *testing.B) {
			realRoot, err := filepath.EvalSymlinks(dir)
			if err != nil {
				realRoot = dir
			}
			sb := &sandbox{
				root:            dir,
				realRoot:        realRoot,
				originals:       make(map[string]origFileSnap),
				absByRel:        make(map[string]string),
				committedOnDisk: make(map[string]bool),
				staged:          make(map[string][]byte),
			}
			opts := normalizeReadSmartOptions(readSmartOptions{MaxBytes: 12000, Symbols: true})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sb.ledger = newExecLedger()
				out, err := sb.readSmartFiles(paths, opts)
				if err != nil || len(out) == 0 {
					b.Fatalf("readSmartFiles failed: err=%v len=%d", err, len(out))
				}
			}
		})

		b.Run("Callers_"+lang.name, func(b *testing.B) {
			code := fmt.Sprintf(`fs.callers(%q, "**/*%s");`, lang.call, lang.ext)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res := execNoShell(dir, code)
				if res.Error != "" {
					b.Fatalf("callers failed: %s", res.Error)
				}
			}
		})
	}
}


