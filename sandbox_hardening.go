package main

import (
	"errors"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/token"
)

// vmHardeningFlags is a bitmask of per-VM hardening groups required by a
// compiled script. Every group is installed idempotently on demand by
// ensureHardening before script execution.
type vmHardeningFlags uint16

const (
	hardeningJSON          vmHardeningFlags = 1 << iota // JSON.stringify allocation cap
	hardeningTypedArray                                 // ArrayBuffer, TypedArray ctors, %TypedArray%.from/join
	hardeningRegExp                                     // RegExp ReDoS timeout & prototype-tampering guard
	hardeningReflect                                    // Eagerly capture Reflect.has and RangeError before script runs
	hardeningStringProto                                // String.prototype repeat/padStart/padEnd/replace/replaceAll/split/concat
	hardeningStringStatic                               // String.fromCharCode / String.fromCodePoint
	hardeningArrayJoin                                  // Array.prototype.join (and implicit array-to-string coercion)
	hardeningArrayFrom                                  // Array.from
	hardeningArrayProto                                 // Array.prototype concat/fill/flat/slice/splice/map/flatMap/filter/copyWithin/reverse/sort
	hardeningURIEncode                                  // encodeURI / encodeURIComponent / escape
	hardeningFunctionApply                              // Function.prototype.apply argument-list cap

	hardeningAll = hardeningJSON | hardeningTypedArray | hardeningRegExp | hardeningReflect |
		hardeningStringProto | hardeningStringStatic | hardeningArrayJoin | hardeningArrayFrom |
		hardeningArrayProto | hardeningURIEncode | hardeningFunctionApply
)

