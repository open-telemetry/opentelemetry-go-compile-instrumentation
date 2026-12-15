// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"go/token"
	"slices"

	"github.com/dave/dst"
	"github.com/dave/dst/dstutil"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// applyLitRule sets fields on, then wraps, every composite literal of the
// rule's type found in the target file. It reports whether it changed root.
func (ip *instrumentPhase) applyLitRule(ctx context.Context, r *rule.InstLitRule, root *dst.File) (bool, error) {
	importAliases := ip.importAliasMap(root)

	setters, err := newLitFieldSetters(r, ip.fileTypes())
	if err != nil {
		return false, err
	}
	valueAliases := litFieldValueRuleAliases(r, setters)
	var pointerTmpl, valueTmpl *callTemplate
	if r.Pointer != "" {
		if pointerTmpl, err = newCallTemplate(r.Pointer); err != nil {
			return false, ex.Wrapf(err, "failed to compile pointer template for %s", r.StructLiteral)
		}
	}
	if r.Value != "" {
		if valueTmpl, err = newCallTemplate(r.Value); err != nil {
			return false, ex.Wrapf(err, "failed to compile value template for %s", r.StructLiteral)
		}
	}

	matched := ip.collectMatchedLiterals(r, root, importAliases)

	modified := false
	usedAliases := make(map[string]bool)
	// Walk matched in reverse. dst.Inspect visits a literal before the literals
	// nested inside it, so the reverse order edits the innermost literal first
	// and an enclosing literal always wraps a finished subtree.
	for _, m := range slices.Backward(matched) {
		if len(setters) == 0 {
			break
		}
		lit, enclosing := m.lit, m.enclosing
		// Go rejects a literal that mixes keyed and positional elements, so a
		// positional literal cannot take the keyed elements this rule produces.
		// The skip also precedes the shadowing check: a literal the rule never
		// injects code into cannot resolve a rule alias to a local.
		if hasPositionalElements(lit) {
			ip.Warn("Skipping positional composite literal; set_fields requires keyed elements",
				"rule", r.Name, "type", r.StructLiteral)
			continue
		}
		if shadowErr := checkRuleAliasShadowingAt(valueAliases, enclosing, lit); shadowErr != nil {
			return false, shadowErr
		}
		litModified, fieldAliases, setErr := ip.setLitFields(lit, enclosing, setters, r)
		if setErr != nil {
			return false, setErr
		}
		if litModified {
			modified = true
			mergeNamesInto(usedAliases, fieldAliases)
		}
	}

	if pointerTmpl != nil || valueTmpl != nil {
		wrapped, wrapAliases, wrapErr := wrapLiterals(root, matched, pointerTmpl, valueTmpl, r.Imports)
		if wrapErr != nil {
			return false, ex.Wrapf(wrapErr, "failed to wrap literal of %s", r.StructLiteral)
		}
		if wrapped {
			modified = true
			mergeNamesInto(usedAliases, wrapAliases)
		}
	}

	if !modified {
		return false, nil
	}

	if err = ip.addRuleImports(ctx, root, selectedRuleImports(r.Imports, usedAliases), r.Name); err != nil {
		return false, err
	}
	ip.Debug("Apply literal rule", "rule", r)

	return true, nil
}

// collectMatchedLiterals returns every composite literal in root matching r,
// skipping literals enclosed in a function carrying //otelc:ignore.
func (ip *instrumentPhase) collectMatchedLiterals(
	r *rule.InstLitRule,
	root *dst.File,
	importAliases map[string]string,
) []litWithEnclosingFunc {
	var matched []litWithEnclosingFunc
	walkLiteralsWithEnclosingFunc(root, func(lit *dst.CompositeLit, enclosing *dst.FuncDecl) bool {
		if !MatchesLitRule(lit, r, importAliases) {
			return true
		}
		if enclosing != nil && ast.FuncLeadHasDirective(enclosing, util.DirectiveIgnore) {
			ip.ignoredSites++
			ip.Debug("Skip literal due to function //otelc:ignore", "rule", r.Name, "func", enclosing.Name.Name)
			return true
		}
		matched = append(matched, litWithEnclosingFunc{lit: lit, enclosing: enclosing})
		return true
	})
	return matched
}

// litWithEnclosingFunc pairs a matched composite literal with the top-level
// function that contains it.
type litWithEnclosingFunc struct {
	lit       *dst.CompositeLit
	enclosing *dst.FuncDecl
}

