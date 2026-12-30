package main

import (
	"errors"
	"math/big"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/token"
)

// vmHardeningFlags is a bitmask of optional per-VM hardening groups required
// by a compiled script. Mandatory baseline hardening (String.prototype and
// Array.prototype allocation limits) is always installed when the VM is created.
type vmHardeningFlags uint8

const (
	hardeningJSON        vmHardeningFlags = 1 << iota // JSON.stringify allocation cap
	hardeningTypedArray                               // ArrayBuffer, TypedArray ctors, %TypedArray%.from/join/iterators
	hardeningRegExp                                   // RegExp ReDoS timeout & prototype-tampering guard
	hardeningReflect                                  // Eagerly capture Reflect.has and RangeError before script runs
	hardeningCollections                              // Set, Map, WeakSet, WeakMap, Promise combinators, Object.fromEntries
	hardeningBigInt                                   // BigInt builtin caps, AST op guards, eval/Function rewriting

	hardeningAll = hardeningJSON | hardeningTypedArray | hardeningRegExp | hardeningReflect | hardeningCollections | hardeningBigInt
)

// ensureHardening idempotently installs the requested optional hardening groups
// on vm before bytecode execution. Installed groups are tracked on budget so
// warm persistent sessions pay the setup cost at most once per group per VM.
func ensureHardening(vm *goja.Runtime, budget *vmRegExpBudget, flags vmHardeningFlags) {
	if vm == nil || budget == nil {
		return
	}
	maxBytes := budget.allocLimit()
	if !budget.baselineDone {
		installBaselineAllocLimits(vm, maxBytes, budget)
		budget.baselineDone = true
	}
	if flags == 0 {
		return
	}
	if flags&hardeningReflect != 0 {
		_ = budget.ensureRangeErrorCtor(vm)
		_ = budget.ensureReflectHas(vm)
		if !budget.reflectDone {
			installReflectAllocLimits(vm, maxBytes, budget)
			budget.reflectDone = true
		}
	}
	if flags&hardeningJSON != 0 && !budget.jsonDone {
		installJSONAllocLimits(vm, maxBytes, budget)
		budget.jsonDone = true
	}
	if flags&hardeningTypedArray != 0 && !budget.typedArrayDone {
		installTypedArrayAllocLimits(vm, maxBytes, budget)
		budget.typedArrayDone = true
	}
	if flags&hardeningRegExp != 0 && !budget.regExpDone {
		if !installRegExpGuard(vm, budget) {
			panic(vm.NewGoError(errors.New("failed to install RegExp security guard")))
		}
		budget.regExpDone = true
	}
	if flags&hardeningCollections != 0 && !budget.collectionsDone {
		installCollectionAllocLimits(vm, maxBytes, budget)
		budget.collectionsDone = true
	}
	if flags&hardeningBigInt != 0 && !budget.bigIntDone {
		installBigIntAllocLimits(vm, maxBytes, budget)
		budget.bigIntDone = true
	}
}

