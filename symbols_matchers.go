package main

import "strings"

const (
	asciiFlagSpace        uint8 = 1 << 0
	asciiFlagIdentStart   uint8 = 1 << 1
	asciiFlagIdentPart    uint8 = 1 << 2
	asciiFlagWordStart    uint8 = 1 << 3
	asciiFlagWordPart     uint8 = 1 << 4
	asciiFlagKeywordStart uint8 = 1 << 5

	asciiFlagsWord    = asciiFlagIdentStart | asciiFlagIdentPart | asciiFlagWordStart | asciiFlagWordPart
	asciiFlagsKwWord  = asciiFlagsWord | asciiFlagKeywordStart
	asciiFlagsDigit   = asciiFlagIdentPart | asciiFlagWordPart
	asciiFlagsDollar  = asciiFlagIdentStart | asciiFlagIdentPart
)

var asciiCharFlags = [256]uint8{
	' ': asciiFlagSpace, '\t': asciiFlagSpace, '\r': asciiFlagSpace, '\f': asciiFlagSpace, '\n': asciiFlagSpace,
	'$': asciiFlagsDollar, '_': asciiFlagsWord,
	'0': asciiFlagsDigit, '1': asciiFlagsDigit, '2': asciiFlagsDigit, '3': asciiFlagsDigit, '4': asciiFlagsDigit,
	'5': asciiFlagsDigit, '6': asciiFlagsDigit, '7': asciiFlagsDigit, '8': asciiFlagsDigit, '9': asciiFlagsDigit,
	'A': asciiFlagsWord, 'B': asciiFlagsWord, 'C': asciiFlagsWord, 'D': asciiFlagsWord, 'E': asciiFlagsWord,
	'F': asciiFlagsWord, 'G': asciiFlagsWord, 'H': asciiFlagsWord, 'I': asciiFlagsWord, 'J': asciiFlagsWord,
	'K': asciiFlagsWord, 'L': asciiFlagsWord, 'M': asciiFlagsWord, 'N': asciiFlagsWord, 'O': asciiFlagsWord,
	'P': asciiFlagsWord, 'Q': asciiFlagsWord, 'R': asciiFlagsWord, 'S': asciiFlagsWord, 'T': asciiFlagsWord,
	'U': asciiFlagsWord, 'V': asciiFlagsWord, 'W': asciiFlagsWord, 'X': asciiFlagsWord, 'Y': asciiFlagsWord,
	'Z': asciiFlagsWord,
	'a': asciiFlagsKwWord, 'b': asciiFlagsWord, 'c': asciiFlagsKwWord, 'd': asciiFlagsKwWord, 'e': asciiFlagsKwWord,
	'f': asciiFlagsKwWord, 'g': asciiFlagsWord, 'h': asciiFlagsWord, 'i': asciiFlagsKwWord, 'j': asciiFlagsWord,
	'k': asciiFlagsWord, 'l': asciiFlagsKwWord, 'm': asciiFlagsWord, 'n': asciiFlagsWord, 'o': asciiFlagsWord,
	'p': asciiFlagsKwWord, 'q': asciiFlagsWord, 'r': asciiFlagsWord, 's': asciiFlagsWord, 't': asciiFlagsKwWord,
	'u': asciiFlagsKwWord, 'v': asciiFlagsKwWord, 'w': asciiFlagsWord, 'x': asciiFlagsWord, 'y': asciiFlagsWord,
	'z': asciiFlagsWord,
}

func isASCIIWhitespace(c byte) bool { return asciiCharFlags[c]&asciiFlagSpace != 0 }
func isIdentStart(c byte) bool      { return asciiCharFlags[c]&asciiFlagIdentStart != 0 }
func isWordByte(c byte) bool        { return asciiCharFlags[c]&asciiFlagWordPart != 0 }

func skipSpaces(s string) string {
	i := 0
	for i < len(s) && isASCIIWhitespace(s[i]) {
		i++
	}
	return s[i:]
}

