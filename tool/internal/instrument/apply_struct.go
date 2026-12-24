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

func (ip *instrumentPhase) matchingStructDecls(
	r *rule.InstStructRule,
	root *dst.File,
) ([]ast.StructDecl, error) {
	if !r.Struct.IsPattern() {
		typeSpec, structType := ast.FindStructTypeSpec(root, r.Struct.Name)
		if structType == nil {
			return nil, ex.Newf("can not find struct %q (missing, or not a struct type)", r.Struct.Name)
		}
		return []ast.StructDecl{{Spec: typeSpec, Type: structType}}, nil
	}
	decls := ast.FindStructTypeSpecs(root, r.Struct.Exported)
	filtered := make([]ast.StructDecl, 0, len(decls))
	for _, decl := range decls {
		if ast.IsGenericTypeSpec(decl.Spec) {
			ip.Debug("Skip generic struct for pattern rule", "rule", r, "struct", decl.Spec.Name.Name)
			continue
		}
		filtered = append(filtered, decl)
	}
	if !r.Struct.HasImplements() {
		return filtered, nil
	}
	return ip.fileTypes().filterStructsImplementing(filtered, r.Struct.Implements)
}

func (ip *instrumentPhase) applyStructRule(
	ctx context.Context,
	r *rule.InstStructRule,
	root *dst.File,
) ([]string, error) {
	decls, err := ip.matchingStructDecls(r, root)
	if err != nil {
		return nil, err
	}
	if len(decls) == 0 {
		ip.Debug("Skip struct rule, no matching structs in file", "rule", r, "file", ip.currentSourceFile)
		return nil, nil
	}

	declared := ast.TopLevelNames(root)
	matchedNames := make([]string, 0, len(decls))
	injectedNodes := make([]dst.Node, 0, len(r.NewField)*len(decls))
	for _, decl := range decls {
		nodes, applyErr := ip.applyStructFields(r, decl.Spec, decl.Type, root, declared)
		if applyErr != nil {
			return nil, applyErr
		}
		injectedNodes = append(injectedNodes, nodes...)
		matchedNames = append(matchedNames, decl.Spec.Name.Name)
	}

	usedAliases := injectedRuleAliases(r.Imports, injectedNodes...)
	if err = ip.addRuleImports(ctx, root, selectedRuleImports(r.Imports, usedAliases), r.Name); err != nil {
		return nil, err
	}

	ip.Debug("Apply struct rule", "rule", r, "structs", matchedNames)
	return matchedNames, nil
}

func (ip *instrumentPhase) applyStructFields(
	r *rule.InstStructRule,
	typeSpec *dst.TypeSpec,
	structType *dst.StructType,
	root *dst.File,
	declared map[string]bool,
) ([]dst.Node, error) {
	structName := typeSpec.Name.Name
	if structType.Fields == nil {
		structType.Fields = &dst.FieldList{}
	}
	existingFields := make(map[string]bool, len(structType.Fields.List))
	for _, f := range structType.Fields.List {
		if len(f.Names) == 0 {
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

	injectedNodes := make([]dst.Node, 0, len(r.NewField))
	for _, field := range r.NewField {
		if field.Name != ast.IdentIgnore && existingFields[field.Name] {
			return nil, ex.Newf("struct %q already has a field named %q", structName, field.Name)
		}
		typeExpr, err := parseGoTypeExpression(field.Type)
		if err != nil {
			return nil, ex.Wrapf(err, "failed to parse type %q for field %q", field.Type, field.Name)
		}
		injectedNodes = append(injectedNodes, typeExpr)
		structType.Fields.List = append(structType.Fields.List, ast.Field(field.Name, typeExpr))
		if field.Name != ast.IdentIgnore {
			existingFields[field.Name] = true
		}
	}

	if err := ip.addStructFieldAccessors(r, typeSpec, root, declared); err != nil {
		return nil, err
	}
	return injectedNodes, nil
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
	declared map[string]bool,
) error {
	ip.target = root
	structName := typeSpec.Name.Name
	added := false
	for _, field := range r.NewField {
		if !field.Accessors {
			continue
		}
		// A generic function has no single symbol for //go:linkname to name:
		// the compiler only emits instantiations, so a hook could not link to
		// an accessor on a generic struct.
		if ast.IsGenericTypeSpec(typeSpec) {
			return ex.Newf("struct %q is generic, so otelc cannot add accessors for field %q", structName, field.Name)
		}
		getter := rule.StructFieldGetterName(structName, field.Name)
		setter := rule.StructFieldSetterName(structName, field.Name)
		for _, name := range []string{getter, setter} {
			if declared[name] {
				return ex.Newf("cannot add accessor %s for field %q of struct %q: %s is already declared",
					name, field.Name, structName, name)
			}
		}
		getterType, err := parseGoTypeExpression(field.Type)
		if err != nil {
			return ex.Wrapf(err, "failed to parse type %q for field %q", field.Type, field.Name)
		}
		setterType := util.AssertType[dst.Expr](dst.Clone(getterType))
		ip.addDecl(accessorDecl(getter,
			[]*dst.Field{ast.Field(accessorRecv, ast.DereferenceOf(ast.Ident(structName)))},
			&dst.FieldList{List: []*dst.Field{{Type: getterType}}},
			ast.ReturnStmt(ast.Exprs(ast.SelectorExpr(ast.Ident(accessorRecv), field.Name))),
		))
		ip.addDecl(accessorDecl(setter,
			[]*dst.Field{
				ast.Field(accessorRecv, ast.DereferenceOf(ast.Ident(structName))),
				ast.Field(accessorVal, setterType),
			},
			nil,
			ast.AssignStmt(ast.SelectorExpr(ast.Ident(accessorRecv), field.Name), ast.Ident(accessorVal)),
		))
		declared[getter], declared[setter] = true, true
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