// classifyHardeningName maps an identifier or property name to the hardening
// capabilities it requires. Dynamic/reflective global-access patterns fail
// closed by returning hardeningAll.
func classifyHardeningName(name string) vmHardeningFlags {
	switch name {
	// Fail-closed dynamic evaluation, reflection, proxy, and property-introspection patterns.
	case "eval", "Function", "AsyncFunction", "GeneratorFunction", "AsyncGeneratorFunction",
		"Reflect", "Proxy", "Object", "globalThis",
		"defineProperty", "defineProperties", "freeze", "seal", "preventExtensions",
		"setPrototypeOf", "__defineGetter__", "__defineSetter__",
		"getOwnPropertyDescriptor", "getOwnPropertyDescriptors",
		"getOwnPropertyNames", "getOwnPropertySymbols",
		"values", "entries",
		"getPrototypeOf", "constructor", "__proto__":
		return hardeningAll
	// Error constructor capture if script references RangeError directly.
	case "RangeError":
		return hardeningReflect
	// JSON.stringify allocation cap.
	case "JSON":
		return hardeningJSON
	// RegExp ReDoS guard (including String.prototype.match/matchAll/search which
	// can implicitly construct a RegExp from a string pattern).
	case "RegExp", "match", "matchAll", "search":
		return hardeningRegExp
	// Native iterable consumers.
	case "Set", "Map", "WeakSet", "WeakMap", "Promise", "fromEntries":
		return hardeningCollections
	// BigInt constructors/methods and DataView BigInt accessors.
	case "BigInt", "getBigInt64", "getBigUint64":
		return hardeningBigInt
	// ArrayBuffer and all 11 standard TypedArray constructors.
	case "ArrayBuffer", "SharedArrayBuffer", "TypedArray",
		"Int8Array", "Uint8Array", "Uint8ClampedArray",
		"Int16Array", "Uint16Array",
		"Int32Array", "Uint32Array",
		"Float32Array", "Float64Array":
		return hardeningTypedArray
	case "DataView", "BigInt64Array", "BigUint64Array":
		return hardeningTypedArray | hardeningBigInt
	default:
		return 0
	}
}

// isExplicitBigIntName reports whether name is an explicit BigInt-producing
// API that should taint persistent sessions for subsequent turns.
func isExplicitBigIntName(name string) bool {
	switch name {
	case "BigInt64Array", "BigUint64Array", "DataView", "getBigInt64", "getBigUint64":
		return true
	default:
		return false
	}
}

// isProvablyNumericExpr reports whether expr is guaranteed by ECMAScript
// semantics to evaluate to a numeric primitive (Number or BigInt, or throw),
// never a non-numeric string property name or symbol.
func isProvablyNumericExpr(expr ast.Expression) bool {
	return isProvablyNumericExprInScope(expr, nil, 0)
}

func isProvablyNumericExprInScope(expr ast.Expression, scope *lexicalScope, maxID int) bool {
	switch e := expr.(type) {
	case *ast.NumberLiteral:
		_, isBI := e.Value.(*big.Int)
		return !isBI
	case *ast.Identifier:
		if scope == nil {
			return false
		}
		b := scope.lookup(e.Name.String())
		return b != nil && b.numeric && b.id <= maxID
	case *ast.UnaryExpression:
		switch e.Operator {
		case token.PLUS, token.MINUS, token.BITWISE_NOT, token.INCREMENT, token.DECREMENT:
			return true
		}
	case *ast.BinaryExpression:
		switch e.Operator {
		case token.MINUS, token.MULTIPLY, token.SLASH, token.REMAINDER, token.EXPONENT,
			token.OR, token.AND, token.EXCLUSIVE_OR,
			token.SHIFT_LEFT, token.SHIFT_RIGHT, token.UNSIGNED_SHIFT_RIGHT:
			return true
		case token.PLUS:
			return isProvablyNumericExprInScope(e.Left, scope, maxID) &&
				isProvablyNumericExprInScope(e.Right, scope, maxID)
		}
	case *ast.ConditionalExpression:
		return isProvablyNumericExprInScope(e.Consequent, scope, maxID) &&
			isProvablyNumericExprInScope(e.Alternate, scope, maxID)
	}
	return false
}

// isAlwaysNumericCompoundAssign reports whether op is a compound assignment
// operator that, when applied to a primitive Number LHS, always produces a
// primitive Number (or throws TypeError if RHS is a BigInt).
func isAlwaysNumericCompoundAssign(op token.Token) bool {
	switch op {
	case token.MINUS, token.SUBTRACT_ASSIGN,
		token.MULTIPLY, token.MULTIPLY_ASSIGN,
		token.SLASH, token.QUOTIENT_ASSIGN,
		token.REMAINDER, token.REMAINDER_ASSIGN,
		token.EXPONENT, token.EXPONENT_ASSIGN,
		token.OR, token.OR_ASSIGN,
		token.AND, token.AND_ASSIGN,
		token.EXCLUSIVE_OR, token.EXCLUSIVE_OR_ASSIGN,
		token.SHIFT_LEFT, token.SHIFT_LEFT_ASSIGN,
		token.SHIFT_RIGHT, token.SHIFT_RIGHT_ASSIGN,
		token.UNSIGNED_SHIFT_RIGHT, token.UNSIGNED_SHIFT_RIGHT_ASSIGN:
		return true
	}
	return false
}

