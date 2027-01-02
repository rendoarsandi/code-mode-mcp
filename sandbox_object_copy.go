package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
)

// installObjectCopyAllocLimits installs only the object spread/rest copy
// helpers on the shared hidden helper object without wrapping BigInt or
// eval/Function globals. If BigInt hardening runs later on the same VM, it
// reuses budget.helperObj and skips redefining already-installed copy props.
func installObjectCopyAllocLimits(vm *goja.Runtime, maxBytes int64, budget *vmRegExpBudget) {
	if vm == nil || maxBytes <= 0 || budget == nil {
		return
	}
	ops := budget.bigIntOps
	if ops == nil {
		ops = &bigIntRuntimeOps{
			vm:             vm,
			budget:         budget,
			rangeErrorCtor: budget.ensureRangeErrorCtor(vm),
			maxBytes:       maxBytes,
			maxBits:        maxBigIntBits(maxBytes),
			helperName:     budget.ensureBigIntHelperName(),
		}
	}
	helperObj := budget.helperObj
	if helperObj == nil {
		helperObj = vm.NewObject()
		defineHardenedProp(helperObj, "k", vm.ToValue(func(call goja.FunctionCall) goja.Value {
			v := call.Argument(0)
			if _, isSym := v.(*goja.Symbol); isSym {
				return v
			}
			prim := jsToPrimitive(vm, v, "string")
			if _, isSym := prim.(*goja.Symbol); isSym {
				return prim
			}
			return prim.ToString()
		}))
		installObjectCopyHelpers(ops, helperObj)
		budget.helperObj = helperObj
		defineHardenedProp(vm.GlobalObject(), ops.helperName, helperObj)
		ops.hideHelperFromIntrospection()
		return
	}
	installObjectCopyHelpers(ops, helperObj)
}