// ensureHardening idempotently installs the requested hardening groups on vm
// before bytecode execution. Installed groups are tracked on budget so warm
// persistent sessions pay the setup cost at most once per group per VM.
func ensureHardening(vm *goja.Runtime, budget *vmRegExpBudget, flags vmHardeningFlags) {
	if vm == nil || budget == nil || flags == 0 {
		return
	}
	maxBytes := budget.allocLimit()
	if flags&hardeningReflect != 0 {
		_ = budget.ensureRangeErrorCtor(vm)
		_ = budget.ensureReflectHas(vm)
		if !budget.reflectDone {
			installReflectAllocLimits(vm, maxBytes, budget)
			budget.reflectDone = true
		}
	}
	if flags&hardeningStringProto != 0 && !budget.stringProtoDone {
		rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
		wrapStringProtoAllocBuiltins(vm, rangeErrorCtor, maxBytes, budget)
		budget.stringProtoDone = true
	}
	if flags&hardeningStringStatic != 0 && !budget.stringStaticDone {
		rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
		wrapStringStaticConstructors(vm, rangeErrorCtor, maxBytes, budget)
		budget.stringStaticDone = true
	}
	if flags&hardeningArrayJoin != 0 && !budget.arrayJoinDone {
		rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
		wrapArrayProtoJoin(vm, rangeErrorCtor, maxBytes, budget)
		budget.arrayJoinDone = true
	}
	if flags&hardeningArrayFrom != 0 && !budget.arrayFromDone {
		rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
		wrapArrayFrom(vm, rangeErrorCtor, lazyTAMetaGetter(budget), maxBytes, budget)
		budget.arrayFromDone = true
	}
	if flags&hardeningArrayProto != 0 && !budget.arrayProtoDone {
		rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
		wrapArrayProtoAllocBuiltins(vm, rangeErrorCtor, maxBytes, budget)
		budget.arrayProtoDone = true
	}
	if flags&hardeningURIEncode != 0 && !budget.uriEncodeDone {
		rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
		wrapGlobalURIEncodeBuiltins(vm, rangeErrorCtor, maxBytes, budget)
		budget.uriEncodeDone = true
	}
	if flags&hardeningFunctionApply != 0 && !budget.functionApplyDone {
		rangeErrorCtor := budget.ensureRangeErrorCtor(vm)
		wrapFunctionProtoApply(vm, rangeErrorCtor, lazyTAMetaGetter(budget), maxBytes, budget)
		budget.functionApplyDone = true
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
}

// classifyHardeningName maps an identifier or property name to the hardening
// capabilities it requires. Dynamic/reflective global-access patterns fail
// closed by returning hardeningAll.
func classifyHardeningName(name string) vmHardeningFlags {
	switch name {
	// Fail-closed dynamic evaluation, reflection, proxy, symbol, and property-introspection patterns.
	case "eval", "Function", "AsyncFunction", "GeneratorFunction", "AsyncGeneratorFunction",
		"Reflect", "Proxy", "Object", "globalThis", "Symbol",
		"defineProperty", "defineProperties", "freeze", "seal", "preventExtensions",
		"setPrototypeOf", "__defineGetter__", "__defineSetter__",
		"getOwnPropertyDescriptor", "getOwnPropertyDescriptors",
		"getOwnPropertyNames", "getOwnPropertySymbols",
		"keys", "values", "entries",
		"getPrototypeOf", "constructor", "__proto__":
		return hardeningAll
	// Error constructor capture if script references RangeError directly.
	case "RangeError":
		return hardeningReflect
	// String.prototype allocation caps.
	case "repeat", "padStart", "padEnd", "replace", "replaceAll", "split":
		return hardeningStringProto
	// Shared String.prototype.concat and Array.prototype.concat.
	case "concat":
		return hardeningStringProto | hardeningArrayProto
	// String constructor & static code-unit constructors (also handles String(arr) coercion).
	case "String", "fromCharCode", "fromCodePoint":
		return hardeningStringStatic | hardeningStringProto | hardeningArrayJoin
	// Array.prototype.join and methods that delegate to it.
	case "join", "toString", "toLocaleString":
		return hardeningArrayJoin
	// Array.from.
	case "from":
		return hardeningArrayFrom
	// Array global constructor (covers Array.from, Array.prototype.* tampering, and join).
	case "Array":
		return hardeningArrayJoin | hardeningArrayFrom | hardeningArrayProto
	// Array.prototype allocation caps.
	case "fill", "flat", "slice", "splice", "map", "flatMap", "filter", "copyWithin", "reverse", "sort":
		return hardeningArrayProto
	// Global URI encoding allocation caps.
	case "encodeURI", "encodeURIComponent", "escape":
		return hardeningURIEncode
	// Function.prototype.apply argument-list cap.
	case "apply":
		return hardeningFunctionApply
	// JSON.stringify allocation cap.
	case "JSON":
		return hardeningJSON
	// RegExp ReDoS guard (including String.prototype.match/matchAll/search which
	// can implicitly construct a RegExp from a string pattern).
	case "RegExp", "match", "matchAll", "search":
		return hardeningRegExp
	// ArrayBuffer and all 11 standard TypedArray constructors.
	case "ArrayBuffer", "SharedArrayBuffer", "DataView", "TypedArray",
		"Int8Array", "Uint8Array", "Uint8ClampedArray",
		"Int16Array", "Uint16Array",
		"Int32Array", "Uint32Array",
		"Float32Array", "Float64Array",
		"BigInt64Array", "BigUint64Array":
		return hardeningTypedArray
	default:
		return 0
	}
}

// scanASTHardening walks a parsed Goja AST once and returns the bitmask of
// optional hardening groups required before executing the program. Unknown
// AST nodes and dynamic property accesses fail closed to hardeningAll.
func scanASTHardening(prog *ast.Program) vmHardeningFlags {
	if prog == nil {
		return 0
	}
	s := astHardeningScanner{}
	for _, stmt := range prog.Body {
		s.scanStmt(stmt)
		if s.flags == hardeningAll {
			return hardeningAll
		}
	}
	return s.flags
}

type astHardeningScanner struct {
	flags vmHardeningFlags
}

func (s *astHardeningScanner) add(f vmHardeningFlags) {
	s.flags |= f
}

func (s *astHardeningScanner) scanName(name string) {
	if f := classifyHardeningName(name); f != 0 {
		s.flags |= f
	}
}

func (s *astHardeningScanner) scanStmts(stmts []ast.Statement) {
	for _, stmt := range stmts {
		if s.flags == hardeningAll {
			return
		}
		s.scanStmt(stmt)
	}
}

func (s *astHardeningScanner) scanExprs(exprs []ast.Expression) {
	for _, expr := range exprs {
		if s.flags == hardeningAll {
			return
		}
		s.scanExpr(expr)
	}
}

func (s *astHardeningScanner) scanBindings(bindings []*ast.Binding) {
	for _, b := range bindings {
		if s.flags == hardeningAll {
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
	if pl == nil || s.flags == hardeningAll {
		return
	}
	s.scanBindings(pl.List)
	s.scanExpr(pl.Rest)
}

func (s *astHardeningScanner) scanFunc(fn *ast.FunctionLiteral) {
	if fn == nil || s.flags == hardeningAll {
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
	if cl == nil || s.flags == hardeningAll {
		return
	}
	if cl.Name != nil {
		s.scanName(cl.Name.Name.String())
	}
	s.scanExpr(cl.SuperClass)
	for _, elem := range cl.Body {
		if s.flags == hardeningAll {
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
	if init == nil || s.flags == hardeningAll {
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
	if into == nil || s.flags == hardeningAll {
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
	if prop == nil || s.flags == hardeningAll {
		return
	}
	switch p := prop.(type) {
	case *ast.PropertyKeyed:
		if inPattern {
			if p.Computed {
				// Computed destructuring key (e.g. const { [k]: x } = globalThis) fails closed.
				s.flags = hardeningAll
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
	if stmt == nil || s.flags == hardeningAll {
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
			if s.flags == hardeningAll {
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
	case *ast.BranchStatement, *ast.EmptyStatement, *ast.DebuggerStatement:
		// No child expressions or dynamic access.
	case *ast.BadStatement:
		s.flags = hardeningAll
	default:
		s.flags = hardeningAll
	}
}

func (s *astHardeningScanner) scanExpr(expr ast.Expression) {
	if expr == nil || s.flags == hardeningAll {
		return
	}
	switch n := expr.(type) {
	case *ast.Identifier:
		s.scanName(n.Name.String())
	case *ast.RegExpLiteral:
		s.add(hardeningRegExp)
	case *ast.BracketExpression:
		s.flags = hardeningAll
	case *ast.DotExpression:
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
		if n.Operator == token.PLUS || n.Operator == token.ADD_ASSIGN {
			s.add(hardeningArrayJoin)
		}
		s.scanExpr(n.Left)
		s.scanExpr(n.Right)
	case *ast.BinaryExpression:
		if n.Operator == token.PLUS {
			s.add(hardeningArrayJoin)
		}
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
			if s.flags == hardeningAll {
				return
			}
			s.scanProperty(prop, false)
		}
	case *ast.ObjectPattern:
		for _, prop := range n.Properties {
			if s.flags == hardeningAll {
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
		s.add(hardeningArrayJoin)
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
	case *ast.BooleanLiteral, *ast.NullLiteral, *ast.NumberLiteral, *ast.StringLiteral,
		*ast.ThisExpression, *ast.SuperExpression, *ast.PrivateIdentifier:
		// Primitive/keyword literals with no child expressions.
	case *ast.BadExpression:
		s.flags = hardeningAll
	default:
		s.flags = hardeningAll
	}
}
