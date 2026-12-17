// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"fmt"
	"go/token"
	"go/types"
	"strconv"

	"github.com/dave/dst"
	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	hookGateLinkPrefix = "otelc_gate_"
	hookDeclKindFunc   = "func"
)

// gateLinkName returns the package-local identifier bound via //go:linkname to
// varName in the hook package at path. Hashing path prevents collisions when two
// hook packages expose the same enable variable name.
func gateLinkName(path, varName string) string {
	return hookGateLinkPrefix + util.CRC32(path) + "_" + varName
}

// isRuleHookPackage reports whether the package currently being compiled is the
// hook package itself, in which case the enable variable is already in package
// scope without a //go:linkname alias.
func (ip *instrumentPhase) isRuleHookPackage(hookPath string) bool {
	return hookPath != "" && util.FindFlagValue(ip.compileArgs, "-p") == hookPath
}

func (ip *instrumentPhase) hookGateExpr(t *rule.InstFuncRule) dst.Expr {
	if ip.isRuleHookPackage(t.Path) {
		return ast.Ident(t.EnableVar)
	}
	return ast.Ident(gateLinkName(t.Path, t.EnableVar))
}

// validateHookGateVar checks that t.EnableVar names a package-level bool
// variable in t.ResolvedPath so invalid rule configs fail at instrument time
// rather than failing Go compilation or linking with cryptic errors.
func (ip *instrumentPhase) validateHookGateVar(ctx context.Context, t *rule.InstFuncRule) error {
	if t.EnableVar == "" {
		return nil
	}
	hookFiles, err := hookPackageFiles(t)
	if err != nil {
		return err
	}
	if pkgInfo := ip.getHookPackageGoTypes(ctx, t, nil); pkgInfo != nil && pkgInfo.pkg != nil {
		return validateHookGateVarFromTypes(pkgInfo.pkg, t)
	}
	return ip.validateHookGateVarFromAST(hookFiles, t)
}

func validateHookGateVarFromTypes(pkg *types.Package, t *rule.InstFuncRule) error {
	obj := pkg.Scope().Lookup(t.EnableVar)
	if obj == nil {
		return ex.Newf("enable_var %q not found in hook package %s", t.EnableVar, t.ResolvedPath)
	}
	varObj, ok := obj.(*types.Var)
	if !ok {
		return ex.Newf("enable_var %q in %s must be a package-level bool variable, found %s",
			t.EnableVar, t.ResolvedPath, gateObjectKind(obj))
	}
	if !types.Identical(varObj.Type(), types.Typ[types.Bool]) {
		typeDesc := types.TypeString(varObj.Type(), func(p *types.Package) string {
			return p.Name()
		})
		return ex.Newf("enable_var %q in %s must have type bool, got %s",
			t.EnableVar, t.ResolvedPath, typeDesc)
	}
	return nil
}

func gateObjectKind(obj types.Object) string {
	switch obj.(type) {
	case *types.Func:
		return hookDeclKindFunc
	case *types.Const:
		return "const"
	case *types.TypeName:
		return "type"
	default:
		return "non-variable declaration"
	}
}

func (ip *instrumentPhase) validateHookGateVarFromAST(hookFiles []string, t *rule.InstFuncRule) error {
	var (
		foundSpec    *dst.ValueSpec
		foundIdx     int
		foundFile    string
		wrongKind    string
		wrongFile    string
		boolShadowed bool
	)
	for _, file := range hookFiles {
		hookRoot, parseErr := ip.parseHookFileCached(file)
		if parseErr != nil {
			return parseErr
		}
		if ast.FindNamedDecl(hookRoot, "bool", "type") != nil {
			boolShadowed = true
		}
		if foundSpec == nil {
			if spec, idx := findPackageVarSpec(hookRoot, t.EnableVar); spec != nil {
				foundSpec = spec
				foundIdx = idx
				foundFile = file
				continue
			}
			if wrongKind == "" {
				for _, kind := range []string{hookDeclKindFunc, "const", "type"} {
					if ast.FindNamedDecl(hookRoot, t.EnableVar, kind) != nil {
						wrongKind = kind
						wrongFile = file
						break
					}
				}
			}
		}
	}
	if foundSpec != nil {
		if ok, desc := isBoolVarSpec(foundSpec, foundIdx, boolShadowed); !ok {
			return ex.Newf("enable_var %q in %s must have type bool, got %s", t.EnableVar, foundFile, desc)
		}
		return nil
	}
	if wrongKind != "" {
		return ex.Newf("enable_var %q in %s must be a package-level bool variable, found %s",
			t.EnableVar, wrongFile, wrongKind)
	}
	return ex.Newf("enable_var %q not found in hook package %s", t.EnableVar, t.ResolvedPath)
}

