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
				g.off += 2
				for g.off < n && src[g.off] != '\n' {
					c := src[g.off]
					if c == 0 {
						g.setIllegal()
						return
					}
					if c >= utf8.RuneSelf {
						r, size := utf8.DecodeRuneInString(src[g.off:])
						if (r == utf8.RuneError && size == 1) || r == 0xFEFF {
							g.setIllegal()
							return
						}
						g.off += size
						continue
					}
					g.off++
				}
				continue
			}
			if nextCh == '*' {
				if g.off+7 <= n && src[g.off:g.off+6] == "/*line" && (src[g.off+6] == ' ' || src[g.off+6] == '\t') {
					g.setIllegal()
					return
				}
				commentStart := g.off
				commentLine := g.line
				g.off += 2
				hasNL := false
				closed := false
				for g.off+1 < n {
					c := src[g.off]
					if c == '\n' {
						g.line++
						hasNL = true
					} else if c == 0 {
						g.setIllegal()
						return
					} else if c == '*' && src[g.off+1] == '/' {
						g.off += 2
						closed = true
						break
					} else if c >= utf8.RuneSelf {
						r, size := utf8.DecodeRuneInString(src[g.off:])
						if (r == utf8.RuneError && size == 1) || r == 0xFEFF {
							g.setIllegal()
							return
						}
						g.off += size
						continue
					}
					g.off++
				}
				if !closed {
					g.setIllegal()
					return
				}
				if hasNL && g.insertSemi {
					g.tokStart = commentStart
					g.tokLine = commentLine
					g.tokEnd = commentLine
					g.insertSemi = false
					g.tok = token.SEMICOLON
					g.lit = ""
					return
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
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
		i := start + 1
		for i < n {
			b := src[i]
			if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' {
				i++
				continue
			}
			if b >= utf8.RuneSelf {
				r, size := utf8.DecodeRuneInString(src[i:])
				if (r == utf8.RuneError && size == 1) || r == 0xFEFF {
					g.setIllegal()
					return
				}
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					i += size
					continue
				}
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
				if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' {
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
	if g.tok != token.LBRACE {
		return 0, false
	}
	lbraceOff := g.tokStart
	lbraceLine := g.tokLine
	src := g.src
	n := len(src)

	braceDepth := 1
	parenDepth := 0
	brackDepth := 0
	newlines := 0

	for i := lbraceOff + 1; i < n; {
		b := src[i]
		switch b {
		case '\n':
			newlines++
			i++
		case '/':
			if i+1 < n {
				next := src[i+1]
				if next == '/' {
					if i+7 <= n && src[i:i+6] == "//line" && (src[i+6] == ' ' || src[i+6] == '\t') {
						return 0, false
					}
					i += 2
					for i < n && src[i] != '\n' {
						i++
					}
					continue
				}
				if next == '*' {
					if i+7 <= n && src[i:i+6] == "/*line" && (src[i+6] == ' ' || src[i+6] == '\t') {
						return 0, false
					}
					i += 2
					closed := false
					for i+1 < n {
						if src[i] == '\n' {
							newlines++
						} else if src[i] == '*' && src[i+1] == '/' {
							i += 2
							closed = true
							break
						}
						i++
					}
					if !closed {
						return 0, false
					}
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
			closed := false
			for i < n {
				c := src[i]
				if c == '\n' {
					newlines++
				} else if c == '`' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return 0, false
			}
		case '{':
			braceDepth++
			i++
		case '}':
			braceDepth--
			if braceDepth == 0 {
				if parenDepth != 0 || brackDepth != 0 {
					return 0, false
				}
				endLine := lbraceLine + newlines
				g.off = i + 1
				g.line = endLine
				g.insertSemi = true
				g.next()
				if g.hadErr {
					return 0, false
				}
				return endLine, true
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
			i++
		case '[':
			brackDepth++
			i++
		case ']':
			brackDepth--
			if brackDepth < 0 {
				return 0, false
			}
			i++
		default:
			i++
		}
	}
	return 0, false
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
		g.next()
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

	parenDepth := 0
	brackDepth := 0
	seenParams := false

	for {
		if g.hadErr || g.tok == token.ILLEGAL {
			return false
		}
		if parenDepth == 0 && brackDepth == 0 {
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
		}
		if g.tok == token.EOF {
			return false
		}

		switch g.tok {
		case token.LBRACE:
			rbraceLine, ok := g.skipBraces()
			if !ok {
				return false
			}
			lastLine = rbraceLine
			prevTok = token.RBRACE
			continue
		case token.LPAREN:
			if parenDepth == 0 && brackDepth == 0 {
				seenParams = true
			}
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
	allocOut := func() {
		if out == nil {
			out = make([]symbolInfo, 0, min(max(len(src)/104, 8), 64))
		}
	}
	seenNonImport := false
	for g.tok != token.EOF {
		if g.hadErr {
			return nil, false
		}
		switch g.tok {
		case token.IMPORT:
			if seenNonImport || !g.skipImportDecl() {
				return nil, false
			}
		case token.FUNC:
			seenNonImport = true
			allocOut()
			if !g.parseFuncDecl(&out) {
				return nil, false
			}
		case token.TYPE:
			seenNonImport = true
			allocOut()
			if !g.parseTypeDecl(&out) {
				return nil, false
			}
		case token.CONST:
			seenNonImport = true
			allocOut()
			if !g.parseValueDecl("const", &out) {
				return nil, false
			}
		case token.VAR:
			seenNonImport = true
			allocOut()
			if !g.parseValueDecl("var", &out) {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	if g.hadErr {
		return nil, false
	}
	if len(out) == 0 {
		return nil, true
	}

	slices.SortStableFunc(out, func(a, b symbolInfo) int {
		if c := cmp.Compare(a.Line, b.Line); c != 0 {
			return c
		}
		return cmp.Compare(a.EndLine, b.EndLine)
	})
	return out, true
}

func extractGoSymbols(rel, src string) ([]symbolInfo, bool) {
	if syms, ok := extractGoSymbolsScan(src); ok {
		return syms, true
	}
	return extractGoSymbolsAST(rel, src)
}

// extractGoSymbolsFromBytes extracts Go symbols using a temporary zero-copy
// string view over data. Returned symbol strings may alias data, so callers
// must keep data immutable until any needed symbol text is copied out.
func extractGoSymbolsFromBytes(rel string, data []byte) ([]symbolInfo, bool) {
	if len(data) == 0 {
		return extractGoSymbols(rel, "")
	}
	return extractGoSymbols(rel, unsafe.String(unsafe.SliceData(data), len(data)))
}

const (
	goCharIdentStart uint8 = 1 << iota // ASCII [A-Za-z_]
	goCharIdentCont                    // ASCII [A-Za-z0-9_]
	goCharPreDecl                      // ASCII byte allowed immediately before a declared Go identifier
	goCharLineStop                     // '\n', ';', ','
)

var (
	goKwPackage         = []byte("package")
	goKwImport          = []byte("import")
	goKwFunc            = []byte("func")
	goKwType            = []byte("type")
	goKwConst           = []byte("const")
	goKwVar             = []byte("var")
	goBlockCommentStart = []byte("/*")
	goBlockCommentEnd   = []byte("*/")
	goCharClass         = func() [256]uint8 {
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
		for _, c := range []byte{' ', '\t', '\n', '\r', '(', ')', ',', ';', '/'} {
			t[c] |= goCharPreDecl
		}
		t['\n'] |= goCharLineStop
		t[';'] |= goCharLineStop
		t[','] |= goCharLineStop
		t[')'] |= goCharLineStop
		t['}'] |= goCharLineStop
		t['/'] |= goCharLineStop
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

// skipGoInlineSpaceAndComments skips ASCII spaces/tabs and inline /*...*/
// comments on a single line. If an unclosed /* comment is encountered on the
// line, it returns (len(line), false).
func skipGoInlineSpaceAndComments(line []byte, i int) (int, bool) {
	n := len(line)
	for i < n {
		b := line[i]
		if b == ' ' || b == '\t' || b == '\r' {
			i++
			continue
		}
		if b == '/' && i+1 < n && line[i+1] == '*' {
			end := bytes.Index(line[i+2:], goBlockCommentEnd)
			if end < 0 {
				return n, false
			}
			i = i + 2 + end + 2
			continue
		}
		break
	}
	return i, true
}

// isGoStmtKeyword reports whether ident is a Go statement/control keyword that
// can never start a top-level declaration.
func isGoStmtKeyword(ident []byte) bool {
	if len(ident) < 2 || len(ident) > 11 || ident[0] < 'a' || ident[0] > 'z' {
		return false
	}
	switch string(ident) {
	case "if", "else", "for", "switch", "select", "case", "default",
		"return", "defer", "go", "break", "continue", "goto", "fallthrough":
		return true
	}
	return false
}

// matchGoFuncHeaderLine checks whether a line beginning with "func" (at kwEnd)
// declares a function or method named baseName.
func matchGoFuncHeaderLine(line []byte, kwEnd int, baseName []byte) (matched, ambiguous bool) {
	i, ok := skipGoInlineSpaceAndComments(line, kwEnd)
	if !ok {
		return false, true
	}
	n := len(line)
	if i >= n {
		return false, false
	}
	// Optional method receiver: func (r *T) Name(...)
	if line[i] == '(' {
		depth := 0
		for i < n {
			b := line[i]
			if b == '/' && i+1 < n {
				if line[i+1] == '/' {
					return false, false
				}
				if line[i+1] == '*' {
					end := bytes.Index(line[i+2:], goBlockCommentEnd)
					if end < 0 {
						return false, true
					}
					i = i + 2 + end + 2
					continue
				}
			}
			if b == '"' || b == '\'' {
				nextIdx, ok := skipGoQuotedLiteral(line, i)
				if !ok {
					return false, true
				}
				i = nextIdx
				continue
			}
			if b == '`' {
				nextIdx, ok := skipGoRawString(line, i)
				if !ok {
					return false, true
				}
				i = nextIdx
				continue
			}
			if b == '(' {
				depth++
			} else if b == ')' {
				depth--
				if depth == 0 {
					i++
					break
				}
			}
			i++
		}
		if depth != 0 {
			// Multi-line receiver; method name is on a subsequent line.
			return false, false
		}
		i, ok = skipGoInlineSpaceAndComments(line, i)
		if !ok {
			return false, true
		}
	}
	if i >= n {
		return false, false
	}
	if nextIdx, ok := scanGoIdent(line, i); ok {
		return bytes.Equal(line[i:nextIdx], baseName), false
	}
	return false, false
}

// matchGoTypeHeaderLine checks whether a line beginning with "type" (at kwEnd)
// declares a type named baseName or opens a single-line "type (" group.
func matchGoTypeHeaderLine(line []byte, kwEnd int, baseName []byte) (matched, ambiguous bool) {
	i, ok := skipGoInlineSpaceAndComments(line, kwEnd)
	if !ok {
		return false, true
	}
	if i >= len(line) {
		return false, false
	}
	if line[i] == '(' {
		return false, true
	}
	if nextIdx, ok := scanGoIdent(line, i); ok {
		return bytes.Equal(line[i:nextIdx], baseName), false
	}
	return false, false
}

// matchGoIdentListLine scans a comma-separated identifier list starting at
// startIdx (e.g. "a, b, c") and reports whether baseName is in the list, the
// index immediately after the list (after trailing inline spaces/comments),
// and whether the syntax was ambiguous (e.g. unclosed inline comment or '(').
func matchGoIdentListLine(line []byte, startIdx int, baseName []byte) (matched bool, afterIdx int, ambiguous bool) {
	i, ok := skipGoInlineSpaceAndComments(line, startIdx)
	if !ok {
		return false, len(line), true
	}
	n := len(line)
	if i >= n {
		return false, i, false
	}
	if line[i] == '(' {
		return false, i, true
	}
	for i < n {
		nextIdx, ok := scanGoIdent(line, i)
		if !ok {
			break
		}
		if bytes.Equal(line[i:nextIdx], baseName) {
			matched = true
		}
		i, ok = skipGoInlineSpaceAndComments(line, nextIdx)
		if !ok {
			return matched, n, true
		}
		if i < n && line[i] == ',' {
			i++
			i, ok = skipGoInlineSpaceAndComments(line, i)
			if !ok {
				return matched, n, true
			}
			continue
		}
		break
	}
	return matched, i, false
}

type goParenPrefixKind uint8

const (
	goParenPrefixNone       goParenPrefixKind = iota // '(' at start of line or immediately after ';'
	goParenPrefixDeclGroup                           // preceded by const, var, or type
	goParenPrefixOther                               // preceded by any other token (import, func, call, etc.)
)

// scanGoLineUnmatchedDelims scans a single Go line left-to-right (skipping
// comments and string/rune literals) and returns:
//   - unmatched opening/closing braces and parens on that line
//   - parenPrefix: what token immediately preceded the outermost unmatched '('
//   - lastSemiIdx: byte offset of the last ';' outside strings/comments (-1 if none)
//   - ambiguous: true if a multi-line comment or raw string crosses the line boundary
func scanGoLineUnmatchedDelims(line []byte) (openBrace, closeBrace, openParen, closeParen int, parenPrefix goParenPrefixKind, lastSemiIdx int, ambiguous bool) {
	n := len(line)
	lastSemiIdx = -1
	lastTok := goParenPrefixNone
	for i := 0; i < n; {
		b := line[i]
		if b == ' ' || b == '\t' || b == '\r' {
			i++
			continue
		}
		if b == '/' && i+1 < n {
			if line[i+1] == '/' {
				break
			}
			if line[i+1] == '*' {
				end := bytes.Index(line[i+2:], goBlockCommentEnd)
				if end < 0 {
					return 0, 0, 0, 0, goParenPrefixNone, -1, true
				}
				i = i + 2 + end + 2
				continue
			}
		}
		if b == '*' && i+1 < n && line[i+1] == '/' {
			return 0, 0, 0, 0, goParenPrefixNone, -1, true
		}
		if b == '"' || b == '\'' {
			nextIdx, ok := skipGoQuotedLiteral(line, i)
			if !ok {
				return 0, 0, 0, 0, goParenPrefixNone, -1, true
			}
			lastTok = goParenPrefixOther
			i = nextIdx
			continue
		}
		if b == '`' {
			nextIdx, ok := skipGoRawString(line, i)
			if !ok {
				return 0, 0, 0, 0, goParenPrefixNone, -1, true
			}
			lastTok = goParenPrefixOther
			i = nextIdx
			continue
		}
		if goCharClass[b]&goCharIdentStart != 0 || b >= utf8.RuneSelf {
			if nextIdx, ok := scanGoIdent(line, i); ok {
				kw := line[i:nextIdx]
				if openParen == 0 && (bytes.Equal(kw, goKwConst) || bytes.Equal(kw, goKwVar) || bytes.Equal(kw, goKwType)) {
					lastTok = goParenPrefixDeclGroup
				} else {
					lastTok = goParenPrefixOther
				}
				i = nextIdx
				continue
			}
		}
		switch b {
		case ';':
			lastSemiIdx = i
			lastTok = goParenPrefixNone
		case '{':
			openBrace++
			lastTok = goParenPrefixOther
		case '}':
			if openBrace > 0 {
				openBrace--
			} else {
				closeBrace++
			}
			lastTok = goParenPrefixOther
		case '(':
			if openParen == 0 {
				parenPrefix = lastTok
			}
			openParen++
			lastTok = goParenPrefixOther
		case ')':
			if openParen > 0 {
				openParen--
			} else {
				closeParen++
			}
			lastTok = goParenPrefixOther
		default:
			lastTok = goParenPrefixOther
		}
		i++
	}
	return openBrace, closeBrace, openParen, closeParen, parenPrefix, lastSemiIdx, false
}

// isInsideGoDeclGroupOrContinuation scans backwards up to a bounded number of
// lines from lineStart to determine whether lineStart may belong to a grouped
// const/var/type (...) block or a multi-line top-level declaration header.
// It returns false when an enclosing '{' or non-declaration group (such as
// import (...) or a function/struct/interface body) is found first, and
// conservatively returns true on ambiguous or deeply nested context.
func isInsideGoDeclGroupOrContinuation(data []byte, lineStart int) bool {
	const maxBackLines = 128
	openBracesNeeded := 0
	openParensNeeded := 0
	curEnd := lineStart

	for linesScanned := 0; curEnd > 0 && linesScanned < maxBackLines; linesScanned++ {
		// Step back over the newline before curEnd.
		prevEnd := curEnd - 1
		if prevEnd > 0 && data[prevEnd-1] == '\r' {
			prevEnd--
		}
		prevStart := 0
		if nl := bytes.LastIndexByte(data[:prevEnd], '\n'); nl >= 0 {
			prevStart = nl + 1
		}
		curEnd = prevStart

		prevLine := data[prevStart:prevEnd]
		trim := 0
		for trim < len(prevLine) && (prevLine[trim] == ' ' || prevLine[trim] == '\t' || prevLine[trim] == '\r') {
			trim++
		}
		if trim >= len(prevLine) {
			continue
		}
		if trim+1 < len(prevLine) && prevLine[trim] == '/' && prevLine[trim+1] == '/' {
			continue
		}

		trimmed := prevLine[trim:]
		ob, cb, op, cp, parenPrefix, lastSemiIdx, amb := scanGoLineUnmatchedDelims(trimmed)
		if amb {
			return true
		}
		if ob > openBracesNeeded {
			// Found an enclosing '{' (e.g. func body, struct, interface, composite literal).
			return false
		}
		braceAfterOpen := openBracesNeeded - ob

		// Check enclosing '(' at brace depth 0 BEFORE adding cb from any earlier '}' on
		// the same line (e.g. "func f() {\n\treturn }; var (\n\tTargetVar = 1\n)").
		if braceAfterOpen == 0 && op > openParensNeeded {
			if op-openParensNeeded > 1 {
				// Multiple nested unmatched '(' on the same line; conservative true.
				return true
			}
			return parenPrefix != goParenPrefixOther
		}

		// If there is a ';' on prevLine and we are at brace/paren depth 0 after the line,
		// check the trailing segment after the last ';' BEFORE applying cb/cp from earlier
		// on the line (e.g. "func f() {\n\treturn }; var\nTargetVar = 1").
		if braceAfterOpen == 0 && openParensNeeded == 0 && lastSemiIdx >= 0 {
			segIdx, ok := skipGoInlineSpaceAndComments(trimmed, lastSemiIdx+1)
			if !ok {
				return true
			}
			if segIdx < len(trimmed) {
				if kwEnd, ok := scanGoIdent(trimmed, segIdx); ok {
					kw := trimmed[segIdx:kwEnd]
					switch {
					case bytes.Equal(kw, goKwFunc), bytes.Equal(kw, goKwType),
						bytes.Equal(kw, goKwConst), bytes.Equal(kw, goKwVar):
						return true
					}
				}
			}
		}

		openBracesNeeded = braceAfterOpen + cb
		openParensNeeded = openParensNeeded - op + cp

		if openBracesNeeded == 0 && openParensNeeded == 0 {
			segStart := 0
			if lastSemiIdx >= 0 {
				segStart = lastSemiIdx + 1
			}
			segIdx, ok := skipGoInlineSpaceAndComments(trimmed, segStart)
			if !ok {
				return true
			}
			if segIdx < len(trimmed) {
				if kwEnd, ok := scanGoIdent(trimmed, segIdx); ok {
					kw := trimmed[segIdx:kwEnd]
					switch {
					case bytes.Equal(kw, goKwFunc), bytes.Equal(kw, goKwType),
						bytes.Equal(kw, goKwConst), bytes.Equal(kw, goKwVar):
						return true
					case bytes.Equal(kw, goKwPackage), bytes.Equal(kw, goKwImport):
						if lastSemiIdx < 0 {
							return false
						}
					}
				}
			}
		}
	}

	if curEnd == 0 && openBracesNeeded == 0 && openParensNeeded == 0 {
		return false
	}
	return true
}

// advanceGoLexStateToHit advances the monotonic lexer cursor lexPos up to hit
// to determine whether hit lies inside a closed /* ... */ block comment, `...`
// raw string literal, // line comment, or quoted string/rune literal.
//
// Invariant: lexPos is always at a normal-code offset <= hit. Because lexPos
// only moves forward across occurrences in mayDeclareGoSymbol, total lexing
// work is strictly O(len(data)).
func advanceGoLexStateToHit(data []byte, lexPos, hit int) (newLexPos int, inside bool, skipTo int, ambiguous bool) {
	if bytes.Index(data[lexPos:hit], goBlockCommentStart) < 0 && bytes.IndexByte(data[lexPos:hit], '`') < 0 {
		return lexPos, false, 0, false
	}
	i := lexPos
	n := len(data)
	for i < hit {
		b := data[i]
		if b == '/' && i+1 < n {
			if data[i+1] == '/' {
				nextIdx, _ := skipGoComment(data, i)
				if nextIdx > hit {
					return nextIdx, true, nextIdx, false
				}
				i = nextIdx
				continue
			}
			if data[i+1] == '*' {
				nextIdx, ok := skipGoComment(data, i)
				if nextIdx > hit {
					if !ok {
						return i, false, 0, true
					}
					return nextIdx, true, nextIdx, false
				}
				i = nextIdx
				continue
			}
		}
		if b == '"' || b == '\'' {
			nextIdx, ok := skipGoQuotedLiteral(data, i)
			if !ok {
				// Unclosed quoted literal before hit; skip to next line or EOF.
				i = nextIdx
				if i < hit && data[i] == '\n' {
					i++
				}
				continue
			}
			if nextIdx > hit {
				return nextIdx, true, nextIdx, false
			}
			i = nextIdx
			continue
		}
		if b == '`' {
			nextIdx, ok := skipGoRawString(data, i)
			if nextIdx > hit {
				if !ok {
					return i, false, 0, true
				}
				return nextIdx, true, nextIdx, false
			}
			i = nextIdx
			continue
		}
		i++
	}
	return hit, false, 0, false
}

// matchGoCandidateAtStart classifies line[relI:] (where relI <= relHit) to
// determine whether the occurrence of baseName at relHit may be a top-level
// Go declaration.
func matchGoCandidateAtStart(data, line []byte, lineStart, relI, relHit int, baseName []byte, hasComma, hasCloseParen bool) (candidate, unclosedComment bool) {
	if relI+1 < len(line) && line[relI] == '*' && line[relI+1] == '/' {
		relI += 2
	}
	if relI < len(line) {
		var ok bool
		relI, ok = skipGoInlineSpaceAndComments(line, relI)
		if !ok {
			return false, true
		}
	}
	if relHit < relI || relI >= len(line) {
		return false, false
	}

	// Check multi-line method receiver closing or grouped decl closing anywhere before relHit:
	// e.g. ") TargetMethod() {}", "r *T) TargetMethod() {}", "(r *T) TargetMethod() {}",
	// or "const (a = 1) var TargetVar = 2".
	if hasCloseParen {
		if rp := bytes.LastIndexByte(line[relI:relHit], ')'); rp >= 0 {
			afterParen, ok := skipGoInlineSpaceAndComments(line, relI+rp+1)
			if !ok {
				return true, false
			}
			if afterParen == relHit {
				return true, false
			}
			if afterParen < relHit {
				if kwEnd, ok := scanGoIdent(line, afterParen); ok {
					kw := line[afterParen:kwEnd]
					if bytes.Equal(kw, goKwFunc) || bytes.Equal(kw, goKwType) ||
						bytes.Equal(kw, goKwConst) || bytes.Equal(kw, goKwVar) {
						return true, false
					}
				}
			}
		}
	}

	if line[relI] == '(' {
		// Possible "const\n(TargetConst = 1)" or "type\n(TargetType int)" or "func\n(r *T) TargetMethod() {}".
		// The "(r *T) TargetMethod() {}" case is already handled by hasCloseParen above.
		matched, _, amb := matchGoIdentListLine(line, relI+1, baseName)
		if matched || amb {
			return true, false
		}
		return false, false
	}

	if line[relI] == ')' {
		// Already checked via hasCloseParen above when ')' < relHit.
		return false, false
	}

	if kwEnd, ok := scanGoIdent(line, relI); ok {
		kw := line[relI:kwEnd]
		switch {
		case bytes.Equal(kw, goKwFunc):
			matched, amb := matchGoFuncHeaderLine(line, kwEnd, baseName)
			return matched || amb, false
		case bytes.Equal(kw, goKwType):
			matched, amb := matchGoTypeHeaderLine(line, kwEnd, baseName)
			return matched || amb, false
		case bytes.Equal(kw, goKwConst), bytes.Equal(kw, goKwVar):
			matched, _, amb := matchGoIdentListLine(line, kwEnd, baseName)
			return matched || amb, false
		case isGoStmtKeyword(kw):
			return false, false
		case bytes.Equal(kw, goKwPackage), bytes.Equal(kw, goKwImport):
			return false, false
		default:
			// Possible spec inside a grouped const/var/type (...) block or
			// multi-line declaration continuation.
			if relI == relHit || hasComma {
				matched, _, amb := matchGoIdentListLine(line, relI, baseName)
				if amb {
					return true, false
				}
				if matched {
					return isInsideGoDeclGroupOrContinuation(data, lineStart), false
				}
			}
		}
	}

	return false, false
}

// mayDeclareGoSymbol reports whether Go source data may contain a top-level
// declaration (func, method, type, const, or var) of baseName. It jumps
// directly to occurrences of baseName via SIMD bytes.Index, verifies whole-
// identifier boundaries, and inspects local line context (with bounded
// backward context checks for grouped specs and O(N) monotonic block-comment /
// raw-string verification) with zero heap allocations on decoy files. Whenever
// local context cannot rule out a declaration, it conservatively returns true
// so the caller falls through to extractSymbols.
func mayDeclareGoSymbol(data []byte, baseName []byte) bool {
	if len(baseName) == 0 {
		return true
	}

	n := len(data)
	baseLen := len(baseName)
	lexPos := 0
	for pos := 0; pos < n; {
		rel := bytes.Index(data[pos:], baseName)
		if rel < 0 {
			return false
		}
		hit := pos + rel
		end := hit + baseLen

		// Verify Go identifier boundary immediately after baseName.
		if end < n {
			b := data[end]
			if b < utf8.RuneSelf {
				if goCharClass[b]&goCharIdentCont != 0 {
					pos = end
					continue
				}
			} else if _, ok := isGoIdentContinue(data, end); ok {
				pos = end
				continue
			}
		}

		// Verify Go identifier boundary and valid pre-declaration byte before baseName.
		if hit > 0 {
			b := data[hit-1]
			if b < utf8.RuneSelf {
				if goCharClass[b]&goCharPreDecl == 0 {
					pos = end
					continue
				}
			} else {
				_, size := utf8.DecodeLastRune(data[:hit])
				if _, ok := isGoIdentContinue(data, hit-size); ok {
					pos = end
					continue
				}
			}
		}

		// Single backward pass in L1 cache to find lineStart, ';', ',', ')', and '*/'.
		lineStart := hit
		hasSemi := false
		hasComma := false
		hasCloseParen := false
		lastBlockCommentEnd := -1
		for lineStart > 0 {
			c := data[lineStart-1]
			if goCharClass[c]&goCharLineStop != 0 {
				if c == '\n' {
					break
				}
				switch c {
				case ';', '}':
					hasSemi = true
				case ',':
					hasComma = true
				case ')':
					hasCloseParen = true
				case '/':
					if lastBlockCommentEnd < 0 && lineStart >= 2 && data[lineStart-2] == '*' {
						lastBlockCommentEnd = lineStart
					}
				}
			}
			lineStart--
		}

		// Skip leading spaces/tabs/carriage returns on the line.
		i := lineStart
		for i < hit && (data[i] == ' ' || data[i] == '\t' || data[i] == '\r') {
			i++
		}

		// Fast path: line comment cannot declare baseName unless a multi-line
		// block comment closed later on the same line (e.g. "/*\n// */ func Foo()").
		if lastBlockCommentEnd < 0 && i+1 < hit && data[i] == '/' && data[i+1] == '/' {
			pos = end
			continue
		}

		// Fast reject: when baseName is not the first token on the line and there is
		// no ';', ',', ')', or '*/' before hit, only lines starting with func/type/
		// const/var, '(', '/*', or '*/' can declare baseName.
		if i < hit && !hasSemi && !hasComma && !hasCloseParen && lastBlockCommentEnd < 0 {
			switch data[i] {
			case 'f', 't', 'c', 'v', '(', '/', '*':
			default:
				pos = end
				continue
			}
		}

		candidate := false
		if hasSemi {
			// A semicolon precedes hit on this line (outside a '//' line comment);
			// conservatively treat as a declaration candidate (e.g. "return }; var X = 1").
			candidate = true
		} else {
			// Compute lineEnd lazily only for lines that pass the fast filter.
			lineEnd := n
			if nextNL := bytes.IndexByte(data[end:], '\n'); nextNL >= 0 {
				lineEnd = end + nextNL
			}
			trimEnd := lineEnd
			if trimEnd > lineStart && data[trimEnd-1] == '\r' {
				trimEnd--
			}
			line := data[lineStart:trimEnd]
			relHit := hit - lineStart
			relI := i - lineStart

			var unclosed bool
			candidate, unclosed = matchGoCandidateAtStart(data, line, lineStart, relI, relHit, baseName, hasComma, hasCloseParen)
			if unclosed {
				newLexPos, inside, skipTo, amb := advanceGoLexStateToHit(data, lexPos, hit)
				lexPos = newLexPos
				if amb || !inside {
					return true
				}
				pos = skipTo
				continue
			}
			// If a '*/' appeared before hit on this line and the line didn't match from
			// relI (e.g. "/*\n some text */ func TargetFn() {}" or "/*\n// */ func TargetFn() {}"),
			// retry classification starting immediately after the closing '*/'.
			if !candidate && lastBlockCommentEnd >= 0 {
				relBlockEnd := lastBlockCommentEnd - lineStart
				if relBlockEnd > relI && relBlockEnd <= relHit {
					candidate, unclosed = matchGoCandidateAtStart(data, line, lineStart, relBlockEnd, relHit, baseName, hasComma, hasCloseParen)
					if unclosed {
						newLexPos, inside, skipTo, amb := advanceGoLexStateToHit(data, lexPos, hit)
						lexPos = newLexPos
						if amb || !inside {
							return true
						}
						pos = skipTo
						continue
					}
				}
			}
		}

		if candidate {
			newLexPos, inside, skipTo, amb := advanceGoLexStateToHit(data, lexPos, hit)
			lexPos = newLexPos
			if amb || !inside {
				return true
			}
			pos = skipTo
			continue
		}

		pos = end
	}
	return false
}