type bindingWrite struct {
	expr  ast.Expression
	scope *lexicalScope
}

type numericBinding struct {
	id       int
	isVar    bool
	poisoned bool
	numeric  bool
	init     bindingWrite
	updates  []bindingWrite
}

type lexicalScope struct {
	parent   *lexicalScope
	isVarEnv bool
	bindings map[string]*numericBinding
}

func (sc *lexicalScope) lookup(name string) *numericBinding {
	for cur := sc; cur != nil; cur = cur.parent {
		if cur.bindings != nil {
			if b, ok := cur.bindings[name]; ok {
				return b
			}
		}
	}
	return nil
}

func (sc *lexicalScope) varScope() *lexicalScope {
	for cur := sc; cur != nil; cur = cur.parent {
		if cur.isVarEnv {
			return cur
		}
	}
	return sc
}

func (sc *lexicalScope) set(name string, b *numericBinding) {
	if sc.bindings == nil {
		sc.bindings = make(map[string]*numericBinding, 4)
	}
	sc.bindings[name] = b
}

type pendingBracket struct {
	expr  ast.Expression
	scope *lexicalScope
	maxID int
}

// scanASTHardening walks a parsed Goja AST once and returns the bitmask of
// optional hardening groups required before executing the program. Unknown
// AST nodes and dynamic property accesses fail closed to hardeningAll.
func scanASTHardening(prog *ast.Program) vmHardeningFlags {
	flags, _ := scanASTHardeningDetail(prog)
	return flags
}

// scanASTHardeningDetail walks a parsed Goja AST once and returns both the
// required optional hardening flags and whether the AST contains explicit
// BigInt syntax that should taint a persistent session.
func scanASTHardeningDetail(prog *ast.Program) (vmHardeningFlags, bool) {
	if prog == nil {
		return hardeningAll, true
	}
	s := astHardeningScanner{
		rootScope: lexicalScope{isVarEnv: true},
	}
	s.scope = &s.rootScope
	for _, stmt := range prog.Body {
		s.scanStmt(stmt)
		if s.done() {
			return s.flags, s.explicitBigInt
		}
	}
	if s.flags != hardeningAll && len(s.pendingBrackets) > 0 {
		s.resolveNumericBindings()
		for _, pb := range s.pendingBrackets {
			if !isProvablyNumericExprInScope(pb.expr, pb.scope, pb.maxID) {
				s.flags = hardeningAll
				break
			}
		}
	}
	return s.flags, s.explicitBigInt
}

type astHardeningScanner struct {
	flags           vmHardeningFlags
	explicitBigInt  bool
	rootScope       lexicalScope
	scope           *lexicalScope
	inFuncDepth     int
	hasTopLevelThis bool
	nextBindingID   int
	allBindings     []*numericBinding
	pendingBrackets []pendingBracket
}

func (s *astHardeningScanner) pushScope(isVarEnv bool) *lexicalScope {
	prev := s.scope
	s.scope = &lexicalScope{
		parent:   prev,
		isVarEnv: isVarEnv,
	}
	return prev
}

func (s *astHardeningScanner) popScope(prev *lexicalScope) {
	s.scope = prev
}

func (s *astHardeningScanner) newBinding(isVar bool) *numericBinding {
	s.nextBindingID++
	b := &numericBinding{
		id:    s.nextBindingID,
		isVar: isVar,
	}
	s.allBindings = append(s.allBindings, b)
	return b
}

