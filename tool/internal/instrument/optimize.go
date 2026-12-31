// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"slices"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// -----------------------------------------------------------------------------
// Trampoline Optimization
//
// Since trampoline-jump-if and trampoline functions are performance-critical,
// we are trying to optimize them as much as possible. The standard form of
// trampoline-jump-if looks like
//
//	if ctx, skip := otel_trampoline_before(&arg); skip {
//	    otel_trampoline_after(ctx, &retval)
//	    return ...
//	} else {
//	    defer otel_trampoline_after(ctx, &retval)
//	    ...
//	}
//
// The obvious optimization opportunities are cases when Before or After hooks
// are not present. For the latter case, we can replace the defer statement to
// empty statement, you might argue that we can remove the whole else block, since
// there might be more than one trampoline-jump-if in the same function, they are
// nested in the else block, i.e.
//
//	if ctx, skip := otel_trampoline_before(&arg); skip {
//	    otel_trampoline_after(ctx, &retval)
//	    return ...
//	} else {
//	    ;
//	    ...
//	}
//
// For the former case, it's a bit more complicated. We need to manually construct
// HookContext on the fly and pass it to After trampoline defer call and rewrite
// the whole condition to always false. The corresponding code snippet is
//
//	if false {
//	    ;
//	} else {
//	    defer otel_trampoline_after(&HookContext{...}, &retval)
//	    ...
//	}
//
// The If skeleton should be kept as is, otherwise inlining of trampoline-jump-if
// will not work. During compiling, the DCE and SCCP passes will remove the whole
// then block. That's not the whole story. We can further optimize the tjump iff
// the Before hook does not use SkipCall. In this case, we can rewrite condition
// of trampoline-jump-if to always false, remove return statement in then block,
// they are memory-aware and may generate memory SSA values during compilation.
//
//	if ctx,_ := otel_trampoline_before(&arg); false {
//	    ;
//	} else {
//	    defer otel_trampoline_after(ctx, &retval)
//	    ...
//	}
//
// The compiler responsible for hoisting the initialization statement out of the
// if skeleton, and the dce and sccp passes will remove the whole then block. All
// these trampoline functions looks as if they are executed sequentially, i.e.
//
//	ctx,_ := otel_trampoline_before(&arg);
//	defer otel_trampoline_after(ctx, &retval)
//
// Note that this optimization pass is fragile as it really heavily depends on
// the structure of trampoline-jump-if and trampoline functions. Any change in
// tjump should be carefully examined.

// tJump describes a trampoline-jump-if optimization candidate
type tJump struct {
	target        *dst.FuncDecl      // Target function we are hooking on
	ifStmt        *dst.IfStmt        // Trampoline-jump-if statement
	rule          *rule.InstFuncRule // Rule associated with the trampoline-jump-if
	unusedContext bool               // Neither hook references its HookContext parameter
	beforeRetVals bool               // The Before trampoline also receives the return values
	typedContext  bool               // HookContextImpl keeps parameters and results in typed fields
}

func mustTJump(ifStmt *dst.IfStmt) {
	util.Assert(len(ifStmt.Decs.If) == 1, "must be a trampoline-jump-if")
	desc := ifStmt.Decs.If[0]
	util.Assert(desc == tJumpLabel, "must be a trampoline-jump-if")
}

func removeAfterTrampolineCall(tjump *tJump) error {
	ifStmt := tjump.ifStmt
	util.Assert(len(ifStmt.Body.List) > 0, "must have then block statements")
	util.AssertType[*dst.ExprStmt](ifStmt.Body.List[0])
	ifStmt.Body.List[0] = ast.EmptyStmt()

	elseBlock := util.AssertType[*dst.BlockStmt](ifStmt.Else)
	for i, stmt := range elseBlock.List {
		switch stmt.(type) {
		case *dst.DeferStmt:
			// Replace defer statement with an empty statement
			elseBlock.List[i] = ast.EmptyStmt()
		case *dst.IfStmt, *dst.EmptyStmt:
			// Expected statement type and do nothing
		default:
			util.ShouldNotReachHere()
		}
	}

	initStmt := util.AssertType[*dst.AssignStmt](ifStmt.Init)
	util.Assert(len(initStmt.Lhs) == 2, "must have two lhs")
	hookContextIdent := util.AssertType[*dst.Ident](initStmt.Lhs[0])
	ast.MakeUnusedIdent(hookContextIdent)
	return nil
}

