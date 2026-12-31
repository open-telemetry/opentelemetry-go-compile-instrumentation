// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"go/token"
	"slices"
	"strings"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// parseValueExpr parses a Go expression string by wrapping it as a var
// declaration and extracting the resulting expression node.
func parseValueExpr(exprSource string) (dst.Expr, error) {
	p := ast.NewAstParser()
	// Wrap as a valid package-level declaration so it can be parsed.
	snippet := "package main\nvar _ = " + exprSource
	file, err := p.ParseSource(snippet)
	if err != nil {
		return nil, err
	}
	genDecl := util.AssertType[*dst.GenDecl](file.Decls[0])
	valueSpec := util.AssertType[*dst.ValueSpec](genDecl.Specs[0])
	if len(valueSpec.Values) != 1 {
		return nil, ex.Newf("invalid value expression %q: expected 1 value, got %d", exprSource, len(valueSpec.Values))
	}
	return valueSpec.Values[0], nil
}

// applyDeclRule applies a declaration rule to the target file, modifying the
// matched named declaration (e.g., assigning a new value to a var or const).
func (ip *instrumentPhase) applyDeclRule(ctx context.Context, r *rule.InstDeclRule, root *dst.File) error {
	util.Assert(r.Replace != "" || r.Wrap != "", "decl rule must set replace or wrap")

	node := ast.FindNamedDecl(root, r.Identifier, r.Kind)
	if node == nil {
		return ex.Newf("can not find declaration %q (kind: %q)", r.Identifier, r.Kind)
	}

	spec, ok := node.(*dst.ValueSpec)
	if !ok {
		return ex.Newf("declaration %q (kind: %q) is not a var or const declaration", r.Identifier, r.Kind)
	}

	// One ValueSpec can declare several names (var a, b = 1, 2), and only the
	// name the rule targets may be rewritten.
	//
	// nameIdx is guaranteed non-negative: FindNamedDecl already selected this
	// spec via the identical name.Name == r.Identifier comparison, so the
	// targeted identifier is present in spec.Names by construction.
	nameIdx := slices.IndexFunc(spec.Names, func(name *dst.Ident) bool { return name.Name == r.Identifier })
	util.Assert(nameIdx >= 0, "matched spec must declare the targeted identifier")

	if err := rejectIotaCascade(root, spec, r.Identifier); err != nil {
		return err
	}

	// Validate and apply the rewrite before touching imports: a rule that
	// fails here (unparsable wrap/replace expression, tuple-valued
	// initializer) must not leave an import spec in root.Decls behind it.
	var (
		usedAliases map[string]bool
		err         error
	)
	if r.Wrap != "" {
		usedAliases, err = wrapDeclValueWithImports(spec, r.Wrap, nameIdx, r.Imports, ip.cloneWithPositions)
	} else {
		inheritedType := inheritedConstType(root, spec)
		usedAliases, err = replaceDeclValue(spec, r.Replace, nameIdx, r.Imports)
		if err == nil && inheritedType != nil {
			spec.Type = inheritedType
		}
	}
	if err != nil {
		return err
	}

	if err = ip.addRuleImports(ctx, root, selectedRuleImports(r.Imports, usedAliases), r.Name); err != nil {
		return err
	}

	ip.Debug("Apply decl rule", "rule", r)
	return nil
}

// rejectIotaCascade returns an error when rewriting spec's value would change
// what a later sibling ValueSpec in the same const block evaluates to. Within
// a parenthesized const declaration, a ValueSpec with no expression list
// textually substitutes the nearest preceding non-empty expression list (the
// Go spec's "Iota" section), so rewriting spec's value also changes every
// later spec that currently inherits it, with no indication in source that
// those constants depend on spec at all. The check is unconditional on the
// matched GenDecl's token, not on the rule's (optional) Kind field: a decl
// rule that omits kind still resolves to a const declaration via
// ast.FindNamedDecl's default branch, and the Go spec's implicit-repeat rule
// only applies to const, so a var's GenDecl is skipped here.
func rejectIotaCascade(root *dst.File, spec *dst.ValueSpec, identifier string) error {
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok {
			continue
		}
		specIdx := slices.Index(genDecl.Specs, dst.Spec(spec))
		if specIdx < 0 {
			continue
		}
		if genDecl.Tok != token.CONST {
			return nil
		}
		var cascaded []string
		for i := specIdx + 1; i < len(genDecl.Specs); i++ {
			sibling, isValueSpec := genDecl.Specs[i].(*dst.ValueSpec)
			if !isValueSpec || len(sibling.Values) > 0 {
				break
			}
			for _, name := range sibling.Names {
				cascaded = append(cascaded, name.Name)
			}
		}
		if len(cascaded) > 0 {
			return ex.Newf(
				"rewriting %q would also change the value of %s, which has no initializer "+
					"of its own and implicitly repeats %q's",
				identifier, strings.Join(cascaded, ", "), identifier,
			)
		}
		return nil
	}
	return nil
}