func findPackageVarSpec(root *dst.File, name string) (*dst.ValueSpec, int) {
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.VAR {
			continue
		}
		for _, s := range genDecl.Specs {
			spec, okSpec := s.(*dst.ValueSpec)
			if !okSpec {
				continue
			}
			for i, ident := range spec.Names {
				if ident.Name == name {
					return spec, i
				}
			}
		}
	}
	return nil, -1
}

func isBoolVarSpec(spec *dst.ValueSpec, nameIdx int, boolShadowed bool) (bool, string) {
	if spec.Type != nil {
		if ident, ok := spec.Type.(*dst.Ident); ok && ident.Name == "bool" {
			if boolShadowed {
				return false, "shadowed bool type"
			}
			return true, ""
		}
		return false, exprTypeDesc(spec.Type)
	}
	if nameIdx >= 0 && nameIdx < len(spec.Values) {
		if ident, ok := spec.Values[nameIdx].(*dst.Ident); ok && (ident.Name == "true" || ident.Name == "false") {
			return true, ""
		}
	}
	return false, "inferred non-bool expression (declare explicit bool type)"
}

func exprTypeDesc(expr dst.Expr) string {
	switch t := expr.(type) {
	case *dst.Ident:
		return t.Name
	case *dst.SelectorExpr:
		if pkg, ok := t.X.(*dst.Ident); ok {
			return pkg.Name + "." + t.Sel.Name
		}
		return t.Sel.Name
	case *dst.StarExpr:
		return "*" + exprTypeDesc(t.X)
	case *dst.ArrayType:
		return "[]" + exprTypeDesc(t.Elt)
	default:
		return "non-bool type"
	}
}

// addHookGateDecl emits a package-scoped //go:linkname bool alias pointing to
// t.EnableVar in t.Path when t.EnableVar is set. Must be called after generated
// trampoline declarations so markLineDirectives stays in lineGenerated state.
func (ip *instrumentPhase) addHookGateDecl(t *rule.InstFuncRule) error {
	if t.EnableVar == "" || ip.isRuleHookPackage(t.Path) {
		return nil
	}
	gateName := gateLinkName(t.Path, t.EnableVar)
	if ip.emittedHookDecls == nil {
		ip.emittedHookDecls = make(map[string]struct{})
	}
	if _, seen := ip.emittedHookDecls[gateName]; seen {
		return nil
	}
	if ast.FindNamedDecl(ip.target, gateName, "var") != nil {
		ip.emittedHookDecls[gateName] = struct{}{}
		return nil
	}
	ip.ensureUnsafeImport()
	varDecl := &dst.GenDecl{
		Tok: token.VAR,
		Specs: []dst.Spec{
			&dst.ValueSpec{
				Names: []*dst.Ident{ast.Ident(gateName)},
				Type:  ast.Ident("bool"),
			},
		},
		Decs: dst.GenDeclDecorations{
			NodeDecs: ast.LineComments(
				fmt.Sprintf("//go:linkname %s %s.%s", gateName, util.LinknameSymbolPrefix(t.Path), t.EnableVar),
			),
		},
	}
	ip.addDecl(varDecl)
	ip.emittedHookDecls[gateName] = struct{}{}
	return nil
}