func skipRequiredSpaces(s string) (string, bool) {
	if len(s) == 0 || !isASCIIWhitespace(s[0]) {
		return s, false
	}
	return skipSpaces(s[1:]), true
}

func consumeKeywordSpace(s, kw string) (string, bool) {
	if len(s) <= len(kw) || !strings.HasPrefix(s, kw) || !isASCIIWhitespace(s[len(kw)]) {
		return s, false
	}
	return skipSpaces(s[len(kw)+1:]), true
}

func skipBracketed(s string, open, close byte) (string, bool) {
	if len(s) == 0 || s[0] != open {
		return s, true
	}
	idx := strings.IndexByte(s[1:], close)
	if idx < 0 {
		return "", false
	}
	return s[idx+2:], true
}

func hasWordPrefix(s, word string) bool {
	return strings.HasPrefix(s, word) && (len(s) == len(word) || !isWordByte(s[len(word)]))
}

func parseIdentWithFlags(s string, startMask, partMask uint8) (name, rest string, ok bool) {
	if len(s) == 0 || asciiCharFlags[s[0]]&startMask == 0 {
		return "", s, false
	}
	i := 1
	for i < len(s) && asciiCharFlags[s[i]]&partMask != 0 {
		i++
	}
	return s[:i], s[i:], true
}

func parseJSIdent(s string) (string, string, bool) {
	return parseIdentWithFlags(s, asciiFlagIdentStart, asciiFlagIdentPart)
}
func parseWordIdent(s string) (string, string, bool) {
	return parseIdentWithFlags(s, asciiFlagWordStart, asciiFlagWordPart)
}

func firstNonWSByte(s string) byte {
	for i := range len(s) {
		if !isASCIIWhitespace(s[i]) {
			return s[i]
		}
	}
	return 0
}

func isMethodModifier(tok string) bool {
	switch tok {
	case "public", "private", "protected", "static", "readonly", "override", "abstract", "async", "get", "set":
		return true
	}
	return false
}

// parseFunctionDeclAfterFunction parses the tail after "function":
// \s*\*?\s*([A-Za-z_$][\w$]*)
func parseFunctionDeclAfterFunction(rest string) (string, bool) {
	s := skipSpaces(rest)
	if len(s) > 0 && s[0] == '*' {
		s = skipSpaces(s[1:])
	}
	name, _, ok := parseJSIdent(s)
	return name, ok
}

// parseFunctionDeclFromFunction matches function\s*\*?\s*([A-Za-z_$][\w$]*)
func parseFunctionDeclFromFunction(s string) (string, bool) {
	if !strings.HasPrefix(s, "function") {
		return "", false
	}
	return parseFunctionDeclAfterFunction(s[len("function"):])
}

// parseFunctionDeclAfterDefault matches (?:async\s+)?function\s*\*?\s*([A-Za-z_$][\w$]*)
func parseFunctionDeclAfterDefault(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "async"); ok {
		s = p
	}
	return parseFunctionDeclFromFunction(s)
}

// matchArrowOrFnRHS matches (?:<[^>]*>\s*)?(?:\(|function\b|[A-Za-z_$][\w$]*\s*=>)
func matchArrowOrFnRHS(s string) bool {
	if len(s) > 0 && s[0] == '<' {
		var ok bool
		if s, ok = skipBracketed(s, '<', '>'); !ok {
			return false
		}
		s = skipSpaces(s)
	}
	if len(s) == 0 {
		return false
	}
	c := s[0]
	if c == '(' || (c == 'f' && hasWordPrefix(s, "function")) {
		return true
	}
	if isIdentStart(c) {
		_, rest, _ := parseJSIdent(s)
		rest = skipSpaces(rest)
		return len(rest) >= 2 && rest[0] == '=' && rest[1] == '>'
	}
	return false
}

