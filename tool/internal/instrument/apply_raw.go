// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
	rule        *rule.InstRawRule
	root        *dst.File
	phase       *instrumentPhase
}

func insertRawAtPattern(
	ctx context.Context,
	decl *dst.FuncDecl,
	restorer *decorator.Restorer,
	insertion rawInsertion,
) (bool, error) {
	pos, stmts, ruleAliases := insertion.pos, insertion.stmts, insertion.ruleAliases
	inserted := false
	var insertErr error

	dstutil.Apply(decl.Body, func(cursor *dstutil.Cursor) bool {
		if inserted || insertErr != nil {
			return false
		}

		stmt, isStmt := cursor.Node().(dst.Stmt)
		if !isStmt || !stmtMatchesPattern(ctx, cursor, restorer, pos.pattern) {
			return true
		}

		// The raw code is injected at stmt, so a local bound between the
		// function body and stmt would shadow the rule's imports there.
		if insertErr = checkRuleAliasShadowingAt(ruleAliases, decl, stmt); insertErr != nil {
			return false
		}
		target := nosplitTarget{
			decl:      decl,
			root:      insertion.root,
			stmt:      stmt,
			afterStmt: pos.placement == "after",
		}
		if insertErr = checkRawNosplitSafety(insertion.phase, insertion.rule, target, stmts); insertErr != nil {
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

	return inserted, insertErr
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
	phase    *instrumentPhase
}

// rawTarget is a function body that a raw rule injects code into.
type rawTarget struct {
	body ast.FuncBody
	// decl is body.Decl, or the FuncDecl view of body.Lit (see funcLitDecl).
	decl *dst.FuncDecl
	// name names the function in logs and errors.
	name string
	// scope holds the names in scope around body.Lit in its enclosing
	// declaration, or is nil to find them for this target alone.
	scope map[string]bool
}

// insertRaw injects the raw code of r into the function declaration decl.
func insertRaw(
	ctx context.Context,
	r *rule.InstRawRule,
	decl *dst.FuncDecl,
	root *dst.File,
	aliases rawAliasContext,
) error {
	_, err := insertRawCollecting(
		ctx,
		r,
		rawTarget{body: ast.FuncBody{Decl: decl}, decl: decl, name: decl.Name.Name},
		root,
		aliases,
	)
	return err
}

// prepareRawStmts renders and parses the raw snippet into AST statements and
// returns the rule import aliases used in the rendered code. name names the
// function in errors.
func prepareRawStmts(
	r *rule.InstRawRule,
	decl *dst.FuncDecl,
	name string,
	aliases rawAliasContext,
	root *dst.File,
	scopeDecl *dst.FuncDecl,
) ([]dst.Stmt, map[string]bool, error) {
	if !strings.Contains(r.Raw, "{{") {
		stmts, err := ast.NewAstParser().ParseSnippet(r.Raw)
		if err != nil {
			return nil, nil, ex.Wrapf(err, "parsing code for func %s", name)
		}
		return stmts, injectedStmtsRuleAliases(r.Imports, stmts), nil
	}

	tmpl, err := rule.ParseFuncTemplate(r.Raw)
	if err != nil {
		return nil, nil, ex.Wrapf(err, "rendering template for func %s", name)
	}
	data := newFuncTemplateData(decl, nil, aliases.imports, r.Identity(), root)
	if scopeDecl != nil {
		data.scope = ast.NewTypeNameScope(scopeDecl, root)
	}
	data.typeInfo = aliases.typeInfo
	return renderFuncTemplateStmts(
		tmpl,
		data,
		r.Imports,
		func(e error) error { return ex.Wrapf(e, "rendering template for func %s", name) },
		func(e error) error { return ex.Wrapf(e, "parsing code for func %s", name) },
	)
}

// insertRawCollecting injects the raw code of r into target and returns the
// rule import aliases the injected code uses.
func insertRawCollecting(
	ctx context.Context,
	r *rule.InstRawRule,
	target rawTarget,
	root *dst.File,
	aliases rawAliasContext,
) (map[string]bool, error) {
	decl := target.decl
	util.Assert(r.Func == "" || decl.Name.Name == r.Func, "sanity check")
	if err := requireFuncBody(r.Name, decl); err != nil {
		return nil, err
	}

	// Rename the unnamed return values so that the raw code can reference them
	renameReturnValues(decl)

	scopeDecl := decl
	if target.body.Lit != nil {
		scopeDecl = target.body.OuterFunc()
	}
	stmts, ruleAliases, err := prepareRawStmts(r, decl, target.name, aliases, root, scopeDecl)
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
			rule:        r,
			root:        root,
			phase:       aliases.phase,
		})
		if insertErr != nil {
			return nil, wrapTargetErr(target, insertErr)
		}
		if !inserted {
			return nil, &noPatternMatchError{pattern: r.Pattern}
		}

		return ruleAliases, nil
	}

	if target.scope != nil {
		err = checkLiteralRuleAliases(ruleAliases, decl, target.scope)
	} else {
		err = checkFuncBodyRuleAliases(ruleAliases, decl, target.body.Lit, target.body.Enclosing)
	}
	if err != nil {
		return nil, wrapTargetErr(target, err)
	}
	if err = checkRawNosplitSafety(aliases.phase, r, nosplitTarget{
		decl:           decl,
		root:           root,
		enclosingScope: target.scope,
	}, stmts); err != nil {
		return nil, err
	}

	// Insert the raw code into target function body
	decl.Body.List = append(stmts, decl.Body.List...)
	return ruleAliases, nil
}

