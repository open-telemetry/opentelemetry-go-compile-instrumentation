// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/dave/dst"
	"github.com/dave/dst/decorator"
	"github.com/dave/dst/dstutil"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	unnamedRetValName = "_unnamedRetVal"
	ignoredParam      = "_ignoredParam"
	// Blank named returns get their own prefix; sharing ignoredParam with a blank
	// param or receiver would collide, since both live in the same scope.
	ignoredRetValName = "_ignoredRetVal"
	ignoredTypeParam  = "_ignoredTypeParam"
)

// renameReturnValues assigns referenceable names to funcDecl's unnamed return
// values. Raw and directive rules can reference these by the resulting bare
// "_unnamedRetValN" name in their injected code, so the naming here is a
// stable, positional convention and intentionally not salted with a rule
// hash the way collectReturnValues/collectArguments are for func rules.
func renameReturnValues(funcDecl *dst.FuncDecl) {
	if retList := funcDecl.Type.Results; retList != nil {
		idx := 0
		for _, field := range retList.List {
			if field.Names == nil {
				name := fmt.Sprintf("%s%d", unnamedRetValName, idx)
				field.Names = []*dst.Ident{ast.Ident(name)}
				idx++
			}
		}
	}
}

// renderRawCode renders the shared function template variables (FuncName,
// FuncArgument N, FuncReturn N, ...) in raw code injected by a raw rule. Raw
// code that does not contain "{{" is returned unchanged. hash salts synthetic
// argument/return names the same way InstRawRule.Identity salts other rules'
// trampoline/template names.
//
// importAliases maps a use site's local identifier to its real import
// path, for {{.FuncArgumentOfType}} and {{.FuncReturnOfType}}. Passing
// nil forces those template functions to guess the package name, even
// when the real name is known. typeInfo is for the ThatImplements helpers,
// and nil makes them match the type name only.
func renderRawCode(
	raw string, decl *dst.FuncDecl, importAliases map[string]string, hash string, typeInfo *funcTypes,
) (string, error) {
	if !strings.Contains(raw, "{{") {
		return raw, nil
	}
	tmpl, err := rule.ParseFuncTemplate(raw)
	if err != nil {
		return "", err
	}
	data := newFuncTemplateData(decl, nil, importAliases, hash)
	data.typeInfo = typeInfo
	return tmpl.Execute(data)
}

type insertPos struct {
	pattern   *regexp.Regexp
	placement string
}

// rawInsertion bundles the statements to insert, the position to insert them
// at, and the rule aliases those statements use, keeping insertRawAtPattern's
// parameter count within the linter's limit.
type rawInsertion struct {
	pos         insertPos
	stmts       []dst.Stmt
	ruleAliases map[string]bool
}

func insertRawAtPattern(
	ctx context.Context,
	decl *dst.FuncDecl,
	restorer *decorator.Restorer,
	insertion rawInsertion,
) (bool, error) {
	pos, stmts, ruleAliases := insertion.pos, insertion.stmts, insertion.ruleAliases
	inserted := false
	var shadowErr error
	logger := util.LoggerFromContext(ctx)

	dstutil.Apply(decl.Body, func(cursor *dstutil.Cursor) bool {
		if inserted || shadowErr != nil {
			return false
		}

		stmt, isStmt := cursor.Node().(dst.Stmt)
		if !isStmt {
			return true
		}

		if !inStatementList(cursor) {
			return true
		}

		text, err := ast.RenderNode(restorer, stmt)
		if err != nil {
			logger.WarnContext(ctx, "Failed to restore AST node to source code", "error", err)
			return true
		}

		logger.DebugContext(ctx, "Matching statement with pattern", "stmt", text, "pattern", pos.pattern.String())
		if !pos.pattern.MatchString(text) {
			return true
		}

		// The raw code is injected at stmt, so a local bound between the
		// function body and stmt would shadow the rule's imports there.
		if shadowErr = checkRuleAliasShadowingAt(ruleAliases, decl, stmt); shadowErr != nil {
			return false
		}

		switch pos.placement {
		default: // default to "before"
			for _, s := range stmts {
				cursor.InsertBefore(s)
			}
		case "after":
			for _, s := range slices.Backward(stmts) {
				cursor.InsertAfter(s)
			}
		}

		inserted = true
		return false
	}, nil)

	return inserted, shadowErr
}