// parseVarDeclAssign parses ([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=\s* and returns
// the variable name and the trimmed RHS slice after '='.
func parseVarDeclAssign(s string) (name, rhs string, ok bool) {
	name, rest, ok := parseJSIdent(s)
	if !ok {
		return "", "", false
	}
	rest = skipSpaces(rest)
	if len(rest) == 0 {
		return "", "", false
	}
	if rest[0] == ':' {
		eq := strings.IndexByte(rest[1:], '=')
		if eq <= 0 {
			return "", "", false
		}
		rest = rest[eq+2:]
	} else if rest[0] == '=' {
		rest = rest[1:]
	} else {
		return "", "", false
	}
	return name, skipSpaces(rest), true
}

func matchVarFnRHS(rhs string) bool {
	if len(rhs) >= len("async") && rhs[0] == 'a' && rhs[:5] == "async" && matchArrowOrFnRHS(skipSpaces(rhs[5:])) {
		return true
	}
	return matchArrowOrFnRHS(rhs)
}

// parseVarFnDeclAfterKeyword matches symbolExtractors[1] after (?:const|let|var)\s+.
func parseVarFnDeclAfterKeyword(s string) (string, bool) {
	name, rhs, ok := parseVarDeclAssign(s)
	if !ok || !matchVarFnRHS(rhs) {
		return "", false
	}
	return name, true
}

// parseWordCallDecl matches ([A-Za-z_]\w*)(?:<genOpen>...<genClose>)?\s*\(.
func parseWordCallDecl(p string, genOpen, genClose byte) (string, bool) {
	name, rest, ok := parseWordIdent(p)
	if !ok {
		return "", false
	}
	if genOpen != 0 {
		if rest, ok = skipBracketed(rest, genOpen, genClose); !ok {
			return "", false
		}
	}
	rest = skipSpaces(rest)
	if len(rest) == 0 || rest[0] != '(' {
		return "", false
	}
	return name, true
}

// parseGoFuncDeclAfterFunc matches symbolExtractors[2] after func\s+:
// (?:\([^)]*\)\s*)?([A-Za-z_]\w*)(?:\[[^\]]*\])?\s*\(
func parseGoFuncDeclAfterFunc(p string) (string, bool) {
	if len(p) > 0 && p[0] == '(' {
		var ok bool
		if p, ok = skipBracketed(p, '(', ')'); !ok {
			return "", false
		}
		p = skipSpaces(p)
	}
	return parseWordCallDecl(p, '[', ']')
}

// parseDefDeclAfterDef matches symbolExtractors[3] after def\s+: ([A-Za-z_]\w*)\s*\(
func parseDefDeclAfterDef(p string) (string, bool) { return parseWordCallDecl(p, 0, 0) }

// parseClassDeclAfterDefault matches (?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)
func parseClassDeclAfterDefault(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "abstract"); ok {
		s = p
	}
	p, ok := consumeKeywordSpace(s, "class")
	if !ok {
		return "", false
	}
	name, _, ok := parseJSIdent(p)
	return name, ok
}

// parseGoTypeDeclAfterType matches symbolExtractors[5] after type\s+:
// ([A-Za-z_]\w*)(?:\[[^\]]*\])?\s+(?:struct|interface)\b
func parseGoTypeDeclAfterType(p string) (string, bool) {
	name, rest, ok := parseWordIdent(p)
	if !ok {
		return "", false
	}
	if rest, ok = skipBracketed(rest, '[', ']'); !ok {
		return "", false
	}
	rest, ok = skipRequiredSpaces(rest)
	if !ok {
		return "", false
	}
	if hasWordPrefix(rest, "struct") || hasWordPrefix(rest, "interface") {
		return name, true
	}
	return "", false
}

// parseRustFnDeclAfterFn matches symbolExtractors[7] after fn\s+: ([A-Za-z_]\w*)(?:<[^>]*>)?\s*\(
func parseRustFnDeclAfterFn(p string) (string, bool) { return parseWordCallDecl(p, '<', '>') }

