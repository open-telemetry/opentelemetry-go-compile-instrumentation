// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func (ip *instrumentPhase) applyStructRule(ctx context.Context, rule *rule.InstStructRule, root *dst.File) error {
	typeSpec, structType := ast.FindStructTypeSpec(root, rule.Struct)
	if structType == nil {
		return ex.Newf("can not find struct %q (missing, or not a struct type)", rule.Struct)
	}

	existingFields := make(map[string]bool, len(structType.Fields.List))
	for _, f := range structType.Fields.List {
		if len(f.Names) == 0 {
			// Embedded field: its effective name is the type name itself.
			if name := embeddedFieldName(f.Type); name != "" && name != ast.IdentIgnore {
				existingFields[name] = true
			}
			continue
		}
		for _, name := range f.Names {
			if name.Name == ast.IdentIgnore {
				continue
			}
			existingFields[name.Name] = true
		}
	}

	injectedNodes := make([]dst.Node, 0, len(rule.NewField))
	for _, field := range rule.NewField {
		if field.Name != ast.IdentIgnore && existingFields[field.Name] {
			return ex.Newf("struct %q already has a field named %q", rule.Struct, field.Name)
		}
		typeExpr, err := parseGoTypeExpression(field.Type)
		if err != nil {
			return ex.Wrapf(err, "failed to parse type %q for field %q", field.Type, field.Name)
		}
		injectedNodes = append(injectedNodes, typeExpr)
		structType.Fields.List = append(structType.Fields.List, ast.Field(field.Name, typeExpr))
		if field.Name != ast.IdentIgnore {
			existingFields[field.Name] = true
		}
	}

	if err := ip.addStructFieldAccessors(rule, typeSpec, root); err != nil {
		return err
	}

	// Handle imports if specified in the rule
	usedAliases := injectedRuleAliases(rule.Imports, injectedNodes...)
	if err := ip.addRuleImports(ctx, root, selectedRuleImports(rule.Imports, usedAliases), rule.Name); err != nil {
		return err
	}

	ip.Debug("Apply struct rule", "rule", rule)
	return nil
}

// embeddedFieldName returns the field name Go derives for an embedded field,
// which is the type name with any pointer, package qualifier and type
// arguments removed (e.g. *pkg.Inner[T] embeds as "Inner").
func embeddedFieldName(typeExpr dst.Expr) string {
	if star, ok := typeExpr.(*dst.StarExpr); ok {
		typeExpr = star.X
	}
	switch e := typeExpr.(type) {
	case *dst.IndexExpr:
		typeExpr = e.X
	case *dst.IndexListExpr:
		typeExpr = e.X
	}
	switch e := typeExpr.(type) {
	case *dst.SelectorExpr:
		return e.Sel.Name
	case *dst.Ident:
		return e.Name
	default:
		return ""
	}
}

// addStructFieldAccessors adds a //go:linkname getter and setter for each new
// field that sets accessors. See "Field accessors for hooks" in docs/rules.md
// for how hooks link to them through util.LinknameSymbolPrefix.
func (ip *instrumentPhase) addStructFieldAccessors(
	r *rule.InstStructRule,
	typeSpec *dst.TypeSpec,
	root *dst.File,
) error {
	ip.target = root
	added := false
	for _, field := range r.NewField {
		if !field.Accessors {
			continue
		}
		// A generic function has no single symbol for //go:linkname to name:
		// the compiler only emits instantiations, so a hook could not link to
		// an accessor on a generic struct.
		if typeSpec.TypeParams != nil && len(typeSpec.TypeParams.List) > 0 {
			return ex.Newf("struct %q is generic, so otelc cannot add accessors for field %q", r.Struct, field.Name)
		}
		getter := rule.StructFieldGetterName(r.Struct, field.Name)
		setter := rule.StructFieldSetterName(r.Struct, field.Name)
		for _, name := range []string{getter, setter} {
			if ast.FindNamedDecl(root, name, "") != nil {
				return ex.Newf("cannot add accessor %s for field %q of struct %q: %s is already declared",
					name, field.Name, r.Struct, name)
			}
		}
		getterType, err := parseGoTypeExpression(field.Type)
		if err != nil {
			return ex.Wrapf(err, "failed to parse type %q for field %q", field.Type, field.Name)
		}
		setterType := util.AssertType[dst.Expr](dst.Clone(getterType))
		ip.addDecl(accessorDecl(getter,
			[]*dst.Field{ast.Field(accessorRecv, ast.DereferenceOf(ast.Ident(r.Struct)))},
			&dst.FieldList{List: []*dst.Field{{Type: getterType}}},
			ast.ReturnStmt(ast.Exprs(ast.SelectorExpr(ast.Ident(accessorRecv), field.Name))),
		))
		ip.addDecl(accessorDecl(setter,
			[]*dst.Field{
				ast.Field(accessorRecv, ast.DereferenceOf(ast.Ident(r.Struct))),
				ast.Field(accessorVal, setterType),
			},
			nil,
			ast.AssignStmt(ast.SelectorExpr(ast.Ident(accessorRecv), field.Name), ast.Ident(accessorVal)),
		))
		added = true
	}
	if added {
		ip.ensureUnsafeImport()
	}
	return nil
}

const (
	accessorRecv = "otelcRecv"
	accessorVal  = "otelcVal"
)

// accessorDecl builds a one-statement function marked with a one-argument
// //go:linkname, so the linker exports it under the package's symbol prefix.
func accessorDecl(name string, params []*dst.Field, results *dst.FieldList, stmt dst.Stmt) *dst.FuncDecl {
	return &dst.FuncDecl{
		Name: ast.Ident(name),
		Type: &dst.FuncType{
			Params:  &dst.FieldList{List: params},
			Results: results,
		},
		Body: ast.BlockStmts(stmt),
		Decs: dst.FuncDeclDecorations{
			NodeDecs: ast.LineComments("//go:linkname " + name),
		},
	}
}