// walkLiteralsWithEnclosingFunc visits every *dst.CompositeLit in root and invokes
// fn with the literal and the top-level *dst.FuncDecl that contains it. Returns
// nil for literals outside any function body, e.g. an element of a package-level
// variable initializer.
func walkLiteralsWithEnclosingFunc(root *dst.File, fn func(lit *dst.CompositeLit, enclosing *dst.FuncDecl) bool) {
	stopped := false
	for _, decl := range root.Decls {
		if stopped {
			return
		}
		enclosing, _ := decl.(*dst.FuncDecl)
		dst.Inspect(decl, func(node dst.Node) bool {
			if stopped {
				return false
			}
			lit, ok := node.(*dst.CompositeLit)
			if ok && !fn(lit, enclosing) {
				stopped = true
				return false
			}
			return true
		})
	}
}

// litFieldSetter holds a field's parsed instructions, built once per rule.
// Applying wrap still happens per literal, since it substitutes that literal's
// own expression.
type litFieldSetter struct {
	name string
	// value is the parsed expression for a literal that omits the field. It is
	// nil when the rule only set wrap, which leaves such literals alone.
	value dst.Expr
	// wrap is the compiled template applied to a value the literal already
	// assigns. It is nil when the rule only set value.
	wrap *callTemplate
}

// newLitFieldSetters returns the setters of the fields of r. typeInfo is for
// the ThatImplements helpers in the wrap templates.
func newLitFieldSetters(
	r *rule.InstLitRule, typeInfo *funcTypes,
) ([]*litFieldSetter, error) {
	setters := make([]*litFieldSetter, 0, len(r.Field))
	for _, f := range r.Field {
		setter := &litFieldSetter{name: f.Name}
		if f.Value != "" {
			value, err := parseGoExpression(f.Value)
			if err != nil {
				return nil, ex.Wrapf(err, "failed to parse value %q for field %q", f.Value, f.Name)
			}
			setter.value = value
		}
		if f.Wrap != "" {
			tmpl, err := newCallTemplate(f.Wrap)
			if err != nil {
				return nil, ex.Wrapf(err, "failed to compile wrap template for field %q", f.Name)
			}
			tmpl.typeInfo = typeInfo
			setter.wrap = tmpl
		}
		setters = append(setters, setter)
	}
	return setters, nil
}

// litFieldValueRuleAliases returns the aliases of r's imports that the parsed
// field values of setters use as a qualifier.
func litFieldValueRuleAliases(r *rule.InstLitRule, setters []*litFieldSetter) map[string]bool {
	nodes := make([]dst.Node, 0, len(setters))
	for _, setter := range setters {
		if setter.value != nil {
			nodes = append(nodes, setter.value)
		}
	}
	return injectedRuleAliases(r.Imports, nodes...)
}

// wrapLiterals replaces each matched literal with its wrap_literal template:
// pointer for &T{...} (the whole & expression) and value for T{...}. A form
// without a template is left alone. It reports whether root changed and returns
// the rule import aliases used by the injected wrappers.
func wrapLiterals(
	root *dst.File,
	matched []litWithEnclosingFunc,
	pointer, value *callTemplate,
	ruleImports map[string]string,
) (bool, map[string]bool, error) {
	enclosingOf := make(map[*dst.CompositeLit]*dst.FuncDecl, len(matched))
	for _, m := range matched {
		enclosingOf[m.lit] = m.enclosing
	}
	// Literals whose address is taken, as in &T{...} or &(T{...}). The value
	// template must not wrap these: &f(T{...}) does not compile.
	addressed := ast.AddressedCompositeLiterals(root)

	changed := false
	emittedAliases := make(map[string]bool)
	var wrapErr error
	// Post-order: a nested literal is wrapped before the literal around it,
	// and a replacement is never walked again, so it cannot match twice.
	dstutil.Apply(root, nil, func(cursor *dstutil.Cursor) bool {
		var (
			lit  *dst.CompositeLit
			expr dst.Expr
			tmpl *callTemplate
		)
		switch node := cursor.Node().(type) {
		case *dst.UnaryExpr:
			if node.Op == token.AND {
				lit, _ = ast.UnwrapExpr(node.X).(*dst.CompositeLit)
				expr, tmpl = node, pointer
			}
		case *dst.CompositeLit:
			if !addressed[node] {
				lit, expr, tmpl = node, node, value
			}
		}
		enclosing, isMatched := enclosingOf[lit]
		if !isMatched || tmpl == nil {
			return true
		}
		wrapped, usedAliases, err := tmpl.compileExpression(expr, callSite{}, enclosing, nil, ruleImports)
		if err == nil {
			// Only a literal this rule wraps gets the rule's code, so only its
			// scope can shadow the rule's imports.
			err = checkRuleAliasShadowingAt(usedAliases, enclosing, lit)
		}
		if err != nil {
			wrapErr = err
			return false
		}
		mergeNamesInto(emittedAliases, usedAliases)
		cursor.Replace(wrapped)
		changed = true
		return true
	})
	return changed, emittedAliases, wrapErr
}

