package main

import (
	"bytes"
	"cmp"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
	"unsafe"
)

func formatGoReceiverType(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "*" + formatGoReceiverType(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr:
		return formatGoReceiverType(e.X) + "[" + formatGoReceiverType(e.Index) + "]"
	case *ast.IndexListExpr:
		parts := make([]string, len(e.Indices))
		for i, idx := range e.Indices {
			parts[i] = formatGoReceiverType(idx)
		}
		return formatGoReceiverType(e.X) + "[" + strings.Join(parts, ", ") + "]"
	case *ast.SelectorExpr:
		return formatGoReceiverType(e.X) + "." + e.Sel.Name
	default:
		return ""
	}
}

func extractGoSymbolsAST(rel, src string) ([]symbolInfo, bool) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil || file == nil {
		return nil, false
	}
	var out []symbolInfo
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			kind := "func"
			recv := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = "method"
				recv = formatGoReceiverType(d.Recv.List[0].Type)
			}
			startLine := fset.Position(d.Pos()).Line
			endLine := max(fset.Position(d.End()).Line, startLine)
			out = append(out, symbolInfo{
				Name:     d.Name.Name,
				Kind:     kind,
				Receiver: recv,
				Line:     startLine,
				EndLine:  endLine,
			})
		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, sp := range d.Specs {
					ts, ok := sp.(*ast.TypeSpec)
					if !ok || ts.Name == nil || ts.Name.Name == "_" {
						continue
					}
					startLine := fset.Position(ts.Pos()).Line
					endLine := max(fset.Position(ts.End()).Line, startLine)
					out = append(out, symbolInfo{
						Name:    ts.Name.Name,
						Kind:    "type",
						Line:    startLine,
						EndLine: endLine,
					})
				}
			case token.CONST, token.VAR:
				kind := "const"
				if d.Tok == token.VAR {
					kind = "var"
				}
				for _, sp := range d.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok {
						continue
					}
					startLine := fset.Position(vs.Pos()).Line
					endLine := max(fset.Position(vs.End()).Line, startLine)
					for _, id := range vs.Names {
						if id == nil || id.Name == "_" {
							continue
						}
						out = append(out, symbolInfo{
							Name:    id.Name,
							Kind:    kind,
							Line:    startLine,
							EndLine: endLine,
						})
					}
				}
			}
		}
	}
	slices.SortStableFunc(out, func(a, b symbolInfo) int {
		if c := cmp.Compare(a.Line, b.Line); c != 0 {
			return c
		}
		return cmp.Compare(a.EndLine, b.EndLine)
	})
	return out, true
}

type goDeclScanner struct {
	src        string
	off        int
	line       int
	insertSemi bool
	hadErr     bool

	tokStart int
	tokLine  int
	tokEnd   int
	tok      token.Token
	lit      string
	nameBuf  []string
}

func (g *goDeclScanner) setIllegal() {
	g.hadErr = true
	g.tok = token.ILLEGAL
	g.lit = ""
	g.insertSemi = false
}

func lookupGoKeyword(ident string) (token.Token, bool) {
	if len(ident) < 2 || len(ident) > 11 || ident[0] < 'a' || ident[0] > 'z' {
		return token.IDENT, true
	}
	switch ident {
	case "break":
		return token.BREAK, true
	case "case":
		return token.CASE, false
	case "chan":
		return token.CHAN, false
	case "const":
		return token.CONST, false
	case "continue":
		return token.CONTINUE, true
	case "default":
		return token.DEFAULT, false
	case "defer":
		return token.DEFER, false
	case "else":
		return token.ELSE, false
	case "fallthrough":
		return token.FALLTHROUGH, true
	case "for":
		return token.FOR, false
	case "func":
		return token.FUNC, false
	case "go":
		return token.GO, false
	case "goto":
		return token.GOTO, false
	case "if":
		return token.IF, false
	case "import":
		return token.IMPORT, false
	case "interface":
		return token.INTERFACE, false
	case "map":
		return token.MAP, false
	case "package":
		return token.PACKAGE, false
	case "range":
		return token.RANGE, false
	case "return":
		return token.RETURN, true
	case "select":
		return token.SELECT, false
	case "struct":
		return token.STRUCT, false
	case "switch":
		return token.SWITCH, false
	case "type":
		return token.TYPE, false
	case "var":
		return token.VAR, false
	default:
		return token.IDENT, true
	}
}

func hexDigitVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c - 'a' + 10)
	case c >= 'A' && c <= 'F':
		return int(c - 'A' + 10)
	default:
		return -1
	}
}

// scanEscape validates a Go escape sequence starting at index i (the byte
// immediately after '\') inside a string or rune literal delimited by quote.
// It returns the index immediately after the escape sequence and ok=true on success.
func scanGoEscape(src string, i int, quote byte) (int, bool) {
	n := len(src)
	if i >= n {
		return i, false
	}
	c := src[i]
	switch c {
	case 'a', 'b', 'f', 'n', 'r', 't', 'v', '\\', quote:
		return i + 1, true
	case '0', '1', '2', '3', '4', '5', '6', '7':
		if i+3 > n {
			return i, false
		}
		var v uint32
		for j := range 3 {
			d := src[i+j]
			if d < '0' || d > '7' {
				return i, false
			}
			v = v*8 + uint32(d-'0')
		}
		if v > 255 {
			return i, false
		}
		return i + 3, true
	case 'x':
		if i+3 > n {
			return i, false
		}
		if hexDigitVal(src[i+1]) < 0 || hexDigitVal(src[i+2]) < 0 {
			return i, false
		}
		return i + 3, true
	case 'u', 'U':
		digits := 4
		if c == 'U' {
			digits = 8
		}
		if i+1+digits > n {
			return i, false
		}
		var v uint32
		for j := range digits {
			d := hexDigitVal(src[i+1+j])
			if d < 0 {
				return i, false
			}
			v = v*16 + uint32(d)
		}
		if v > utf8.MaxRune || (v >= 0xD800 && v <= 0xDFFF) {
			return i, false
		}
		return i + 1 + digits, true
	default:
		return i, false
	}
}

func (g *goDeclScanner) scanString() {
	src := g.src
	n := len(src)
	i := g.off + 1 // skip opening '"'
	for i < n {
		c := src[i]
		if c == '"' {
			g.off = i + 1
			g.tok = token.STRING
			g.lit = ""
			g.insertSemi = true
			return
		}
		if c == '\n' || c == 0 {
			g.setIllegal()
			return
		}
		if c == '\\' {
			nextIdx, ok := scanGoEscape(src, i+1, '"')
			if !ok {
				g.setIllegal()
				return
			}
			i = nextIdx
			continue
		}
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(src[i:])
			if (r == utf8.RuneError && size == 1) || r == 0xFEFF {
				g.setIllegal()
				return
			}
			i += size
			continue
		}
		i++
	}
	g.setIllegal()
}

func (g *goDeclScanner) scanRawString() {
	src := g.src
	n := len(src)
	i := g.off + 1 // skip opening '`'
	for i < n {
		c := src[i]
		if c == '`' {
			g.off = i + 1
			g.tok = token.STRING
			g.tokEnd = g.line
			g.lit = ""
			g.insertSemi = true
			return
		}
		if c == '\n' {
			g.line++
			i++
			continue
		}
		if c == 0 {
			g.setIllegal()
			return
		}
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(src[i:])
			if (r == utf8.RuneError && size == 1) || r == 0xFEFF {
				g.setIllegal()
				return
			}
			i += size
			continue
		}
		i++
	}
	g.setIllegal()
}

func (g *goDeclScanner) scanRune() {
	src := g.src
	n := len(src)
	i := g.off + 1 // skip opening '\''
	if i >= n {
		g.setIllegal()
		return
	}
	c := src[i]
	if c == '\'' || c == '\n' || c == 0 {
		g.setIllegal()
		return
	}
	if c == '\\' {
		nextIdx, ok := scanGoEscape(src, i+1, '\'')
		if !ok {
			g.setIllegal()
			return
		}
		i = nextIdx
	} else if c >= utf8.RuneSelf {
		r, size := utf8.DecodeRuneInString(src[i:])
		if (r == utf8.RuneError && size == 1) || r == 0xFEFF {
			g.setIllegal()
			return
		}
		i += size
	} else {
		i++
	}
	if i >= n || src[i] != '\'' {
		g.setIllegal()
		return
	}
	g.off = i + 1
	g.tok = token.CHAR
	g.lit = ""
	g.insertSemi = true
}