func (s *astHardeningScanner) declarePoisonedIn(sc *lexicalScope, name string, isVar bool) {
	if sc == nil || name == "" {
		return
	}
	if sc.bindings != nil {
		if existing, ok := sc.bindings[name]; ok {
			existing.poisoned = true
			return
		}
	}
	b := s.newBinding(isVar)
	b.poisoned = true
	sc.set(name, b)
}

func (s *astHardeningScanner) poisonPatternTargets(target ast.Expression, declareLocal bool, isVar bool) {
	if target == nil {
		return
	}
	switch t := target.(type) {
	case *ast.Identifier:
		name := t.Name.String()
		if declareLocal {
			sc := s.scope
			if isVar {
				sc = sc.varScope()
			}
			s.declarePoisonedIn(sc, name, isVar)
		} else if b := s.scope.lookup(name); b != nil {
			b.poisoned = true
		}
	case *ast.ArrayPattern:
		for _, elem := range t.Elements {
			s.poisonPatternTargets(elem, declareLocal, isVar)
		}
		s.poisonPatternTargets(t.Rest, declareLocal, isVar)
	case *ast.ObjectPattern:
		for _, prop := range t.Properties {
			switch p := prop.(type) {
			case *ast.PropertyKeyed:
				s.poisonPatternTargets(p.Value, declareLocal, isVar)
			case *ast.PropertyShort:
				s.poisonPatternTargets(&p.Name, declareLocal, isVar)
			case *ast.SpreadElement:
				s.poisonPatternTargets(p.Expression, declareLocal, isVar)
			}
		}
		s.poisonPatternTargets(t.Rest, declareLocal, isVar)
	case *ast.AssignExpression:
		s.poisonPatternTargets(t.Left, declareLocal, isVar)
	case *ast.Binding:
		s.poisonPatternTargets(t.Target, declareLocal, isVar)
	case *ast.SpreadElement:
		s.poisonPatternTargets(t.Expression, declareLocal, isVar)
	}
}

func (s *astHardeningScanner) declareBindings(bindings []*ast.Binding, isVar bool, inForHeader bool) {
	var targetScope *lexicalScope
	sameScopeVar := false
	if isVar {
		targetScope = s.scope.varScope()
		sameScopeVar = s.scope.isVarEnv || (inForHeader && s.scope.parent != nil && s.scope.parent.isVarEnv)
	} else {
		targetScope = s.scope
	}

	for _, b := range bindings {
		if s.done() {
			return
		}
		if b == nil {
			continue
		}
		if id, ok := b.Target.(*ast.Identifier); ok {
			name := id.Name.String()
			if b.Initializer == nil {
				s.declarePoisonedIn(targetScope, name, isVar)
			} else if isVar {
				var existing *numericBinding
				if targetScope.bindings != nil {
					existing = targetScope.bindings[name]
				}
				if existing != nil {
					if !existing.poisoned {
						existing.updates = append(existing.updates, bindingWrite{
							expr:  b.Initializer,
							scope: s.scope,
						})
					}
				} else if sameScopeVar {
					nb := s.newBinding(true)
					nb.init = bindingWrite{expr: b.Initializer, scope: s.scope}
					targetScope.set(name, nb)
				} else {
					s.declarePoisonedIn(targetScope, name, true)
				}
			} else {
				nb := s.newBinding(false)
				nb.init = bindingWrite{expr: b.Initializer, scope: s.scope}
				targetScope.set(name, nb)
			}
		} else {
			s.poisonPatternTargets(b.Target, true, isVar)
		}
		s.scanExpr(b.Target)
		s.scanExpr(b.Initializer)
	}
}