// inStatementList reports whether the cursor sits on a statement that raw
// code can be inserted next to: an entry of a block or of the body of a case
// or select clause. A clause is skipped because nothing but another clause
// may appear in a switch or select body, so the walk looks inside it instead.
// The communication statement of a select clause is a single field, not a
// list entry, so nothing can be inserted beside it either.
func inStatementList(cursor *dstutil.Cursor) bool {
	switch cursor.Node().(type) {
	case *dst.CaseClause, *dst.CommClause:
		return false
	}
	switch cursor.Parent().(type) {
	case *dst.BlockStmt:
		return true
	case *dst.CaseClause, *dst.CommClause:
		return cursor.Index() >= 0
	}
	return false
}

// rawAliasContext bundles the file's import aliases and the file's type
// information that insertRaw needs, keeping insertRaw's parameter count within
// the linter's limit.
type rawAliasContext struct {
	imports  map[string]string
	typeInfo *funcTypes
}

// rawTarget is a function body that a raw rule injects code into.
type rawTarget struct {
	body ast.FuncBody
	// decl is body.Decl, or the FuncDecl view of body.Lit (see funcLitDecl).
	decl *dst.FuncDecl
	// name names the function in logs and errors.
	name string
}

// insertRaw injects the raw code of r into the function declaration decl.
func insertRaw(
	ctx context.Context,
	r *rule.InstRawRule,
	decl *dst.FuncDecl,
	root *dst.File,
	aliases rawAliasContext,
) error {
	return insertRawInto(
		ctx,
		r,
		rawTarget{body: ast.FuncBody{Decl: decl}, decl: decl, name: decl.Name.Name},
		root,
		aliases,
	)
}

// insertRawInto injects the raw code of r into target.
func insertRawInto(
	ctx context.Context,
	r *rule.InstRawRule,
	target rawTarget,
	root *dst.File,
	aliases rawAliasContext,
) error {
	decl := target.decl
	util.Assert(r.Func == "" || decl.Name.Name == r.Func, "sanity check")
	if err := requireFuncBody(r.Name, decl); err != nil {
		return err
	}

	// Rename the unnamed return values so that the raw code can reference them
	renameReturnValues(decl)

	raw, err := renderRawCode(r.Raw, decl, aliases.imports, r.Identity(), aliases.typeInfo)
	if err != nil {
		return ex.Wrapf(err, "rendering template for func %s", target.name)
	}

	// Parse the raw code into AST statements
	p := ast.NewAstParser()
	stmts, err := p.ParseSnippet(raw)
	if err != nil {
		return err
	}

	ruleAliases := injectedStmtsRuleAliases(r.Imports, stmts)

	// if specified, insert raw code at the position matched by the regex
	if r.Pattern != "" {
		restorer := decorator.NewRestorer()
		if _, restoreErr := restorer.RestoreFile(root); restoreErr != nil {
			return ex.Wrapf(restoreErr, "failed to restore the AST")
		}

		pattern, compileErr := regexp.Compile(r.Pattern)
		if compileErr != nil {
			return ex.Wrapf(compileErr, "invalid raw rule pattern %q", r.Pattern)
		}
		pos := insertPos{
			pattern:   pattern,
			placement: r.Placement,
		}

		inserted, insertErr := insertRawAtPattern(ctx, decl, restorer, rawInsertion{
			pos:         pos,
			stmts:       stmts,
			ruleAliases: ruleAliases,
		})
		if insertErr != nil {
			return insertErr
		}
		if !inserted {
			return &noPatternMatchError{pattern: r.Pattern}
		}

		return nil
	}

	if err = checkFuncBodyRuleAliases(ruleAliases, decl, target.body.Lit, target.body.Enclosing); err != nil {
		return err
	}

	// Insert the raw code into target function body
	decl.Body.List = append(stmts, decl.Body.List...)
	return nil
}

// noPatternMatchError reports that no statement of a function matches the
// pattern of a raw rule.
type noPatternMatchError struct {
	pattern string
}

func (e *noPatternMatchError) Error() string {
	return "no statement matches the pattern " + e.pattern
}

