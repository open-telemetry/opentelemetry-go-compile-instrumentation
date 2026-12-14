// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// hookUsesContext deliberately counts every matching identifier, including
// shadowed names, so uncertain uses retain the existing context path.
func hookUsesContext(hook *dst.FuncDecl) bool {
	if hook.Body == nil {
		return true
	}
	if hook.Type == nil || hook.Type.Params == nil || len(hook.Type.Params.List) == 0 {
		return true
	}
	names := hook.Type.Params.List[0].Names
	if len(names) == 0 || names[0].Name == "_" {
		return false
	}
	used := false
	dst.Inspect(hook.Body, func(n dst.Node) bool {
		if id, ok := n.(*dst.Ident); ok && id.Name == names[0].Name {
			used = true
		}
		return !used
	})
	return used
}

// ruleUsesContext reports whether a hook of r may use its context. A hook
// package can define a hook once per platform, in files with build
// constraints, and which of them is built is not known here. So every
// definition counts: the context is omitted only when none uses it.
func (ip *instrumentPhase) ruleUsesContext(r *rule.InstFuncRule) (bool, error) {
	files, err := hookPackageFiles(r)
	if err != nil {
		return true, err
	}
	for _, before := range []bool{true, false} {
		name := getHookFuncName(r, before)
		if name == "" {
			continue
		}
		found := false
		for _, file := range files {
			root, parseErr := ip.parseHookFileCached(file)
			if parseErr != nil {
				return true, parseErr
			}
			hook := ast.FindFuncDeclWithoutRecv(root, name)
			if hook == nil {
				continue
			}
			found = true
			if hookUsesContext(hook) {
				return true, nil
			}
		}
		if !found {
			return true, nil
		}
	}
	return false, nil
}

// omitTrampolineContext keeps the trampoline signature and panic guard while
// removing context construction and passing nil across the linkname boundary.
func omitTrampolineContext(fn *dst.FuncDecl, before bool) {
	fn.Body.List = omitContextStmts(fn.Body.List, before)
}

func omitContextStmts(list []dst.Stmt, before bool) []dst.Stmt {
	stmts := list[:0]
	for _, stmt := range list {
		if assign, ok := stmt.(*dst.AssignStmt); ok && referencesHookContext(assign) {
			continue
		}
		if ret, ok := stmt.(*dst.ReturnStmt); ok && before {
			ret.Results = []dst.Expr{ast.Nil(), ast.Ident("false")}
		}
		if deferStmt, ok := stmt.(*dst.DeferStmt); ok {
			if lit, isLit := deferStmt.Call.Fun.(*dst.FuncLit); isLit {
				lit.Body.List = omitContextStmts(lit.Body.List, false)
			}
		}
		dst.Inspect(stmt, func(n dst.Node) bool {
			if call, ok := n.(*dst.CallExpr); ok && len(call.Args) > 0 {
				if isHookContextIdent(call.Args[0]) {
					call.Args[0] = ast.Nil()
				}
			}
			return true
		})
		stmts = append(stmts, stmt)
	}
	return stmts
}

func referencesHookContext(assign *dst.AssignStmt) bool {
	found := false
	dst.Inspect(assign, func(n dst.Node) bool {
		if id, ok := n.(*dst.Ident); ok &&
			(id.Name == trampolineHookContextName || id.Name == typedAfterCtxIdentifier) {
			found = true
		}
		return !found
	})
	return found
}

// isHookContextIdent reports whether n is the trampoline's hook context variable.
func isHookContextIdent(n dst.Node) bool {
	id, ok := n.(*dst.Ident)
	return ok && id.Name == trampolineHookContextName
}
