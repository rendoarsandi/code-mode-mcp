package main

import (
	"go/token"
	"unicode"
	"unicode/utf8"
)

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
		for j := 0; j < 3; j++ {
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
		for j := 0; j < digits; j++ {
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