// parseRustFnDeclAfterAsync matches (?:unsafe\s+)?fn\s+([A-Za-z_]\w*)(?:<[^>]*>)?\s*\(
func parseRustFnDeclAfterAsync(s string) (string, bool) {
	if p, ok := consumeKeywordSpace(s, "unsafe"); ok {
		s = p
	}
	p, ok := consumeKeywordSpace(s, "fn")
	if !ok {
		return "", false
	}
	return parseRustFnDeclAfterFn(p)
}

// parseRustFnDeclAfterPub matches symbolExtractors[7] after "pub".
func parseRustFnDeclAfterPub(rest string) (string, bool) {
	var ok bool
	if rest, ok = skipBracketed(rest, '(', ')'); !ok {
		return "", false
	}
	s, ok := skipRequiredSpaces(rest)
	if !ok {
		return "", false
	}
	if p, ok := consumeKeywordSpace(s, "async"); ok {
		s = p
	}
	return parseRustFnDeclAfterAsync(s)
}

// parseMethodPrefix consumes leading method modifiers starting from an already-parsed
// leading (tok, rest) pair and returns the method name and the slice starting
// immediately after the opening `(` of its parameter list.
// Matches: (?:(?:public|...|set)\s+)*([A-Za-z_$][\w$]*)(?:<[^>]*>)?\s*\(
func parseMethodPrefix(tok, rest string) (name, afterLParen string, ok bool) {
	for isMethodModifier(tok) {
		afterWS, hasSpace := skipRequiredSpaces(rest)
		if !hasSpace || len(afterWS) == 0 || !isIdentStart(afterWS[0]) {
			break
		}
		tok, rest, _ = parseJSIdent(afterWS)
	}
	if len(rest) > 0 && rest[0] == '<' {
		if rest, ok = skipBracketed(rest, '<', '>'); !ok {
			return "", "", false
		}
	}
	rest = skipSpaces(rest)
	if len(rest) == 0 || rest[0] != '(' {
		return "", "", false
	}
	return tok, rest[1:], true
}

// matchMethodDeclAfterLParen checks the slice after `(` for a closing `)` and
// a single-line method body `{` (optionally preceded by `: ReturnType`), matching
// the suffix of symbolExtractors[9]: [^)]*\)\s*(?::\s*[^={;]+)?\{.
func matchMethodDeclAfterLParen(afterLP string) (hasRParen, isMethod bool) {
	rp := strings.IndexByte(afterLP, ')')
	if rp < 0 {
		return false, false
	}
	rest := skipSpaces(afterLP[rp+1:])
	if len(rest) == 0 {
		return true, false
	}
	if rest[0] == '{' {
		return true, true
	}
	if rest[0] != ':' {
		return true, false
	}
	// Match (?::\s*[^={;]+)\{ — since \s is disjoint from {=, {, ;}, at least one
	// byte before '{' must be non-={;}, and no '=' or ';' may appear before '{'.
	rest = rest[1:]
	if len(rest) == 0 || rest[0] == '=' || rest[0] == '{' || rest[0] == ';' {
		return true, false
	}
	for i := 1; i < len(rest); i++ {
		switch rest[i] {
		case '{':
			return true, true
		case '=', ';':
			return true, false
		}
	}
	return true, false
}

// parseObjectMethodDecl matches symbolExtractors[10]:
// ^\s*([A-Za-z_$][\w$]*)\s*:\s*(?:async\s*)?(?:function\b|\([^)]*\)\s*(?::\s*[^=]+)?=>)
func parseObjectMethodDecl(rest string) bool {
	rest = skipSpaces(rest)
	if len(rest) == 0 || rest[0] != ':' {
		return false
	}
	rest = skipSpaces(rest[1:])
	if strings.HasPrefix(rest, "async") {
		rest = skipSpaces(rest[len("async"):])
	}
	if hasWordPrefix(rest, "function") {
		return true
	}
	if len(rest) == 0 || rest[0] != '(' {
		return false
	}
	rp := strings.IndexByte(rest[1:], ')')
	if rp < 0 {
		return false
	}
	rest = skipSpaces(rest[rp+2:])
	if strings.HasPrefix(rest, "=>") {
		return true
	}
	if len(rest) == 0 || rest[0] != ':' {
		return false
	}
	// Match (?::\s*[^=]+)=> — at least one non-'=' byte between ':' and '=>'.
	rest = rest[1:]
	eq := strings.IndexByte(rest, '=')
	return eq > 0 && eq+1 < len(rest) && rest[eq+1] == '>'
}