// wrapTargetErr adds the name of target, with its receiver and position, to
// err.
func wrapTargetErr(target rawTarget, err error) error {
	return ex.Wrapf(err, "func %s", target.name)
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
// and reports whether it injected code. A file can hold several declarations
// of the same name only for init, and the rule applies to each of them. When
// the rule has a pattern, an init that has no matching statement is left alone
// as long as another one has, also one with //otelc:ignore above it. A rule
// without func applies to every function body whose signature matches, and
// only to the ones in the original source, not to code that other rules
// injected. Finding no such body is not an error. A function with
// //otelc:ignore above it, and a function literal inside one, is left alone,
// and the rule reports false when it targets only such bodies.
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
	bodies, err := ast.FindFuncBodiesReporting(root, rule, ip.importNames, rejection)
	if err != nil {
		return false, err
	}
	if rule.Func == "" {
		bodies = ip.originalFuncBodies(bodies)
		if len(bodies) == 0 {
			// A rule without func names no function that could be missing.
			// Another rule can remove the body setup matched, for example a
			// call rule that drops a literal argument, and the bodies that
			// match can all be injected code. The caller reports no_joinpoint.
			ip.Debug("No function matches raw rule", "rule", rule.Name)
			return false, nil
		}
	}
	if len(bodies) == 0 {
		if rejection != nil {
			ip.reportDecision(rule, reason)
		}
		return false, ex.Newf("can not find function %s", rule.Func)
	}

	var scopes *literalScopes
	if rule.Func == "" && len(rule.Imports) > 0 {
		scopes = newLiteralScopes(bodies)
	}
	applied := false
	var patternErr error
	multiple := len(bodies) > 1
	bodies, ignoredMatched, err := ip.withoutIgnoredBodies(ctx, rule, root, bodies)
	if err != nil {
		return false, err
	}
	usedAliases := make(map[string]bool)
	for _, body := range bodies {
		target := ip.rawTarget(body)
		if scopes != nil && body.Lit != nil {
			target.scope = scopes.at(body)
		}
		var used map[string]bool
		used, err = ip.applyRawRuleTo(ctx, rule, root, target)
		maps.Copy(usedAliases, used)
		var noMatch *noPatternMatchError
		if errors.As(err, &noMatch) && multiple {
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
	// Add the imports once for the whole file, since a rule without func can
	// apply to every function in it.
	if err = ip.addRuleImports(ctx, root, selectedRuleImports(rule.Imports, usedAliases), rule.Name); err != nil {
		return false, err
	}
	ip.Debug("Apply raw rule", "rule", rule)
	return true, nil
}

// withoutIgnoredBodies returns bodies without the ones that //otelc:ignore
// opts out: a function with it above, and a function literal inside such a
// function. It also reports whether r would have applied to
// one of them, so that a pattern that matches only there is not an error.
func (ip *instrumentPhase) withoutIgnoredBodies(
	ctx context.Context,
	r *rule.InstRawRule,
	root *dst.File,
	bodies []ast.FuncBody,
) ([]ast.FuncBody, bool, error) {
	kept := make([]ast.FuncBody, 0, len(bodies))
	matched := false
	for _, body := range bodies {
		if !funcIgnored(body.OuterFunc()) {
			kept = append(kept, body)
			continue
		}
		target := ip.rawTarget(body)
		var err error
		if matched, err = ruleMatchesIgnoredFunc(ctx, r, root, target.decl, matched); err != nil {
			return nil, false, err
		}
		ip.ignoredMatches++
		ip.Debug("Skip raw rule due to //otelc:ignore", "func", target.name, "rule", r.Name)
	}
	return kept, matched, nil
}

// literalScopes finds the names in scope around each function literal that a
// rule targets, walking each enclosing declaration once instead of once per
// literal.
type literalScopes struct {
	targets map[dst.Decl]map[dst.Node]bool
	names   map[dst.Node]map[string]bool
}

func newLiteralScopes(bodies []ast.FuncBody) *literalScopes {
	s := &literalScopes{
		targets: make(map[dst.Decl]map[dst.Node]bool),
		names:   make(map[dst.Node]map[string]bool),
	}
	for _, body := range bodies {
		if body.Lit == nil {
			continue
		}
		if s.targets[body.Enclosing] == nil {
			s.targets[body.Enclosing] = make(map[dst.Node]bool)
		}
		s.targets[body.Enclosing][body.Lit] = true
	}
	return s
}

// at returns the names in scope around body.Lit. The first call for a
// declaration walks it.
func (s *literalScopes) at(body ast.FuncBody) map[string]bool {
	if targets, ok := s.targets[body.Enclosing]; ok {
		maps.Copy(s.names, scopeNamesAt(body.Enclosing, targets))
		delete(s.targets, body.Enclosing)
	}
	return s.names[body.Lit]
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
		name := funcDeclLabel(body.Decl)
		if pos := ip.position(body.Decl); pos != "" {
			name += " at " + pos
		}
		return rawTarget{body: body, decl: body.Decl, name: name}
	}
	name := "literal"
	if pos := ip.position(body.Lit); pos != "" {
		name += " at " + pos
	}
	return rawTarget{body: body, decl: funcLitDecl(body.Lit), name: name}
}

// funcDeclLabel names funcDecl with its receiver type, as in (*T).Do or T.Do.
func funcDeclLabel(funcDecl *dst.FuncDecl) string {
	if funcDecl.Recv == nil || len(funcDecl.Recv.List) == 0 {
		return funcDecl.Name.Name
	}
	recv := funcDecl.Recv.List[0].Type
	pointer := false
	if star, ok := recv.(*dst.StarExpr); ok {
		recv, pointer = star.X, true
	}
	recv = ast.WithoutTypeArguments(recv)
	typeName := "?"
	if ident, ok := recv.(*dst.Ident); ok {
		typeName = ident.Name
	}
	if pointer {
		return "(*" + typeName + ")." + funcDecl.Name.Name
	}
	return typeName + "." + funcDecl.Name.Name
}

// applyRawRuleTo injects the raw code of the rule into target and returns the
// rule import aliases the injected code uses. The caller adds the imports.
func (ip *instrumentPhase) applyRawRuleTo(
	ctx context.Context,
	rule *rule.InstRawRule,
	root *dst.File,
	target rawTarget,
) (map[string]bool, error) {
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
			return map[string]bool{}, nil
		}
	}

	aliases := rawAliasContext{imports: ip.importAliasMap(root), typeInfo: ip.fileTypes(), phase: ip}
	usedAliases, err := insertRawCollecting(ctx, rule, target, root, aliases)
	if err != nil {
		return nil, err
	}

	if ip.appliedRawIdentities == nil {
		ip.appliedRawIdentities = make(map[dst.Node]map[string]struct{})
	}
	if ip.appliedRawIdentities[node] == nil {
		ip.appliedRawIdentities[node] = make(map[string]struct{})
	}
	ip.appliedRawIdentities[node][key] = struct{}{}
	return usedAliases, nil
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