func (s *astHardeningScanner) resolveNumericBindings() {
	if s.hasTopLevelThis {
		for _, b := range s.rootScope.bindings {
			if b.isVar {
				b.poisoned = true
			}
		}
	}
	for _, b := range s.allBindings {
		if !b.poisoned && b.init.expr != nil {
			b.numeric = true
		}
	}
	for {
		changed := false
		for _, b := range s.allBindings {
			if !b.numeric {
				continue
			}
			// Initializer may only reference bindings declared strictly before b
			// to prevent cyclic/hoisted-undefined self-justification.
			if !isProvablyNumericExprInScope(b.init.expr, b.init.scope, b.id-1) {
				b.numeric = false
				changed = true
				continue
			}
			for _, u := range b.updates {
				if !isProvablyNumericExprInScope(u.expr, u.scope, s.nextBindingID) {
					b.numeric = false
					changed = true
					break
				}
			}
		}
		if !changed {
			break
		}
	}
}

func (s *astHardeningScanner) done() bool {
	return s.flags == hardeningAll && s.explicitBigInt
}

func (s *astHardeningScanner) add(f vmHardeningFlags) {
	s.flags |= f
}

func (s *astHardeningScanner) scanName(name string) {
	if f := classifyHardeningName(name); f != 0 {
		s.flags |= f
	}
	if isExplicitBigIntName(name) {
		s.explicitBigInt = true
	}
}

func (s *astHardeningScanner) scanStmts(stmts []ast.Statement) {
	for _, stmt := range stmts {
		if s.done() {
			return
		}
		s.scanStmt(stmt)
	}
}

func (s *astHardeningScanner) scanExprs(exprs []ast.Expression) {
	for _, expr := range exprs {
		if s.done() {
			return
		}
		s.scanExpr(expr)
	}
}

func (s *astHardeningScanner) scanParams(pl *ast.ParameterList) {
	if pl == nil || s.done() {
		return
	}
	for _, b := range pl.List {
		if s.done() {
			return
		}
		if b == nil {
			continue
		}
		s.poisonPatternTargets(b.Target, true, false)
		s.scanExpr(b.Target)
		s.scanExpr(b.Initializer)
	}
	if pl.Rest != nil {
		s.poisonPatternTargets(pl.Rest, true, false)
		s.scanExpr(pl.Rest)
	}
}

func (s *astHardeningScanner) scanFunc(fn *ast.FunctionLiteral) {
	if fn == nil || s.done() {
		return
	}
	prev := s.pushScope(true)
	s.inFuncDepth++
	defer func() {
		s.inFuncDepth--
		s.popScope(prev)
	}()
	if fn.Name != nil {
		s.declarePoisonedIn(s.scope, fn.Name.Name.String(), false)
		s.scanName(fn.Name.Name.String())
	}
	s.scanParams(fn.ParameterList)
	if fn.Body != nil {
		s.scanStmts(fn.Body.List)
	}
}

func (s *astHardeningScanner) scanClass(cl *ast.ClassLiteral) {
	if cl == nil || s.done() {
		return
	}
	prev := s.pushScope(false)
	defer s.popScope(prev)
	if cl.Name != nil {
		s.declarePoisonedIn(s.scope, cl.Name.Name.String(), false)
		s.scanName(cl.Name.Name.String())
	}
	s.scanExpr(cl.SuperClass)
	for _, elem := range cl.Body {
		if s.done() {
			return
		}
		if elem == nil {
			continue
		}
		switch e := elem.(type) {
		case *ast.FieldDefinition:
			s.scanExpr(e.Key)
			s.scanExpr(e.Initializer)
		case *ast.MethodDefinition:
			s.scanExpr(e.Key)
			s.scanFunc(e.Body)
		case *ast.ClassStaticBlock:
			if e.Block != nil {
				sbPrev := s.pushScope(true)
				s.inFuncDepth++
				s.scanStmts(e.Block.List)
				s.inFuncDepth--
				s.popScope(sbPrev)
			}
		default:
			s.flags = hardeningAll
			return
		}
	}
}

func (s *astHardeningScanner) scanForInit(init ast.ForLoopInitializer) {
	if init == nil || s.done() {
		return
	}
	switch n := init.(type) {
	case *ast.ForLoopInitializerExpression:
		s.scanExpr(n.Expression)
	case *ast.ForLoopInitializerLexicalDecl:
		s.declareBindings(n.LexicalDeclaration.List, false, true)
	case *ast.ForLoopInitializerVarDeclList:
		s.declareBindings(n.List, true, true)
	default:
		s.flags = hardeningAll
	}
}

