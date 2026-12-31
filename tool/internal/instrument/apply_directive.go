// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

// applyDirectiveRule finds all functions and function literals annotated with
// the directive, renders the template for each, and prepends the resulting Go
// statements into the function body. A function with //otelc:ignore above it,
// and a function literal inside one, is left alone. It reports whether any
// function was instrumented. It logs a warning for each directive comment that
// annotates no function.
func (ip *instrumentPhase) applyDirectiveRule(
	ctx context.Context,
	r *rule.InstDirectiveRule,
	root *dst.File,
) (bool, error) {
	// Match before mutating. The directive comment may appear anywhere in the
	// file without annotating a function, and the file is rewritten even
	// when no code is injected, so adding imports up front would leave the
	// rewritten file with an unused import.
	matches, err := ast.FindFuncsByDirective(root, r.Directive)
	if err != nil {
		return false, ex.Wrap(err)
	}
	ip.warnStrayDirectives(r, root)
	matches = ip.withoutIgnoredFuncs(r, matches)
	if len(matches) == 0 {
		return false, nil
	}
	tmpl, err := rule.ParseFuncTemplate(r.Template)
	if err != nil {
		return false, ex.Wrap(err)
	}

	imports := ip.importAliasMap(root)
	usedAliases := make(map[string]bool)

	for _, match := range matches {
		funcDecl, name := ip.directiveTarget(match)
		if err = requireFuncBody(r.Name, funcDecl); err != nil {
			return false, err
		}
		data := newFuncTemplateData(funcDecl, match.Args, imports, r.Identity(), root)
		if match.Lit != nil {
			if enclosing, ok := match.Enclosing.(*dst.FuncDecl); ok {
				data.scope = ast.NewTypeNameScope(enclosing, root)
			}
		}
		data.typeInfo = ip.fileTypes()
		stmts, ruleAliases, renderErr := renderFuncTemplateStmts(
			tmpl,
			data,
			r.Imports,
			func(e error) error { return ex.Wrapf(e, "rendering template for func %s", name) },
			func(e error) error { return ex.Wrapf(e, "parsing rendered template for func %s", name) },
		)
		if renderErr != nil {
			return false, renderErr
		}
		if err = checkDirectiveRuleAliases(ruleAliases, match, funcDecl); err != nil {
			return false, ex.Wrapf(err, "checking import aliases for func %s", name)
		}
		mergeNamesInto(usedAliases, ruleAliases)
		funcDecl.Body.List = append(stmts, funcDecl.Body.List...)
		ip.Debug("Apply directive rule", "rule", r, "func", name)
	}

	if importErr := ip.addRuleImports(
		ctx,
		root,
		selectedRuleImports(r.Imports, usedAliases),
		r.Name,
	); importErr != nil {
		return false, importErr
	}

	return true, nil
}

// withoutIgnoredFuncs returns matches without the functions that have
// //otelc:ignore above them and without the function literals inside such a
// function.
func (ip *instrumentPhase) withoutIgnoredFuncs(
	r *rule.InstDirectiveRule,
	matches []ast.FuncDirectiveMatch,
) []ast.FuncDirectiveMatch {
	kept := matches[:0]
	for _, match := range matches {
		funcDecl := match.Func
		if match.Lit != nil {
			funcDecl, _ = match.Enclosing.(*dst.FuncDecl)
		}
		if funcIgnored(funcDecl) {
			ip.ignoredMatches++
			ip.Debug("Skip directive rule due to //otelc:ignore", "rule", r.Name)
			continue
		}
		kept = append(kept, match)
	}
	return kept
}

// directiveTarget returns the function that match annotates, and its name
// for logs and errors. A function literal is returned as the view that
// funcLitDecl builds, and its name is "literal" with its position.
func (ip *instrumentPhase) directiveTarget(match ast.FuncDirectiveMatch) (*dst.FuncDecl, string) {
	if match.Lit == nil {
		return match.Func, match.Func.Name.Name
	}
	name := "literal"
	if pos := ip.position(match.Lit); pos != "" {
		name += " at " + pos
	}
	return funcLitDecl(match.Lit), name
}

// warnStrayDirectives logs a warning for each directive comment of r in root
// that annotates no function.
func (ip *instrumentPhase) warnStrayDirectives(r *rule.InstDirectiveRule, root *dst.File) {
	for _, node := range ast.FindStrayDirectives(root, r.Directive) {
		args := []any{"rule", r.Name, "directive", r.Directive}
		if pos := ip.position(node); pos != "" {
			args = append(args, "pos", pos)
		}
		ip.Warn("Ignoring directive comment that annotates no function", args...)
	}
}

// position returns the source position of node, or "" if it is not known.
func (ip *instrumentPhase) position(node dst.Node) string {
	if ip.parser == nil {
		return ""
	}
	pos := ip.parser.FindPosition(node)
	if !pos.IsValid() {
		return ""
	}
	return pos.String()
}

// renderDirective executes the template with the given data and returns the
// resulting Go source snippet.
func renderDirective(tmpl *rule.FuncTemplate, data *funcTemplateData) (string, error) {
	return tmpl.Execute(data)
}

// checkDirectiveRuleAliases reports an error when a local at the injection
// point of match shadows one of ruleAliases. The code is injected at the top
// of funcDecl, the function or the literal that holds the directive.
func checkDirectiveRuleAliases(
	ruleAliases map[string]bool,
	match ast.FuncDirectiveMatch,
	funcDecl *dst.FuncDecl,
) error {
	return checkFuncBodyRuleAliases(ruleAliases, funcDecl, match.Lit, match.Enclosing)
}

// checkLiteralRuleAliases is checkFuncBodyRuleAliases for funcDecl, the view
// of a function literal, with scope, the names in scope around the literal,
// already found.
func checkLiteralRuleAliases(ruleAliases map[string]bool, funcDecl *dst.FuncDecl, scope map[string]bool) error {
	if err := checkRuleAliasShadowing(ruleAliases, funcDecl); err != nil {
		return err
	}
	return reportRuleAliasConflict(ruleAliases, "a function literal", scope,
		"a parameter or local around the function literal")
}

// checkFuncBodyRuleAliases reports an error when a local shadows one of
// ruleAliases in code injected at the top of funcDecl. When funcDecl is the
// view of the function literal lit (see funcLitDecl), the names in scope
// around lit in its enclosing top-level declaration can also shadow it.
func checkFuncBodyRuleAliases(
	ruleAliases map[string]bool,
	funcDecl *dst.FuncDecl,
	lit *dst.FuncLit,
	enclosing dst.Decl,
) error {
	if err := checkRuleAliasShadowing(ruleAliases, funcDecl); err != nil {
		return err
	}
	if lit == nil {
		return nil
	}
	switch enclosing := enclosing.(type) {
	case *dst.FuncDecl:
		return checkRuleAliasShadowingAt(ruleAliases, enclosing, lit)
	case *dst.GenDecl:
		return checkRuleAliasShadowingInDecl(ruleAliases, enclosing, lit)
	}
	return nil
}