// applyRawRule injects the raw code into every function the rule targets, at
// the beginning of the function or at the position the rule's pattern selects.
// A file can hold several declarations of the same name only for init, and the
// rule applies to each of them. When the rule has a pattern, an init that has
// no matching statement is left alone as long as another one has. A rule
// without func applies to every function body whose signature matches, and
// only to the ones in the original source, not to code that other rules
// injected. Finding no such body is not an error.
func (ip *instrumentPhase) applyRawRule(ctx context.Context, rule *rule.InstRawRule, root *dst.File) error {
	// Find the target functions to be instrumented
	var reason string
	var rejection *string
	if DiffDebugEnabled() {
		rejection = &reason
	}
	bodies, err := ast.FindFuncBodiesReporting(root, rule, ip.importNames, rejection)
	if err != nil {
		return err
	}
	if rule.Func == "" {
		bodies = ip.originalFuncBodies(bodies)
	}
	if len(bodies) == 0 {
		if rejection != nil {
			ip.reportDecision(rule, reason)
		}
		if rule.Func == "" {
			// A rule without func names no function that could be missing.
			// Another rule can remove the body setup matched, for example a
			// call rule that drops a literal argument.
			ip.Debug("No function matches raw rule", "rule", rule.Name)
			return nil
		}
		return ex.Newf("can not find function %s", rule.Func)
	}

	applied := false
	var patternErr error
	for _, body := range bodies {
		err = ip.applyRawRuleTo(ctx, rule, root, ip.rawTarget(body))
		var noMatch *noPatternMatchError
		if errors.As(err, &noMatch) && len(bodies) > 1 {
			patternErr = err
			continue
		}
		if err != nil {
			return err
		}
		applied = true
	}
	if !applied {
		return patternErr
	}
	// Add the imports once for the whole file: finding the used ones walks the
	// file, and a rule without func can apply to every function in it.
	if err = ip.addRuleImports(ctx, root, usedRuleImports(root, rule.Imports), rule.Name); err != nil {
		return err
	}
	ip.Debug("Apply raw rule", "rule", rule)
	return nil
}

// originalFuncBodies returns the bodies that are in the source file ip
// parsed, leaving out the function literals and declarations that other rules
// injected.
func (ip *instrumentPhase) originalFuncBodies(bodies []ast.FuncBody) []ast.FuncBody {
	if ip.parser == nil {
		return bodies
	}
	original := bodies[:0]
	for _, body := range bodies {
		var node dst.Node = body.Decl
		if body.Lit != nil {
			node = body.Lit
		}
		if pos := ip.parser.FindPosition(node); pos.IsValid() {
			original = append(original, body)
		}
	}
	return original
}

// rawTarget returns the rawTarget for body.
func (ip *instrumentPhase) rawTarget(body ast.FuncBody) rawTarget {
	if body.Lit == nil {
		return rawTarget{body: body, decl: body.Decl, name: body.Decl.Name.Name}
	}
	name := "literal"
	if pos := ip.position(body.Lit); pos != "" {
		name += " at " + pos
	}
	return rawTarget{body: body, decl: funcLitDecl(body.Lit), name: name}
}

// applyRawRuleTo injects the raw code of the rule into target. The caller adds
// the rule's imports.
func (ip *instrumentPhase) applyRawRuleTo(
	ctx context.Context,
	rule *rule.InstRawRule,
	root *dst.File,
	target rawTarget,
) error {
	// De-duplicate injection for the same application on this function.
	// Identity() omits Pattern, Placement, and Imports (those do not change
	// template names), so the key includes them. The map is keyed by the
	// target function so a package with several func init() declarations
	// still injects into each one. A literal is keyed by its *dst.FuncLit,
	// because its FuncDecl view is built again for each rule.
	var node dst.Node = target.body.Decl
	if target.body.Lit != nil {
		node = target.body.Lit
	}
	key := rawRuleDedupKey(rule)
	if seen := ip.appliedRawIdentities[node]; seen != nil {
		if _, dup := seen[key]; dup {
			ip.Debug("Skipping duplicate raw rule", "rule", rule.Name, "func", target.name)
			return nil
		}
	}

	aliases := rawAliasContext{imports: ip.importAliasMap(root), typeInfo: ip.fileTypes()}
	if err := insertRawInto(ctx, rule, target, root, aliases); err != nil {
		return err
	}

	if ip.appliedRawIdentities == nil {
		ip.appliedRawIdentities = make(map[dst.Node]map[string]struct{})
	}
	if ip.appliedRawIdentities[node] == nil {
		ip.appliedRawIdentities[node] = make(map[string]struct{})
	}
	ip.appliedRawIdentities[node][key] = struct{}{}
	return nil
}

// rawRuleDedupKey identifies one inject_code application. Identity() covers
// target, version, func, recv, and raw; Pattern, Placement, and Imports are
// appended so the same snippet can be applied at different match sites.
func rawRuleDedupKey(r *rule.InstRawRule) string {
	placement := r.Placement
	if placement == "" {
		placement = "before"
	}
	return enc(r.Identity()) + enc(r.Pattern) + enc(placement) + enc(rawRuleImportsKey(r.Imports))
}

func rawRuleImportsKey(imports map[string]string) string {
	if len(imports) == 0 {
		return ""
	}
	keys := make([]string, 0, len(imports))
	for k := range imports {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys)+len(keys))
	for _, k := range keys {
		parts = append(parts, enc(k), enc(imports[k]))
	}
	return strings.Join(parts, "")
}

func enc(s string) string {
	return strconv.Itoa(len(s)) + ":" + s
}