// newHookContextImpl constructs the HookContextImpl structure literal that is
// passed to the After trampoline of a rule that has no Before hook.
//
// For a typed context the literal is empty: the After trampoline fills in the
// fields, and GetFuncName and GetPackageName return constants. The context of a
// generic target keeps the addresses of all arguments and return values, and
// both names, in fields. Only the Before trampoline sets those otherwise, and
// such a rule has none, so they are all set here.
func newHookContextImpl(targetFile *dst.File, tjump *tJump) dst.Expr {
	targetFunc := tjump.target
	structName := trampolineHookContextImplType + tjump.rule.Identity()
	if tjump.typedContext {
		return ast.StructLit(structName)
	}

	// Build params slice: []interface{}{&param1, &param2, ...}
	// Use createHookArgs to handle underscore parameters correctly
	paramNames := collectArguments(targetFunc, tjump.rule.Identity())
	paramExprs := createTrampArgs(paramNames)
	paramsSlice := ast.CompositeLit(
		ast.ArrayType(ast.InterfaceType()),
		paramExprs,
	)

	// Build returnVals slice: []interface{}{&retval1, &retval2, ...}
	returnExprs := make([]dst.Expr, 0)
	if targetFunc.Type.Results != nil {
		returnNames := collectReturnValues(targetFunc, tjump.rule.Identity())
		returnExprs = createTrampArgs(returnNames)
	}
	returnValsSlice := ast.CompositeLit(
		ast.ArrayType(ast.InterfaceType()),
		returnExprs,
	)

	// Build the struct literal:
	// &HookContextImpl{params:..., returnVals:..., funcName:..., packageName:...}
	return ast.StructLit(
		structName,
		ast.KeyValueExpr(trampolineParamsIdentifier, paramsSlice),
		ast.KeyValueExpr(trampolineReturnValsIdentifier, returnValsSlice),
		ast.KeyValueExpr(trampolineFuncNameIdentifier, ast.StringLit(targetFunc.Name.Name)),
		ast.KeyValueExpr(trampolinePackageNameIdentifier, ast.StringLit(targetFile.Name.Name)),
	)
}

func removeBeforeTrampolineCall(targetFile *dst.File, tjump *tJump) error {
	// Construct HookContext on the fly and pass to After trampoline defer call
	var hookContextExpr dst.Expr = ast.Nil()
	if !tjump.unusedContext {
		hookContextExpr = newHookContextImpl(targetFile, tjump)
	}
	// Find defer call to After and replace its call context with new one
	found := false
	block := util.AssertType[*dst.BlockStmt](tjump.ifStmt.Else)
	for _, stmt := range block.List {
		// Replace call context argument of defer statement to structure literal
		if deferStmt, ok := stmt.(*dst.DeferStmt); ok {
			args := deferStmt.Call.Args
			util.Assert(len(args) >= 1, "must have at least one argument")
			args[0] = hookContextExpr
			found = true
			break
		}
	}
	util.Assert(found, "defer statement not found")
	// Rewrite condition of trampoline-jump-if to always false and null out its
	// initialization statement and then block
	tjump.ifStmt.Init = nil
	tjump.ifStmt.Cond = ast.BoolFalse()
	tjump.ifStmt.Body = ast.Block(ast.EmptyStmt())
	// Remove generated Before trampoline function
	for i, decl := range targetFile.Decls {
		if funcDecl, ok := decl.(*dst.FuncDecl); ok {
			if funcDecl.Name.Name == makeName(tjump.rule, tjump.target, true) {
				targetFile.Decls = append(targetFile.Decls[:i], targetFile.Decls[i+1:]...)
				return nil
			}
		}
	}
	return ex.Newf("can not remove Before trampoline function")
}

