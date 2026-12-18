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

	dstutil.Apply(decl.Body, func(cursor *dstutil.Cursor) bool {
		if inserted || shadowErr != nil {
			return false
		}

		stmt, isStmt := cursor.Node().(dst.Stmt)
		if !isStmt || !stmtMatchesPattern(ctx, cursor, restorer, pos.pattern) {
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

// stmtMatchesPattern reports whether the statement at cursor is one that raw
// code can be inserted next to (see inStatementList) and its source matches
// pattern.
func stmtMatchesPattern(
	ctx context.Context,
	cursor *dstutil.Cursor,
	restorer *decorator.Restorer,
	pattern *regexp.Regexp,
) bool {
	stmt, isStmt := cursor.Node().(dst.Stmt)
	if !isStmt || !inStatementList(cursor) {
		return false
	}
	logger := util.LoggerFromContext(ctx)
	text, err := ast.RenderNode(restorer, stmt)
	if err != nil {
		logger.WarnContext(ctx, "Failed to restore AST node to source code", "error", err)
		return false
	}
	logger.DebugContext(ctx, "Matching statement with pattern", "stmt", text, "pattern", pattern.String())
	return pattern.MatchString(text)
}

// ruleMatchesIgnoredFunc reports whether r would apply to funcDecl, a function
// with //otelc:ignore above it, or matchedBefore is true. A rule with a pattern
// applies only when a statement of funcDecl matches it.
func ruleMatchesIgnoredFunc(
	ctx context.Context,
	r *rule.InstRawRule,
	root *dst.File,
	funcDecl *dst.FuncDecl,
	matchedBefore bool,
) (bool, error) {
	if matchedBefore || r.Pattern == "" {
		return true, nil
	}
	return funcMatchesPattern(ctx, r, root, funcDecl)
}

// funcMatchesPattern reports whether a statement of funcDecl matches the
// pattern of r, without inserting anything.
func funcMatchesPattern(
	ctx context.Context,
	r *rule.InstRawRule,
	root *dst.File,
	funcDecl *dst.FuncDecl,
) (bool, error) {
	if funcDecl.Body == nil {
		return false, nil
	}
	restorer := decorator.NewRestorer()
	if _, err := restorer.RestoreFile(root); err != nil {
		return false, ex.Wrapf(err, "failed to restore the AST")
	}
	pattern, err := regexp.Compile(r.Pattern)
	if err != nil {
		return false, ex.Wrapf(err, "invalid raw rule pattern %q", r.Pattern)
	}
	matched := false
	dstutil.Apply(funcDecl.Body, func(cursor *dstutil.Cursor) bool {
		matched = matched || stmtMatchesPattern(ctx, cursor, restorer, pattern)
		return !matched
	}, nil)
	return matched, nil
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

func insertRaw(
	ctx context.Context,
	r *rule.InstRawRule,
	decl *dst.FuncDecl,
	root *dst.File,
	aliases rawAliasContext,
) error {
	_, err := insertRawCollecting(ctx, r, decl, root, aliases)
	return err
}

// prepareRawStmts renders and parses the raw snippet into AST statements and
// returns the rule import aliases used in the rendered code.
func prepareRawStmts(
	r *rule.InstRawRule,
	decl *dst.FuncDecl,
	aliases rawAliasContext,
) ([]dst.Stmt, map[string]bool, error) {
	if !strings.Contains(r.Raw, "{{") {
		stmts, err := ast.NewAstParser().ParseSnippet(r.Raw)
		if err != nil {
			return nil, nil, err
		}
		return stmts, injectedStmtsRuleAliases(r.Imports, stmts), nil
	}

	tmpl, err := rule.ParseFuncTemplate(r.Raw)
	if err != nil {
		return nil, nil, ex.Wrapf(err, "rendering template for func %s", decl.Name.Name)
	}
	data := newFuncTemplateData(decl, nil, aliases.imports, r.Identity())
	data.typeInfo = aliases.typeInfo
	return renderFuncTemplateStmts(
		tmpl,
		data,
		r.Imports,
		func(e error) error { return ex.Wrapf(e, "rendering template for func %s", decl.Name.Name) },
		func(e error) error { return e },
	)
}

func insertRawCollecting(
	ctx context.Context,
	r *rule.InstRawRule,
	decl *dst.FuncDecl,
	root *dst.File,
	aliases rawAliasContext,
) (map[string]bool, error) {
	util.Assert(decl.Name.Name == r.Func, "sanity check")
	if err := requireFuncBody(r.Name, decl); err != nil {
		return nil, err
	}

	// Rename the unnamed return values so that the raw code can reference them
	renameReturnValues(decl)

	stmts, ruleAliases, err := prepareRawStmts(r, decl, aliases)
	if err != nil {
		return nil, err
	}

	// if specified, insert raw code at the position matched by the regex
	if r.Pattern != "" {
		restorer := decorator.NewRestorer()
		if _, restoreErr := restorer.RestoreFile(root); restoreErr != nil {
			return nil, ex.Wrapf(restoreErr, "failed to restore the AST")
		}

		pattern, compileErr := regexp.Compile(r.Pattern)
		if compileErr != nil {
			return nil, ex.Wrapf(compileErr, "invalid raw rule pattern %q", r.Pattern)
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
			return nil, insertErr
		}
		if !inserted {
			return nil, &noPatternMatchError{pattern: r.Pattern}
		}

		return ruleAliases, nil
	}

	if err = checkRuleAliasShadowing(ruleAliases, decl); err != nil {
		return nil, err
	}

	// Insert the raw code into target function body
	decl.Body.List = append(stmts, decl.Body.List...)
	return ruleAliases, nil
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
// the beginning of the function or at the position the rule's pattern selects,
// and reports whether it injected code into a function. A file can hold
// several declarations of the same name only for init, and the rule applies to
// each of them. When the rule has a pattern, an init that has no matching
// statement is left alone as long as another one has, also one with
// //otelc:ignore above it. A function with //otelc:ignore above it is left alone, and the
// rule reports false when it targets only such functions.
func (ip *instrumentPhase) applyRawRule(
	ctx context.Context,
	rule *rule.InstRawRule,
	root *dst.File,
) (bool, error) {
	// Find the target functions to be instrumented
	var reason string
	var rejection *string
	if DiffDebugEnabled() {
		rejection = &reason
	}
	funcDecls, err := ast.FindFuncDeclsReporting(root, rule, ip.importNames, rejection)
	if err != nil {
		return false, err
	}
	if len(funcDecls) == 0 {
		if rejection != nil {
			ip.reportDecision(rule, reason)
		}
		return false, ex.Newf("can not find function %s", rule.Func)
	}

	applied := false
	// ignoredMatched records that a function with //otelc:ignore was skipped
	// where the rule would have applied, so that a pattern that matches only
	// there is not an error.
	ignoredMatched := false
	var patternErr error
	for _, funcDecl := range funcDecls {
		if funcIgnored(funcDecl) {
			if ignoredMatched, err = ruleMatchesIgnoredFunc(ctx, rule, root, funcDecl, ignoredMatched); err != nil {
				return false, err
			}
			ip.ignoredMatches++
			ip.Debug("Skip raw rule due to //otelc:ignore", "func", rule.Func, "rule", rule.Name)
			continue
		}
		err = ip.applyRawRuleTo(ctx, rule, root, funcDecl)
		var noMatch *noPatternMatchError
		if errors.As(err, &noMatch) && len(funcDecls) > 1 {
			patternErr = err
			continue
		}
		if err != nil {
			return false, err
		}
		applied = true
	}
	if !applied {
		if ignoredMatched {
			return false, nil
		}
		if patternErr == nil && rule.Pattern != "" {
			patternErr = &noPatternMatchError{pattern: rule.Pattern}
		}
		return false, patternErr
	}
	ip.Debug("Apply raw rule", "rule", rule)
	return true, nil
}

// applyRawRuleTo injects the raw code of the rule into funcDecl.
func (ip *instrumentPhase) applyRawRuleTo(
	ctx context.Context,
	rule *rule.InstRawRule,
	root *dst.File,
	funcDecl *dst.FuncDecl,
) error {
	// De-duplicate injection for the same application on this *dst.FuncDecl.
	// Identity() omits Pattern, Placement, and Imports (those do not change
	// template names), so the key includes them. The map is keyed by the
	// target function so a package with several func init() declarations
	// still injects into each one.
	key := rawRuleDedupKey(rule)
	if seen := ip.appliedRawIdentities[funcDecl]; seen != nil {
		if _, dup := seen[key]; dup {
			ip.Debug("Skipping duplicate raw rule", "rule", rule.Name, "func", rule.Func)
			return nil
		}
	}

	aliases := rawAliasContext{imports: ip.importAliasMap(root), typeInfo: ip.fileTypes()}
	usedAliases, err := insertRawCollecting(ctx, rule, funcDecl, root, aliases)
	if err != nil {
		return err
	}

	// Handle imports if specified in the rule.
	if err = ip.addRuleImports(ctx, root, selectedRuleImports(rule.Imports, usedAliases), rule.Name); err != nil {
		return err
	}
	if ip.appliedRawIdentities == nil {
		ip.appliedRawIdentities = make(map[*dst.FuncDecl]map[string]struct{})
	}
	if ip.appliedRawIdentities[funcDecl] == nil {
		ip.appliedRawIdentities[funcDecl] = make(map[string]struct{})
	}
	ip.appliedRawIdentities[funcDecl][key] = struct{}{}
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