// applyHookGates wraps gated trampoline jumps in an inline `if <gate> { ... }`
// guard after optimizeTJumps finishes. Whenever a target function has at least
// one gated rule, sibling jumps on that function are hoisted out of nested Else
// chains into sequential body statements so disabling one rule never bypasses
// independent rules on the same function.
func (ip *instrumentPhase) applyHookGates() {
	hasGate := false
	for _, tj := range ip.tjumps {
		if tj.rule != nil && tj.rule.EnableVar != "" {
			hasGate = true
			break
		}
	}
	if !hasGate {
		return
	}

	var orderedTargets []*dst.FuncDecl
	byTarget := make(map[*dst.FuncDecl][]*tJump)
	for _, tj := range ip.tjumps {
		if _, exists := byTarget[tj.target]; !exists {
			orderedTargets = append(orderedTargets, tj.target)
		}
		byTarget[tj.target] = append(byTarget[tj.target], tj)
	}

	for _, targetFunc := range orderedTargets {
		tjumps := byTarget[targetFunc]
		targetHasGate := false
		for _, tj := range tjumps {
			if tj.rule != nil && tj.rule.EnableVar != "" {
				targetHasGate = true
				break
			}
		}
		if !targetHasGate {
			continue
		}
		ip.rewriteTargetFunctionGates(targetFunc, tjumps)
	}
}

func (ip *instrumentPhase) rewriteTargetFunctionGates(targetFunc *dst.FuncDecl, tjumps []*tJump) {
	if len(tjumps) == 0 || targetFunc.Body == nil {
		return
	}
	if len(tjumps) == 1 {
		tj := tjumps[0]
		replaceStmtInBlock(targetFunc.Body, tj.ifStmt, ip.wrapTJumpWithGate(tj))
		return
	}

	// Hoist nested child tjumps out of preceding tjumps' Else blocks in order,
	// preserving entry execution order and defer LIFO semantics while letting
	// each rule's gate act independently.
	hoisted := make([]dst.Stmt, 0, len(tjumps))
	rootStmt := tjumps[0].ifStmt
	hoisted = append(hoisted, ip.wrapTJumpWithGate(tjumps[0]))

	for i := 1; i < len(tjumps); i++ {
		child := tjumps[i]
		detached := false
		for _, prev := range tjumps[:i] {
			if detachChildTJump(prev.ifStmt, child.ifStmt) {
				detached = true
				break
			}
		}
		if detached {
			hoisted = append(hoisted, ip.wrapTJumpWithGate(child))
			continue
		}
		// Fallback if a child tjump was not nested inside an earlier Else block.
		replaceStmtInBlock(targetFunc.Body, child.ifStmt, ip.wrapTJumpWithGate(child))
	}

	replaceStmtWithSliceInBlock(targetFunc.Body, rootStmt, hoisted)
}

func (ip *instrumentPhase) wrapTJumpWithGate(tj *tJump) dst.Stmt {
	if tj.rule == nil || tj.rule.EnableVar == "" {
		return tj.ifStmt
	}
	preStmts := scopeGatedTJumpAddrs(tj.ifStmt, tj.rule.Identity())
	bodyList := make([]dst.Stmt, 0, len(preStmts)+1)
	bodyList = append(bodyList, preStmts...)
	bodyList = append(bodyList, tj.ifStmt)
	return &dst.IfStmt{
		Cond: ip.hookGateExpr(tj.rule),
		Body: &dst.BlockStmt{List: bodyList},
		Decs: dst.IfStmtDecorations{
			NodeDecs: dst.NodeDecs{
				Before: dst.NewLine,
			},
		},
	}
}

type scopedAddrCopy struct {
	orig string
	copy string
}

// scopeGatedTJumpAddrs replaces &param / &retVal operands inside a gated tJump
// with block-scoped copies so Go's escape analyzer keeps outer parameters and
// return slots on the stack when the gate variable is false at runtime.
func scopeGatedTJumpAddrs(ifStmt *dst.IfStmt, ruleID string) []dst.Stmt {
	preStmts := scopeGatedBeforeInit(ifStmt, ruleID)

	if ifStmt.Body != nil {
		scopeGatedSkipAfter(ifStmt.Body, "_otelcGateSkipRet_"+ruleID+"_")
	}
	if elseBlock, okElse := ifStmt.Else.(*dst.BlockStmt); okElse {
		paramDecls := scopeGatedElseDefer(elseBlock, ruleID)
		preStmts = append(preStmts, paramDecls...)
	}
	return preStmts
}