func (s *astHardeningScanner) scanForInto(into ast.ForInto) {
	if into == nil || s.done() {
		return
	}
	switch n := into.(type) {
	case *ast.ForDeclaration:
		s.poisonPatternTargets(n.Target, true, false)
		s.scanExpr(n.Target)
	case *ast.ForIntoExpression:
		s.poisonPatternTargets(n.Expression, false, false)
		s.scanExpr(n.Expression)
	case *ast.ForIntoVar:
		if n.Binding != nil {
			s.poisonPatternTargets(n.Binding.Target, true, true)
			s.scanExpr(n.Binding.Target)
			s.scanExpr(n.Binding.Initializer)
		}
	default:
		s.flags = hardeningAll
	}
}

func (s *astHardeningScanner) scanProperty(prop ast.Property, inPattern bool) {
	if prop == nil || s.done() {
		return
	}
	switch p := prop.(type) {
	case *ast.PropertyKeyed:
		if inPattern {
			if p.Computed {
				// Computed destructuring key (e.g. const { [k]: x } = globalThis) fails closed.
				s.flags = hardeningAll
				s.scanExpr(p.Key)
				s.scanExpr(p.Value)
				return
			}
			switch k := p.Key.(type) {
			case *ast.Identifier:
				s.scanName(k.Name.String())
			case *ast.StringLiteral:
				s.scanName(k.Value.String())
			default:
				s.scanExpr(p.Key)
			}
		} else {
			s.scanExpr(p.Key)
		}
		s.scanExpr(p.Value)
	case *ast.PropertyShort:
		s.scanName(p.Name.Name.String())
		s.scanExpr(p.Initializer)
	case *ast.SpreadElement:
		s.scanExpr(p.Expression)
	default:
		s.flags = hardeningAll
	}
}