func isDigitForBase(c byte, base int) bool {
	switch base {
	case 2:
		return c == '0' || c == '1'
	case 8:
		return c >= '0' && c <= '7'
	case 10:
		return c >= '0' && c <= '9'
	case 16:
		return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
	default:
		return false
	}
}

func scanGoDigits(src string, i, base int, allowLeadingSep bool) (nextIdx int, hasDigits bool, ok bool) {
	n := len(src)
	prevSep := false
	if allowLeadingSep && i < n && src[i] == '_' {
		prevSep = true
		i++
	}
	for i < n {
		c := src[i]
		if c == '_' {
			if prevSep || !hasDigits {
				return i, hasDigits, false
			}
			prevSep = true
			i++
			continue
		}
		if isDigitForBase(c, base) {
			hasDigits = true
			prevSep = false
			i++
			continue
		}
		break
	}
	if prevSep {
		return i, hasDigits, false
	}
	return i, hasDigits, true
}

func (g *goDeclScanner) scanNumber(seenDecimalPoint bool) {
	src := g.src
	n := len(src)
	i := g.off
	tok := token.INT
	base := 10
	hasDigits := false
	prefix := byte(0)

	if seenDecimalPoint {
		tok = token.FLOAT
		i++ // skip '.'
		var ok bool
		i, hasDigits, ok = scanGoDigits(src, i, 10, false)
		if !ok || !hasDigits {
			g.setIllegal()
			return
		}
	} else {
		if src[i] == '0' && i+1 < n {
			switch src[i+1] {
			case 'x', 'X':
				base = 16
				prefix = 'x'
				i += 2
			case 'b', 'B':
				base = 2
				prefix = 'b'
				i += 2
			case 'o', 'O':
				base = 8
				prefix = 'o'
				i += 2
			default:
				// Leading '0' without prefix: decimal if float/imag, octal if int.
				prefix = '0'
			}
		}
		var ok bool
		if prefix == '0' || prefix == 'b' || prefix == 'o' {
			realBase := base
			if prefix == '0' {
				realBase = 8
			}
			// Scan decimal digits first to mirror go/scanner; validate against realBase.
			intStart := i
			i, hasDigits, ok = scanGoDigits(src, i, 10, prefix != '0')
			if !ok {
				g.setIllegal()
				return
			}
			// Leading '0' without prefix may be a decimal float/imag; '0b'/'0o' always require valid base digits.
			isFloatOrImag := prefix == '0' && i < n && (src[i] == '.' || src[i] == 'e' || src[i] == 'E' || src[i] == 'i')
			if !isFloatOrImag {
				for j := intStart; j < i; j++ {
					if src[j] >= '0' && src[j] <= '9' && int(src[j]-'0') >= realBase {
						g.setIllegal()
						return
					}
				}
			}
		} else {
			i, hasDigits, ok = scanGoDigits(src, i, base, prefix != 0)
			if !ok {
				g.setIllegal()
				return
			}
		}

		// Fractional part
		if i < n && src[i] == '.' {
			if prefix == 'b' || prefix == 'o' {
				g.setIllegal()
				return
			}
			tok = token.FLOAT
			i++
			fracDigits := false
			i, fracDigits, ok = scanGoDigits(src, i, base, false)
			if !ok {
				g.setIllegal()
				return
			}
			hasDigits = hasDigits || fracDigits
		}
	}

	if !hasDigits {
		g.setIllegal()
		return
	}

	// Exponent
	if i < n && (src[i] == 'e' || src[i] == 'E' || src[i] == 'p' || src[i] == 'P') {
		expCh := src[i]
		if (expCh == 'p' || expCh == 'P') && base != 16 {
			g.setIllegal()
			return
		}
		if (expCh == 'e' || expCh == 'E') && base != 10 {
			g.setIllegal()
			return
		}
		tok = token.FLOAT
		i++
		if i < n && (src[i] == '+' || src[i] == '-') {
			i++
		}
		var expDigits, ok bool
		i, expDigits, ok = scanGoDigits(src, i, 10, false)
		if !ok || !expDigits {
			g.setIllegal()
			return
		}
	} else if base == 16 && tok == token.FLOAT {
		// Hexadecimal floating-point literals require a 'p'/'P' exponent.
		g.setIllegal()
		return
	}

	// Imaginary suffix
	if i < n && src[i] == 'i' {
		tok = token.IMAG
		i++
	}

	g.off = i
	g.tok = tok
	g.lit = ""
	g.insertSemi = true
}

func validateGoCommentBody(s string) bool {
	n := len(s)
	i := 0
	for i+8 <= n {
		c := s[i : i+8]
		w := uint64(c[0]) | uint64(c[1])<<8 | uint64(c[2])<<16 | uint64(c[3])<<24 |
			uint64(c[4])<<32 | uint64(c[5])<<40 | uint64(c[6])<<48 | uint64(c[7])<<56
		if (w|(w-0x0101010101010101))&0x8080808080808080 != 0 {
			break
		}
		i += 8
	}
	for i < n {
		b := s[i]
		if b == 0 {
			return false
		}
		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s[i:])
			if (r == utf8.RuneError && size == 1) || r == 0xFEFF {
				return false
			}
			i += size
			continue
		}
		i++
	}
	return true
}