func scopeGatedBeforeInit(ifStmt *dst.IfStmt, ruleID string) []dst.Stmt {
	beforeAssign, ok := ifStmt.Init.(*dst.AssignStmt)
	if !ok || len(beforeAssign.Rhs) != 1 {
		return nil
	}
	call, isCall := beforeAssign.Rhs[0].(*dst.CallExpr)
	if !isCall {
		return nil
	}
	copies, decls := copyAddressOperands(call.Args, "_otelcGateArg_"+ruleID+"_")
	if len(copies) == 0 {
		return decls
	}
	ifStmt.Body.List = append(assignCopiesBack(copies), ifStmt.Body.List...)
	if elseBlock, okElse := ifStmt.Else.(*dst.BlockStmt); okElse {
		elseBlock.List = append(assignCopiesBack(copies), elseBlock.List...)
	}
	return decls
}

func scopeGatedSkipAfter(body *dst.BlockStmt, prefix string) {
	for i, stmt := range body.List {
		exprStmt, ok := stmt.(*dst.ExprStmt)
		if !ok {
			continue
		}
		call, ok := exprStmt.X.(*dst.CallExpr)
		if !ok || len(call.Args) <= 1 {
			continue
		}
		copies, decls := copyAddressOperands(call.Args[1:], prefix)
		if len(copies) == 0 {
			continue
		}
		replacement := make([]dst.Stmt, 0, len(decls)+1+len(copies))
		replacement = append(replacement, decls...)
		replacement = append(replacement, stmt)
		replacement = append(replacement, assignCopiesBack(copies)...)
		body.List = replaceOneStmtWithSlice(body.List, i, replacement)
		return
	}
}

func scopeGatedElseDefer(elseBlock *dst.BlockStmt, ruleID string) []dst.Stmt {
	var paramDecls []dst.Stmt
	for i, stmt := range elseBlock.List {
		deferStmt, ok := stmt.(*dst.DeferStmt)
		if !ok || len(deferStmt.Call.Args) == 0 {
			continue
		}
		if ctxLit, isLit := unwrapHookContextComposite(deferStmt.Call.Args[0]); isLit {
			paramDecls = scopeHookCtxFieldAddrs(ctxLit, trampolineParamsIdentifier, "_otelcGateCtxArg_"+ruleID+"_")
		}
		retCopies, retDecls := copyAddressOperands(deferStmt.Call.Args[1:], "_otelcGateRet_"+ruleID+"_")
		if len(retCopies) == 0 {
			break
		}
		if ctxLit, isLit := unwrapHookContextComposite(deferStmt.Call.Args[0]); isLit {
			rewriteHookCtxRetAddrs(ctxLit, retCopies)
		}
		closureBody := make([]dst.Stmt, 0, len(retDecls)+1+len(retCopies))
		closureBody = append(closureBody, retDecls...)
		closureBody = append(closureBody, ast.ExprStmt(deferStmt.Call))
		closureBody = append(closureBody, assignCopiesBack(retCopies)...)
		elseBlock.List[i] = &dst.DeferStmt{
			Call: &dst.CallExpr{
				Fun: &dst.FuncLit{
					Type: &dst.FuncType{},
					Body: &dst.BlockStmt{List: closureBody},
				},
			},
		}
		break
	}
	return paramDecls
}

func copyAddressOperands(args []dst.Expr, prefix string) ([]scopedAddrCopy, []dst.Stmt) {
	var copies []scopedAddrCopy
	var decls []dst.Stmt
	for i, arg := range args {
		unary, ok := arg.(*dst.UnaryExpr)
		if !ok || unary.Op != token.AND {
			continue
		}
		ident, ok := unary.X.(*dst.Ident)
		if !ok {
			continue
		}
		copyName := prefix + strconv.Itoa(i)
		unary.X = ast.Ident(copyName)
		copies = append(copies, scopedAddrCopy{orig: ident.Name, copy: copyName})
		decls = append(decls, ast.DefineStmts(ast.Exprs(ast.Ident(copyName)), ast.Exprs(ast.Ident(ident.Name))))
	}
	return copies, decls
}

