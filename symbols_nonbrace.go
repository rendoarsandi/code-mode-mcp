package main

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"
)

// smaliMethodToken extracts the last whitespace-delimited token from a
// trimmed Smali .method declaration (equivalent to fields := strings.Fields(decl);
// len(fields) >= 2; fields[len(fields)-1]) without allocating a []string slice.
func smaliMethodToken(decl string) (string, bool) {
	end := len(decl)
	i := end
	for i > 0 {
		b := decl[i-1]
		if b < utf8.RuneSelf {
			if b == ' ' || b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r' {
				break
			}
			i--
			continue
		}
		r, size := utf8.DecodeLastRuneInString(decl[:i])
		if unicode.IsSpace(r) {
			break
		}
		i -= size
	}
	if i == 0 || i == end {
		return "", false
	}
	return decl[i:end], true
}

func extractSmaliSymbols(lines []string) []symbolInfo {
	return extractSmaliSymbolsInto(lines, nil)
}

func extractSmaliSymbolsInto(lines []string, dst []symbolInfo) []symbolInfo {
	var out []symbolInfo
	if cap(dst) > 0 {
		out = dst[:0]
	}
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(trimmed, ".method ") && !strings.HasPrefix(trimmed, ".method\t") {
			continue
		}
		decl := trimmed
		if hash := strings.IndexByte(decl, '#'); hash >= 0 {
			decl = strings.TrimSpace(decl[:hash])
		}
		tok, ok := smaliMethodToken(decl)
		if !ok {
			continue
		}
		name := tok
		sig := ""
		if paren := strings.IndexByte(tok, '('); paren > 0 {
			name = tok[:paren]
			sig = tok[paren:]
		}
		endIdx := len(lines) - 1
		for j := i + 1; j < len(lines); j++ {
			t := strings.TrimSpace(lines[j])
			if t == ".end method" || strings.HasPrefix(t, ".end method ") || strings.HasPrefix(t, ".end method\t") || strings.HasPrefix(t, ".end method#") {
				endIdx = j
				break
			}
			if strings.HasPrefix(t, ".method ") || strings.HasPrefix(t, ".method\t") {
				endIdx = j - 1
				break
			}
		}
		out = append(out, symbolInfo{
			Name:      name,
			Kind:      "method",
			Signature: sig,
			Line:      i + 1,
			EndLine:   endIdx + 1,
		})
		i = endIdx
	}
	return out
}

// extractSmaliSymbolsFromBytesInto scans Smali .method blocks directly over
// raw file bytes without splitting lines. Returned Name/Signature strings may
// alias data.
func extractSmaliSymbolsFromBytesInto(data []byte, dst []symbolInfo) []symbolInfo {
	var out []symbolInfo
	if cap(dst) > 0 {
		out = dst[:0]
	}
	openSymIdx := -1
	lineCount := 0
	pos := 0
	eof := false
	for i := 0; !eof; i++ {
		var line string
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			line = bytesToReadOnlyString(data[pos:])
			eof = true
		} else {
			line = bytesToReadOnlyString(data[pos : pos+nl])
			pos += nl + 1
		}
		lineCount = i + 1

		trimmed := strings.TrimSpace(line)
		if openSymIdx >= 0 {
			if trimmed == ".end method" || strings.HasPrefix(trimmed, ".end method ") || strings.HasPrefix(trimmed, ".end method\t") || strings.HasPrefix(trimmed, ".end method#") {
				out[openSymIdx].EndLine = i + 1
				openSymIdx = -1
				continue
			}
			if strings.HasPrefix(trimmed, ".method ") || strings.HasPrefix(trimmed, ".method\t") {
				out[openSymIdx].EndLine = i
				openSymIdx = -1
			} else {
				continue
			}
		}

		if !strings.HasPrefix(trimmed, ".method ") && !strings.HasPrefix(trimmed, ".method\t") {
			continue
		}
		decl := trimmed
		if hash := strings.IndexByte(decl, '#'); hash >= 0 {
			decl = strings.TrimSpace(decl[:hash])
		}
		tok, ok := smaliMethodToken(decl)
		if !ok {
			continue
		}
		name := tok
		sig := ""
		if paren := strings.IndexByte(tok, '('); paren > 0 {
			name = tok[:paren]
			sig = tok[paren:]
		}
		openSymIdx = len(out)
		out = append(out, symbolInfo{
			Name:      name,
			Kind:      "method",
			Signature: sig,
			Line:      i + 1,
			EndLine:   i + 1,
		})
	}
	if openSymIdx >= 0 {
		out[openSymIdx].EndLine = lineCount
	}
	return out
}

type pyOpenSym struct {
	symIdx     int
	defIdx     int
	baseIndent int
}

