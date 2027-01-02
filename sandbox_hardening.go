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
	hardeningJSON        vmHardeningFlags = 1 << iota // JSON.stringify and JSON.parse allocation caps
	hardeningTypedArray                               // ArrayBuffer, TypedArray ctors, %TypedArray%.from/join/iterators
	hardeningRegExp                                   // RegExp ReDoS timeout & prototype-tampering guard
	hardeningReflect                                  // Eagerly capture Reflect.has and RangeError before script runs
	hardeningCollections                              // Set, Map, WeakSet, WeakMap, Promise combinators, Object.fromEntries
	hardeningBigInt                                   // BigInt builtin caps, AST op guards, eval/Function rewriting
	hardeningObjectCopy                               // ES2018 object spread/rest copy caps without BigInt arithmetic rewriting

	hardeningAll = hardeningJSON | hardeningTypedArray | hardeningRegExp | hardeningReflect | hardeningCollections | hardeningBigInt | hardeningObjectCopy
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
		budget.objectCopyDone = true
	} else if flags&hardeningObjectCopy != 0 && !budget.objectCopyDone {
		installObjectCopyAllocLimits(vm, maxBytes, budget)
		budget.objectCopyDone = true
	}
}

// classifyHardeningName maps an identifier or property name to the hardening
// capabilities it requires. Dynamic/reflective global-access patterns fail
// closed by returning hardeningAll.
func classifyHardeningName(name string) vmHardeningFlags {
	switch name {
	// Fail-closed dynamic evaluation, reflection, proxy, and Object.prototype introspection patterns.
	// Static-only Object.* method names (entries, values, create, freeze, seal, etc.) are intentionally
	// omitted here because reaching them requires Object, globalThis, Reflect, Proxy, constructor, or
	// dynamic bracket access — all of which already escalate to hardeningAll.
	case "eval", "Function", "AsyncFunction", "GeneratorFunction", "AsyncGeneratorFunction",
		"Reflect", "Proxy", "Object", "globalThis",
		"__defineGetter__", "__defineSetter__",
		"constructor", "__proto__":
		return hardeningAll
	// Error constructor capture if script references RangeError directly.
	case "RangeError":
		return hardeningReflect
	// JSON.stringify and JSON.parse allocation caps.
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
// never a non-numeric string property name or symbol. Binary '+' is excluded
// because it can concatenate strings (e.g. "Big" + "Int").
func isProvablyNumericExpr(expr ast.Expression) bool {
	switch e := expr.(type) {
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
		}
	}
	return false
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
	s := astHardeningScanner{}
	for _, stmt := range prog.Body {
		s.scanStmt(stmt)
		if s.done() {
			return s.flags, s.explicitBigInt
		}
	}
	return s.flags, s.explicitBigInt
}

type astHardeningScanner struct {
	flags          vmHardeningFlags
	explicitBigInt bool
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

func (s *astHardeningScanner) scanBindings(bindings []*ast.Binding) {
	for _, b := range bindings {
		if s.done() {
			return
		}
		if b == nil {
			continue
		}
		s.scanExpr(b.Target)
		s.scanExpr(b.Initializer)
	}
}

func (s *astHardeningScanner) scanParams(pl *ast.ParameterList) {
	if pl == nil || s.done() {
		return
	}
	s.scanBindings(pl.List)
	s.scanExpr(pl.Rest)
}

func (s *astHardeningScanner) scanFunc(fn *ast.FunctionLiteral) {
	if fn == nil || s.done() {
		return
	}
	if fn.Name != nil {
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
	if cl.Name != nil {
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
				s.scanStmts(e.Block.List)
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
		s.scanBindings(n.LexicalDeclaration.List)
	case *ast.ForLoopInitializerVarDeclList:
		s.scanBindings(n.List)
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
		s.scanExpr(n.Target)
	case *ast.ForIntoExpression:
		s.scanExpr(n.Expression)
	case *ast.ForIntoVar:
		if n.Binding != nil {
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
		s.scanStmts(n.List)
	case *ast.ExpressionStatement:
		s.scanExpr(n.Expression)
	case *ast.VariableStatement:
		s.scanBindings(n.List)
	case *ast.LexicalDeclaration:
		s.scanBindings(n.List)
	case *ast.FunctionDeclaration:
		s.scanFunc(n.Function)
	case *ast.ClassDeclaration:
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
		s.scanForInit(n.Initializer)
		s.scanExpr(n.Test)
		s.scanExpr(n.Update)
		s.scanStmt(n.Body)
	case *ast.ForInStatement:
		s.scanForInto(n.Into)
		s.scanExpr(n.Source)
		s.scanStmt(n.Body)
	case *ast.ForOfStatement:
		s.scanForInto(n.Into)
		s.scanExpr(n.Source)
		s.scanStmt(n.Body)
	case *ast.WhileStatement:
		s.scanExpr(n.Test)
		s.scanStmt(n.Body)
	case *ast.DoWhileStatement:
		s.scanStmt(n.Body)
		s.scanExpr(n.Test)
	case *ast.SwitchStatement:
		s.scanExpr(n.Discriminant)
		for _, c := range n.Body {
			if s.done() {
				return
			}
			if c == nil {
				continue
			}
			s.scanExpr(c.Test)
			s.scanStmts(c.Consequent)
		}
	case *ast.CaseStatement:
		s.scanExpr(n.Test)
		s.scanStmts(n.Consequent)
	case *ast.TryStatement:
		if n.Body != nil {
			s.scanStmts(n.Body.List)
		}
		if n.Catch != nil {
			s.scanExpr(n.Catch.Parameter)
			if n.Catch.Body != nil {
				s.scanStmts(n.Catch.Body.List)
			}
		}
		if n.Finally != nil {
			s.scanStmts(n.Finally.List)
		}
	case *ast.CatchStatement:
		s.scanExpr(n.Parameter)
		if n.Body != nil {
			s.scanStmts(n.Body.List)
		}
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
			if isProvablyNumericExpr(n.Member) {
				s.scanExpr(n.Left)
				s.scanExpr(n.Member)
			} else {
				s.flags = hardeningAll
				s.scanExpr(n.Left)
				s.scanExpr(n.Member)
			}
		}
	case *ast.DotExpression:
		if id, ok := n.Left.(*ast.Identifier); ok && id.Name.String() == "Object" {
			switch n.Identifier.Name.String() {
			case "keys", "values", "entries", "assign", "hasOwn", "is",
				"create", "freeze", "seal", "preventExtensions",
				"isFrozen", "isSealed", "isExtensible", "getOwnPropertyNames":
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
			if _, isSpread := prop.(*ast.SpreadElement); isSpread {
				s.add(hardeningObjectCopy)
			}
			s.scanProperty(prop, false)
		}
	case *ast.ObjectPattern:
		for _, prop := range n.Properties {
			if s.done() {
				return
			}
			if _, isSpread := prop.(*ast.SpreadElement); isSpread {
				s.add(hardeningObjectCopy)
			}
			s.scanProperty(prop, true)
		}
		if n.Rest != nil {
			s.add(hardeningObjectCopy)
		}
		s.scanExpr(n.Rest)
	case *ast.PropertyKeyed:
		s.scanProperty(n, false)
	case *ast.PropertyShort:
		s.scanProperty(n, false)
	case *ast.FunctionLiteral:
		s.scanFunc(n)
	case *ast.ArrowFunctionLiteral:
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
	case *ast.BooleanLiteral, *ast.NullLiteral, *ast.StringLiteral,
		*ast.ThisExpression, *ast.SuperExpression, *ast.PrivateIdentifier:
		// Primitive/keyword literals with no child expressions.
	case *ast.BadExpression:
		s.flags = hardeningAll
	default:
		s.flags = hardeningAll
	}
}