func installObjectCopyHelpers(ops *bigIntRuntimeOps, helperObj *goja.Object) {
	vm := ops.vm
	maxBytes := ops.maxBytes
	budget := ops.budget
	rangeErrorCtor := ops.rangeErrorCtor
	if rangeErrorCtor == nil {
		rangeErrorCtor = budget.ensureRangeErrorCtor(vm)
	}
	getTAMeta := lazyTAMetaGetter(budget)
	assignMax := maxObjectEntriesForBudget(maxBytes, objectAssignCostPerEntry)

	var origGetOwnPropDesc goja.Callable
	var origDefineProp goja.Callable
	var origSetProtoOf goja.Callable
	if objVal := vm.Get("Object"); objVal != nil && !goja.IsUndefined(objVal) {
		objCtor := objVal.ToObject(vm)
		origGetOwnPropDesc, _ = goja.AssertFunction(objCtor.Get("getOwnPropertyDescriptor"))
		origDefineProp, _ = goja.AssertFunction(objCtor.Get("defineProperty"))
		origSetProtoOf, _ = goja.AssertFunction(objCtor.Get("setPrototypeOf"))
	}

	toPropertyKey := func(v goja.Value) (string, *goja.Symbol) {
		if sym, isSym := v.(*goja.Symbol); isSym {
			return "", sym
		}
		prim := jsToPrimitive(vm, v, "string")
		if sym, isSym := prim.(*goja.Symbol); isSym {
			return "", sym
		}
		return prim.ToString().String(), nil
	}

	// cs(target, ...sources): bounded ES2018 CopyDataProperties for object spread.
	defineHardenedProp(helperObj, "cs", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		targetVal := call.Argument(0)
		targetObj, ok := targetVal.(*goja.Object)
		if !ok || targetObj == nil {
			targetObj = targetVal.ToObject(vm)
		}
		origOwnKeys := budget.ensureReflectOwnKeys(vm)
		var copied int64
		for i := 1; i < len(call.Arguments); i++ {
			copyEnumerableDataProps(
				vm, rangeErrorCtor, getTAMeta, budget,
				origOwnKeys, origGetOwnPropDesc,
				maxBytes, assignMax, "object spread",
				targetObj, call.Arguments[i],
				nil, nil, &copied,
			)
		}
		return targetObj
	}))

	// cr(source, excluded): bounded ES2018 CopyDataProperties for object rest destructuring.
	defineHardenedProp(helperObj, "cr", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		src := call.Argument(0)
		if isJSNullish(src) {
			panic(vm.NewTypeError("Cannot destructure 'undefined' or 'null'"))
		}
		var exclStr map[string]bool
		var exclSym map[*goja.Symbol]bool
		if exclVal := call.Argument(1); exclVal != nil && !isJSNullish(exclVal) {
			if exclArr, ok := exclVal.(*goja.Object); ok {
				l := toJSLength(exclArr.Get("length"))
				for i := int64(0); i < l; i++ {
					if i&1023 == 0 {
						budget.checkDeadline(vm)
					}
					kStr, kSym := toPropertyKey(exclArr.Get(intKey(i)))
					if kSym != nil {
						if exclSym == nil {
							exclSym = make(map[*goja.Symbol]bool)
						}
						exclSym[kSym] = true
					} else {
						if exclStr == nil {
							exclStr = make(map[string]bool)
						}
						exclStr[kStr] = true
					}
				}
			}
		}
		targetObj := vm.NewObject()
		origOwnKeys := budget.ensureReflectOwnKeys(vm)
		var copied int64
		copyEnumerableDataProps(
			vm, rangeErrorCtor, getTAMeta, budget,
			origOwnKeys, origGetOwnPropDesc,
			maxBytes, assignMax, "object rest",
			targetObj, src,
			exclStr, exclSym, &copied,
		)
		return targetObj
	}))

	// dp(target, key, val): ES2018 CreateDataProperty on object literal after spread.
	defineHardenedProp(helperObj, "dp", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		targetObj := call.Argument(0).ToObject(vm)
		kStr, kSym := toPropertyKey(call.Argument(1))
		val := call.Argument(2)
		var err error
		if kSym != nil {
			err = targetObj.DefineDataPropertySymbol(kSym, val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
		} else {
			err = targetObj.DefineDataProperty(kStr, val, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
		}
		if err != nil {
			rethrowGojaErr(vm, err)
		}
		return targetObj
	}))

	// cd(target, src): copy own enumerable descriptors (preserves getters/setters/methods after spread).
	defineHardenedProp(helperObj, "cd", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		targetObj := call.Argument(0).ToObject(vm)
		srcObj := call.Argument(1).ToObject(vm)
		if origGetOwnPropDesc != nil && origDefineProp != nil {
			for _, k := range srcObj.Keys() {
				desc, err := origGetOwnPropDesc(goja.Undefined(), srcObj, vm.ToValue(k))
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if desc != nil && !goja.IsUndefined(desc) {
					if _, err := origDefineProp(goja.Undefined(), targetObj, vm.ToValue(k), desc); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
			}
			for _, sym := range srcObj.Symbols() {
				desc, err := origGetOwnPropDesc(goja.Undefined(), srcObj, sym)
				if err != nil {
					rethrowGojaErr(vm, err)
				}
				if desc != nil && !goja.IsUndefined(desc) {
					if _, err := origDefineProp(goja.Undefined(), targetObj, sym, desc); err != nil {
						rethrowGojaErr(vm, err)
					}
				}
			}
		}
		return targetObj
	}))

	// sp(target, proto): ES2018 non-computed __proto__ setter after spread.
	defineHardenedProp(helperObj, "sp", vm.ToValue(func(call goja.FunctionCall) goja.Value {
		targetObj := call.Argument(0).ToObject(vm)
		proto := call.Argument(1)
		if proto == nil || goja.IsUndefined(proto) {
			return targetObj
		}
		if goja.IsNull(proto) || func() bool { _, ok := proto.(*goja.Object); return ok }() {
			if origSetProtoOf != nil {
				if _, err := origSetProtoOf(goja.Undefined(), targetObj, proto); err != nil {
					rethrowGojaErr(vm, err)
				}
			}
		}
		return targetObj
	}))
}

func (r *biRewriter) nextTmp() string {
	r.tmpSeq++
	return r.helperName + "_t" + strconv.Itoa(r.tmpSeq)
}

func objectLiteralHasSpread(n *ast.ObjectLiteral) bool {
	if n == nil {
		return false
	}
	for _, p := range n.Value {
		if _, ok := p.(*ast.SpreadElement); ok {
			return true
		}
	}
	return false
}

