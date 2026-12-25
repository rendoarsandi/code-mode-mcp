package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
)

const (
	maxSyntaxCheckWarnings   = 10
	maxSyntaxCheckFiles      = 20
	maxSyntaxCheckFileBytes  = 1024 * 1024     // 1 MiB per file
	maxSyntaxCheckTotalBytes = 2 * 1024 * 1024 // 2 MiB per turn
)

// syntaxCheckCandidateHook is an optional test hook invoked when a worker starts
// checking a candidate in checkEditedFilesSyntaxParallel. Nil in production.
var syntaxCheckCandidateHook atomic.Pointer[func(rel string)]

func isSyntaxCheckEligible(rel string, data []byte) bool {
	if len(data) == 0 || len(data) > maxSyntaxCheckFileBytes {
		return false
	}
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go", ".json":
		return true
	default:
		return false
	}
}

func checkEditedFileSyntax(rel string, data []byte) string {
	return checkEditedFileSyntaxCandidate(syntaxCandidate{
		rel:  rel,
		data: data,
	})
}

func checkEditedFileSyntaxCandidate(c syntaxCandidate) string {
	if len(c.data) == 0 || len(c.data) > maxSyntaxCheckFileBytes {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(c.rel))
	switch ext {
	case ".go":
		return checkEditedGoSyntax(c)
	case ".json":
		if json.Valid(c.data) {
			return ""
		}
		var sink any
		if err := json.Unmarshal(c.data, &sink); err != nil {
			msg := strings.TrimSpace(err.Error())
			if len(msg) > 160 {
				msg = trimUTF8Prefix(msg, 157) + "..."
			}
			return fmt.Sprintf("%s: invalid JSON: %s", c.rel, msg)
		}
		return fmt.Sprintf("%s: invalid JSON", c.rel)
	default:
		return ""
	}
}

func formatGoSyntaxError(err error) string {
	msg := strings.TrimSpace(err.Error())
	if nl := strings.IndexByte(msg, '\n'); nl >= 0 {
		msg = msg[:nl]
	}
	if len(msg) > 180 {
		msg = trimUTF8Prefix(msg, 177) + "..."
	}
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "string literal not terminated") || strings.Contains(lower, "newline in string") || strings.Contains(lower, "illegal character") {
		msg += " (hint: pass raw Go/backtick text via files: [{path,content}] or vars + fs.write — JS template literals unescape \\n and String.raw breaks on backticks)"
	}
	return msg
}

func parseAndFormatGoSyntaxError(rel string, src []byte) string {
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err == nil {
		return ""
	}
	return formatGoSyntaxError(err)
}

type goDeclSpan struct {
	start     int
	end       int
	startLine int
}

type goScanSummary struct {
	pkgStart  int
	headerEnd int
	decls     []goDeclSpan
	ok        bool
}

// computeChangedByteSpan returns the half-open byte span [start, end) in data
// that differs from orig, along with the deleted byte count in orig.
func computeChangedByteSpan(orig, data []byte) (start, end, deleted int) {
	minLen := min(len(orig), len(data))
	prefix := 0
	for prefix < minLen && orig[prefix] == data[prefix] {
		prefix++
	}
	maxSuffix := min(len(orig)-prefix, len(data)-prefix)
	suffix := 0
	for suffix < maxSuffix && orig[len(orig)-1-suffix] == data[len(data)-1-suffix] {
		suffix++
	}
	return prefix, len(data) - suffix, len(orig) - prefix - suffix
}

