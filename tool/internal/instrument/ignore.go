// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/util"
)

// funcIgnored reports whether funcDecl has //otelc:ignore in the comment
// directly above it. Every rule leaves such a function unchanged: a rule that
// targets it, and a rule that matches a call or a literal in it, also in a
// function literal. A nil funcDecl, such as the enclosing function of code in
// a package-level declaration, is not ignored.
func funcIgnored(funcDecl *dst.FuncDecl) bool {
	return funcDecl != nil && ast.FuncLeadHasDirective(funcDecl, util.DirectiveIgnore)
}

// callIgnored reports whether //otelc:ignore opts out a call: above stmt, the
// statement that holds the call, or above the function that holds it.
func callIgnored(stmt dst.Stmt, enclosing callEnclosure) bool {
	return funcIgnored(enclosing.funcDecl) || ast.HasLeadingDirective(stmt, util.DirectiveIgnore)
}

// applyIgnoredFuncs makes each function with //otelc:ignore above it turn off
// hooks while it runs. This gives every call that the function makes the
// result of a //otelc:ignore comment above it. It reports whether it changed
// root.
//
// Hooks stay off until the function returns or panics, also in the functions
// it calls and in its deferred calls. Hooks are counted per goroutine (see
// runtime.HooksSuppressed), so a goroutine that the function starts, as in go
// f() or go func() {...}(), runs with hooks on, and so does a function literal
// that runs after the function returns. A function without a call of its own
// (see ast.FuncHasCall) is left alone. So are the functions of package
// runtime, which can run without a goroutine.
func (ip *instrumentPhase) applyIgnoredFuncs(root *dst.File) (bool, error) {
	if ip.isSuppressHooksPackage() {
		return false, nil
	}
	modified := false
	for _, decl := range root.Decls {
		funcDecl, ok := decl.(*dst.FuncDecl)
		if ok && funcIgnored(funcDecl) && ast.FuncHasCall(funcDecl) {
			funcDecl.Body.List = append(suppressFuncHooksStmts(), funcDecl.Body.List...)
			modified = true
		}
	}
	if !modified {
		return false, nil
	}
	if err := ip.ensureRuntimeLinknameDecl(root, suppressHooksLinkName, suppressHooksFuncName, false); err != nil {
		return false, err
	}
	if err := ip.ensureRuntimeLinknameDecl(root, unsuppressHooksLinkName, unsuppressHooksFuncName, false); err != nil {
		return false, err
	}
	return true, nil
}

// suppressFuncHooksStmts returns the statements that turn off hooks from the
// top of a function until it returns. The deferred call also runs when the
// function panics.
func suppressFuncHooksStmts() []dst.Stmt {
	return []dst.Stmt{
		ast.ExprStmt(ast.CallTo(suppressHooksLinkName, nil, nil)),
		ast.DeferStmt(ast.CallTo(unsuppressHooksLinkName, nil, nil)),
	}
}
