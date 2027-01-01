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

func parseAndCompileScriptWithBudget(src string, budget *vmRegExpBudget) (*goja.Program, *ast.Program, vmHardeningFlags, error) {
	astProg, err := goja.Parse("", src)
	if err != nil {
		return nil, nil, 0, err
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

func compileScriptWithBudget(code string, budget *vmRegExpBudget) (prog *goja.Program, lineOffset int, hardening vmHardeningFlags, err error) {
	prog, _, hardening, err = parseAndCompileScriptWithBudget(code, budget)
	if err != nil && strings.Contains(err.Error(), "Illegal return statement") {
		prog, _, hardening, err = parseAndCompileScriptWithBudget("(function(){\n"+code+"\n})()", budget)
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

func compileScript(code string) (prog *goja.Program, lineOffset int, hardening vmHardeningFlags, err error) {
	return compileScriptWithBudget(code, nil)
}