// scanGoFileStructure runs a single-pass zero-allocation Go lexer check over
// data to verify token validity, ()[]{} delimiter balance, package/import
// header bounds, and top-level declaration spans at delimiter depth 0 without
// building an AST or allocating token strings.
func scanGoFileStructure(data []byte, declBuf []goDeclSpan) goScanSummary {
	if len(data) == 0 {
		return goScanSummary{ok: false}
	}

	var g goDeclScanner
	g.src = unsafe.String(unsafe.SliceData(data), len(data))
	g.line = 1
	if bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}) {
		g.off = 3
	}

	var stackBuf [64]token.Token
	stack := stackBuf[:0]

	decls := declBuf[:0]

	const (
		phaseExpectPackage = iota
		phaseExpectPkgName
		phaseExpectPkgSemi
		phaseHeaderOrDecl
		phaseInImport
		phaseInDecl
	)

	phase := phaseExpectPackage
	seenDecl := false
	pkgStart := -1
	headerEnd := -1
	curDeclStart := -1
	curDeclLine := 0

	for {
		g.next()
		if g.hadErr || g.tok == token.ILLEGAL {
			return goScanSummary{ok: false}
		}
		tok := g.tok
		if tok == token.EOF {
			if len(stack) != 0 {
				return goScanSummary{ok: false}
			}
			switch phase {
			case phaseExpectPackage, phaseExpectPkgName:
				return goScanSummary{ok: false}
			case phaseExpectPkgSemi, phaseInImport:
				headerEnd = len(data)
			case phaseInDecl:
				decls = append(decls, goDeclSpan{start: curDeclStart, end: len(data), startLine: curDeclLine})
			}
			return goScanSummary{
				pkgStart:  pkgStart,
				headerEnd: headerEnd,
				decls:     decls,
				ok:        true,
			}
		}

		depthBefore := len(stack)
		switch tok {
		case token.LPAREN:
			stack = append(stack, token.RPAREN)
		case token.LBRACK:
			stack = append(stack, token.RBRACK)
		case token.LBRACE:
			stack = append(stack, token.RBRACE)
		case token.RPAREN, token.RBRACK, token.RBRACE:
			if len(stack) == 0 || stack[len(stack)-1] != tok {
				return goScanSummary{ok: false}
			}
			stack = stack[:len(stack)-1]
		}

		if depthBefore != 0 {
			continue
		}

		off := g.tokStart
		switch phase {
		case phaseExpectPackage:
			if tok != token.PACKAGE {
				return goScanSummary{ok: false}
			}
			pkgStart = off
			phase = phaseExpectPkgName
		case phaseExpectPkgName:
			if tok != token.IDENT {
				return goScanSummary{ok: false}
			}
			phase = phaseExpectPkgSemi
		case phaseExpectPkgSemi:
			if tok != token.SEMICOLON {
				return goScanSummary{ok: false}
			}
			headerEnd = semicolonEndOffset(off, data)
			phase = phaseHeaderOrDecl
		case phaseHeaderOrDecl:
			switch tok {
			case token.IMPORT:
				if seenDecl {
					return goScanSummary{ok: false}
				}
				phase = phaseInImport
			case token.FUNC, token.TYPE, token.VAR, token.CONST:
				seenDecl = true
				curDeclStart = off
				curDeclLine = g.tokLine
				phase = phaseInDecl
			default:
				return goScanSummary{ok: false}
			}
		case phaseInImport:
			if len(stack) == 0 && tok == token.SEMICOLON {
				headerEnd = semicolonEndOffset(off, data)
				phase = phaseHeaderOrDecl
			}
		case phaseInDecl:
			if len(stack) == 0 && tok == token.SEMICOLON {
				endOff := semicolonEndOffset(off, data)
				decls = append(decls, goDeclSpan{start: curDeclStart, end: endOff, startLine: curDeclLine})
				curDeclStart = -1
				curDeclLine = 0
				phase = phaseHeaderOrDecl
			}
		}
	}
}

func semicolonEndOffset(off int, data []byte) int {
	end := off
	if off < len(data) && data[off] == ';' {
		end++
	}
	if end > len(data) {
		end = len(data)
	}
	return end
}