func parsePythonLine(line string) (indent int, rest string, isBlank, isComment bool) {
	pos := 0
	n := len(line)
	for pos < n {
		c := line[pos]
		if c == ' ' {
			indent++
			pos++
		} else if c == '\t' {
			indent += 4
			pos++
		} else {
			break
		}
	}
	if pos == n {
		return indent, "", true, false
	}
	rest = line[pos:]
	c := rest[0]
	if c == '#' {
		return indent, "", false, true
	}
	if c == '\r' || c == '\n' || c == '\f' || c == '\v' || c >= 0x80 {
		trimmed := strings.TrimSpace(rest)
		if trimmed == "" {
			return indent, "", true, false
		}
		if trimmed[0] == '#' {
			return indent, "", false, true
		}
		rest = skipSpaces(rest)
	}
	return indent, rest, false, false
}

func closePythonSymbols(stack []pyOpenSym, out []symbolInfo, indent, lastNonBlank int, closeAll bool) []pyOpenSym {
	for len(stack) > 0 && (closeAll || indent <= stack[len(stack)-1].baseIndent) {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		endIdx := max(lastNonBlank, top.defIdx)
		out[top.symIdx].EndLine = endIdx + 1
	}
	return stack
}

// parseDefDecl matches symbolExtractors[3]:
// ^\s*(?:async\s+)?def\s+([A-Za-z_]\w*)\s*\(
func parseDefDecl(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "async"); ok {
		s = p
	}
	p, ok := consumeKeywordSpace(s, "def")
	if !ok {
		return "", false
	}
	return parseDefDeclAfterDef(p)
}

// parseClassDecl matches symbolExtractors[4]:
// ^\s*(?:export\s+)?(?:default\s+)?(?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)
func parseClassDecl(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "export"); ok {
		s = p
	}
	if p, ok := consumeKeywordSpace(s, "default"); ok {
		s = p
	}
	return parseClassDeclAfterDefault(s)
}

func matchPythonDecl(rest string) (name, kind string, ok bool) {
	if len(rest) == 0 {
		return "", "", false
	}
	switch rest[0] {
	case 'd', 'a':
		if sym, ok := parseDefDecl(rest); ok && !isIgnoredControlKeyword(sym) {
			return sym, "def", true
		}
	case 'c':
		if sym, ok := parseClassDecl(rest); ok && !isIgnoredControlKeyword(sym) {
			return sym, "class", true
		}
	}
	return "", "", false
}

func extractPythonSymbolsInto(lines []string, dst []symbolInfo) []symbolInfo {
	var out []symbolInfo
	if cap(dst) > 0 {
		out = dst[:0]
	}
	var stackBuf [16]pyOpenSym
	stack := stackBuf[:0]
	lastNonBlank := -1

	for i, line := range lines {
		indent, rest, isBlank, isComment := parsePythonLine(line)
		if isBlank {
			continue
		}
		if isComment {
			lastNonBlank = i
			continue
		}

		stack = closePythonSymbols(stack, out, indent, lastNonBlank, false)
		lastNonBlank = i

		if name, kind, matched := matchPythonDecl(rest); matched {
			if out == nil {
				out = make([]symbolInfo, 0, symbolSliceCapHint(len(lines), 8))
			}
			symIdx := len(out)
			out = append(out, symbolInfo{
				Name:    name,
				Kind:    kind,
				Line:    i + 1,
				EndLine: i + 1,
			})
			stack = append(stack, pyOpenSym{
				symIdx:     symIdx,
				defIdx:     i,
				baseIndent: indent,
			})
		}
	}

	closePythonSymbols(stack, out, 0, lastNonBlank, true)
	return out
}

// extractPythonSymbolsFromBytesInto scans Python def/class declarations
// directly over raw file bytes without splitting lines. Returned Name strings
// may alias data.
func extractPythonSymbolsFromBytesInto(data []byte, dst []symbolInfo) []symbolInfo {
	var out []symbolInfo
	if cap(dst) > 0 {
		out = dst[:0]
	}
	var stackBuf [16]pyOpenSym
	stack := stackBuf[:0]
	lastNonBlank := -1

	pos := 0
	eof := false
	for i := 0; !eof; i++ {
		var line string
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			line = bytesToReadOnlyString(data[pos:])
			eof = true
		} else {
			line = bytesToReadOnlyString(data[pos : pos+nl])
			pos += nl + 1
		}
		indent, rest, isBlank, isComment := parsePythonLine(line)
		if isBlank {
			continue
		}
		if isComment {
			lastNonBlank = i
			continue
		}

		stack = closePythonSymbols(stack, out, indent, lastNonBlank, false)
		lastNonBlank = i

		if name, kind, matched := matchPythonDecl(rest); matched {
			if out == nil {
				out = make([]symbolInfo, 0, symbolSliceCapHint(len(data)/40+1, 8))
			}
			symIdx := len(out)
			out = append(out, symbolInfo{
				Name:    name,
				Kind:    kind,
				Line:    i + 1,
				EndLine: i + 1,
			})
			stack = append(stack, pyOpenSym{
				symIdx:     symIdx,
				defIdx:     i,
				baseIndent: indent,
			})
		}
	}

	closePythonSymbols(stack, out, 0, lastNonBlank, true)
	return out
}