// acceptSymbolName returns (name, kind, handled=true, ok) where handled=true means an extractor
// matched (even if rejected by ignoredControlKeywords), so callers must stop without trying later rules.
func acceptSymbolName(name, kind string) (string, string, bool, bool) {
	if !isIgnoredControlKeyword(name) {
		return name, kind, true, true
	}
	return "", "", true, false
}

func matchDefaultSymbolLine(rest string) (name, kind string, handled, ok bool) {
	p, hasSpace := skipRequiredSpaces(rest)
	if !hasSpace {
		return "", "", false, false
	}
	if n, matched := parseFunctionDeclAfterDefault(p); matched {
		return acceptSymbolName(n, "function")
	}
	if n, matched := parseClassDeclAfterDefault(p); matched {
		return acceptSymbolName(n, "class")
	}
	return "", "", false, false
}

func matchClassOrInterfaceKeyword(tok, rest string) (name, kind string, handled, ok bool) {
	p, hasSpace := skipRequiredSpaces(rest)
	if !hasSpace {
		return "", "", false, false
	}
	kind = tok
	if tok == "abstract" {
		var hasClass bool
		p, hasClass = consumeKeywordSpace(p, "class")
		if !hasClass {
			return "", "", false, false
		}
		kind = "class"
	}
	if n, _, matched := parseJSIdent(p); matched {
		return acceptSymbolName(n, kind)
	}
	return "", "", false, false
}

func matchExportVarLine(rest string) (name, kind string, handled, ok bool) {
	if p, ok := skipRequiredSpaces(rest); ok {
		if n, rhs, matched := parseVarDeclAssign(p); matched {
			if matchVarFnRHS(rhs) {
				return acceptSymbolName(n, "function")
			}
			return acceptSymbolName(n, "const")
		}
	}
	return "", "", false, false
}

func matchExportSymbolLine(rest string) (name, kind string, handled, ok bool) {
	after, hasSpace := skipRequiredSpaces(rest)
	if !hasSpace {
		return "", "", false, false
	}
	tok2, rest2, ok2 := parseJSIdent(after)
	if !ok2 {
		return "", "", false, false
	}
	switch tok2 {
	case "default":
		return matchDefaultSymbolLine(rest2)
	case "async":
		if p, ok := skipRequiredSpaces(rest2); ok {
			if n, matched := parseFunctionDeclFromFunction(p); matched {
				return acceptSymbolName(n, "function")
			}
		}
	case "function":
		if n, matched := parseFunctionDeclAfterFunction(rest2); matched {
			return acceptSymbolName(n, "function")
		}
	case "const", "let", "var":
		return matchExportVarLine(rest2)
	case "abstract", "class", "interface":
		return matchClassOrInterfaceKeyword(tok2, rest2)
	default:
		if strings.HasPrefix(tok2, "function") {
			if n, matched := parseFunctionDeclFromFunction(after); matched {
				return acceptSymbolName(n, "function")
			}
		}
	}
	return "", "", false, false
}

