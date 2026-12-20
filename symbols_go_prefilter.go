package main

import (
	"bytes"
	"unicode"
	"unicode/utf8"
)

const (
	goCharBodySpecial uint8 = 1 << iota // '/', '"', '\'', '`', '{', '}'
	goCharIdentStart                    // ASCII [A-Za-z_]
	goCharIdentCont                     // ASCII [A-Za-z0-9_]
)

var (
	goKwPackage       = []byte("package")
	goKwImport        = []byte("import")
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
			t[c] |= goCharBodySpecial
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

// mayDeclareGoSymbol reports whether Go source data may contain a top-level
// declaration (func, method, type, const, or var) of baseName. It scans data
// directly with zero allocations, skipping comments, string/rune literals, and
// brace-delimited bodies (braceDepth > 0). On any lexical or structural
// anomaly (unclosed comment/literal, unbalanced braces or top-level parens),
// it conservatively returns true so the caller falls through to extractSymbols.
func mayDeclareGoSymbol(data []byte, baseName []byte) bool {
	if len(baseName) == 0 {
		return true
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

	for i := 0; i < n; {
		if braceDepth > 0 {
			for i < n && goCharClass[data[i]]&goCharBodySpecial == 0 {
				i++
			}
			if i >= n {
				break
			}
		}

		b := data[i]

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
			if braceDepth == 0 && state == goDeclFunc {
				state = goDeclNone
			}
			braceDepth++
			i++
			continue
		}
		if b == '}' {
			if braceDepth == 0 {
				return true
			}
			braceDepth--
			i++
			continue
		}

		// Ignore everything inside brace-delimited bodies.
		if braceDepth > 0 {
			i++
			continue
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

		// Scan whole identifiers at braceDepth == 0.
		if nextIdx, ok := scanGoIdent(data, i); ok {
			ident := data[i:nextIdx]
			i = nextIdx

			if parenDepth == 0 {
				switch {
				case bytes.Equal(ident, goKwPackage), bytes.Equal(ident, goKwImport):
					state = goDeclNone
				case bytes.Equal(ident, goKwFunc):
					state = goDeclFunc
				case bytes.Equal(ident, goKwType), bytes.Equal(ident, goKwConst), bytes.Equal(ident, goKwVar):
					state = goDeclPending
				default:
					switch state {
					case goDeclFunc:
						if bytes.Equal(ident, baseName) {
							return true
						}
						state = goDeclNone
					case goDeclPending:
						state = goDeclSingle
						if bytes.Equal(ident, baseName) {
							return true
						}
					case goDeclSingle:
						if bytes.Equal(ident, baseName) {
							return true
						}
					}
				}
			} else if parenDepth == 1 && state == goDeclGroup {
				if bytes.Equal(ident, baseName) {
					return true
				}
			}
			continue
		}

		i++
	}

	if braceDepth != 0 || parenDepth != 0 {
		return true
	}
	return false
}