func (g *goDeclScanner) next() {
	src := g.src
	n := len(src)

	// Skip whitespace and comments, handling automatic semicolon insertion.
	for {
		for g.off < n {
			c := src[g.off]
			if c == ' ' || c == '\t' || c == '\r' {
				g.off++
				continue
			}
			if c == '\n' {
				if g.insertSemi {
					g.tokStart = g.off
					g.tokLine = g.line
					g.tokEnd = g.line
					g.off++
					g.line++
					g.insertSemi = false
					g.tok = token.SEMICOLON
					g.lit = ""
					return
				}
				g.off++
				g.line++
				continue
			}
			break
		}

		if g.off >= n {
			g.tokStart = n
			g.tokLine = g.line
			g.tokEnd = g.line
			g.lit = ""
			if g.insertSemi {
				g.insertSemi = false
				g.tok = token.SEMICOLON
				return
			}
			g.tok = token.EOF
			return
		}

		// Comments
		if src[g.off] == '/' && g.off+1 < n {
			nextCh := src[g.off+1]
			if nextCh == '/' {
				if g.off+7 <= n && src[g.off:g.off+6] == "//line" && (src[g.off+6] == ' ' || src[g.off+6] == '\t') {
					g.setIllegal()
					return
				}
				bodyStart := g.off + 2
				bodyEnd := n
				if nl := strings.IndexByte(src[bodyStart:], '\n'); nl >= 0 {
					bodyEnd = bodyStart + nl
				}
				if !validateGoCommentBody(src[bodyStart:bodyEnd]) {
					g.setIllegal()
					return
				}
				g.off = bodyEnd
				continue
			}
			if nextCh == '*' {
				if g.off+7 <= n && src[g.off:g.off+6] == "/*line" && (src[g.off+6] == ' ' || src[g.off+6] == '\t') {
					g.setIllegal()
					return
				}
				commentStart := g.off
				commentLine := g.line
				bodyStart := g.off + 2
				end := strings.Index(src[bodyStart:], "*/")
				if end < 0 {
					g.setIllegal()
					return
				}
				body := src[bodyStart : bodyStart+end]
				if !validateGoCommentBody(body) {
					g.setIllegal()
					return
				}
				g.off = bodyStart + end + 2
				if nl := strings.Count(body, "\n"); nl > 0 {
					g.line += nl
					if g.insertSemi {
						g.tokStart = commentStart
						g.tokLine = commentLine
						g.tokEnd = commentLine
						g.insertSemi = false
						g.tok = token.SEMICOLON
						g.lit = ""
						return
					}
				}
				continue
			}
		}

		break
	}

	start := g.off
	g.tokStart = start
	g.tokLine = g.line
	g.tokEnd = g.line
	g.lit = ""
	c := src[start]

	// Fast path for ASCII identifiers and keywords.
	if goCharClass[c]&goCharIdentStart != 0 {
		i := start + 1
		for i < n && goCharClass[src[i]]&goCharIdentCont != 0 {
			i++
		}
		for i < n && src[i] >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(src[i:])
			if (r == utf8.RuneError && size == 1) || r == 0xFEFF {
				g.setIllegal()
				return
			}
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				i += size
				for i < n && goCharClass[src[i]]&goCharIdentCont != 0 {
					i++
				}
				continue
			}
			break
		}
		ident := src[start:i]
		g.off = i
		tok, semi := lookupGoKeyword(ident)
		g.tok = tok
		if tok == token.IDENT {
			g.lit = ident
		}
		g.insertSemi = semi
		return
	}

	// Non-ASCII UTF-8 identifiers.
	if c >= utf8.RuneSelf {
		r, size := utf8.DecodeRuneInString(src[start:])
		if (r == utf8.RuneError && size == 1) || !unicode.IsLetter(r) {
			g.setIllegal()
			return
		}
		i := start + size
		for i < n {
			b := src[i]
			if b < utf8.RuneSelf {
				if goCharClass[b]&goCharIdentCont != 0 {
					i++
					continue
				}
				break
			}
			r, size = utf8.DecodeRuneInString(src[i:])
			if (r == utf8.RuneError && size == 1) || r == 0xFEFF {
				g.setIllegal()
				return
			}
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				i += size
				continue
			}
			break
		}
		g.off = i
		g.tok = token.IDENT
		g.lit = src[start:i]
		g.insertSemi = true
		return
	}

	// Numbers
	if c >= '0' && c <= '9' {
		g.scanNumber(false)
		return
	}

	// Literals, delimiters, and operators.
	switch c {
	case '"':
		g.scanString()
	case '`':
		g.scanRawString()
	case '\'':
		g.scanRune()
	case '(':
		g.off = start + 1
		g.tok = token.LPAREN
		g.insertSemi = false
	case ')':
		g.off = start + 1
		g.tok = token.RPAREN
		g.insertSemi = true
	case '[':
		g.off = start + 1
		g.tok = token.LBRACK
		g.insertSemi = false
	case ']':
		g.off = start + 1
		g.tok = token.RBRACK
		g.insertSemi = true
	case '{':
		g.off = start + 1
		g.tok = token.LBRACE
		g.insertSemi = false
	case '}':
		g.off = start + 1
		g.tok = token.RBRACE
		g.insertSemi = true
	case ',':
		g.off = start + 1
		g.tok = token.COMMA
		g.insertSemi = false
	case ';':
		g.off = start + 1
		g.tok = token.SEMICOLON
		g.insertSemi = false
	case '~':
		g.off = start + 1
		g.tok = token.TILDE
		g.insertSemi = false
	case '.':
		if start+1 < n && src[start+1] >= '0' && src[start+1] <= '9' {
			g.scanNumber(true)
		} else if start+2 < n && src[start+1] == '.' && src[start+2] == '.' {
			g.off = start + 3
			g.tok = token.ELLIPSIS
			g.insertSemi = false
		} else {
			g.off = start + 1
			g.tok = token.PERIOD
			g.insertSemi = false
		}
	case ':':
		if start+1 < n && src[start+1] == '=' {
			g.off = start + 2
			g.tok = token.DEFINE
		} else {
			g.off = start + 1
			g.tok = token.COLON
		}
		g.insertSemi = false
	case '+':
		if start+1 < n && src[start+1] == '+' {
			g.off = start + 2
			g.tok = token.INC
			g.insertSemi = true
		} else if start+1 < n && src[start+1] == '=' {
			g.off = start + 2
			g.tok = token.ADD_ASSIGN
			g.insertSemi = false
		} else {
			g.off = start + 1
			g.tok = token.ADD
			g.insertSemi = false
		}
	case '-':
		if start+1 < n && src[start+1] == '-' {
			g.off = start + 2
			g.tok = token.DEC
			g.insertSemi = true
		} else if start+1 < n && src[start+1] == '=' {
			g.off = start + 2
			g.tok = token.SUB_ASSIGN
			g.insertSemi = false
		} else {
			g.off = start + 1
			g.tok = token.SUB
			g.insertSemi = false
		}
	case '*':
		if start+1 < n && src[start+1] == '=' {
			g.off = start + 2
			g.tok = token.MUL_ASSIGN
		} else {
			g.off = start + 1
			g.tok = token.MUL
		}
		g.insertSemi = false
	case '/':
		if start+1 < n && src[start+1] == '=' {
			g.off = start + 2
			g.tok = token.QUO_ASSIGN
		} else {
			g.off = start + 1
			g.tok = token.QUO
		}
		g.insertSemi = false
	case '%':
		if start+1 < n && src[start+1] == '=' {
			g.off = start + 2
			g.tok = token.REM_ASSIGN
		} else {
			g.off = start + 1
			g.tok = token.REM
		}
		g.insertSemi = false
	case '^':
		if start+1 < n && src[start+1] == '=' {
			g.off = start + 2
			g.tok = token.XOR_ASSIGN
		} else {
			g.off = start + 1
			g.tok = token.XOR
		}
		g.insertSemi = false
	case '=':
		if start+1 < n && src[start+1] == '=' {
			g.off = start + 2
			g.tok = token.EQL
		} else {
			g.off = start + 1
			g.tok = token.ASSIGN
		}
		g.insertSemi = false
	case '!':
		if start+1 < n && src[start+1] == '=' {
			g.off = start + 2
			g.tok = token.NEQ
		} else {
			g.off = start + 1
			g.tok = token.NOT
		}
		g.insertSemi = false
	case '<':
		if start+1 < n {
			switch src[start+1] {
			case '-':
				g.off = start + 2
				g.tok = token.ARROW
				g.insertSemi = false
				return
			case '=':
				g.off = start + 2
				g.tok = token.LEQ
				g.insertSemi = false
				return
			case '<':
				if start+2 < n && src[start+2] == '=' {
					g.off = start + 3
					g.tok = token.SHL_ASSIGN
				} else {
					g.off = start + 2
					g.tok = token.SHL
				}
				g.insertSemi = false
				return
			}
		}
		g.off = start + 1
		g.tok = token.LSS
		g.insertSemi = false
	case '>':
		if start+1 < n {
			switch src[start+1] {
			case '=':
				g.off = start + 2
				g.tok = token.GEQ
				g.insertSemi = false
				return
			case '>':
				if start+2 < n && src[start+2] == '=' {
					g.off = start + 3
					g.tok = token.SHR_ASSIGN
				} else {
					g.off = start + 2
					g.tok = token.SHR
				}
				g.insertSemi = false
				return
			}
		}
		g.off = start + 1
		g.tok = token.GTR
		g.insertSemi = false
	case '&':
		if start+1 < n {
			switch src[start+1] {
			case '&':
				g.off = start + 2
				g.tok = token.LAND
				g.insertSemi = false
				return
			case '=':
				g.off = start + 2
				g.tok = token.AND_ASSIGN
				g.insertSemi = false
				return
			case '^':
				if start+2 < n && src[start+2] == '=' {
					g.off = start + 3
					g.tok = token.AND_NOT_ASSIGN
				} else {
					g.off = start + 2
					g.tok = token.AND_NOT
				}
				g.insertSemi = false
				return
			}
		}
		g.off = start + 1
		g.tok = token.AND
		g.insertSemi = false
	case '|':
		if start+1 < n && src[start+1] == '|' {
			g.off = start + 2
			g.tok = token.LOR
		} else if start+1 < n && src[start+1] == '=' {
			g.off = start + 2
			g.tok = token.OR_ASSIGN
		} else {
			g.off = start + 1
			g.tok = token.OR
		}
		g.insertSemi = false
	default:
		g.setIllegal()
	}
}

