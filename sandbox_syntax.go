package main

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
)

var (
	syntaxLineColRe   = regexp.MustCompile(`Line (\d+):(\d+)`)
	syntaxAtLineColRe = regexp.MustCompile(`at [^:\s]*:(\d+):(\d+)`)
)

func extractSyntaxErrorLocation(err error, errText string) (line, col int, ok bool) {
	var cse *goja.CompilerSyntaxError
	if errors.As(err, &cse) && cse.File != nil {
		pos := cse.File.Position(cse.Offset)
		if pos.Line > 0 {
			return pos.Line, pos.Column, true
		}
	}
	for _, re := range []*regexp.Regexp{syntaxLineColRe, syntaxAtLineColRe} {
		if m := re.FindStringSubmatch(errText); len(m) == 3 {
			l, errL := strconv.Atoi(m[1])
			c, errC := strconv.Atoi(m[2])
			if errL == nil && errC == nil && l > 0 {
				return l, c, true
			}
		}
	}
	return 0, 0, false
}

func computeSnippetLineRange(lines []string, line int) (errLine, startLine, endLine int, pastEOF bool) {
	errLine = line
	if errLine > len(lines) {
		errLine = len(lines)
		pastEOF = true
	}
	startLine = max(1, errLine-1)
	if len(lines) >= 3 && (pastEOF || (errLine == len(lines) && strings.TrimSpace(lines[errLine-1]) == "")) {
		startLine = max(1, errLine-2)
	}
	endLine = min(len(lines), errLine+1)
	return errLine, startLine, endLine, pastEOF
}

func windowErrorLineRunes(rawRunes []rune, col, maxDisplayRunes int) ([]rune, int) {
	if len(rawRunes) <= maxDisplayRunes {
		return rawRunes, col
	}
	c := min(max(col, 1), len(rawRunes)+1)
	winStart := max(0, c-1-60)
	winEnd := min(len(rawRunes), winStart+maxDisplayRunes)
	if winEnd == len(rawRunes) {
		winStart = max(0, winEnd-maxDisplayRunes)
	}
	prefixDots := ""
	if winStart > 0 {
		prefixDots = "..."
	}
	suffixDots := ""
	if winEnd < len(rawRunes) {
		suffixDots = "..."
	}
	displayRunes := []rune(prefixDots + string(rawRunes[winStart:winEnd]) + suffixDots)
	caretCol := col
	if col >= 1 {
		caretCol = col - winStart + len(prefixDots)
	}
	return displayRunes, caretCol
}

func buildCaretLine(displayRunes []rune, caretCol int) string {
	caretIdx := min(max(caretCol-1, 0), len(displayRunes))
	var caret strings.Builder
	for i := range caretIdx {
		if displayRunes[i] == '\t' {
			caret.WriteByte('\t')
		} else {
			caret.WriteByte(' ')
		}
	}
	caret.WriteByte('^')
	return caret.String()
}

