// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ast

import (
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
)

func TestCallTargetAndLiteralTarget(t *testing.T) {
	selector := func(ident *dst.Ident) *dst.SelectorExpr {
		return &dst.SelectorExpr{X: ident, Sel: dst.NewIdent("Target")}
	}
	qualified := selector(dst.NewIdent("pkg"))
	for _, tt := range []struct {
		name        string
		expr        dst.Expr
		wantPath    string
		wantCall    bool
		wantLiteral bool
	}{
		{name: "qualified", expr: qualified, wantPath: "example.com/pkg", wantCall: true, wantLiteral: true},
		{name: "single type argument", expr: &dst.IndexExpr{X: qualified, Index: dst.NewIdent("int")}, wantPath: "example.com/pkg", wantCall: true, wantLiteral: true},
		{name: "multiple type arguments", expr: &dst.IndexListExpr{X: qualified, Indices: []dst.Expr{dst.NewIdent("int"), dst.NewIdent("string")}}, wantPath: "example.com/pkg", wantCall: true, wantLiteral: true},
		{name: "resolved path", expr: selector(&dst.Ident{Name: "unknown", Path: "resolved/pkg"}), wantPath: "resolved/pkg", wantCall: true, wantLiteral: true},
		{name: "resolved path overrides alias", expr: selector(&dst.Ident{Name: "pkg", Path: "other/pkg"}), wantPath: "other/pkg", wantCall: true, wantLiteral: true},
		{name: "shadowed qualifier", expr: selector(&dst.Ident{Name: "pkg", Obj: &dst.Object{Kind: dst.Var}}), wantPath: "example.com/pkg", wantLiteral: true},
		{name: "shadowed resolved qualifier", expr: selector(&dst.Ident{Name: "pkg", Path: "resolved/pkg", Obj: &dst.Object{Kind: dst.Var}}), wantPath: "resolved/pkg", wantLiteral: true},
		{name: "unknown alias", expr: selector(dst.NewIdent("other"))},
		{name: "unqualified", expr: dst.NewIdent("Target")},
		{name: "chained selector", expr: &dst.SelectorExpr{X: qualified, Sel: dst.NewIdent("Target")}},
		{name: "call result qualifier", expr: &dst.SelectorExpr{X: &dst.CallExpr{Fun: dst.NewIdent("get")}, Sel: dst.NewIdent("Target")}},
		{name: "parenthesized", expr: &dst.ParenExpr{X: qualified}},
		{name: "nested instantiation", expr: &dst.IndexExpr{X: &dst.IndexExpr{X: qualified, Index: dst.NewIdent("int")}, Index: dst.NewIdent("string")}},
		{name: "slice type", expr: &dst.ArrayType{Elt: qualified}},
		{name: "pointer type", expr: &dst.StarExpr{X: qualified}},
		{name: "elided type"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			aliases := map[string]string{"pkg": "example.com/pkg"}
			callTarget, callOK := CallTarget(&dst.CallExpr{Fun: tt.expr}, aliases)
			assert.Equal(t, tt.wantCall, callOK)
			if tt.wantCall {
				assert.Equal(t, tt.wantPath, callTarget.ImportPath)
				assert.Equal(t, "Target", callTarget.Name)
			}
			litTarget, litOK := LiteralTarget(&dst.CompositeLit{Type: tt.expr}, aliases)
			assert.Equal(t, tt.wantLiteral, litOK)
			if tt.wantLiteral {
				assert.Equal(t, tt.wantPath, litTarget.ImportPath)
				assert.Equal(t, "Target", litTarget.Name)
			}
		})
	}
}

func TestCallTargetAndLiteralTargetWithoutAliases(t *testing.T) {
	for _, tt := range []struct{ name, path string }{{"no path", ""}, {"resolved path", "net/http"}} {
		t.Run(tt.name, func(t *testing.T) {
			expr := &dst.SelectorExpr{X: &dst.Ident{Name: "http", Path: tt.path}, Sel: dst.NewIdent("Get")}
			callTarget, callOK := CallTarget(&dst.CallExpr{Fun: expr}, nil)
			litTarget, litOK := LiteralTarget(&dst.CompositeLit{Type: expr}, nil)
			assert.Equal(t, tt.path != "", callOK)
			assert.Equal(t, callOK, litOK)
			assert.Equal(t, callTarget.ImportPath, litTarget.ImportPath)
			assert.Equal(t, callTarget.Name, litTarget.Name)
			if callOK {
				assert.Equal(t, tt.path, callTarget.ImportPath)
				assert.Equal(t, "Get", callTarget.Name)
			}
		})
	}
}