func removeAfterTrampolineDecl(targetFile *dst.File, tjump *tJump) error {
	afterTrampolineName := makeName(tjump.rule, tjump.target, false)
	for i, decl := range targetFile.Decls {
		if funcDecl, ok := decl.(*dst.FuncDecl); ok {
			if funcDecl.Name.Name == afterTrampolineName {
				targetFile.Decls = append(targetFile.Decls[:i], targetFile.Decls[i+1:]...)
				return nil
			}
		}
	}
	return ex.Newf("can not remove After trampoline function")
}

// emptyUnusedHookContextMethods empties the bodies (not the declarations) of
// the return-value methods on tjump's HookContextImpl when there is no After
// hook to populate returnVals. These methods stay reachable through the
// HookContext interface from a Before hook. Without this, a target function
// with at least one return value crashes there today: GetReturnVal/
// SetReturnVal's generated case clauses index into the nil returnVals slice
// for any in-range idx, panicking with "index out of range" rather than
// returning a sane value, since the After trampoline that would populate
// returnVals never runs. This replaces those bodies with nil/no-op/0
// (matching what an out-of-range idx already returned), fixing the crash
// instead of papering over it, since a panic here would abort the Before
// hook partway through under the trampoline's recover, or crash the app
// outright if the context escaped it.
//
// Done in the optimize pass alongside the other no-After removals, so the
// decision stays with the rule.After == "" branch: generation always
// produces the full real method bodies first, since it has no per-rule
// knowledge of After yet, and only this pass (which does, via tjump.rule)
// empties the three that go unused.
//
// Generic targets keep their per-slot guards: rewriteHookContextMethods made
// the type-parameter slots of GetReturnVal and SetReturnVal panic,
// regardless of After, since they are unsupported for generics altogether
// (see #1252/#1173). Those panic clauses are kept; only the concrete-slot
// clauses are dropped, since they would index into the nil returnVals
// slice and panic with "index out of range" for any in-range idx. A dropped
// idx falls through the switch to the trailing return nil / empty body.
// GetReturnValCount is emptied to return 0 for generic and non-generic
// targets alike, since returnVals is never populated without an After
// hook.
func emptyUnusedHookContextMethods(targetFile *dst.File, tjump *tJump) error {
	structName := trampolineHookContextImplType + tjump.rule.Identity()

	var getReturnVal, setReturnVal, getReturnValCount *dst.FuncDecl
	found := 0
	for _, decl := range targetFile.Decls {
		funcDecl, ok := decl.(*dst.FuncDecl)
		if !ok || !ast.HasReceiver(funcDecl) {
			continue
		}
		starExpr, ok := funcDecl.Recv.List[0].Type.(*dst.StarExpr)
		if !ok {
			continue
		}
		recvIdent, ok := starExpr.X.(*dst.Ident)
		if !ok || recvIdent.Name != structName {
			continue
		}
		switch funcDecl.Name.Name {
		case trampolineGetReturnValName:
			getReturnVal = funcDecl
		case trampolineSetReturnValName:
			setReturnVal = funcDecl
		case trampolineGetReturnValCountName:
			getReturnValCount = funcDecl
		default:
			continue
		}
		found++
	}
	const expectedReturnValMethods = 3
	if found != expectedReturnValMethods {
		return ex.Newf("can not find unused HookContext methods for %s (found %d, expected %d)",
			structName, found, expectedReturnValMethods)
	}

	// returnVals is never populated without an After hook, so the count is
	// always 0, even for generic targets.
	getReturnValCount.Body = ast.Block(ast.ReturnStmt(ast.Exprs(ast.IntLit(0))))

	if findTargetGenericType(targetFile, tjump.target) != nil {
		// Generic target: keep the type-parameter panic clauses, drop the
		// concrete-slot clauses that would index into the nil returnVals.
		dropConcreteSlotClauses(getReturnVal)
		dropConcreteSlotClauses(setReturnVal)
		return nil
	}

	// Non-generic target: replace both bodies wholesale.
	getReturnVal.Body = ast.Block(ast.ReturnStmt(ast.Exprs(ast.Nil())))
	setReturnVal.Body = ast.BlockStmts()
	return nil
}