func patternHasObjectRest(expr ast.Expression) bool {
	if expr == nil {
		return false
	}
	switch n := expr.(type) {
	case *ast.ObjectPattern:
		if n.Rest != nil {
			return true
		}
		for _, p := range n.Properties {
			switch prop := p.(type) {
			case *ast.SpreadElement:
				return true
			case *ast.PropertyKeyed:
				if patternHasObjectRest(prop.Value) {
					return true
				}
			case *ast.PropertyShort:
				if prop.Initializer != nil && patternHasObjectRest(prop.Initializer) {
					return true
				}
			}
		}
	case *ast.ArrayPattern:
		for _, el := range n.Elements {
			if patternHasObjectRest(el) {
				return true
			}
		}
		return patternHasObjectRest(n.Rest)
	case *ast.AssignExpression:
		return patternHasObjectRest(n.Left)
	case *ast.SpreadElement:
		return patternHasObjectRest(n.Expression)
	}
	return false
}

func (r *biRewriter) walkObjectLiteralProps(props []ast.Property) {
	for _, p := range props {
		r.walkObjectProp(p)
	}
}

func (r *biRewriter) walkObjectProp(p ast.Property) {
	switch prop := p.(type) {
	case *ast.PropertyKeyed:
		if prop.Computed {
			r.walkExpr(prop.Key)
		}
		r.walkExpr(prop.Value)
	case *ast.PropertyShort:
		name := prop.Name.Name.String()
		r.checkName(name)
		if r.isInsideDirectEval && !r.evalShadowed && name == "eval" {
			ps, pe := int(prop.Name.Idx0())-1, int(prop.Name.Idx1())-1
			r.addEdit(ps, pe, "eval: "+r.helperName+".wE")
		}
		if prop.Initializer != nil {
			r.walkExpr(prop.Initializer)
		}
	case *ast.SpreadElement:
		r.walkExpr(prop.Expression)
	}
}

func (r *biRewriter) propRawSpan(prevEnd, propEnd int) (int, int) {
	start := r.skipWSAndCommentsFwd(prevEnd, len(r.src))
	if start < len(r.src) && (r.src[start] == ',' || r.src[start] == '{') {
		start = r.skipWSAndCommentsFwd(start+1, len(r.src))
	}
	end := propEnd
	if end < start {
		end = start
	}
	if end > len(r.src) {
		end = len(r.src)
	}
	return start, end
}

