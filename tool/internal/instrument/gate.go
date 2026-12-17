// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"fmt"
	"go/token"
	"go/types"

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
	return &dst.IfStmt{
		Cond: ip.hookGateExpr(tj.rule),
		Body: ast.Block(tj.ifStmt),
		Decs: dst.IfStmtDecorations{
			NodeDecs: dst.NodeDecs{
				Before: dst.NewLine,
			},
		},
	}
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
