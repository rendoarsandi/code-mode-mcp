package main

import (
	"cmp"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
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
func extractGoSymbolsScan(_, src string) ([]symbolInfo, bool) {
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
			out = make([]symbolInfo, 0, min(max(len(src)/96, 8), 512))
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
	if syms, ok := extractGoSymbolsScan(rel, src); ok {
		return syms, true
	}
	return extractGoSymbolsAST(rel, src)
}