func (s *astHardeningScanner) scanStmt(stmt ast.Statement) {
	if stmt == nil || s.done() {
		return
	}
	switch n := stmt.(type) {
	case *ast.BlockStatement:
		prev := s.pushScope(false)
		s.scanStmts(n.List)
		s.popScope(prev)
	case *ast.ExpressionStatement:
		s.scanExpr(n.Expression)
	case *ast.VariableStatement:
		s.declareBindings(n.List, true, false)
	case *ast.LexicalDeclaration:
		s.declareBindings(n.List, false, false)
	case *ast.FunctionDeclaration:
		if n.Function != nil && n.Function.Name != nil {
			s.declarePoisonedIn(s.scope, n.Function.Name.Name.String(), false)
		}
		s.scanFunc(n.Function)
	case *ast.ClassDeclaration:
		if n.Class != nil && n.Class.Name != nil {
			s.declarePoisonedIn(s.scope, n.Class.Name.Name.String(), false)
		}
		s.scanClass(n.Class)
	case *ast.ReturnStatement:
		s.scanExpr(n.Argument)
	case *ast.ThrowStatement:
		s.scanExpr(n.Argument)
	case *ast.IfStatement:
		s.scanExpr(n.Test)
		s.scanStmt(n.Consequent)
		s.scanStmt(n.Alternate)
	case *ast.ForStatement:
		prev := s.pushScope(false)
		s.scanForInit(n.Initializer)
		s.scanExpr(n.Test)
		s.scanExpr(n.Update)
		s.scanStmt(n.Body)
		s.popScope(prev)
	case *ast.ForInStatement:
		prev := s.pushScope(false)
		s.scanForInto(n.Into)
		s.scanExpr(n.Source)
		s.scanStmt(n.Body)
		s.popScope(prev)
	case *ast.ForOfStatement:
		prev := s.pushScope(false)
		s.scanForInto(n.Into)
		s.scanExpr(n.Source)
		s.scanStmt(n.Body)
		s.popScope(prev)
	case *ast.WhileStatement:
		s.scanExpr(n.Test)
		s.scanStmt(n.Body)
	case *ast.DoWhileStatement:
		s.scanStmt(n.Body)
		s.scanExpr(n.Test)
	case *ast.SwitchStatement:
		s.scanExpr(n.Discriminant)
		prev := s.pushScope(false)
		for _, c := range n.Body {
			if s.done() {
				s.popScope(prev)
				return
			}
			if c == nil {
				continue
			}
			s.scanExpr(c.Test)
			s.scanStmts(c.Consequent)
		}
		s.popScope(prev)
	case *ast.CaseStatement:
		s.scanExpr(n.Test)
		s.scanStmts(n.Consequent)
	case *ast.TryStatement:
		if n.Body != nil {
			prev := s.pushScope(false)
			s.scanStmts(n.Body.List)
			s.popScope(prev)
		}
		if n.Catch != nil {
			prev := s.pushScope(false)
			s.poisonPatternTargets(n.Catch.Parameter, true, false)
			s.scanExpr(n.Catch.Parameter)
			if n.Catch.Body != nil {
				s.scanStmts(n.Catch.Body.List)
			}
			s.popScope(prev)
		}
		if n.Finally != nil {
			prev := s.pushScope(false)
			s.scanStmts(n.Finally.List)
			s.popScope(prev)
		}
	case *ast.CatchStatement:
		prev := s.pushScope(false)
		s.poisonPatternTargets(n.Parameter, true, false)
		s.scanExpr(n.Parameter)
		if n.Body != nil {
			s.scanStmts(n.Body.List)
		}
		s.popScope(prev)
	case *ast.LabelledStatement:
		s.scanStmt(n.Statement)
	case *ast.WithStatement:
		s.flags = hardeningAll
		s.scanExpr(n.Object)
		s.scanStmt(n.Body)
	case *ast.BranchStatement, *ast.EmptyStatement, *ast.DebuggerStatement:
		// No child expressions or dynamic access.
	case *ast.BadStatement:
		s.flags = hardeningAll
	default:
		s.flags = hardeningAll
	}
}