func (r *biRewriter) rewriteObjectLiteralSpread(n *ast.ObjectLiteral, rawStart, rawEnd int) (int, int) {
	h := r.helperName
	firstSpread := -1
	for i, p := range n.Value {
		if _, isSp := p.(*ast.SpreadElement); isSp {
			firstSpread = i
			break
		}
	}
	if firstSpread < 0 {
		r.walkObjectLiteralProps(n.Value)
		return rawStart, rawEnd
	}

	prevEnd := rawStart + 1
	var acc string
	if firstSpread == 0 {
		acc = "{}"
	} else {
		var leadParts []string
		for i := 0; i < firstSpread; i++ {
			p := n.Value[i]
			pEnd := int(p.Idx1()) - 1
			pStart, pEnd := r.propRawSpan(prevEnd, pEnd)
			mark := len(r.edits)
			r.walkObjectProp(p)
			leadParts = append(leadParts, r.render(pStart, pEnd, mark))
			r.edits = r.edits[:mark]
			prevEnd = pEnd
		}
		acc = "{ " + strings.Join(leadParts, ", ") + " }"
	}

	var spreadArgs []string
	flushSpreads := func() {
		if len(spreadArgs) == 0 {
			return
		}
		acc = h + ".cs(" + acc + ", " + strings.Join(spreadArgs, ", ") + ")"
		spreadArgs = nil
	}

	for i := firstSpread; i < len(n.Value); i++ {
		p := n.Value[i]
		pEnd := int(p.Idx1()) - 1
		pStart, pEnd := r.propRawSpan(prevEnd, pEnd)
		switch prop := p.(type) {
		case *ast.SpreadElement:
			mark := len(r.edits)
			eStart, eEnd := r.walkExpr(prop.Expression)
			spreadArgs = append(spreadArgs, r.render(eStart, eEnd, mark))
			r.edits = r.edits[:mark]
		case *ast.PropertyShort:
			flushSpreads()
			name := prop.Name.Name.String()
			r.checkName(name)
			valCode := name
			if r.isInsideDirectEval && !r.evalShadowed && name == "eval" {
				valCode = h + ".wE"
			}
			acc = h + ".dp(" + acc + ", " + strconv.Quote(name) + ", " + valCode + ")"
		case *ast.PropertyKeyed:
			flushSpreads()
			if prop.Kind == ast.PropertyKindValue || prop.Kind == "" {
				if !prop.Computed {
					if id, isID := prop.Key.(*ast.Identifier); isID && id.Name.String() == "__proto__" {
						mark := len(r.edits)
						vStart, vEnd := r.walkExpr(prop.Value)
						valCode := r.render(vStart, vEnd, mark)
						r.edits = r.edits[:mark]
						acc = h + ".sp(" + acc + ", " + valCode + ")"
						prevEnd = pEnd
						continue
					}
					if sl, isSL := prop.Key.(*ast.StringLiteral); isSL && sl.Value.String() == "__proto__" {
						mark := len(r.edits)
						vStart, vEnd := r.walkExpr(prop.Value)
						valCode := r.render(vStart, vEnd, mark)
						r.edits = r.edits[:mark]
						acc = h + ".sp(" + acc + ", " + valCode + ")"
						prevEnd = pEnd
						continue
					}
				}
				var keyCode string
				if prop.Computed {
					kMark := len(r.edits)
					kStart, kEnd := r.walkExpr(prop.Key)
					keyCode = r.render(kStart, kEnd, kMark)
					r.edits = r.edits[:kMark]
				} else if id, isID := prop.Key.(*ast.Identifier); isID {
					keyCode = strconv.Quote(id.Name.String())
				} else if sl, isSL := prop.Key.(*ast.StringLiteral); isSL {
					keyCode = strconv.Quote(sl.Value.String())
				} else {
					kStart, kEnd := int(prop.Key.Idx0())-1, int(prop.Key.Idx1())-1
					keyCode = r.src[kStart:kEnd]
				}
				vMark := len(r.edits)
				vStart, vEnd := r.walkExpr(prop.Value)
				valCode := r.render(vStart, vEnd, vMark)
				r.edits = r.edits[:vMark]
				acc = h + ".dp(" + acc + ", " + keyCode + ", " + valCode + ")"
			} else {
				mark := len(r.edits)
				r.walkObjectProp(prop)
				propCode := r.render(pStart, pEnd, mark)
				r.edits = r.edits[:mark]
				acc = h + ".cd(" + acc + ", { " + propCode + " })"
			}
		}
		prevEnd = pEnd
	}
	flushSpreads()
	r.addEdit(rawStart, rawEnd, acc)
	return rawStart, rawEnd
}

func (r *biRewriter) renderExprCode(expr ast.Expression) string {
	if expr == nil {
		return ""
	}
	mark := len(r.edits)
	s, e := r.walkExpr(expr)
	code := r.render(s, e, mark)
	r.edits = r.edits[:mark]
	return code
}