// inheritedConstType returns a copy of the type that spec implicitly repeats
// from the closest preceding const spec with an initializer, or nil when spec
// has its own initializer, is not a const, or repeats an untyped constant. Go
// repeats the type only together with the value, so a spec that is given its
// own value must also spell out the type to keep it.
func inheritedConstType(root *dst.File, spec *dst.ValueSpec) dst.Expr {
	if len(spec.Values) > 0 {
		return nil
	}
	for _, decl := range root.Decls {
		genDecl, ok := decl.(*dst.GenDecl)
		if !ok || genDecl.Tok != token.CONST {
			continue
		}
		specIdx := slices.Index(genDecl.Specs, dst.Spec(spec))
		if specIdx < 0 {
			continue
		}
		for _, prev := range slices.Backward(genDecl.Specs[:specIdx]) {
			prevSpec, isValueSpec := prev.(*dst.ValueSpec)
			if !isValueSpec || len(prevSpec.Values) == 0 {
				continue
			}
			if prevSpec.Type == nil {
				return nil
			}
			return util.AssertType[dst.Expr](dst.Clone(prevSpec.Type))
		}
	}
	return nil
}

// replaceDeclValue assigns the parsed replacement expression to the initializer
// of the name at nameIdx, leaving every sibling name in the spec untouched, and
// returns the rule import aliases referenced by the replacement expression.
func replaceDeclValue(
	spec *dst.ValueSpec, replace string, nameIdx int, ruleImports map[string]string,
) (map[string]bool, error) {
	expr, err := parseValueExpr(replace)
	if err != nil {
		return nil, err
	}

	switch {
	case len(spec.Values) == len(spec.Names):
		spec.Values[nameIdx] = util.AssertType[dst.Expr](dst.Clone(expr))
	case len(spec.Names) == 1 && len(spec.Values) == 0:
		// A single name with no initializer gains one: var X T -> var X T = expr.
		spec.Values = []dst.Expr{util.AssertType[dst.Expr](dst.Clone(expr))}
	default:
		return nil, declArityError(spec, nameIdx)
	}

	return injectedRuleAliases(ruleImports, expr), nil
}

// wrapDeclValue wraps the initializer of the name at nameIdx using the given
// template, leaving every sibling name in the spec untouched.
func wrapDeclValue(spec *dst.ValueSpec, templateStr string, nameIdx int) error {
	_, err := wrapDeclValueWithImports(spec, templateStr, nameIdx, nil, func(expr dst.Expr) dst.Expr {
		return util.AssertType[dst.Expr](dst.Clone(expr))
	})
	return err
}

// wrapDeclValueWithImports is wrapDeclValue that also returns the rule import
// aliases the wrapped expression uses. clone copies the wrapped expression:
// pass ip.cloneWithPositions so the source nodes it holds, such as a function
// literal, keep their positions for later rules.
func wrapDeclValueWithImports(
	spec *dst.ValueSpec, templateStr string, nameIdx int, ruleImports map[string]string,
	clone func(dst.Expr) dst.Expr,
) (map[string]bool, error) {
	if len(spec.Values) == 0 {
		return nil, ex.Newf(
			"wrap requires an existing initializer but the declaration has none",
		)
	}
	if len(spec.Values) != len(spec.Names) {
		return nil, declArityError(spec, nameIdx)
	}

	tmpl, err := newCallTemplate(templateStr)
	if err != nil {
		return nil, err
	}

	// Package-level var/const initializers have no enclosing function.
	wrapped, usedAliases, err := tmpl.compileExpression(spec.Values[nameIdx], callSite{}, nil, nil, ruleImports)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to wrap expression at index %d", nameIdx)
	}
	spec.Values[nameIdx] = clone(wrapped)

	return usedAliases, nil
}

// declArityError reports a declaration whose initializers cannot be attributed
// to individual names, such as a tuple-valued `var a, b = f()`. Rewriting one
// name there would change the shape of the declaration, so it is refused
// instead of guessed at.
func declArityError(spec *dst.ValueSpec, nameIdx int) error {
	return ex.Newf(
		"declaration %q declares %d names but has %d initializer(s); "+
			"rewriting a single name requires one initializer per name "+
			"(tuple-valued declarations such as `var a, b = f()` are not supported)",
		spec.Names[nameIdx].Name, len(spec.Names), len(spec.Values),
	)
}
