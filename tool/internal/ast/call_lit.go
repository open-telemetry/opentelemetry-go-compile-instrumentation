// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ast

import "github.com/dave/dst"

// QualifiedTarget identifies a package-qualified function or type reference.
type QualifiedTarget struct {
	ImportPath string
	Name       string
}

// CallTarget returns the import path and function name of a qualified call.
// Explicit type arguments are ignored. A shadowed package identifier does not
// match. Shadow detection needs an object-resolved tree. Trees parsed with
// ParseBytesFast or ParseFileFast have no objects, so shadowed calls match.
func CallTarget(call *dst.CallExpr, aliases map[string]string) (QualifiedTarget, bool) {
	return qualifiedTarget(call.Fun, aliases, true)
}

// LiteralTarget returns the import path and type name of a qualified composite
// literal, including the literal in &pkg.Type{}. Explicit type arguments are
// ignored. A literal with an elided type does not match. Shadowed identifiers
// are not rejected, because a shadowed package name cannot name a type.
func LiteralTarget(lit *dst.CompositeLit, aliases map[string]string) (QualifiedTarget, bool) {
	return qualifiedTarget(lit.Type, aliases, false)
}

func qualifiedTarget(expr dst.Expr, aliases map[string]string, rejectShadowed bool) (QualifiedTarget, bool) {
	sel, ok := WithoutTypeArguments(expr).(*dst.SelectorExpr)
	if !ok {
		return QualifiedTarget{}, false
	}
	ident, ok := sel.X.(*dst.Ident)
	if !ok || (rejectShadowed && ident.Obj != nil) {
		return QualifiedTarget{}, false
	}
	if ident.Path != "" {
		return QualifiedTarget{ImportPath: ident.Path, Name: sel.Sel.Name}, true
	}
	path, ok := aliases[ident.Name]
	if !ok {
		return QualifiedTarget{}, false
	}
	return QualifiedTarget{ImportPath: path, Name: sel.Sel.Name}, true
}