// dropConcreteSlotClauses removes the case clauses of the type-aware switch
// that starts method's body which do not panic, keeping only the ones
// rewriteReturnValMethods emits for type-parameter slots.
func dropConcreteSlotClauses(method *dst.FuncDecl) {
	switchStmt := util.AssertType[*dst.SwitchStmt](method.Body.List[0])
	kept := make([]dst.Stmt, 0, len(switchStmt.Body.List))
	for _, stmt := range switchStmt.Body.List {
		if isPanicClause(util.AssertType[*dst.CaseClause](stmt)) {
			kept = append(kept, stmt)
		}
	}
	switchStmt.Body.List = kept
}

// isPanicClause reports whether clause's body is exactly one panic call.
func isPanicClause(clause *dst.CaseClause) bool {
	if len(clause.Body) != 1 {
		return false
	}
	exprStmt, ok := clause.Body[0].(*dst.ExprStmt)
	if !ok {
		return false
	}
	call, ok := exprStmt.X.(*dst.CallExpr)
	if !ok {
		return false
	}
	ident, ok := call.Fun.(*dst.Ident)
	return ok && ident.Name == "panic"
}

// hookContextParam returns the name of the HookContext parameter of hookFunc,
// which is always its first one, or "" when the hook cannot refer to it.
func hookContextParam(hookFunc *dst.FuncDecl) string {
	if hookFunc.Type == nil || hookFunc.Type.Params == nil || len(hookFunc.Type.Params.List) == 0 {
		return ""
	}
	names := hookFunc.Type.Params.List[0].Names
	if len(names) == 0 || names[0].Name == ast.IdentIgnore {
		return ""
	}
	return names[0].Name
}

// usesContextMethod reports whether hookFunc selects method on its HookContext
// parameter. It matches the bare selector rather than requiring a CallExpr, so
// the method-value form (f := ctx.SetSkipCall) is caught too: contextEscapes
// treats it as a valid receiver use.
func usesContextMethod(hookFunc *dst.FuncDecl, method string) bool {
	param := hookContextParam(hookFunc)
	if param == "" {
		return false
	}
	found := false
	dst.Inspect(hookFunc, func(node dst.Node) bool {
		if found {
			return false
		}
		sel, isSel := node.(*dst.SelectorExpr)
		if !isSel {
			return true
		}
		id, isID := sel.X.(*dst.Ident)
		if isID && id.Name == param && sel.Sel.Name == method {
			found = true
			return false
		}
		return true
	})
	return found
}

// contextEscapes reports whether hookFunc uses its HookContext parameter for
// anything but selecting a method on it, such as passing it to a helper.
func contextEscapes(hookFunc *dst.FuncDecl) bool {
	param := hookContextParam(hookFunc)
	if param == "" {
		return false
	}
	escape := false
	dst.Inspect(hookFunc.Body, func(n dst.Node) bool {
		if escape {
			return false
		}
		switch n := n.(type) {
		case *dst.SelectorExpr:
			// Check if ictx is used as method receiver: ictx.Method()
			if id, ok := n.X.(*dst.Ident); ok && id.Name == param {
				// Valid usage.
				// Return false to stop visiting children, so we don't visit
				// the Ident "ictx", which would be caught by the case below.
				return false
			}
		case *dst.Ident:
			// If we encounter ictx here, it means it wasn't part of a method
			// call receiver (because we returned false above). So it is an
			// invalid usage.
			if n.Name == param {
				escape = true
				return false
			}
		}
		return true
	})
	return escape
}