func assignCopiesBack(copies []scopedAddrCopy) []dst.Stmt {
	out := make([]dst.Stmt, 0, len(copies))
	for _, c := range copies {
		out = append(out, ast.AssignStmt(ast.Ident(c.orig), ast.Ident(c.copy)))
	}
	return out
}

func unwrapHookContextComposite(expr dst.Expr) (*dst.CompositeLit, bool) {
	unary, ok := expr.(*dst.UnaryExpr)
	if !ok || unary.Op != token.AND {
		return nil, false
	}
	lit, ok := unary.X.(*dst.CompositeLit)
	return lit, ok
}

func findHookCtxSliceLit(ctxLit *dst.CompositeLit, fieldName string) (*dst.CompositeLit, bool) {
	for _, elt := range ctxLit.Elts {
		kv, ok := elt.(*dst.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*dst.Ident)
		if !ok || key.Name != fieldName {
			continue
		}
		sliceLit, ok := kv.Value.(*dst.CompositeLit)
		return sliceLit, ok
	}
	return nil, false
}

func scopeHookCtxFieldAddrs(ctxLit *dst.CompositeLit, fieldName, prefix string) []dst.Stmt {
	sliceLit, ok := findHookCtxSliceLit(ctxLit, fieldName)
	if !ok {
		return nil
	}
	_, decls := copyAddressOperands(sliceLit.Elts, prefix)
	return decls
}

func rewriteHookCtxRetAddrs(ctxLit *dst.CompositeLit, retCopies []scopedAddrCopy) {
	sliceLit, ok := findHookCtxSliceLit(ctxLit, trampolineReturnValsIdentifier)
	if !ok {
		return
	}
	byOrig := make(map[string]string, len(retCopies))
	for _, c := range retCopies {
		byOrig[c.orig] = c.copy
	}
	for _, elt := range sliceLit.Elts {
		unary, isUnary := elt.(*dst.UnaryExpr)
		if !isUnary || unary.Op != token.AND {
			continue
		}
		ident, isIdent := unary.X.(*dst.Ident)
		if !isIdent {
			continue
		}
		if copyName, exists := byOrig[ident.Name]; exists {
			unary.X = ast.Ident(copyName)
		}
	}
}

func replaceOneStmtWithSlice(list []dst.Stmt, idx int, replacement []dst.Stmt) []dst.Stmt {
	out := make([]dst.Stmt, 0, len(list)-1+len(replacement))
	out = append(out, list[:idx]...)
	out = append(out, replacement...)
	out = append(out, list[idx+1:]...)
	return out
}

func detachChildTJump(parentIf, childIf *dst.IfStmt) bool {
	elseBlock, ok := parentIf.Else.(*dst.BlockStmt)
	if !ok {
		return false
	}
	for idx, stmt := range elseBlock.List {
		if stmt != childIf {
			continue
		}
		start := idx
		if idx > 0 {
			if _, isEmpty := elseBlock.List[idx-1].(*dst.EmptyStmt); isEmpty {
				start = idx - 1
			}
		}
		elseBlock.List = append(elseBlock.List[:start], elseBlock.List[idx+1:]...)
		return true
	}
	return false
}

func replaceStmtInBlock(block *dst.BlockStmt, target, replacement dst.Stmt) {
	for i, stmt := range block.List {
		if stmt == target {
			block.List[i] = replacement
			return
		}
	}
}

func replaceStmtWithSliceInBlock(block *dst.BlockStmt, target dst.Stmt, replacements []dst.Stmt) {
	for i, stmt := range block.List {
		if stmt != target {
			continue
		}
		out := make([]dst.Stmt, 0, len(block.List)-1+len(replacements))
		out = append(out, block.List[:i]...)
		out = append(out, replacements...)
		out = append(out, block.List[i+1:]...)
		block.List = out
		return
	}
}