func (r *biRewriter) formatRestTarget(target ast.Expression, srcExpr string, isDecl bool, out *[]string) {
	if target == nil || r.err != nil {
		return
	}
	h := r.helperName
	switch n := target.(type) {
	case *ast.Identifier:
		name := n.Name.String()
		r.checkName(name)
		if isDecl {
			*out = append(*out, name+" = "+srcExpr)
		} else {
			*out = append(*out, name+" = "+srcExpr+";")
		}
	case *ast.ObjectPattern:
		hasRest := n.Rest != nil
		var restTarget ast.Expression
		if hasRest {
			restTarget = n.Rest
		}
		var excl []string
		var patProps []string
		type nestedItem struct {
			target ast.Expression
			src    string
		}
		var nested []nestedItem
		for _, p := range n.Properties {
			switch prop := p.(type) {
			case *ast.SpreadElement:
				hasRest = true
				restTarget = prop.Expression
			case *ast.PropertyShort:
				name := prop.Name.Name.String()
				r.checkName(name)
				excl = append(excl, strconv.Quote(name))
				if prop.Initializer != nil {
					patProps = append(patProps, name+" = "+r.renderExprCode(prop.Initializer))
				} else {
					patProps = append(patProps, name)
				}
			case *ast.PropertyKeyed:
				var keyPart string
				if prop.Computed {
					kCode := r.renderExprCode(prop.Key)
					kt := r.nextTmp()
					if isDecl {
						*out = append(*out, kt+" = "+h+".k("+kCode+")")
					} else {
						*out = append(*out, "const "+kt+" = "+h+".k("+kCode+");")
					}
					excl = append(excl, kt)
					keyPart = "[" + kt + "]"
				} else if id, isID := prop.Key.(*ast.Identifier); isID {
					excl = append(excl, strconv.Quote(id.Name.String()))
					keyPart = id.Name.String()
				} else if sl, isSL := prop.Key.(*ast.StringLiteral); isSL {
					q := strconv.Quote(sl.Value.String())
					excl = append(excl, q)
					keyPart = q
				} else {
					kStart, kEnd := int(prop.Key.Idx0())-1, int(prop.Key.Idx1())-1
					rawK := r.src[kStart:kEnd]
					excl = append(excl, "String("+rawK+")")
					keyPart = rawK
				}
				valExpr := prop.Value
				var defCode string
				if assign, isAssign := valExpr.(*ast.AssignExpression); isAssign {
					valExpr = assign.Left
					defCode = " = " + r.renderExprCode(assign.Right)
				}
				if patternHasObjectRest(valExpr) {
					vt := r.nextTmp()
					patProps = append(patProps, keyPart+": "+vt+defCode)
					nested = append(nested, nestedItem{target: valExpr, src: vt})
				} else {
					vCode := r.renderPatternNoRest(valExpr) + defCode
					patProps = append(patProps, keyPart+": "+vCode)
				}
			}
		}
		if len(patProps) > 0 {
			pat := "{ " + strings.Join(patProps, ", ") + " } = " + srcExpr
			if isDecl {
				*out = append(*out, pat)
			} else {
				*out = append(*out, "("+pat+");")
			}
		}
		for _, ni := range nested {
			r.formatRestTarget(ni.target, ni.src, isDecl, out)
		}
		if hasRest {
			crCall := h + ".cr(" + srcExpr + ", [" + strings.Join(excl, ", ") + "])"
			if restTarget != nil {
				r.formatRestTarget(restTarget, crCall, isDecl, out)
			}
		}
	case *ast.ArrayPattern:
		var elems []string
		type nestedItem struct {
			target ast.Expression
			src    string
		}
		var nested []nestedItem
		for _, el := range n.Elements {
			if el == nil {
				elems = append(elems, "")
				continue
			}
			valExpr := el
			var defCode string
			if assign, isAssign := el.(*ast.AssignExpression); isAssign {
				valExpr = assign.Left
				defCode = " = " + r.renderExprCode(assign.Right)
			}
			if patternHasObjectRest(valExpr) {
				vt := r.nextTmp()
				elems = append(elems, vt+defCode)
				nested = append(nested, nestedItem{target: valExpr, src: vt})
			} else {
				elems = append(elems, r.renderPatternNoRest(valExpr)+defCode)
			}
		}
		if n.Rest != nil {
			if patternHasObjectRest(n.Rest) {
				vt := r.nextTmp()
				elems = append(elems, "..."+vt)
				nested = append(nested, nestedItem{target: n.Rest, src: vt})
			} else {
				elems = append(elems, "..."+r.renderPatternNoRest(n.Rest))
			}
		}
		pat := "[" + strings.Join(elems, ", ") + "] = " + srcExpr
		if isDecl {
			*out = append(*out, pat)
		} else {
			*out = append(*out, pat+";")
		}
		for _, ni := range nested {
			r.formatRestTarget(ni.target, ni.src, isDecl, out)
		}
	default:
		r.err = fmt.Errorf("unsupported object rest binding target %T", target)
	}
}

func (r *biRewriter) renderPatternNoRest(target ast.Expression) string {
	if target == nil {
		return ""
	}
	mark := len(r.edits)
	s, e := int(target.Idx0())-1, int(target.Idx1())-1
	r.walkBindingPattern(target)
	code := r.render(s, e, mark)
	r.edits = r.edits[:mark]
	return code
}

