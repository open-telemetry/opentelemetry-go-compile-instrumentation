// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"fmt"
	"strings"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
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

	if err := addStructFieldAccessors(rule, typeSpec, root); err != nil {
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

// addStructFieldAccessors adds a getter and a setter to root for every new
// field of r that asks for accessors. Each one carries a one-argument
// //go:linkname so that a hook package can pull it by its symbol name
// without the target package importing anything new. The symbol is
// util.LinknameSymbolPrefix(<import path>) + "." + <name>, not the raw import
// path: the toolchain escapes '.' in the last path element, so a raw path
// fails to link for packages such as gopkg.in/yaml.v3.
//
//	//go:linkname getState example.com/lib.otelcGet_Conn_otelState
//	func getState(c *lib.Conn) any
//
//	//go:linkname getNode gopkg.in/yaml%2ev3.otelcGet_Node_otelState
//	func getNode(n *yaml.Node) any
//
// The field's type is written out as the rule spells it, so the accessors
// need no imports beyond the ones the field itself needs.
func addStructFieldAccessors(r *rule.InstStructRule, typeSpec *dst.TypeSpec, root *dst.File) error {
	var src strings.Builder
	for _, field := range r.NewField {
		if !field.Accessors {
			continue
		}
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
		fmt.Fprintf(&src, `
//go:linkname %[1]s
func %[1]s(otelcRecv *%[3]s) %[4]s { return otelcRecv.%[5]s }

//go:linkname %[2]s
func %[2]s(otelcRecv *%[3]s, otelcVal %[4]s) { otelcRecv.%[5]s = otelcVal }
`, getter, setter, r.Struct, field.Type, field.Name)
	}
	if src.Len() == 0 {
		return nil
	}
	parsed, err := ast.NewAstParser().ParseSource("package " + root.Name.Name + "\n" + src.String())
	if err != nil {
		return ex.Wrapf(err, "generating field accessors for struct %q", r.Struct)
	}
	root.Decls = append(root.Decls, parsed.Decls...)
	ensureUnsafeImport(root)
	return nil
}