// canFlattenTJump checks if the tjump can be safely flattened based on
// the hook function's usage of HookContext. Returns true if:
// 1. SetSkipCall is never called (so skip is always false)
// 2. The HookContext parameter is only used as a receiver for method calls
func canFlattenTJump(hookFunc *dst.FuncDecl) bool {
	return !usesContextMethod(hookFunc, trampolineSetSkipCallName) && !contextEscapes(hookFunc)
}

// mayReplaceCall checks if a Before hook may skip the target call and set the
// values it returns instead. A hook that passes its HookContext on can do both
// in a helper, so it counts as well.
func mayReplaceCall(hookFunc *dst.FuncDecl) bool {
	return contextEscapes(hookFunc) ||
		usesContextMethod(hookFunc, trampolineSetSkipCallName) &&
			usesContextMethod(hookFunc, trampolineSetReturnValName)
}

// flattenTJump transforms the trampoline-jump-if AST to a flattened form.
// It sets the condition to false and empties the then block, effectively
// converting the branching pattern to sequential execution.
func flattenTJump(tjump *tJump, removedOnExit bool) error {
	// The current standard tjump pattern is as follows:
	//
	// 	if ctx, skip := otel_trampoline_before(&arg); skip {
	// 		otel_trampoline_after(ctx, &retval)
	// 		return ...
	// 	} else {
	// 		defer otel_trampoline_after(ctx, &retval)
	// 		...
	// 	}
	//
	// A key optimization opportunity lies in "skip", which is highly likely to
	// be false. In this scenario, tjump can be optimized into the following form:
	//
	// 	ctx,_ := otel_trampoline_before(&arg);
	// 	defer otel_trampoline_after(ctx, &retval)
	//
	// Consider the following hook code
	//
	//	func hookFunc(ictx HookContext, arg1....) {
	// 		ictx.SetSkipCall()
	// 		passTo(ictx)
	// 		var escape interface{} = ictx
	//	}
	//
	// This optimization can be applied when the HookContext parameter meets these conditions:
	// 1. SetSkipCall is never called (so skip is always false)
	// 2. The HookContext is ONLY used as a receiver for method calls
	//
	// Allowed usage (optimization can proceed):
	//	func hookFunc(ictx HookContext, arg1....) {
	// 		ictx.GetParam(0)      // ✓ Method calls are allowed
	// 		ictx.SetParam(1, val) // ✓ Method calls are allowed
	//	}
	//
	// Disallowed usage (prevents optimization):
	//	func hookFunc(ictx HookContext, arg1....) {
	// 		ictx.SetSkipCall()           // ✗ SetSkipCall prevents optimization
	// 		passTo(ictx)                 // ✗ Cannot pass as argument
	// 		var escape interface{} = ictx // ✗ Cannot assign to variable
	// 		_ = ictx                     // ✗ Cannot use in any assignment
	//	}
	//
	// When both conditions are met, the HookContext doesn't escape and we can
	// safely flatten the trampoline-jump-if pattern, significantly boosting performance.
	// 1. If "SetSkipCall" string never appears in the Hook code,
	// 2. and HookContext parameter is never used for purposes other than method
	// calls (e.g. assignment, pass as args, etc.), then the HookContext parameter
	// does not escape, and the tjump represents a valid candidate for optimization.
	// This would significantly boost performance.
	ifStmt := tjump.ifStmt
	initStmt := util.AssertType[*dst.AssignStmt](ifStmt.Init)
	util.Assert(len(initStmt.Lhs) == 2, "must have two lhs")

	// Set condition to false and empty the then block
	ifStmt.Cond = ast.BoolFalse()
	ifStmt.Body = ast.Block(ast.EmptyStmt())

	if removedOnExit {
		// We removed the last reference to hook context after nulling out body
		// block, at this point, all lhs are unused, replace assignment to simple
		// function call
		ifStmt.Init = ast.ExprStmt(initStmt.Rhs[0])
	} else {
		// Otherwise, mark skipCall identifier as unused
		skipCallIdent := util.AssertType[*dst.Ident](initStmt.Lhs[1])
		ast.MakeUnusedIdent(skipCallIdent)
	}
	return nil
}