func (r *biRewriter) walkBindingsWithObjectRest(bindings []*ast.Binding) {
	for _, b := range bindings {
		if b == nil || r.err != nil {
			continue
		}
		if !patternHasObjectRest(b.Target) {
			r.walkBindingPattern(b.Target)
			if b.Initializer != nil {
				r.walkExpr(b.Initializer)
			}
			continue
		}
		bStart := int(b.Target.Idx0()) - 1
		bEnd := int(b.Target.Idx1()) - 1
		initCode := "undefined"
		if b.Initializer != nil {
			mark := len(r.edits)
			iStart, iEnd := r.walkExpr(b.Initializer)
			initCode = r.render(iStart, iEnd, mark)
			r.edits = r.edits[:mark]
			bEnd = iEnd
		}
		tmp := r.nextTmp()
		decls := []string{tmp + " = " + initCode}
		r.formatRestTarget(b.Target, tmp, true, &decls)
		r.addEdit(bStart, bEnd, strings.Join(decls, ", "))
	}
}

func (r *biRewriter) walkParamTargetWithObjectRest(target ast.Expression, decls *[]string) {
	if target == nil || r.err != nil {
		return
	}
	if !patternHasObjectRest(target) {
		r.walkBindingPattern(target)
		return
	}
	tStart, tEnd := int(target.Idx0())-1, int(target.Idx1())-1
	tmp := r.nextTmp()
	r.formatRestTarget(target, tmp, true, decls)
	r.addEdit(tStart, tEnd, tmp)
}

func (r *biRewriter) walkParamsWithObjectRest(pl *ast.ParameterList, decls *[]string) {
	if pl == nil || r.err != nil {
		return
	}
	for _, b := range pl.List {
		if b == nil || r.err != nil {
			continue
		}
		r.walkParamTargetWithObjectRest(b.Target, decls)
		if b.Initializer != nil {
			r.walkExpr(b.Initializer)
		}
	}
	if pl.Rest != nil {
		r.walkParamTargetWithObjectRest(pl.Rest, decls)
	}
}

func (r *biRewriter) walkBlockWithPreamble(blk *ast.BlockStatement, decls []string) {
	r.walkBlockWithPreambleAndVars(blk, decls, nil)
}

func (r *biRewriter) walkBlockWithPreambleAndVars(blk *ast.BlockStatement, decls []string, varNames *[]string) {
	if blk == nil || r.err != nil {
		return
	}
	editMark := len(r.edits)
	r.walkStmts(blk.List)
	var vars []string
	if varNames != nil {
		vars = *varNames
	}
	if len(decls) == 0 && len(vars) == 0 {
		return
	}
	insertAt := int(blk.Idx0())
	if insertAt < 0 {
		insertAt = 0
	}
	// Preserve any leading "use strict" directive before inserting preamble bindings.
	for _, st := range blk.List {
		es, ok := st.(*ast.ExpressionStatement)
		if !ok {
			break
		}
		sl, ok := es.Expression.(*ast.StringLiteral)
		if !ok || sl.Value.String() != "use strict" {
			break
		}
		insertAt = int(st.Idx1()) - 1
		if insertAt < len(r.src) && r.src[insertAt] == ';' {
			insertAt++
		}
	}
	var preamble strings.Builder
	if len(decls) > 0 {
		preamble.WriteString(" let ")
		preamble.WriteString(strings.Join(decls, ", "))
		preamble.WriteString("; ")
	}
	if len(vars) > 0 {
		preamble.WriteString(" var ")
		preamble.WriteString(strings.Join(vars, ", "))
		preamble.WriteString("; ")
	}
	r.insertEditAt(editMark, insertAt, insertAt, preamble.String())
}

func (r *biRewriter) walkExprBodyWithPreamble(body *ast.ExpressionBody, decls []string) {
	r.walkExprBodyWithPreambleAndVars(body, decls, nil)
}