func matchAsyncSymbolLine(rest string, isJS, isGo, isRS bool) (name, kind string, handled, ok bool) {
	after, hasSpace := skipRequiredSpaces(rest)
	if !hasSpace {
		return "", "", false, false
	}
	if !isGo && !isRS {
		if n, matched := parseFunctionDeclFromFunction(after); matched {
			return acceptSymbolName(n, "function")
		}
	}
	if !isJS && !isGo && !isRS {
		if p, ok := consumeKeywordSpace(after, "def"); ok {
			if n, matched := parseDefDeclAfterDef(p); matched {
				return acceptSymbolName(n, "def")
			}
		}
	}
	if isRS || (!isJS && !isGo) {
		if n, matched := parseRustFnDeclAfterAsync(after); matched {
			return acceptSymbolName(n, "fn")
		}
	}
	return "", "", false, false
}

func matchKeywordSymbolLine(tok, rest string, isJS, isGo, isRS bool) (name, kind string, handled, ok bool) {
	return matchKeywordSymbolLineScanned(tok, rest, ^uint8(0), isJS, isGo, isRS)
}

func matchKeywordSymbolLineScanned(tok, rest string, flags uint8, isJS, isGo, isRS bool) (name, kind string, handled, ok bool) {
	switch tok {
	case "async":
		return matchAsyncSymbolLine(rest, isJS, isGo, isRS)
	case "export":
		if !isGo && !isRS {
			return matchExportSymbolLine(rest)
		}
	case "default":
		if !isGo && !isRS {
			return matchDefaultSymbolLine(rest)
		}
	case "function":
		if !isGo && !isRS {
			if n, matched := parseFunctionDeclAfterFunction(rest); matched {
				return acceptSymbolName(n, "function")
			}
		}
		return "", "", true, false
	case "const", "let", "var":
		if !isGo && !isRS && flags&lineFlagHasEq != 0 {
			if flags&(lineFlagHasLParen|lineFlagHasGT) != 0 {
				if p, ok := skipRequiredSpaces(rest); ok {
					if n, matched := parseVarFnDeclAfterKeyword(p); matched {
						return acceptSymbolName(n, "function")
					}
				}
			} else if strings.IndexByte(rest, 'f') >= 0 {
				if p, ok := skipRequiredSpaces(rest); ok {
					if n, rhs, matched := parseVarDeclAssign(p); matched && len(rhs) > 0 && (rhs[0] == 'f' || rhs[0] == 'a') && matchVarFnRHS(rhs) {
						return acceptSymbolName(n, "function")
					}
				}
			}
		}
	case "class", "abstract", "interface":
		if !isGo && !isRS {
			return matchClassOrInterfaceKeyword(tok, rest)
		}
	case "func":
		if !isJS && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, matched := parseGoFuncDeclAfterFunc(p); matched {
					return acceptSymbolName(n, "func")
				}
			}
		}
		return "", "", true, false
	case "type":
		if !isJS && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, matched := parseGoTypeDeclAfterType(p); matched {
					return acceptSymbolName(n, "type")
				}
			}
		}
	case "pub":
		if isRS || (!isJS && !isGo) {
			if n, matched := parseRustFnDeclAfterPub(rest); matched {
				return acceptSymbolName(n, "fn")
			}
		}
	case "unsafe":
		if isRS || (!isJS && !isGo) {
			if p, ok := skipRequiredSpaces(rest); ok {
				if q, ok := consumeKeywordSpace(p, "fn"); ok {
					if n, matched := parseRustFnDeclAfterFn(q); matched {
						return acceptSymbolName(n, "fn")
					}
				}
			}
		}
	case "fn":
		if isRS || (!isJS && !isGo) {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, matched := parseRustFnDeclAfterFn(p); matched {
					return acceptSymbolName(n, "fn")
				}
			}
		}
	case "def":
		if !isJS && !isGo && !isRS {
			if p, ok := skipRequiredSpaces(rest); ok {
				if n, matched := parseDefDeclAfterDef(p); matched {
					return acceptSymbolName(n, "def")
				}
			}
		}
	}
	return "", "", false, false
}