// skipBraces skips a balanced `{ ... }` block starting at the current
// token.LBRACE without allocating per-token strings inside the body, then
// advances the lexer past the closing `}` with insertSemi=true to preserve
// automatic semicolon insertion. On success, g.tok is the token immediately
// following the matching `}` and endLine is the 1-based line number of that `}`.
func (g *goDeclScanner) skipBraces() (int, bool) {
	return g.skipBalanced(token.LBRACE)
}

// skipBalanced skips a balanced `{ ... }`, `( ... )`, or `[ ... ]` block
// starting at openTok without allocating per-token strings inside the block,
// then advances the lexer past the closing delimiter with insertSemi=true to
// preserve automatic semicolon insertion. On success, g.tok is the token
// immediately following the matching closing delimiter and endLine is its
// 1-based line number.
func (g *goDeclScanner) skipBalanced(openTok token.Token) (int, bool) {
	if g.tok != openTok {
		return 0, false
	}
	braceDepth := 0
	parenDepth := 0
	brackDepth := 0
	switch openTok {
	case token.LBRACE:
		braceDepth = 1
	case token.LPAREN:
		parenDepth = 1
	case token.LBRACK:
		brackDepth = 1
	default:
		return 0, false
	}

	openOff := g.tokStart
	openLine := g.tokLine
	src := g.src
	n := len(src)

	for i := openOff + 1; i < n; {
		for i+8 <= n {
			chunk := src[i : i+8]
			if (goCharClass[chunk[0]]|goCharClass[chunk[1]]|
				goCharClass[chunk[2]]|goCharClass[chunk[3]]|
				goCharClass[chunk[4]]|goCharClass[chunk[5]]|
				goCharClass[chunk[6]]|goCharClass[chunk[7]])&goCharSkipSpecial != 0 {
				break
			}
			i += 8
		}
		for i < n && goCharClass[src[i]]&goCharSkipSpecial == 0 {
			i++
		}
		if i >= n {
			break
		}

		b := src[i]
		switch b {
		case '/':
			if i+1 < n {
				next := src[i+1]
				if next == '/' {
					if i+7 <= n && src[i:i+6] == "//line" && (src[i+6] == ' ' || src[i+6] == '\t') {
						return 0, false
					}
					i += 2
					if nl := strings.IndexByte(src[i:], '\n'); nl >= 0 {
						i += nl + 1
					} else {
						i = n
					}
					continue
				}
				if next == '*' {
					if i+7 <= n && src[i:i+6] == "/*line" && (src[i+6] == ' ' || src[i+6] == '\t') {
						return 0, false
					}
					i += 2
					end := strings.Index(src[i:], "*/")
					if end < 0 {
						return 0, false
					}
					i += end + 2
					continue
				}
			}
			i++
		case '"', '\'':
			quote := b
			i++
			closed := false
			for i < n {
				c := src[i]
				if c == '\\' {
					if i+1 >= n || src[i+1] == '\n' {
						return 0, false
					}
					i += 2
					continue
				}
				if c == '\n' {
					return 0, false
				}
				if c == quote {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return 0, false
			}
		case '`':
			i++
			end := strings.IndexByte(src[i:], '`')
			if end < 0 {
				return 0, false
			}
			i += end + 1
		case '{':
			braceDepth++
			i++
		case '}':
			braceDepth--
			if braceDepth < 0 {
				return 0, false
			}
			if openTok == token.LBRACE && braceDepth == 0 {
				if parenDepth != 0 || brackDepth != 0 {
					return 0, false
				}
				return g.finishSkipBalanced(openOff, openLine, i)
			}
			i++
		case '(':
			parenDepth++
			i++
		case ')':
			parenDepth--
			if parenDepth < 0 {
				return 0, false
			}
			if openTok == token.LPAREN && parenDepth == 0 {
				if braceDepth != 0 || brackDepth != 0 {
					return 0, false
				}
				return g.finishSkipBalanced(openOff, openLine, i)
			}
			i++
		case '[':
			brackDepth++
			i++
		case ']':
			brackDepth--
			if brackDepth < 0 {
				return 0, false
			}
			if openTok == token.LBRACK && brackDepth == 0 {
				if braceDepth != 0 || parenDepth != 0 {
					return 0, false
				}
				return g.finishSkipBalanced(openOff, openLine, i)
			}
			i++
		default:
			i++
		}
	}
	return 0, false
}

func (g *goDeclScanner) finishSkipBalanced(openOff, openLine, closeOff int) (int, bool) {
	endLine := openLine + strings.Count(g.src[openOff+1:closeOff], "\n")
	g.off = closeOff + 1
	g.line = endLine
	g.insertSemi = true
	g.next()
	if g.hadErr {
		return 0, false
	}
	return endLine, true
}

func (g *goDeclScanner) skipImportDecl() bool {
	g.next()
	if g.hadErr {
		return false
	}
	if g.tok == token.LPAREN {
		g.next()
		for g.tok != token.RPAREN {
			if g.hadErr || g.tok == token.EOF {
				return false
			}
			if g.tok == token.IDENT || g.tok == token.PERIOD {
				g.next()
			}
			if g.hadErr || g.tok != token.STRING {
				return false
			}
			g.next()
			if g.tok == token.SEMICOLON {
				g.next()
			} else if g.tok != token.RPAREN {
				return false
			}
		}
		g.next() // consume ')'
		if g.tok == token.SEMICOLON {
			g.next()
		}
		return !g.hadErr
	}
	if g.tok == token.IDENT || g.tok == token.PERIOD {
		g.next()
	}
	if g.hadErr || g.tok != token.STRING {
		return false
	}
	g.next()
	if g.tok == token.SEMICOLON {
		g.next()
	} else if g.tok != token.EOF {
		return false
	}
	return !g.hadErr
}

// parseReceiverType formats a receiver type expression identically to
// formatGoReceiverType (StarExpr, Ident, SelectorExpr, IndexExpr, IndexListExpr).
func (g *goDeclScanner) parseReceiverType() (string, bool) {
	if g.hadErr {
		return "", false
	}
	if g.tok == token.MUL {
		mulStart := g.tokStart
		mulEnd := g.off
		g.next()
		if !g.hadErr && g.tok == token.IDENT && g.tokStart == mulEnd {
			base := g.src[mulStart:g.off]
			g.next()
			return g.parseReceiverTypeSuffix(base)
		}
		inner, ok := g.parseReceiverType()
		if !ok {
			return "", false
		}
		return "*" + inner, true
	}
	if g.tok != token.IDENT {
		return "", false
	}
	name := g.lit
	g.next()
	return g.parseReceiverTypeSuffix(name)
}

func (g *goDeclScanner) parseReceiverTypeSuffix(base string) (string, bool) {
	for {
		if g.hadErr {
			return "", false
		}
		switch g.tok {
		case token.PERIOD:
			g.next()
			if g.hadErr || g.tok != token.IDENT {
				return "", false
			}
			base = base + "." + g.lit
			g.next()
		case token.LBRACK:
			g.next()
			var parts []string
			for g.tok != token.RBRACK {
				part, ok := g.parseReceiverType()
				if !ok {
					return "", false
				}
				parts = append(parts, part)
				if g.tok == token.COMMA {
					g.next()
				} else if g.tok != token.RBRACK {
					return "", false
				}
			}
			if len(parts) == 0 {
				return "", false
			}
			g.next() // consume ']'
			base = base + "[" + strings.Join(parts, ", ") + "]"
		default:
			return base, true
		}
	}
}

func (g *goDeclScanner) parseReceiver() (string, bool) {
	if g.tok != token.LPAREN {
		return "", false
	}
	g.next()
	if g.hadErr {
		return "", false
	}
	var recv string
	var ok bool
	switch g.tok {
	case token.MUL:
		recv, ok = g.parseReceiverType()
	case token.IDENT:
		first := g.lit
		g.next()
		if g.hadErr {
			return "", false
		}
		switch g.tok {
		case token.RPAREN:
			recv, ok = first, true
		case token.PERIOD, token.LBRACK:
			recv, ok = g.parseReceiverTypeSuffix(first)
		case token.MUL, token.IDENT:
			recv, ok = g.parseReceiverType()
		default:
			return "", false
		}
	default:
		return "", false
	}
	if !ok || g.hadErr || g.tok != token.RPAREN {
		return "", false
	}
	g.next() // consume ')'
	return recv, true
}

func (g *goDeclScanner) parseFuncDecl(out *[]symbolInfo) bool {
	startLine := g.tokLine
	g.next()
	if g.hadErr {
		return false
	}

	kind := "func"
	recv := ""
	if g.tok == token.LPAREN {
		var ok bool
		recv, ok = g.parseReceiver()
		if !ok {
			return false
		}
		kind = "method"
	}

	if g.hadErr || g.tok != token.IDENT {
		return false
	}
	name := g.lit
	lastLine := g.tokLine
	prevTok := g.tok
	g.next()

	seenParams := false

	for {
		if g.hadErr || g.tok == token.ILLEGAL {
			return false
		}
		switch g.tok {
		case token.LBRACE:
			if prevTok == token.STRUCT || prevTok == token.INTERFACE {
				rbraceLine, ok := g.skipBraces()
				if !ok {
					return false
				}
				lastLine = rbraceLine
				prevTok = token.RBRACE
				continue
			}
			if !seenParams {
				return false
			}
			endLine, ok := g.skipBraces()
			if !ok {
				return false
			}
			if g.tok == token.SEMICOLON {
				g.next()
			}
			endLine = max(endLine, startLine)
			*out = append(*out, symbolInfo{
				Name:     name,
				Kind:     kind,
				Receiver: recv,
				Line:     startLine,
				EndLine:  endLine,
			})
			return true
		case token.LPAREN:
			seenParams = true
			rparenLine, ok := g.skipBalanced(token.LPAREN)
			if !ok {
				return false
			}
			lastLine = rparenLine
			prevTok = token.RPAREN
			continue
		case token.LBRACK:
			rbrackLine, ok := g.skipBalanced(token.LBRACK)
			if !ok {
				return false
			}
			lastLine = rbrackLine
			prevTok = token.RBRACK
			continue
		case token.RPAREN, token.RBRACK, token.RBRACE:
			return false
		case token.SEMICOLON, token.EOF:
			if !seenParams {
				return false
			}
			if g.tok == token.SEMICOLON {
				g.next()
			}
			endLine := max(lastLine, startLine)
			*out = append(*out, symbolInfo{
				Name:     name,
				Kind:     kind,
				Receiver: recv,
				Line:     startLine,
				EndLine:  endLine,
			})
			return true
		case token.PACKAGE, token.IMPORT, token.TYPE, token.CONST, token.VAR:
			return false
		}

		lastLine = g.tokEnd
		prevTok = g.tok
		g.next()
	}
}

func (g *goDeclScanner) parseTypeSpec(grouped bool, out *[]symbolInfo) bool {
	if g.hadErr || g.tok != token.IDENT {
		return false
	}
	name := g.lit
	startLine := g.tokLine
	lastLine := startLine
	g.next()

	parenDepth := 0
	brackDepth := 0
	seenTypeTok := false

	for {
		if g.hadErr || g.tok == token.ILLEGAL {
			return false
		}
		if parenDepth == 0 && brackDepth == 0 {
			switch g.tok {
			case token.SEMICOLON:
				g.next()
				goto done
			case token.EOF:
				if grouped {
					return false
				}
				goto done
			case token.RPAREN:
				if grouped {
					goto done
				}
				return false
			case token.PACKAGE, token.IMPORT, token.TYPE, token.CONST, token.VAR:
				return false
			}
		}
		if g.tok == token.EOF {
			return false
		}

		seenTypeTok = true
		switch g.tok {
		case token.LBRACE:
			rbraceLine, ok := g.skipBraces()
			if !ok {
				return false
			}
			lastLine = rbraceLine
			continue
		case token.LPAREN:
			parenDepth++
		case token.RPAREN:
			parenDepth--
			if parenDepth < 0 {
				return false
			}
		case token.LBRACK:
			brackDepth++
		case token.RBRACK:
			brackDepth--
			if brackDepth < 0 {
				return false
			}
		}

		lastLine = g.tokEnd
		g.next()
	}

done:
	if !seenTypeTok {
		return false
	}
	if name != "_" {
		endLine := max(lastLine, startLine)
		*out = append(*out, symbolInfo{
			Name:    name,
			Kind:    "type",
			Line:    startLine,
			EndLine: endLine,
		})
	}
	return true
}

func (g *goDeclScanner) parseTypeDecl(out *[]symbolInfo) bool {
	g.next()
	if g.hadErr {
		return false
	}
	if g.tok == token.LPAREN {
		g.next()
		for g.tok != token.RPAREN {
			if g.hadErr || g.tok == token.EOF {
				return false
			}
			if !g.parseTypeSpec(true, out) {
				return false
			}
		}
		g.next() // consume ')'
		if g.tok == token.SEMICOLON {
			g.next()
		}
		return !g.hadErr
	}
	return g.parseTypeSpec(false, out)
}

func (g *goDeclScanner) parseValueSpec(kind string, grouped bool, out *[]symbolInfo) bool {
	if g.hadErr || g.tok != token.IDENT {
		return false
	}
	startLine := g.tokLine
	lastLine := startLine
	lastTok := g.tok
	names := g.nameBuf[:0]
	names = append(names, g.lit)
	g.next()

	for g.tok == token.COMMA {
		g.next()
		if g.hadErr || g.tok != token.IDENT {
			return false
		}
		names = append(names, g.lit)
		lastLine = g.tokLine
		lastTok = g.tok
		g.next()
	}
	g.nameBuf = names

	parenDepth := 0
	brackDepth := 0
	seenRest := false

	for {
		if g.hadErr || g.tok == token.ILLEGAL {
			return false
		}
		if parenDepth == 0 && brackDepth == 0 {
			switch g.tok {
			case token.SEMICOLON:
				g.next()
				goto done
			case token.EOF:
				if grouped {
					return false
				}
				goto done
			case token.RPAREN:
				if grouped {
					goto done
				}
				return false
			case token.PACKAGE, token.IMPORT, token.TYPE, token.CONST, token.VAR:
				return false
			}
		}
		if g.tok == token.EOF {
			return false
		}

		if lastTok == token.FUNC && g.tok != token.LPAREN {
			return false
		}
		seenRest = true
		switch g.tok {
		case token.LBRACE:
			rbraceLine, ok := g.skipBraces()
			if !ok {
				return false
			}
			lastLine = rbraceLine
			lastTok = token.RBRACE
			continue
		case token.LPAREN:
			parenDepth++
		case token.RPAREN:
			parenDepth--
			if parenDepth < 0 {
				return false
			}
		case token.LBRACK:
			brackDepth++
		case token.RBRACK:
			brackDepth--
			if brackDepth < 0 {
				return false
			}
		}

		lastLine = g.tokEnd
		lastTok = g.tok
		g.next()
	}

done:
	if lastTok == token.ASSIGN {
		return false
	}
	if !seenRest && (kind == "var" || !grouped) {
		return false
	}
	endLine := max(lastLine, startLine)
	for _, name := range names {
		if name == "_" {
			continue
		}
		*out = append(*out, symbolInfo{
			Name:    name,
			Kind:    kind,
			Line:    startLine,
			EndLine: endLine,
		})
	}
	return true
}

func (g *goDeclScanner) parseValueDecl(kind string, out *[]symbolInfo) bool {
	g.next()
	if g.hadErr {
		return false
	}
	if g.tok == token.LPAREN {
		g.next()
		for g.tok != token.RPAREN {
			if g.hadErr || g.tok == token.EOF {
				return false
			}
			if !g.parseValueSpec(kind, true, out) {
				return false
			}
		}
		g.next() // consume ')'
		if g.tok == token.SEMICOLON {
			g.next()
		}
		return !g.hadErr
	}
	return g.parseValueSpec(kind, false, out)
}

// extractGoSymbolsScan extracts top-level Go declarations using a direct
// zero-copy lexer over src without building full ASTs for function bodies.
// It returns (nil, false) on any lexical error, line directive, unbalanced
// delimiter, or unsupported/malformed syntax so callers can fall back to
// extractGoSymbolsAST.
func extractGoSymbolsScan(src string) ([]symbolInfo, bool) {
	return extractGoSymbolsScanInto(src, nil)
}

// extractGoSymbolsScanInto is the scratch-reusing variant of extractGoSymbolsScan.
// When dst has capacity, symbols are appended into dst[:0] instead of allocating
// a fresh slice. On failure it clears any partially written elements and returns
// (nil, false).
func extractGoSymbolsScanInto(src string, dst []symbolInfo) ([]symbolInfo, bool) {
	var g goDeclScanner
	g.src = src
	g.line = 1
	if strings.HasPrefix(src, "\xef\xbb\xbf") {
		g.off = 3
	}

	g.next()
	if g.hadErr || g.tok != token.PACKAGE {
		return nil, false
	}
	g.next()
	if g.hadErr || g.tok != token.IDENT {
		return nil, false
	}
	g.next()
	if g.tok == token.SEMICOLON {
		g.next()
	} else if g.tok != token.EOF {
		return nil, false
	}

	var out []symbolInfo
	if cap(dst) > 0 {
		out = dst[:0]
	}
	allocOut := func() {
		if out == nil {
			out = make([]symbolInfo, 0, min(max(len(src)/160, 8), 32))
		}
	}
	fail := func() ([]symbolInfo, bool) {
		if len(out) > 0 {
			clear(out)
		}
		return nil, false
	}
	seenNonImport := false
	for g.tok != token.EOF {
		if g.hadErr {
			return fail()
		}
		switch g.tok {
		case token.IMPORT:
			if seenNonImport || !g.skipImportDecl() {
				return fail()
			}
		case token.FUNC:
			seenNonImport = true
			allocOut()
			if !g.parseFuncDecl(&out) {
				return fail()
			}
		case token.TYPE:
			seenNonImport = true
			allocOut()
			if !g.parseTypeDecl(&out) {
				return fail()
			}
		case token.CONST:
			seenNonImport = true
			allocOut()
			if !g.parseValueDecl("const", &out) {
				return fail()
			}
		case token.VAR:
			seenNonImport = true
			allocOut()
			if !g.parseValueDecl("var", &out) {
				return fail()
			}
		default:
			return fail()
		}
	}
	if g.hadErr {
		return fail()
	}
	if len(out) == 0 {
		if cap(dst) > 0 {
			return out, true
		}
		return nil, true
	}

	sorted := true
	for i := 1; i < len(out); i++ {
		if out[i-1].Line > out[i].Line || (out[i-1].Line == out[i].Line && out[i-1].EndLine > out[i].EndLine) {
			sorted = false
			break
		}
	}
	if !sorted {
		slices.SortStableFunc(out, func(a, b symbolInfo) int {
			if c := cmp.Compare(a.Line, b.Line); c != 0 {
				return c
			}
			return cmp.Compare(a.EndLine, b.EndLine)
		})
	}
	return out, true
}

func extractGoSymbolsInto(rel, src string, dst []symbolInfo) ([]symbolInfo, bool) {
	if syms, ok := extractGoSymbolsScanInto(src, dst); ok {
		return syms, true
	}
	return extractGoSymbolsAST(rel, src)
}

// extractGoSymbolsFromBytesInto extracts Go symbols into dst using a temporary
// zero-copy string view over data. Returned symbol strings may alias data, so
// callers must keep data immutable until any needed symbol text is copied out.
func extractGoSymbolsFromBytesInto(rel string, data []byte, dst []symbolInfo) ([]symbolInfo, bool) {
	if len(data) == 0 {
		return extractGoSymbolsInto(rel, "", dst)
	}
	return extractGoSymbolsInto(rel, unsafe.String(unsafe.SliceData(data), len(data)), dst)
}

const (
	goCharBodySpecial uint8 = 1 << iota // '/', '"', '\'', '`', '{', '}'
	goCharSkipSpecial                   // '/', '"', '\'', '`', '{', '}', '(', ')', '[', ']'
	goCharIdentStart                    // ASCII [A-Za-z_]
	goCharIdentCont                     // ASCII [A-Za-z0-9_]
)

var (
	goKwFunc          = []byte("func")
	goKwType          = []byte("type")
	goKwConst         = []byte("const")
	goKwVar           = []byte("var")
	goBlockCommentEnd = []byte("*/")
	goCharClass       = func() [256]uint8 {
		var t [256]uint8
		for c := 'a'; c <= 'z'; c++ {
			t[c] |= goCharIdentStart | goCharIdentCont
		}
		for c := 'A'; c <= 'Z'; c++ {
			t[c] |= goCharIdentStart | goCharIdentCont
		}
		for c := '0'; c <= '9'; c++ {
			t[c] |= goCharIdentCont
		}
		t['_'] |= goCharIdentStart | goCharIdentCont
		for _, c := range []byte{'/', '"', '\'', '`', '{', '}'} {
			t[c] |= goCharBodySpecial | goCharSkipSpecial
		}
		for _, c := range []byte{'(', ')', '[', ']'} {
			t[c] |= goCharSkipSpecial
		}
		return t
	}()
)

func isGoIdentStart(data []byte, i int) (int, bool) {
	b := data[i]
	if b < utf8.RuneSelf {
		return 1, goCharClass[b]&goCharIdentStart != 0
	}
	r, size := utf8.DecodeRune(data[i:])
	if r == utf8.RuneError && size == 1 {
		return 1, false
	}
	return size, unicode.IsLetter(r)
}

func isGoIdentContinue(data []byte, i int) (int, bool) {
	b := data[i]
	if b < utf8.RuneSelf {
		return 1, goCharClass[b]&goCharIdentCont != 0
	}
	r, size := utf8.DecodeRune(data[i:])
	if r == utf8.RuneError && size == 1 {
		return 1, false
	}
	return size, unicode.IsLetter(r) || unicode.IsDigit(r)
}

func skipGoComment(data []byte, i int) (int, bool) {
	if data[i+1] == '/' {
		i += 2
		if nl := bytes.IndexByte(data[i:], '\n'); nl >= 0 {
			return i + nl, true
		}
		return len(data), true
	}
	i += 2
	if end := bytes.Index(data[i:], goBlockCommentEnd); end >= 0 {
		return i + end + 2, true
	}
	return len(data), false
}

func skipGoQuotedLiteral(data []byte, i int) (int, bool) {
	n := len(data)
	quote := data[i]
	i++
	for i < n {
		c := data[i]
		if c == '\\' {
			if i+1 >= n {
				return i, false
			}
			i += 2
			continue
		}
		if c == '\n' {
			return i, false
		}
		if c == quote {
			return i + 1, true
		}
		i++
	}
	return i, false
}

func skipGoRawString(data []byte, i int) (int, bool) {
	i++
	if end := bytes.IndexByte(data[i:], '`'); end >= 0 {
		return i + end + 1, true
	}
	return len(data), false
}

func scanGoIdent(data []byte, i int) (int, bool) {
	b := data[i]
	if goCharClass[b]&goCharIdentStart != 0 {
		i++
	} else if b < utf8.RuneSelf {
		return i, false
	} else {
		step, ok := isGoIdentStart(data, i)
		if !ok {
			return i, false
		}
		i += step
	}
	n := len(data)
	for i < n {
		c := data[i]
		if goCharClass[c]&goCharIdentCont != 0 {
			i++
			continue
		}
		if c < utf8.RuneSelf {
			break
		}
		cstep, cok := isGoIdentContinue(data, i)
		if !cok {
			break
		}
		i += cstep
	}
	return i, true
}

func isGoIdentBoundaryBefore(data []byte, hit int) bool {
	if hit == 0 {
		return true
	}
	prev := data[hit-1]
	if prev < utf8.RuneSelf {
		return goCharClass[prev]&goCharIdentCont == 0
	}
	r, size := utf8.DecodeLastRune(data[:hit])
	if r == utf8.RuneError && size == 1 {
		return true
	}
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

func isGoIdentBoundaryAfter(data []byte, hitEnd int) bool {
	if hitEnd >= len(data) {
		return true
	}
	next := data[hitEnd]
	if next < utf8.RuneSelf {
		return goCharClass[next]&goCharIdentCont == 0
	}
	_, isCont := isGoIdentContinue(data, hitEnd)
	return !isCont
}

func endsWithGoWordAt(data []byte, end int, kw []byte) bool {
	kwStart := end - len(kw)
	if kwStart < 0 {
		return false
	}
	return bytes.Equal(data[kwStart:end], kw) && isGoIdentBoundaryBefore(data, kwStart)
}

func trimTrailingGoHSpaceLine(data []byte, end int) int {
	for end > 0 {
		c := data[end-1]
		if c == ' ' || c == '\t' || c == '\r' {
			end--
			continue
		}
		break
	}
	return end
}

// linePrefixExcludesHit reports whether data[lineStart:hit] proves that hit
// lies inside a line comment, block comment, or interpreted string/rune literal.
// If a backtick or block-comment terminator ("*/") appears anywhere in
// data[lineStart:hit], the line could be exiting a multi-line raw string or
// block comment, so we conservatively return false.
func linePrefixExcludesHit(data []byte, lineStart, hit int) bool {
	prefix := data[lineStart:hit]
	if bytes.IndexByte(prefix, '`') >= 0 || bytes.Index(prefix, goBlockCommentEnd) >= 0 {
		return false
	}
	for j := lineStart; j < hit; {
		c := data[j]
		switch c {
		case '/':
			if j+1 < hit {
				next := data[j+1]
				if next == '/' || next == '*' {
					// Since neither '`' nor "*/" appears in data[lineStart:hit],
					// an unquoted "//" or "/*" means hit is definitely inside a
					// comment (or still inside a prior multi-line comment/raw string).
					return true
				}
			}
			j++
		case '"', '\'':
			quote := c
			j++
			closed := false
			for j < hit {
				qc := data[j]
				if qc == '\\' {
					j += 2
					continue
				}
				if qc == quote {
					j++
					closed = true
					break
				}
				j++
			}
			if !closed {
				return true
			}
		default:
			j++
		}
	}
	return false
}

// isPlausibleGoDeclCandidate checks the enclosing line around a whole-identifier
// match data[hit:hitEnd] and returns false when local syntax rules out a
// top-level Go declaration (func, method, type, const, or var).
func isPlausibleGoDeclCandidate(data []byte, hit, hitEnd int) bool {
	// Reject selector references (Name.X), short var decls (Name :=),
	// composite literal keys (Name: val), and labels (Name:).
	n := len(data)
	for j := hitEnd; j < n; j++ {
		c := data[j]
		if c == ' ' || c == '\t' {
			continue
		}
		if c == '.' || c == ':' {
			return false
		}
		break
	}

	end := trimTrailingGoHSpaceLine(data, hit)
	if end == 0 || data[end-1] == '\n' {
		// Start of line (possibly indented): valid for grouped var/const/type
		// entries, continuation of comma lists, or multiline func/method headers.
		return true
	}

	prev := data[end-1]
	plausible := false
	switch prev {
	case ',', ')', ';':
		// Comma-separated var/const lists, method receiver ")", or ";" separator.
		plausible = true
	case '/':
		// Inline block comment "/* ... */" immediately before the identifier.
		plausible = end >= 2 && data[end-2] == '*'
	case 'c':
		plausible = endsWithGoWordAt(data, end, goKwFunc)
	case 'e':
		plausible = endsWithGoWordAt(data, end, goKwType)
	case 't':
		plausible = endsWithGoWordAt(data, end, goKwConst)
	case 'r':
		plausible = endsWithGoWordAt(data, end, goKwVar)
	case '(':
		// Single-line grouped declaration: var (Name ...), const (Name ...),
		// type (Name ...), or start-of-line "(Name ...)" after keyword on prior line.
		beforeParen := trimTrailingGoHSpaceLine(data, end-1)
		if beforeParen == 0 || data[beforeParen-1] == '\n' {
			plausible = true
		} else {
			switch data[beforeParen-1] {
			case ';':
				plausible = true
			case '/':
				plausible = beforeParen >= 2 && data[beforeParen-2] == '*'
			case 'r':
				plausible = endsWithGoWordAt(data, beforeParen, goKwVar)
			case 't':
				plausible = endsWithGoWordAt(data, beforeParen, goKwConst)
			case 'e':
				plausible = endsWithGoWordAt(data, beforeParen, goKwType)
			}
		}
	}
	if !plausible {
		return false
	}

	lineStart := 0
	if prevNL := bytes.LastIndexByte(data[:end], '\n'); prevNL >= 0 {
		lineStart = prevNL + 1
	}
	return !linePrefixExcludesHit(data, lineStart, hit)
}

// findLastGoDeclCandidateAnchored jumps between occurrences of baseName
// starting at firstHit using anchor and returns the end offset of the last
// plausible top-level declaration candidate, or 0 if none exists.
func findLastGoDeclCandidateAnchored(data, baseName []byte, anchor, firstHit int) int {
	n := len(data)
	baseLen := len(baseName)
	lastEnd := 0

	for hit := firstHit; hit >= 0 && hit < n; {
		hitEnd := hit + baseLen
		if isGoIdentBoundaryBefore(data, hit) && isGoIdentBoundaryAfter(data, hitEnd) {
			if isPlausibleGoDeclCandidate(data, hit, hitEnd) {
				lastEnd = hitEnd
			}
		}
		if hitEnd >= n {
			break
		}
		relIdx := indexExactAnchored(data[hitEnd:], baseName, anchor)
		if relIdx < 0 {
			break
		}
		hit = hitEnd + relIdx
	}
	return lastEnd
}

// mayDeclareGoSymbol reports whether Go source data may contain a top-level
// declaration (func, method, type, const, or var) of baseName. It first jumps
// between occurrences of baseName using indexExactAnchored to locate the last
// plausible declaration candidate, then runs a zero-allocation structural scan
// bounded to that offset, skipping comments, string/rune literals, and
// brace-delimited bodies (braceDepth > 0). On any lexical or structural anomaly
// encountered before the last candidate (unclosed comment/literal, extra closing
// brace or top-level paren), it conservatively returns true so the caller falls
// through to extractSymbols.
func mayDeclareGoSymbol(data []byte, baseName []byte) bool {
	if len(baseName) == 0 {
		return true
	}
	anchor := selectExactAnchor(baseName)
	firstHit := indexExactAnchored(data, baseName, anchor)
	if firstHit < 0 {
		return false
	}
	return mayDeclareGoSymbolAnchored(data, baseName, anchor, firstHit)
}

func mayDeclareGoSymbolAnchored(data, baseName []byte, anchor, firstHit int) bool {
	if len(baseName) == 0 {
		return true
	}
	if firstHit < 0 {
		return false
	}

	limit := findLastGoDeclCandidateAnchored(data, baseName, anchor, firstHit)
	if limit == 0 {
		return false
	}

	const (
		goDeclNone = iota
		goDeclFunc
		goDeclPending
		goDeclSingle
		goDeclGroup
	)

	n := len(data)
	braceDepth := 0
	parenDepth := 0
	state := goDeclNone

	i := 0
	for i < limit {
		if braceDepth > 0 {
			for i < limit && braceDepth > 0 {
				for i+8 <= limit {
					chunk := data[i : i+8 : i+8]
					if (goCharClass[chunk[0]]|goCharClass[chunk[1]]|
						goCharClass[chunk[2]]|goCharClass[chunk[3]]|
						goCharClass[chunk[4]]|goCharClass[chunk[5]]|
						goCharClass[chunk[6]]|goCharClass[chunk[7]])&goCharBodySpecial != 0 {
						break
					}
					i += 8
				}
				for i < limit && goCharClass[data[i]]&goCharBodySpecial == 0 {
					i++
				}
				if i >= limit {
					break
				}
				switch data[i] {
				case '{':
					braceDepth++
					i++
				case '}':
					braceDepth--
					i++
				case '/':
					if i+1 < n && (data[i+1] == '/' || data[i+1] == '*') {
						nextIdx, ok := skipGoComment(data, i)
						if !ok {
							return true
						}
						i = nextIdx
					} else {
						i++
					}
				case '"', '\'':
					nextIdx, ok := skipGoQuotedLiteral(data, i)
					if !ok {
						return true
					}
					i = nextIdx
				case '`':
					nextIdx, ok := skipGoRawString(data, i)
					if !ok {
						return true
					}
					i = nextIdx
				default:
					i++
				}
			}
			continue
		}

		if parenDepth > 0 && (parenDepth != 1 || state != goDeclGroup) {
			for i+8 <= limit {
				chunk := data[i : i+8 : i+8]
				if (goCharClass[chunk[0]]|goCharClass[chunk[1]]|
					goCharClass[chunk[2]]|goCharClass[chunk[3]]|
					goCharClass[chunk[4]]|goCharClass[chunk[5]]|
					goCharClass[chunk[6]]|goCharClass[chunk[7]])&goCharSkipSpecial != 0 {
					break
				}
				i += 8
			}
			for i < limit && goCharClass[data[i]]&goCharSkipSpecial == 0 {
				i++
			}
			if i >= limit {
				break
			}
		}

		b := data[i]
		if b == ' ' || b == '\n' || b == '\t' || b == '\r' {
			i++
			continue
		}

		// Fast path for ASCII identifiers at braceDepth == 0.
		if goCharClass[b]&goCharIdentStart != 0 {
			if parenDepth > 0 && (parenDepth != 1 || state != goDeclGroup) {
				i++
				continue
			}
			start := i
			i++
			for i < n && goCharClass[data[i]]&goCharIdentCont != 0 {
				i++
			}
			if i < n && data[i] >= utf8.RuneSelf {
				for i < n {
					c := data[i]
					if goCharClass[c]&goCharIdentCont != 0 {
						i++
						continue
					}
					if c < utf8.RuneSelf {
						break
					}
					cstep, cok := isGoIdentContinue(data, i)
					if !cok {
						break
					}
					i += cstep
				}
			}
			ident := data[start:i]
			if parenDepth == 0 {
				isKW := false
				switch len(ident) {
				case 3:
					if ident[0] == 'v' && ident[1] == 'a' && ident[2] == 'r' {
						state = goDeclPending
						isKW = true
					}
				case 4:
					if ident[0] == 'f' && ident[1] == 'u' && ident[2] == 'n' && ident[3] == 'c' {
						state = goDeclFunc
						isKW = true
					} else if ident[0] == 't' && ident[1] == 'y' && ident[2] == 'p' && ident[3] == 'e' {
						state = goDeclPending
						isKW = true
					}
				case 5:
					if ident[0] == 'c' && string(ident) == "const" {
						state = goDeclPending
						isKW = true
					}
				case 6:
					if ident[0] == 'i' && string(ident) == "import" {
						state = goDeclNone
						isKW = true
					}
				case 7:
					if ident[0] == 'p' && string(ident) == "package" {
						state = goDeclNone
						isKW = true
					}
				}
				if !isKW {
					switch state {
					case goDeclFunc:
						if len(ident) == len(baseName) && bytes.Equal(ident, baseName) {
							return true
						}
						state = goDeclNone
					case goDeclPending:
						state = goDeclSingle
						if len(ident) == len(baseName) && bytes.Equal(ident, baseName) {
							return true
						}
					case goDeclSingle:
						if len(ident) == len(baseName) && bytes.Equal(ident, baseName) {
							return true
						}
					}
				}
			} else if len(ident) == len(baseName) && bytes.Equal(ident, baseName) {
				return true
			}
			continue
		}

		// Skip comments.
		if b == '/' && i+1 < n && (data[i+1] == '/' || data[i+1] == '*') {
			nextIdx, ok := skipGoComment(data, i)
			if !ok {
				return true
			}
			i = nextIdx
			continue
		}

		// Skip interpreted string literals and rune literals.
		if b == '"' || b == '\'' {
			nextIdx, ok := skipGoQuotedLiteral(data, i)
			if !ok {
				return true
			}
			i = nextIdx
			continue
		}

		// Skip raw backtick string literals.
		if b == '`' {
			nextIdx, ok := skipGoRawString(data, i)
			if !ok {
				return true
			}
			i = nextIdx
			continue
		}

		// Track brace depth across all levels.
		if b == '{' {
			if state == goDeclFunc {
				state = goDeclNone
			}
			braceDepth++
			i++
			continue
		}
		if b == '}' {
			return true
		}

		// Track parentheses at top level (braceDepth == 0).
		if b == '(' {
			if parenDepth == 0 && state == goDeclPending {
				state = goDeclGroup
			}
			parenDepth++
			i++
			continue
		}
		if b == ')' {
			if parenDepth == 0 {
				return true
			}
			parenDepth--
			if parenDepth == 0 && state == goDeclGroup {
				state = goDeclNone
			}
			i++
			continue
		}

		// Non-ASCII UTF-8 identifiers at braceDepth == 0.
		if b >= utf8.RuneSelf && (parenDepth == 0 || (parenDepth == 1 && state == goDeclGroup)) {
			if nextIdx, ok := scanGoIdent(data, i); ok {
				ident := data[i:nextIdx]
				i = nextIdx
				if parenDepth == 0 {
					switch state {
					case goDeclFunc:
						if len(ident) == len(baseName) && bytes.Equal(ident, baseName) {
							return true
						}
						state = goDeclNone
					case goDeclPending:
						state = goDeclSingle
						if len(ident) == len(baseName) && bytes.Equal(ident, baseName) {
							return true
						}
					case goDeclSingle:
						if len(ident) == len(baseName) && bytes.Equal(ident, baseName) {
							return true
						}
					}
				} else if len(ident) == len(baseName) && bytes.Equal(ident, baseName) {
					return true
				}
				continue
			}
		}

		i++
	}

	// If we stopped at limit while still inside braces or top-level parens (e.g. a
	// struct field, grouped type block, or an unclosed {/ ( before a real declaration),
	// continue scanning only until the enclosing scope balances back to (0, 0).
	// If it never balances before EOF, conservatively return true so extractSymbols
	// can recover declarations via its malformed-Go fallback.
	for (braceDepth > 0 || parenDepth > 0) && i < n {
		if braceDepth > 0 {
			for i+8 <= n {
				chunk := data[i : i+8 : i+8]
				if (goCharClass[chunk[0]]|goCharClass[chunk[1]]|
					goCharClass[chunk[2]]|goCharClass[chunk[3]]|
					goCharClass[chunk[4]]|goCharClass[chunk[5]]|
					goCharClass[chunk[6]]|goCharClass[chunk[7]])&goCharBodySpecial != 0 {
					break
				}
				i += 8
			}
			for i < n && goCharClass[data[i]]&goCharBodySpecial == 0 {
				i++
			}
			if i >= n {
				break
			}
		}
		b := data[i]
		if b == '/' && i+1 < n && (data[i+1] == '/' || data[i+1] == '*') {
			nextIdx, ok := skipGoComment(data, i)
			if !ok {
				return true
			}
			i = nextIdx
			continue
		}
		if b == '"' || b == '\'' {
			nextIdx, ok := skipGoQuotedLiteral(data, i)
			if !ok {
				return true
			}
			i = nextIdx
			continue
		}
		if b == '`' {
			nextIdx, ok := skipGoRawString(data, i)
			if !ok {
				return true
			}
			i = nextIdx
			continue
		}
		if b == '{' {
			braceDepth++
		} else if b == '}' {
			if braceDepth == 0 {
				return true
			}
			braceDepth--
		} else if braceDepth == 0 {
			if b == '(' {
				parenDepth++
			} else if b == ')' {
				if parenDepth == 0 {
					return true
				}
				parenDepth--
			}
		}
		i++
	}
	return braceDepth != 0 || parenDepth != 0
}