func (r *biRewriter) walkExprBodyWithPreambleAndVars(body *ast.ExpressionBody, decls []string, varNames *[]string) {
	if body == nil || r.err != nil {
		return
	}
	mark := len(r.edits)
	s, e := r.walkExpr(body.Expression)
	var vars []string
	if varNames != nil {
		vars = *varNames
	}
	if len(decls) == 0 && len(vars) == 0 {
		return
	}
	exprCode := r.render(s, e, mark)
	r.edits = r.edits[:mark]
	bs, be := int(body.Idx0())-1, int(body.Idx1())-1
	if bs < 0 || be < bs || bs > s || be < e {
		bs, be = s, e
	}
	// Expand around any outer parentheses wrapping an object-literal arrow body: () => ({ ... }).
	for {
		ls := bs - 1
		for ls >= 0 && (r.src[ls] == ' ' || r.src[ls] == '\t' || r.src[ls] == '\r' || r.src[ls] == '\n') {
			ls--
		}
		rs := r.skipWSAndCommentsFwd(be, len(r.src))
		if ls >= 0 && r.src[ls] == '(' && rs < len(r.src) && r.src[rs] == ')' {
			bs, be = ls, rs+1
			continue
		}
		break
	}
	var preamble strings.Builder
	preamble.WriteString("{ ")
	if len(decls) > 0 {
		preamble.WriteString("let ")
		preamble.WriteString(strings.Join(decls, ", "))
		preamble.WriteString("; ")
	}
	if len(vars) > 0 {
		preamble.WriteString("var ")
		preamble.WriteString(strings.Join(vars, ", "))
		preamble.WriteString("; ")
	}
	preamble.WriteString("return (")
	preamble.WriteString(exprCode)
	preamble.WriteString("); }")
	r.addEdit(bs, be, preamble.String())
}

func (r *biRewriter) walkForEachWithObjectRest(into ast.ForInto, source ast.Expression, body ast.Statement) {
	var preamble string
	switch it := into.(type) {
	case *ast.ForDeclaration:
		if patternHasObjectRest(it.Target) {
			var decls []string
			r.walkParamTargetWithObjectRest(it.Target, &decls)
			kw := "let "
			if it.IsConst {
				kw = "const "
			}
			preamble = kw + strings.Join(decls, ", ") + "; "
		} else {
			r.walkBindingPattern(it.Target)
		}
	case *ast.ForIntoExpression:
		if patternHasObjectRest(it.Expression) {
			tStart, tEnd := int(it.Expression.Idx0())-1, int(it.Expression.Idx1())-1
			tmp := r.nextTmp()
			var stmts []string
			r.formatRestTarget(it.Expression, tmp, false, &stmts)
			r.addEdit(tStart, tEnd, "let "+tmp)
			preamble = strings.Join(stmts, " ") + " "
		} else {
			r.walkAssignTarget(it.Expression)
		}
	case *ast.ForIntoVar:
		if it.Binding != nil {
			if patternHasObjectRest(it.Binding.Target) {
				var decls []string
				r.walkParamTargetWithObjectRest(it.Binding.Target, &decls)
				preamble = "var " + strings.Join(decls, ", ") + "; "
			} else {
				r.walkBindingPattern(it.Binding.Target)
			}
			r.walkExpr(it.Binding.Initializer)
		}
	}
	r.walkExpr(source)
	if preamble == "" {
		r.walkStmt(body)
		return
	}
	if blk, isBlk := body.(*ast.BlockStatement); isBlk {
		insertAt := int(blk.Idx0())
		r.addEdit(insertAt, insertAt, " "+preamble)
		r.walkStmts(blk.List)
		return
	}
	bMark := len(r.edits)
	bStart, bEnd := int(body.Idx0())-1, int(body.Idx1())-1
	r.walkStmt(body)
	bCode := r.render(bStart, bEnd, bMark)
	r.edits = r.edits[:bMark]
	r.addEdit(bStart, bEnd, "{ "+preamble+bCode+" }")
}

func (r *biRewriter) rewriteObjectRestAssign(n *ast.AssignExpression, rawStart, rawEnd int) (int, int) {
	if containsAwaitOrYield(n.Left) || containsAwaitOrYield(n.Right) {
		r.err = fmt.Errorf("await/yield in object rest assignment is not supported")
		return rawStart, rawEnd
	}
	rMark := len(r.edits)
	rStart, rEnd := r.walkExpr(n.Right)
	rhsCode := r.render(rStart, rEnd, rMark)
	r.edits = r.edits[:rMark]
	tmp := r.nextTmp()
	var stmts []string
	r.formatRestTarget(n.Left, tmp, false, &stmts)
	if r.err != nil {
		return rawStart, rawEnd
	}
	rewritten := "((" + tmp + ") => { " + strings.Join(stmts, " ") + " return " + tmp + "; })(" + rhsCode + ")"
	r.addEdit(rawStart, rawEnd, rewritten)
	return rawStart, rawEnd
}