func formatSyntaxErrorSnippet(code string, line, col int) string {
	if line < 1 || code == "" {
		return ""
	}
	norm := strings.ReplaceAll(code, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")
	if len(lines) == 0 {
		return ""
	}

	errLine, startLine, endLine, pastEOF := computeSnippetLineRange(lines, line)
	width := len(strconv.Itoa(endLine))

	const maxDisplayRunes = 160
	var b strings.Builder
	for ln := startLine; ln <= endLine; ln++ {
		rawRunes := []rune(lines[ln-1])
		if ln != errLine {
			display := string(rawRunes)
			if len(rawRunes) > maxDisplayRunes {
				display = string(rawRunes[:maxDisplayRunes]) + "..."
			}
			fmt.Fprintf(&b, "  %*d | %s\n", width, ln, display)
			continue
		}

		displayRunes, caretCol := windowErrorLineRunes(rawRunes, col, maxDisplayRunes)
		fmt.Fprintf(&b, "> %*d | %s\n", width, ln, string(displayRunes))
		if !pastEOF && caretCol >= 1 {
			fmt.Fprintf(&b, "  %*s | %s\n", width, "", buildCaretLine(displayRunes, caretCol))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatGojaSyntaxErrorForSession(code string, err error, lineOffset int, ctx jsModeHintContext) string {
	errText := err.Error()
	if line, col, ok := extractSyntaxErrorLocation(err, errText); ok {
		userLine := max(line-lineOffset, 1)
		if lineOffset > 0 && userLine != line {
			errText = strings.Replace(errText, fmt.Sprintf("Line %d:%d", line, col), fmt.Sprintf("Line %d:%d", userLine, col), 1)
			errText = strings.Replace(errText, fmt.Sprintf(":%d:%d", line, col), fmt.Sprintf(":%d:%d", userLine, col), 1)
		}
		if snip := formatSyntaxErrorSnippet(code, userLine, col); snip != "" {
			errText += "\n" + snip
		}
	}
	errText = appendJSModeHint(code, errText, ctx)
	return errText
}

// rewriteTopLevelLexicalDeclarations rewrites top-level let/const/class
// statements in a persistent session into REPL-rebindable var declarations so
// reusing variable names across turns never fails with "Identifier '...' has
// already been declared", while preserving cross-turn readability, var/function
// persistence, "use strict" directives, and inner block/loop let/const scoping.
func rewriteTopLevelLexicalDeclarations(code string, astProg *ast.Program) (string, bool) {
	if astProg == nil {
		return code, false
	}
	type textEdit struct {
		start int
		end   int
		rep   string
	}
	var edits []textEdit
	for _, stmt := range astProg.Body {
		switch s := stmt.(type) {
		case *ast.LexicalDeclaration:
			start := int(s.Idx) - 1
			if start < 0 || start >= len(code) {
				continue
			}
			switch {
			case strings.HasPrefix(code[start:], "const"):
				edits = append(edits, textEdit{start: start, end: start + len("const"), rep: "var  "})
			case strings.HasPrefix(code[start:], "let"):
				edits = append(edits, textEdit{start: start, end: start + len("let"), rep: "var"})
			}
		case *ast.ClassDeclaration:
			if s.Class == nil || s.Class.Name == nil {
				continue
			}
			name := s.Class.Name.Name.String()
			start := int(s.Class.Class) - 1
			end := int(s.Class.Idx1()) - 1
			if name == "" || start < 0 || end < start || end > len(code) || !strings.HasPrefix(code[start:], "class") {
				continue
			}
			edits = append(edits, textEdit{start: start, end: start + len("class"), rep: "var " + name + " = class"})
			if end >= len(code) || code[end] != ';' {
				edits = append(edits, textEdit{start: end, end: end, rep: ";"})
			}
		}
	}
	if len(edits) == 0 {
		return code, false
	}
	var b strings.Builder
	b.Grow(len(code) + len(edits)*16)
	pos := 0
	for _, e := range edits {
		if e.start < pos {
			continue
		}
		b.WriteString(code[pos:e.start])
		b.WriteString(e.rep)
		pos = e.end
	}
	b.WriteString(code[pos:])
	return b.String(), true
}

func parseAndCompileScriptWithBudget(src string, budget *vmRegExpBudget) (*goja.Program, *ast.Program, vmHardeningFlags, error) {
	return parseAndCompileScriptWithOptions(src, budget, false)
}

func parseAndCompileScriptWithOptions(src string, budget *vmRegExpBudget, isolateLexical bool) (*goja.Program, *ast.Program, vmHardeningFlags, error) {
	astProg, err := goja.Parse("", src)
	if err != nil {
		return nil, nil, 0, err
	}
	if isolateLexical {
		if rewritten, changed := rewriteTopLevelLexicalDeclarations(src, astProg); changed {
			// Validate the original AST first so same-turn duplicate lexical
			// declarations still fail with Goja's exact SyntaxError/location.
			if _, earlyErr := goja.CompileAST(astProg, false); earlyErr != nil {
				return nil, nil, 0, earlyErr
			}
			if rewrittenAST, werr := goja.Parse("", rewritten); werr == nil {
				src = rewritten
				astProg = rewrittenAST
			}
		}
	}
	hardening, explicitBigInt := scanASTHardeningDetail(astProg)
	needBigInt := hardening&hardeningBigInt != 0 || explicitBigInt || (budget != nil && budget.bigIntTainted)
	needObjCopy := hardening&hardeningObjectCopy != 0
	if needBigInt || needObjCopy {
		if needBigInt {
			hardening |= hardeningBigInt
		}
		helperName := budget.ensureBigIntHelperName()
		rewritten, rwErr := rewriteSandboxAST(src, astProg, helperName, maxBigIntBits(budget.allocLimit()), false, needBigInt)
		if rwErr != nil {
			return nil, nil, 0, rwErr
		}
		if rewritten != src {
			prog, err := goja.Compile("", rewritten, false)
			if err != nil {
				return nil, nil, 0, err
			}
			if explicitBigInt && budget != nil {
				budget.bigIntTainted = true
			}
			return prog, astProg, hardening, nil
		}
	}
	prog, err := goja.CompileAST(astProg, false)
	if err != nil {
		return nil, nil, 0, err
	}
	if explicitBigInt && budget != nil {
		budget.bigIntTainted = true
	}
	return prog, astProg, hardening, nil
}

func compileScriptForSession(code string, budget *vmRegExpBudget, isolateLexical bool) (prog *goja.Program, lineOffset int, hardening vmHardeningFlags, err error) {
	prog, _, hardening, err = parseAndCompileScriptWithOptions(code, budget, isolateLexical)
	if err != nil && strings.Contains(err.Error(), "Illegal return statement") {
		prog, _, hardening, err = parseAndCompileScriptWithOptions("(function(){\n"+code+"\n})()", budget, false)
		if err != nil {
			return nil, 1, 0, err
		}
		return prog, 1, hardening, nil
	}
	if err != nil {
		return nil, 0, 0, err
	}
	return prog, 0, hardening, nil
}

func compileScriptWithBudget(code string, budget *vmRegExpBudget) (prog *goja.Program, lineOffset int, hardening vmHardeningFlags, err error) {
	return compileScriptForSession(code, budget, false)
}

func compileScript(code string) (prog *goja.Program, lineOffset int, hardening vmHardeningFlags, err error) {
	return compileScriptWithBudget(code, nil)
}
