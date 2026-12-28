// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

func (ip *instrumentPhase) applyVarRules(
	ctx context.Context,
	varRules []*rule.InstVarRule,
	pkgName string,
) error {
	if len(varRules) == 0 {
		return nil
	}
	if pkgName == "" {
		return ex.Newf("cannot resolve the package name for rule %q; refusing to expose variables", varRules[0].Name)
	}

	resolvedVars, contributors, err := collectUniqueResolvedVars(varRules)
	if err != nil {
		return err
	}
	if len(resolvedVars) == 0 {
		return nil
	}

	root, err := buildExposeVarsFile(pkgName, resolvedVars)
	if err != nil {
		return err
	}

	if err = ip.updateImportConfigForFile(ctx, root, contributors[0]); err != nil {
		return err
	}

	newFile := ip.addedFilePath("vars.go")
	if err = ast.WriteFile(newFile, root); err != nil {
		return ex.Wrapf(err, "writing expose_vars file %s", newFile)
	}
	ip.Debug("Apply expose_vars rules", "rules", contributors, "file", newFile)

	ip.addCompileArg(newFile)
	ip.keepForDebug(newFile)
	header := FormatGeneratedFileHeader(filepath.Base(newFile), contributors)
	ip.writeAddedSourceDiffForDebug(newFile, header)
	return nil
}

func collectUniqueResolvedVars(varRules []*rule.InstVarRule) ([]rule.ResolvedVar, []string, error) {
	seen := make(map[string]bool)
	var resolved []rule.ResolvedVar
	contributors := make([]string, 0, len(varRules))

	for _, vr := range varRules {
		if vr == nil {
			continue
		}
		if len(vr.ResolvedVars) == 0 {
			return nil, nil, ex.Newf("expose_vars rule %q has no resolved variables", vr.Name)
		}
		contributors = append(contributors, vr.Name)
		for _, rv := range vr.ResolvedVars {
			if seen[rv.Name] {
				continue
			}
			seen[rv.Name] = true
			resolved = append(resolved, rv)
		}
	}
	return resolved, contributors, nil
}

func buildExposeVarsFile(pkgName string, resolvedVars []rule.ResolvedVar) (*dst.File, error) {
	avoidNames := make(map[string]bool, len(resolvedVars))
	parsedTypes := make([]dst.Expr, len(resolvedVars))
	for i, rv := range resolvedVars {
		avoidNames[rv.Name] = true
		typeExpr, err := parseGoTypeExpression(rv.Type)
		if err != nil {
			return nil, ex.Wrapf(err, "failed to parse resolved type %q for var %q", rv.Type, rv.Name)
		}
		parsedTypes[i] = typeExpr
		collectTypeAvoidNames(typeExpr, rv.Imports, avoidNames)
	}

	pathToAlias := make(map[string]string)
	usedAliases := make(map[string]bool)
	nextIdx := 0
	assignAlias := func(impPath, preferredAlias string) string {
		if alias, ok := pathToAlias[impPath]; ok {
			return alias
		}
		if preferredAlias != "" && !avoidNames[preferredAlias] && !usedAliases[preferredAlias] {
			pathToAlias[impPath] = preferredAlias
			usedAliases[preferredAlias] = true
			return preferredAlias
		}
		for {
			alias := fmt.Sprintf("otelcVarImp%d", nextIdx)
			nextIdx++
			if !avoidNames[alias] && !usedAliases[alias] {
				pathToAlias[impPath] = alias
				usedAliases[alias] = true
				return alias
			}
		}
	}

	funcDecls := make([]dst.Decl, 0, len(resolvedVars))
	for i, rv := range resolvedVars {
		typeExpr := parsedTypes[i]
		if len(rv.Imports) > 0 {
			rewriteTypeImportAliases(typeExpr, rv.Imports, assignAlias)
		}
		getter := rule.VarGetterName(rv.Name)
		funcDecls = append(funcDecls, accessorDecl(
			getter,
			nil,
			&dst.FieldList{List: []*dst.Field{{Type: ast.DereferenceOf(typeExpr)}}},
			ast.ReturnStmt(ast.Exprs(ast.AddressOf(rv.Name))),
		))
	}

	decls := make([]dst.Decl, 0, len(pathToAlias)+1+len(funcDecls))
	for _, impPath := range slices.Sorted(maps.Keys(pathToAlias)) {
		decls = append(decls, ast.ImportDecl(pathToAlias[impPath], impPath))
	}
	if _, hasUnsafe := pathToAlias[unsafePackageName]; !hasUnsafe {
		decls = append(decls, ast.ImportDecl(ast.IdentIgnore, unsafePackageName))
	}
	decls = append(decls, funcDecls...)

	return &dst.File{
		Name:  ast.Ident(pkgName),
		Decls: decls,
	}, nil
}

func collectTypeAvoidNames(typeExpr dst.Expr, localImports map[string]string, avoid map[string]bool) {
	dst.Inspect(typeExpr, func(n dst.Node) bool {
		switch node := n.(type) {
		case *dst.Field:
			collectTypeAvoidNames(node.Type, localImports, avoid)
			return false
		case *dst.SelectorExpr:
			if ident, ok := node.X.(*dst.Ident); ok {
				if _, isImport := localImports[ident.Name]; isImport {
					return false
				}
			}
			collectTypeAvoidNames(node.X, localImports, avoid)
			return false
		case *dst.Ident:
			avoid[node.Name] = true
		}
		return true
	})
}

func rewriteTypeImportAliases(
	typeExpr dst.Expr,
	localImports map[string]string,
	assignAlias func(impPath, preferredAlias string) string,
) {
	dst.Inspect(typeExpr, func(n dst.Node) bool {
		sel, ok := n.(*dst.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*dst.Ident)
		if !ok {
			return true
		}
		if impPath, exists := localImports[ident.Name]; exists {
			ident.Name = assignAlias(impPath, ident.Name)
		}
		return true
	})
}