func stripTJumpLabel(tjump *tJump) {
	ifStmt := tjump.ifStmt
	ifStmt.Decs.If = nil
}

// omitUnusedContext marks tjump when no hook of its rule uses the hook
// context, and removes building the context from the rule's trampolines.
func (ip *instrumentPhase) omitUnusedContext(tjump *tJump) error {
	usesContext, err := ip.ruleUsesContext(tjump.rule)
	if err != nil {
		return err
	}
	tjump.unusedContext = !usesContext
	if !tjump.unusedContext {
		return nil
	}
	for _, before := range []bool{true, false} {
		name := makeName(tjump.rule, tjump.target, before)
		for _, decl := range ip.target.Decls {
			if fn, ok := decl.(*dst.FuncDecl); ok && fn.Name.Name == name {
				omitTrampolineContext(fn, before)
				if !before && tjump.typedContext && tjump.rule.After != "" {
					omitTypedAfterParams(tjump, fn)
				}
			}
		}
	}
	return nil
}

func omitTypedAfterParams(tjump *tJump, fn *dst.FuncDecl) {
	paramCount := len(findTargetParamType(tjump.target).List)
	fn.Type.Params.List = slices.Delete(fn.Type.Params.List, 1, 1+paramCount)
	dst.Inspect(tjump.ifStmt, func(n dst.Node) bool {
		call, ok := n.(*dst.CallExpr)
		if !ok {
			return true
		}
		if id, isIdent := call.Fun.(*dst.Ident); isIdent && id.Name == fn.Name.Name {
			call.Args = slices.Delete(call.Args, 1, 1+paramCount)
		}
		return true
	})
}

// removeAfterTrampoline removes the After trampoline of a rule that has no
// After hook: its deferred call, its declaration, and the HookContext methods
// that only it would have used, unless the Before hook uses them.
func (ip *instrumentPhase) removeAfterTrampoline(tjump *tJump) error {
	if err := removeAfterTrampolineCall(tjump); err != nil {
		return err
	}
	if err := removeAfterTrampolineDecl(ip.target, tjump); err != nil {
		return err
	}
	if tjump.beforeRetVals {
		return nil
	}
	return emptyUnusedHookContextMethods(ip.target, tjump)
}

func (ip *instrumentPhase) optimizeTJumps() error {
	for _, tjump := range ip.tjumps {
		mustTJump(tjump.ifStmt)
		// Strip the trampoline-jump-if anchor label as no longer needed
		stripTJumpLabel(tjump)

		if err := ip.omitUnusedContext(tjump); err != nil {
			return err
		}

		// No After hook present? Remove generated calls to After trampoline.
		// Why we don't remove the whole else block of trampoline-jump-if? Well,
		// because there might be more than one trampoline-jump-if in the same
		// function, they are nested in the else block. See findJumpPoint for
		// more details.
		removedOnExit := false
		rule := tjump.rule
		if rule.After == "" {
			if err := ip.removeAfterTrampoline(tjump); err != nil {
				return err
			}
			removedOnExit = true
		}

		// No Before hook present? Construct HookContext on the fly and pass it
		// to After trampoline defer call and rewrite the whole condition to
		// always false, then null out its initialization statement.
		if rule.Before == "" {
			err := removeBeforeTrampolineCall(ip.target, tjump)
			if err != nil {
				return err
			}
		}

		// No SkipCall used in Before hook? Rewrite cond of trampoline-jump-if
		// to always false, and remove return statement in then block, they are
		// memory aware and may generate memory SSA values during compilation.
		// This further simplifies the trampoline-jump-if and gives more chances
		// for optimization passes to kick in.
		if rule.Before != "" {
			hookFunc, err := ip.getHookFunc(tjump.rule, true)
			if err != nil {
				return err
			}
			if canFlattenTJump(hookFunc) {
				err1 := flattenTJump(tjump, removedOnExit)
				if err1 != nil {
					return err1
				}
			}
		}
	}
	return nil
}