func (s *astHardeningScanner) scanExpr(expr ast.Expression) {
	if expr == nil || s.done() {
		return
	}
	switch n := expr.(type) {
	case *ast.Identifier:
		s.scanName(n.Name.String())
	case *ast.RegExpLiteral:
		s.add(hardeningRegExp)
	case *ast.BracketExpression:
		switch m := n.Member.(type) {
		case *ast.NumberLiteral:
			if _, isBI := m.Value.(*big.Int); isBI {
				s.add(hardeningBigInt)
				s.explicitBigInt = true
			}
			s.scanExpr(n.Left)
		case *ast.StringLiteral:
			s.scanExpr(n.Left)
			s.scanName(m.Value.String())
		default:
			if s.flags != hardeningAll {
				s.pendingBrackets = append(s.pendingBrackets, pendingBracket{
					expr:  n.Member,
					scope: s.scope,
					maxID: s.nextBindingID,
				})
			}
			s.scanExpr(n.Left)
			s.scanExpr(n.Member)
		}
	case *ast.DotExpression:
		if id, ok := n.Left.(*ast.Identifier); ok && id.Name.String() == "Object" {
			switch n.Identifier.Name.String() {
			case "keys", "hasOwn", "is":
				return
			case "fromEntries":
				s.add(hardeningCollections)
				return
			}
		}
		s.scanExpr(n.Left)
		s.scanName(n.Identifier.Name.String())
	case *ast.PrivateDotExpression:
		s.scanExpr(n.Left)
	case *ast.CallExpression:
		s.scanExpr(n.Callee)
		s.scanExprs(n.ArgumentList)
	case *ast.NewExpression:
		s.scanExpr(n.Callee)
		s.scanExprs(n.ArgumentList)
	case *ast.AssignExpression:
		if id, ok := n.Left.(*ast.Identifier); ok {
			if b := s.scope.lookup(id.Name.String()); b != nil && !b.poisoned {
				switch n.Operator {
				case token.ASSIGN, token.PLUS, token.ADD_ASSIGN:
					b.updates = append(b.updates, bindingWrite{
						expr:  n.Right,
						scope: s.scope,
					})
				default:
					if !isAlwaysNumericCompoundAssign(n.Operator) {
						b.poisoned = true
					}
				}
			}
		} else {
			s.poisonPatternTargets(n.Left, false, false)
		}
		s.scanExpr(n.Left)
		s.scanExpr(n.Right)
	case *ast.BinaryExpression:
		s.scanExpr(n.Left)
		s.scanExpr(n.Right)
	case *ast.UnaryExpression:
		s.scanExpr(n.Operand)
	case *ast.ConditionalExpression:
		s.scanExpr(n.Test)
		s.scanExpr(n.Consequent)
		s.scanExpr(n.Alternate)
	case *ast.SequenceExpression:
		s.scanExprs(n.Sequence)
	case *ast.ArrayLiteral:
		s.scanExprs(n.Value)
	case *ast.ArrayPattern:
		s.scanExprs(n.Elements)
		s.scanExpr(n.Rest)
	case *ast.ObjectLiteral:
		for _, prop := range n.Value {
			if s.done() {
				return
			}
			s.scanProperty(prop, false)
		}
	case *ast.ObjectPattern:
		for _, prop := range n.Properties {
			if s.done() {
				return
			}
			s.scanProperty(prop, true)
		}
		s.scanExpr(n.Rest)
	case *ast.PropertyKeyed:
		s.scanProperty(n, false)
	case *ast.PropertyShort:
		s.scanProperty(n, false)
	case *ast.FunctionLiteral:
		s.scanFunc(n)
	case *ast.ArrowFunctionLiteral:
		prev := s.pushScope(true)
		s.scanParams(n.ParameterList)
		if n.Body != nil {
			switch body := n.Body.(type) {
			case *ast.BlockStatement:
				s.scanStmts(body.List)
			case *ast.ExpressionBody:
				s.scanExpr(body.Expression)
			default:
				s.flags = hardeningAll
			}
		}
		s.popScope(prev)
	case *ast.ClassLiteral:
		s.scanClass(n)
	case *ast.TemplateLiteral:
		s.scanExpr(n.Tag)
		s.scanExprs(n.Expressions)
	case *ast.SpreadElement:
		s.scanExpr(n.Expression)
	case *ast.Optional:
		s.scanExpr(n.Expression)
	case *ast.OptionalChain:
		s.scanExpr(n.Expression)
	case *ast.AwaitExpression:
		s.scanExpr(n.Argument)
	case *ast.YieldExpression:
		s.scanExpr(n.Argument)
	case *ast.Binding:
		s.scanExpr(n.Target)
		s.scanExpr(n.Initializer)
	case *ast.MetaProperty:
		if n.Meta != nil {
			s.scanName(n.Meta.Name.String())
		}
		if n.Property != nil {
			s.scanName(n.Property.Name.String())
		}
	case *ast.NumberLiteral:
		if _, isBI := n.Value.(*big.Int); isBI {
			s.add(hardeningBigInt)
			s.explicitBigInt = true
		}
	case *ast.ThisExpression:
		// Top-level `this` (including inside top-level arrow functions) aliases
		// global `var` properties in non-strict mode, so poison Program-scope
		// `var` bindings whenever top-level `this` is referenced.
		if s.inFuncDepth == 0 {
			s.hasTopLevelThis = true
		}
	case *ast.BooleanLiteral, *ast.NullLiteral, *ast.StringLiteral,
		*ast.SuperExpression, *ast.PrivateIdentifier:
		// Primitive/keyword literals with no child expressions.
	case *ast.BadExpression:
		s.flags = hardeningAll
	default:
		s.flags = hardeningAll
	}
}