func checkEditedGoSyntax(c syntaxCandidate) string {
	// Newly created or previously empty files always use full-file parsing.
	if !c.origExisted || len(c.orig) == 0 {
		return parseAndFormatGoSyntaxError(c.rel, c.data)
	}

	changeStart, changeEnd, deleted := computeChangedByteSpan(c.orig, c.data)
	if changeEnd-changeStart > len(c.data)/2 || deleted > len(c.orig)/2 {
		return parseAndFormatGoSyntaxError(c.rel, c.data)
	}

	var declBuf [64]goDeclSpan
	summary := scanGoFileStructure(c.data, declBuf[:0])
	if !summary.ok {
		return parseAndFormatGoSyntaxError(c.rel, c.data)
	}

	// If no bytes changed, lexical/balance/structure check suffices.
	if changeStart == len(c.data) && changeEnd == len(c.data) && deleted == 0 {
		return ""
	}

	// Package or import header edits fall back to full-file parsing.
	touchesHeader := false
	if changeStart == changeEnd {
		touchesHeader = summary.pkgStart <= changeStart && changeStart <= summary.headerEnd
	} else {
		touchesHeader = changeStart < summary.headerEnd && changeEnd > summary.pkgStart
	}
	if touchesHeader {
		return parseAndFormatGoSyntaxError(c.rel, c.data)
	}

	// Locate top-level declarations overlapping [changeStart, changeEnd].
	firstDecl := -1
	lastDecl := -1
	for i, d := range summary.decls {
		if d.end >= changeStart && firstDecl < 0 {
			firstDecl = i
		}
		if d.start <= changeEnd {
			lastDecl = i
		} else {
			break
		}
	}
	if firstDecl < 0 || lastDecl < firstDecl {
		// Change occurred solely in comments or whitespace outside headers and declarations;
		// token validity and delimiter balance were already verified by go/scanner.
		return ""
	}

	sliceStart := summary.decls[firstDecl].start
	sliceEnd := summary.decls[lastDecl].end
	if sliceStart < 0 || sliceEnd > len(c.data) || sliceStart >= sliceEnd {
		return parseAndFormatGoSyntaxError(c.rel, c.data)
	}
	if sliceEnd-sliceStart > len(c.data)/2 {
		return parseAndFormatGoSyntaxError(c.rel, c.data)
	}

	startLine := summary.decls[firstDecl].startLine
	startCol := sliceStart - (bytes.LastIndexByte(c.data[:sliceStart], '\n') + 1) + 1
	if startLine <= 0 || strings.ContainsAny(c.rel, "\r\n") {
		return parseAndFormatGoSyntaxError(c.rel, c.data)
	}

	var buf bytes.Buffer
	buf.Grow(len("package _\n//line ") + len(c.rel) + 24 + (sliceEnd - sliceStart))
	buf.WriteString("package _\n//line ")
	buf.WriteString(c.rel)
	buf.WriteByte(':')
	buf.WriteString(strconv.Itoa(startLine))
	buf.WriteByte(':')
	buf.WriteString(strconv.Itoa(startCol))
	buf.WriteByte('\n')
	buf.Write(c.data[sliceStart:sliceEnd])

	return parseAndFormatGoSyntaxError("", buf.Bytes())
}

type syntaxCandidate struct {
	rel         string
	orig        []byte
	origExisted bool
	data        []byte
}

func checkEditedFilesSyntaxParallel(candidates []syntaxCandidate) []string {
	if len(candidates) == 0 {
		return nil
	}
	workers := min(runtime.GOMAXPROCS(0), len(candidates), 8)
	if len(candidates) == 1 || workers <= 1 {
		var warnings []string
		for _, c := range candidates {
			if hook := syntaxCheckCandidateHook.Load(); hook != nil {
				(*hook)(c.rel)
			}
			if warn := checkEditedFileSyntaxCandidate(c); warn != "" {
				warnings = append(warnings, warn)
				if len(warnings) >= maxSyntaxCheckWarnings {
					break
				}
			}
		}
		return warnings
	}

	results := make([]string, len(candidates))
	var nextIdx atomic.Int64
	var warnCount atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if warnCount.Load() >= maxSyntaxCheckWarnings {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(candidates) {
					return
				}
				c := candidates[idx]
				if hook := syntaxCheckCandidateHook.Load(); hook != nil {
					(*hook)(c.rel)
				}
				if warn := checkEditedFileSyntaxCandidate(c); warn != "" {
					results[idx] = warn
					warnCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	var warnings []string
	for _, warn := range results {
		if warn == "" {
			continue
		}
		warnings = append(warnings, warn)
		if len(warnings) >= maxSyntaxCheckWarnings {
			break
		}
	}
	return warnings
}