func matchMethodFallbackLine(tok, rest string) (name, kind string, isMultiline, ok bool) {
	nextByte := firstNonWSByte(rest)
	var prefixName string
	var prefixOK, hasRParen bool
	if isMethodModifier(tok) || nextByte == '(' || nextByte == '<' {
		var afterLP string
		if prefixName, afterLP, prefixOK = parseMethodPrefix(tok, rest); prefixOK {
			var isMethod bool
			if hasRParen, isMethod = matchMethodDeclAfterLParen(afterLP); isMethod {
				n, kd, _, ok := acceptSymbolName(prefixName, "method")
				return n, kd, false, ok
			}
		}
	}
	if nextByte == ':' && parseObjectMethodDecl(rest) {
		n, kd, _, ok := acceptSymbolName(tok, "method")
		return n, kd, false, ok
	}
	if prefixOK && !hasRParen && !isIgnoredControlKeyword(prefixName) {
		return prefixName, "method", true, true
	}
	return "", "", false, false
}

func matchMethodFallbackLineScanned(tok, rest string, flags uint8) (name, kind string, isMultiline, ok bool) {
	canMethod := flags&lineFlagCanMethod != 0
	hasColon := flags&lineFlagHasColon != 0
	if !canMethod && !hasColon {
		return "", "", false, false
	}
	nextByte := firstNonWSByte(rest)
	var prefixName string
	var prefixOK, hasRParen bool
	if canMethod && (isMethodModifier(tok) || nextByte == '(' || nextByte == '<') {
		var afterLP string
		if prefixName, afterLP, prefixOK = parseMethodPrefix(tok, rest); prefixOK {
			var isMethod bool
			if hasRParen, isMethod = matchMethodDeclAfterLParen(afterLP); isMethod {
				n, kd, _, ok := acceptSymbolName(prefixName, "method")
				return n, kd, false, ok
			}
		}
	}
	if hasColon && nextByte == ':' && parseObjectMethodDecl(rest) {
		n, kd, _, ok := acceptSymbolName(tok, "method")
		return n, kd, false, ok
	}
	if prefixOK && !hasRParen && !isIgnoredControlKeyword(prefixName) {
		return prefixName, "method", true, true
	}
	return "", "", false, false
}

// matchSymbolLineScanned parses a pre-trimmed line whose first byte is already
// known to satisfy isIdentStart, gating keyword and method fallbacks with
// lexical signals captured during scanning.
func matchSymbolLineScanned(trimmed string, flags uint8, isJS, isGo, isRS bool) (name, kind string, isMultiline, ok bool) {
	i := 1
	for i < len(trimmed) && asciiCharFlags[trimmed[i]]&asciiFlagIdentPart != 0 {
		i++
	}
	tok, rest := trimmed[:i], trimmed[i:]
	if isIgnoredControlKeyword(tok) && tok != "func" && tok != "function" {
		return "", "", false, false
	}
	if flags&lineFlagStartsKeyword != 0 {
		if n, kd, handled, matched := matchKeywordSymbolLineScanned(tok, rest, flags, isJS, isGo, isRS); handled {
			return n, kd, false, matched
		}
	}
	if flags&(lineFlagCanMethod|lineFlagHasColon) == 0 {
		return "", "", false, false
	}
	return matchMethodFallbackLineScanned(tok, rest, flags)
}

// matchSymbolLine parses line with zero-allocation byte parsers, preserving the
// exact match priority, extension guards, and ignoredControlKeywords semantics
// of symbolExtractors and multilineMethodStart.
func matchSymbolLine(line string, isJS, isGo, isRS bool) (name, kind string, isMultiline, ok bool) {
	tok, rest, ok := parseJSIdent(skipSpaces(line))
	if !ok {
		return "", "", false, false
	}
	if isIgnoredControlKeyword(tok) && tok != "func" && tok != "function" {
		return "", "", false, false
	}
	if n, kd, handled, matched := matchKeywordSymbolLine(tok, rest, isJS, isGo, isRS); handled {
		return n, kd, false, matched
	}
	return matchMethodFallbackLine(tok, rest)
}