// MatchesLitRule compares the qualified target from [ast.LiteralTarget] with the rule.
// Fast skip is sound because this matcher requires the literal type name
// identifier in the source bytes. Changes to name matching must stay in sync
// with canFastSkipCallLit in instrument.go.
func MatchesLitRule(lit *dst.CompositeLit, r *rule.InstLitRule, importAliases map[string]string) bool {
	target, ok := ast.LiteralTarget(lit, importAliases)
	return ok && target.ImportPath == r.ImportPath && target.Name == r.TypeName
}

// hasPositionalElements reports whether the literal uses positional elements.
// An empty literal has none and can take keyed elements.
func hasPositionalElements(lit *dst.CompositeLit) bool {
	for _, elt := range lit.Elts {
		if _, ok := elt.(*dst.KeyValueExpr); !ok {
			return true
		}
	}
	return false
}

// setLitFields applies each setter to the literal, overriding fields already
// present in place and prepending the rest. The literal's own elements are
// otherwise left untouched. enclosing is the function containing the literal,
// or nil for a package-level literal. It reports whether the literal changed and
// returns the rule import aliases referenced by injected field expressions.
func (ip *instrumentPhase) setLitFields(
	lit *dst.CompositeLit,
	enclosing *dst.FuncDecl,
	setters []*litFieldSetter,
	r *rule.InstLitRule,
) (bool, map[string]bool, error) {
	changed := false
	emittedAliases := make(map[string]bool)
	var prepend []dst.Expr
	for _, setter := range setters {
		util.Assert(setter.value != nil || setter.wrap != nil, "field setter has neither value nor wrap")

		if existing := findKeyedElement(lit, setter.name); existing != nil {
			if setter.wrap == nil {
				existing.Value = util.AssertType[dst.Expr](dst.Clone(setter.value))
				mergeNamesInto(emittedAliases, injectedRuleAliases(r.Imports, setter.value))
				changed = true
				continue
			}
			// enclosing, when the literal sits inside a function, makes the shared
			// function template variables ({{ .FuncArgument N }} etc.) available
			// in the wrap template alongside {{ . }}.
			wrapped, usedAliases, err := setter.wrap.compileExpression(
				existing.Value,
				callSite{},
				enclosing,
				nil,
				r.Imports,
			)
			if err == nil {
				err = checkRuleAliasShadowingAt(usedAliases, enclosing, lit)
			}
			if err != nil {
				return false, nil, ex.Wrapf(err, "failed to wrap field %q of %s", setter.name, r.StructLiteral)
			}
			// wrapped holds the literal's own expression, so cloning it would
			// detach any literal nested in that expression from the tree.
			// compileExpression already returns a fresh tree, and the old value
			// leaves the tree in the same assignment, so no node is reused.
			mergeNamesInto(emittedAliases, usedAliases)
			existing.Value = wrapped
			changed = true
			continue
		}

		// Nothing for wrap to substitute when the literal omits the field.
		if setter.value == nil {
			ip.Warn("Skipping field absent from composite literal; wrap has no value to substitute",
				"rule", r.Name, "type", r.StructLiteral, "field", setter.name)
			continue
		}
		mergeNamesInto(emittedAliases, injectedRuleAliases(r.Imports, setter.value))
		prepend = append(prepend, &dst.KeyValueExpr{
			Key:   &dst.Ident{Name: setter.name},
			Value: util.AssertType[dst.Expr](dst.Clone(setter.value)),
		})
	}
	if len(prepend) > 0 {
		lit.Elts = append(prepend, lit.Elts...)
		changed = true
	}
	return changed, emittedAliases, nil
}

// findKeyedElement returns the literal's element keyed by name, or nil.
func findKeyedElement(lit *dst.CompositeLit, name string) *dst.KeyValueExpr {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*dst.KeyValueExpr)
		if !ok {
			continue
		}
		ident, ok := kv.Key.(*dst.Ident)
		if !ok || ident.Name != name {
			continue
		}
		return kv
	}
	return nil
}
