// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	goast "go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/dave/dst"
	"golang.org/x/sync/errgroup"
	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	// matchDepsConcurrencyMultiplier controls the maximum number of concurrent goroutines
	// used in the matchDeps function. It multiplies the number of CPUs to determine
	// the concurrency limit for errgroup execution within matchDeps.
	matchDepsConcurrencyMultiplier = 2
)

func checkRuleFileVersion(ctx context.Context, path string, doc rule.File, current string) error {
	if doc.Legacy {
		util.LoggerFromContext(ctx).WarnContext(ctx,
			"rule file has no minimum otelc version; assuming legacy version", "file", path,
			"version", rule.LegacyVersion)
	}
	if err := rule.CheckVersion(current, doc.MinimumVersion); err != nil {
		return ex.Wrapf(err, "rule file %s", path)
	}
	return nil
}

// parseRuleFile parses file's already-read content into the rules it
// declares, checking the rule-file version along the way. Shared by
// loadCustomRuleFile and loadRulesFromToolFiles, which otherwise differ only
// in how they find file paths and in the wording each gives for its own
// read error. otelcVersion is the version of otelc that the rule file must
// support.
func parseRuleFile(ctx context.Context, file string, content []byte, otelcVersion string) ([]rule.InstRule, error) {
	doc, parseErr := rule.ParseFile(content)
	if parseErr != nil {
		return nil, ex.Wrapf(parseErr, "parsing rule file %s", file)
	}
	if err := checkRuleFileVersion(ctx, file, doc, otelcVersion); err != nil {
		return nil, err
	}
	doc.Path = file
	return doc.Rules()
}

func matchVersion(dependency *Dependency, rule rule.InstRule) bool {
	return util.VersionInRange(dependency.Version, rule.GetVersion())
}

type targetRule struct {
	target *rule.Target
	rule   rule.InstRule
}

func (sp *setupPhase) matchGlobRules(
	dep *Dependency,
	relevantRules []rule.InstRule,
	globRules []targetRule,
) []rule.InstRule {
	var matched []rule.InstRule
	var seen map[rule.InstRule]bool
	for _, gr := range globRules {
		if !gr.target.Matches(dep.ImportPath, sp.rootModulePaths) {
			// Not reported: like an exact target for another package, a glob
			// that misses this dependency never makes the rule a candidate.
			continue
		}
		if matched == nil {
			matched = make([]rule.InstRule, 0, len(relevantRules)+1)
			matched = append(matched, relevantRules...)
			seen = make(map[rule.InstRule]bool, len(relevantRules)+1)
			for _, r := range relevantRules {
				seen[r] = true
			}
		}
		if seen[gr.rule] {
			continue
		}
		seen[gr.rule] = true
		matched = append(matched, gr.rule)
		sp.Debug("Match target", "rule", gr.rule.GetName(), "target", gr.target.String(), "dep", dep.ImportPath)
	}
	if matched == nil {
		return relevantRules
	}
	return matched
}

// markIgnoredCallFiles records source files in dep that hold a
// //otelc:ignore comment that suppresses hooks (see suppressesHooks).
func markIgnoredCallFiles(dep *Dependency, set *rule.InstRuleSet) error {
	for _, source := range dep.Sources {
		maybe, err := ast.FileContainsDirectiveText(source, util.DirectiveIgnore)
		if err != nil {
			return ex.Wrapf(err, "scanning %s for %s", source, util.DirectiveIgnore)
		}
		if !maybe {
			continue
		}
		tree, err := ast.ParseFileFast(source)
		if err != nil {
			return ex.Wrapf(err, "parsing %s for %s", source, util.DirectiveIgnore)
		}
		if suppressesHooks(tree) {
			set.AddIgnoredCallFile(source)
		}
	}
	return nil
}

// suppressesHooks reports whether tree holds a //otelc:ignore comment that
// turns off hooks at run time: one directly above a call, or one directly
// above a function that holds a call.
func suppressesHooks(tree *dst.File) bool {
	return ast.FileHasIgnoredCall(tree, util.DirectiveIgnore) ||
		ast.FileHasIgnoredFunc(tree, util.DirectiveIgnore)
}

type pkgImportKey struct {
	importPath string
	isTest     bool
	dir        string
}

func collectPackageImports(pkgs []*packages.Package) map[pkgImportKey]map[string]struct{} {
	result := make(map[pkgImportKey]map[string]struct{})
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		if pkg.PkgPath == "" || len(pkg.Errors) > 0 || len(pkg.GoFiles) == 0 {
			return
		}
		key := pkgImportKey{
			importPath: pkg.PkgPath,
			isTest:     pkg.ForTest != "",
			dir:        filepath.Clean(filepath.Dir(pkg.GoFiles[0])),
		}
		imps := result[key]
		if imps == nil {
			imps = make(map[string]struct{}, len(pkg.Imports))
			result[key] = imps
		}
		for impPath, impPkg := range pkg.Imports {
			imps[impPath] = struct{}{}
			if impPkg != nil && impPkg.PkgPath != "" {
				imps[impPkg.PkgPath] = struct{}{}
			}
		}
	})
	return result
}

func (sp *setupPhase) packageImports(dep *Dependency) (map[string]struct{}, bool) {
	if sp.pkgImports == nil || len(dep.Sources) == 0 {
		return nil, false
	}
	key := pkgImportKey{
		importPath: dep.ImportPath,
		isTest:     dep.IsTest,
		dir:        filepath.Clean(filepath.Dir(dep.Sources[0])),
	}
	imps, ok := sp.pkgImports[key]
	return imps, ok
}

// directImportRequirement returns the import path a package must directly
// import for r to possibly match. Rules that do not require a direct import
// (such as method_call, func, raw, struct, decl, directive) return ("", false).
func directImportRequirement(r rule.InstRule) (string, bool) {
	switch rt := r.(type) {
	case *rule.InstCallRule:
		if rt.MethodCall == "" {
			return rt.ImportPath, true
		}
	case *rule.InstLitRule:
		return rt.ImportPath, true
	}
	return "", false
}

func (sp *setupPhase) filterRulesByPkgImports(dep *Dependency, ruleFilters []ruleFilter) []ruleFilter {
	directImports, known := sp.packageImports(dep)
	if !known {
		return ruleFilters
	}
	kept := ruleFilters[:0]
	for _, rf := range ruleFilters {
		if impPath, needsImport := directImportRequirement(rf.rule); needsImport {
			if _, imported := directImports[impPath]; !imported {
				sp.reportDecision("", rf.rule, "import_not_found")
				continue
			}
		}
		kept = append(kept, rf)
	}
	return kept
}

// runMatch performs precise matching of rules against the dependency's source code.
// It parses source files and matches rules by examining AST nodes.
//
// Rules reach this function through two paths:
//   - exactRules is the rule index keyed by exact target import path. The fast
//     path is a single map lookup on dep.ImportPath.
//   - globRules are rules whose target is anything but a single exact import
//     path (a glob, $root, or a list); each one's target is evaluated against
//     dep.ImportPath because it cannot be pre-indexed by key.
func (sp *setupPhase) runMatch(
	ctx context.Context,
	dep *Dependency,
	exactRules map[string][]rule.InstRule,
	globRules []targetRule,
) (*rule.InstRuleSet, error) {
	sp = sp.withMatchDiagnostics(dep)
	set := rule.NewInstRuleSet(dep.ImportPath)
	set.IsTest = dep.IsTest

	if len(dep.CgoFiles) > 0 {
		set.SetCgoFileMap(dep.CgoFiles)
		sp.Debug("Set CGO and cover file map", "dep", dep.ImportPath, "cgoFiles", dep.CgoFiles)
	}

	// Fast path: exact-target rules via a single map lookup.
	relevantRules := exactRules[dep.ImportPath]

	// Glob path: a rule applies when its glob target matches this dependency's
	// import path. The combined slice is built lazily, on the first glob match,
	// so a dependency that matches no glob rule (the common case) stays
	// allocation-free. When built, it is a fresh slice to avoid aliasing the
	// exact-match slice shared read-only across goroutines.
	if len(globRules) > 0 {
		relevantRules = sp.matchGlobRules(dep, relevantRules, globRules)
	}

	if len(relevantRules) == 0 {
		if err := markIgnoredCallFiles(dep, set); err != nil {
			return nil, err
		}
		return set, nil
	}

	filteredRules := sp.filterCandidateRules(dep, relevantRules)
	return sp.matchFilteredRules(ctx, dep, filteredRules, set)
}

// candidateRules is the set of rules that were a candidate for at least one
// package: their target package is in the build, at a version inside the
// rule's range. The test runner that go test generates does not count as a
// target package. A candidate may still match nothing in the package source.
type candidateRules struct {
	mu    sync.Mutex
	rules map[rule.InstRule]struct{}
}

func newCandidateRules() *candidateRules {
	return &candidateRules{rules: make(map[rule.InstRule]struct{})}
}

func (cr *candidateRules) add(r rule.InstRule) {
	if cr == nil {
		return
	}
	cr.mu.Lock()
	defer cr.mu.Unlock()
	cr.rules[r] = struct{}{}
}

func (cr *candidateRules) contains(r rule.InstRule) bool {
	if cr == nil {
		return false
	}
	cr.mu.Lock()
	defer cr.mu.Unlock()
	_, ok := cr.rules[r]
	return ok
}

func (sp *setupPhase) filterCandidateRules(dep *Dependency, rules []rule.InstRule) []rule.InstRule {
	filteredRules := make([]rule.InstRule, 0, len(rules))
	for _, r := range rules {
		if !matchVersion(dep, r) {
			sp.reportDecision("", r, "version_mismatch")
			if unresolvedVersionSkip(dep.Version, r.GetVersion()) {
				// Per-rule: setup drops individual rules, so each skip is actionable.
				warnUnresolvedVersionSkip(sp.Warn, dep.ImportPath, r.GetVersion(),
					"rule", r.GetName(),
				)
			}
			continue
		}
		if !sp.canCallMethod(dep, r) {
			sp.reportDecision("", r, "receiver_not_in_deps")
			continue
		}
		// The source of the test runner that go test generates, which compiles as
		// main, does not exist yet, so no rule can match in it.
		if !dep.IsTest || len(dep.Sources) > 0 {
			sp.candidateRules.add(r)
		}
		filteredRules = append(filteredRules, r)
	}
	return filteredRules
}

func (sp *setupPhase) matchFilteredRules(
	ctx context.Context,
	dep *Dependency,
	filteredRules []rule.InstRule,
	set *rule.InstRuleSet,
) (*rule.InstRuleSet, error) {
	// Separate file rules from rules that need precise matching
	preciseRules := make([]rule.InstRule, 0, len(filteredRules))
	var trees []*dst.File
	parseTrees := func() ([]*dst.File, error) {
		if trees == nil {
			var err error
			trees, err = parsePackageSources(ctx, dep)
			if err != nil {
				return nil, err
			}
		}
		return trees, nil
	}
	for _, r := range filteredRules {
		if fr, ok := r.(*rule.InstFileRule); ok {
			applies, matchErr := fileRuleApplies(dep, fr, parseTrees)
			if matchErr != nil {
				return nil, matchErr
			}
			if !applies {
				sp.Debug("Skip file rule, where clause did not match", "rule", fr, "dep", dep)
				continue
			}
			set.AddFileRule(fr)
			sp.reportDecision("", r, "")
			sp.Debug("Match file rule", "rule", fr, "dep", dep)
			continue
		}
		// We can't decide whether the rule is applicable yet, add it to the
		// precise rules list to be processed later.
		preciseRules = append(preciseRules, r)
	}

	ruleFilters, err := compileRuleFilters(preciseRules)
	if err != nil {
		return nil, err
	}

	// Package-level import pre-filter: when the package's direct imports are
	// known from the package graph, drop function_call and struct_literal rules
	// whose target package is not imported before reading/parsing any files.
	ruleFilters = sp.filterRulesByPkgImports(dep, ruleFilters)

	if len(ruleFilters) == 0 {
		if err = markIgnoredCallFiles(dep, set); err != nil {
			return nil, err
		}
		if !set.IsEmpty() && len(dep.Sources) > 0 {
			name, parseErr := packageNameForSet(dep, trees)
			if parseErr != nil {
				return nil, parseErr
			}
			set.SetPackageName(name)
		}

		return set, nil
	}

	return sp.preciseMatchingWithFilters(ctx, dep, ruleFilters, set, trees)
}

// packageNameForSet reuses the parsed package clause when available.
func packageNameForSet(dep *Dependency, trees []*dst.File) (string, error) {
	if len(trees) > 0 {
		return trees[0].Name.Name, nil
	}
	return ast.ParsePackageName(dep.Sources[0])
}

func parsePackageSources(ctx context.Context, dep *Dependency) ([]*dst.File, error) {
	trees := make([]*dst.File, 0, len(dep.Sources))
	for _, source := range dep.Sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tree, err := ast.ParseFileFast(source)
		if err != nil {
			return nil, err
		}
		trees = append(trees, tree)
	}
	return trees, nil
}

// fileRuleApplies evaluates a file rule's where clause across the package.
// parseTrees supplies the ASTs lazily so a pure is_test clause needs no parse.
func fileRuleApplies(dep *Dependency, fr *rule.InstFileRule, parseTrees func() ([]*dst.File, error)) (bool, error) {
	if fr.GetWhere() == nil {
		return true, nil
	}
	f, err := build(fr.GetWhere())
	if err != nil {
		return false, ex.Wrapf(err, "build where filter for rule %q", fr.GetName())
	}
	if f == nil {
		return true, nil
	}
	var trees []*dst.File
	if needsPackage(f) {
		if trees, err = parseTrees(); err != nil {
			return false, err
		}
	}
	return f.Match(&matchContext{IsTest: dep.IsTest || util.IsTestBuild(dep.Sources), Package: trees}), nil
}

// ruleFilter pairs a rule with its pre-compiled where filter (if any).
// Using a struct instead of parallel slices prevents index-desync bugs if
// the rules slice is ever sorted or deduplicated before this point.
type ruleFilter struct {
	rule  rule.InstRule
	where filter // nil means no where clause — apply unconditionally
}

func compileRuleFilters(rules []rule.InstRule) ([]ruleFilter, error) {
	ruleFilters := make([]ruleFilter, 0, len(rules))
	for _, r := range rules {
		var f filter
		if where := r.GetWhere(); where != nil {
			var err error
			f, err = build(where)
			if err != nil {
				return nil, ex.Wrapf(err, "build where filter for rule %q", r.GetName())
			}
		}
		ruleFilters = append(ruleFilters, ruleFilter{rule: r, where: f})
	}
	return ruleFilters, nil
}

// canUseFastCallLitPath reports whether every rule in ruleFilters is a
// function_call or struct_literal rule whose where filter does not need a
// full *dst.File.
func canUseFastCallLitPath(ruleFilters []ruleFilter) bool {
	for _, rf := range ruleFilters {
		if filterNeedsAST(rf.where) {
			return false
		}
		switch r := rf.rule.(type) {
		case *rule.InstCallRule:
			if r.MethodCall != "" {
				return false
			}
		case *rule.InstLitRule:
		default:
			return false
		}
	}
	return true
}

type qualifiedName struct {
	importPath string
	name       string
}

type fileCallLiterals struct {
	calls    map[qualifiedName]struct{}
	literals map[qualifiedName]struct{}
}

type preciseMatchEnv struct {
	dep              *Dependency
	ruleFilters      []ruleFilter
	isTest           bool
	hasCallLitRules  bool
	hasPkgNameFilter bool
	known            map[string]bool
	set              *rule.InstRuleSet
}

func goastWithoutTypeArguments(expr goast.Expr) goast.Expr {
	switch e := expr.(type) {
	case *goast.IndexExpr:
		return e.X
	case *goast.IndexListExpr:
		return e.X
	default:
		return expr
	}
}

func collectGoASTCallsAndLiterals(
	file *goast.File,
	aliases map[string]string,
	dotImportedPaths map[string]bool,
) fileCallLiterals {
	res := fileCallLiterals{
		calls:    make(map[qualifiedName]struct{}),
		literals: make(map[qualifiedName]struct{}),
	}
	goast.Inspect(file, func(n goast.Node) bool {
		switch node := n.(type) {
		case *goast.CallExpr:
			collectGoASTCall(node, aliases, dotImportedPaths, res)
		case *goast.CompositeLit:
			sel, ok := goastWithoutTypeArguments(node.Type).(*goast.SelectorExpr)
			if !ok {
				return true
			}
			ident, isIdent := sel.X.(*goast.Ident)
			if !isIdent {
				return true
			}
			if pkgPath, hasAlias := aliases[ident.Name]; hasAlias {
				res.literals[qualifiedName{importPath: pkgPath, name: sel.Sel.Name}] = struct{}{}
			}
		}
		return true
	})
	return res
}

// collectGoASTCall records node in res if it is a qualified call to an
// aliased package, or an unqualified call that matches one of
// dotImportedPaths.
func collectGoASTCall(
	node *goast.CallExpr,
	aliases map[string]string,
	dotImportedPaths map[string]bool,
	res fileCallLiterals,
) {
	fun := goastWithoutTypeArguments(node.Fun)
	// An unqualified call, e.g. Get() rather than pkg.Get(), matches when the
	// file dot-imports one of the rules' packages.
	if ident, ok := fun.(*goast.Ident); ok {
		if ident.Obj == nil {
			for path := range dotImportedPaths {
				res.calls[qualifiedName{importPath: path, name: ident.Name}] = struct{}{}
			}
		}
		return
	}
	sel, ok := fun.(*goast.SelectorExpr)
	if !ok {
		return
	}
	ident, isIdent := sel.X.(*goast.Ident)
	if !isIdent || ident.Obj != nil {
		return
	}
	if pkgPath, hasAlias := aliases[ident.Name]; hasAlias {
		res.calls[qualifiedName{importPath: pkgPath, name: sel.Sel.Name}] = struct{}{}
	}
}

func collectDSTCallsAndLiterals(
	file *dst.File,
	aliases map[string]string,
	dotImportedPaths map[string]bool,
) fileCallLiterals {
	res := fileCallLiterals{
		calls:    make(map[qualifiedName]struct{}),
		literals: make(map[qualifiedName]struct{}),
	}
	dst.Inspect(file, func(n dst.Node) bool {
		switch node := n.(type) {
		case *dst.CallExpr:
			if target, ok := ast.CallTarget(node, aliases); ok {
				res.calls[qualifiedName{importPath: target.ImportPath, name: target.Name}] = struct{}{}
				break
			}
			// An unqualified call, e.g. Get() rather than pkg.Get(), matches
			// when the file dot-imports one of the rules' packages.
			if ident, ok := ast.WithoutTypeArguments(node.Fun).(*dst.Ident); ok && ident.Obj == nil {
				for path := range dotImportedPaths {
					res.calls[qualifiedName{importPath: path, name: ident.Name}] = struct{}{}
				}
			}
		case *dst.CompositeLit:
			if target, ok := ast.LiteralTarget(node, aliases); ok {
				res.literals[qualifiedName{importPath: target.ImportPath, name: target.Name}] = struct{}{}
			}
		}
		return true
	})
	return res
}

// matchCallLitFast matches function_call and struct_literal rules without DST
// decoration. Each source file is read once, its imports parsed with
// parser.ImportsOnly, and a plain go/parser full parse runs lazily only when at
// least one rule's import and target identifier both appear in the file.
func (sp *setupPhase) matchCallLitFast(ctx context.Context, env *preciseMatchEnv) (*rule.InstRuleSet, error) {
	for _, source := range env.dep.Sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := sp.matchCallLitFile(env, source); err != nil {
			return nil, err
		}
	}
	return env.set, nil
}

func (sp *setupPhase) matchCallLitFile(env *preciseMatchEnv, source string) error {
	src, err := os.ReadFile(source)
	if err != nil {
		return ex.Wrapf(err, "failed to read file %s", source)
	}

	fset := token.NewFileSet()
	impFile, err := parser.ParseFile(fset, filepath.Base(source), src, parser.ImportsOnly)
	if err != nil {
		return ex.Wrapf(err, "failed to parse file %s", source)
	}
	env.set.SetPackageName(impFile.Name.Name)

	if ast.ContainsIgnoringCR(src, "//"+util.DirectivePrefix) {
		dstTree, parseErr := ast.ParseBytesFast(source, src)
		if parseErr != nil {
			return parseErr
		}
		sp.warnUnknownDirectives(source, dstTree, env.known)
		if ast.ContainsIgnoringCR(src, "//"+util.DirectiveIgnore) && suppressesHooks(dstTree) {
			env.set.AddIgnoredCallFile(source)
		}
	}

	aliases, imported, dotImported := ast.GoASTImportAliasMap(impFile, sp.resolvedNames)
	mctx := matchContext{
		IsTest:        env.isTest,
		SourceFile:    source,
		PackageName:   impFile.Name.Name,
		ResolvedNames: sp.resolvedNames,
	}

	surviving := sp.filterCallLitCandidates(source, src, env.ruleFilters, &mctx, imported)
	if len(surviving) == 0 {
		return nil
	}

	fullFile, err := parser.ParseFile(fset, filepath.Base(source), src, 0)
	if err != nil {
		return ex.Wrapf(err, "failed to parse file %s", source)
	}
	found := collectGoASTCallsAndLiterals(fullFile, aliases, dotImported)
	sp.applyCallLitMatches(env, source, surviving, found)
	return nil
}

func callLitRuleCanInjectCode(r rule.InstRule) bool {
	switch rt := r.(type) {
	case *rule.InstCallRule:
		return rt.Replace != "" || len(rt.AppendArgs) > 0
	case *rule.InstLitRule:
		return rt.Pointer != "" || rt.Value != "" || len(rt.Field) > 0
	default:
		return false
	}
}

func (sp *setupPhase) filterCallLitCandidates(
	source string,
	src []byte,
	ruleFilters []ruleFilter,
	mctx *matchContext,
	imported map[string]bool,
) []rule.InstRule {
	var eligible []rule.InstRule
	hasTextMatch := false
	for _, rf := range ruleFilters {
		if rf.where != nil && !rf.where.Match(mctx) {
			sp.reportDecision(source, rf.rule, "where_mismatch")
			continue
		}
		switch r := rf.rule.(type) {
		case *rule.InstCallRule:
			if !imported[r.ImportPath] {
				sp.reportDecision(source, r, "import_not_found")
				continue
			}
			eligible = append(eligible, r)
			if !hasTextMatch && bytes.Contains(src, []byte(r.FuncName)) {
				hasTextMatch = true
			}
		case *rule.InstLitRule:
			if !imported[r.ImportPath] {
				sp.reportDecision(source, r, "import_not_found")
				continue
			}
			eligible = append(eligible, r)
			if !hasTextMatch && bytes.Contains(src, []byte(r.TypeName)) {
				hasTextMatch = true
			}
		}
	}
	if !hasTextMatch {
		for _, r := range eligible {
			switch r.(type) {
			case *rule.InstCallRule:
				sp.reportDecision(source, r, "call_not_found")
			case *rule.InstLitRule:
				sp.reportDecision(source, r, "literal_not_found")
			}
		}
		return nil
	}
	return eligible
}

func (sp *setupPhase) applyCallLitMatches(
	env *preciseMatchEnv,
	source string,
	rules []rule.InstRule,
	found fileCallLiterals,
) {
	// Instrumentation groups calls before literals, then sorts by explicit order.
	rules = slices.Clone(rules)
	slices.SortStableFunc(rules, func(a, b rule.InstRule) int {
		if order := cmp.Compare(a.GetOrder(), b.GetOrder()); order != 0 {
			return order
		}
		_, aCall := a.(*rule.InstCallRule)
		_, bCall := b.(*rule.InstCallRule)
		switch {
		case aCall && !bCall:
			return -1
		case !aCall && bCall:
			return 1
		default:
			return 0
		}
	})
	injected := false
	for _, r := range rules {
		switch rt := r.(type) {
		case *rule.InstCallRule:
			_, ok := found.calls[qualifiedName{importPath: rt.ImportPath, name: rt.FuncName}]
			if ok || injected {
				env.set.AddCallRule(source, rt)
				sp.Debug("Match call rule", "rule", rt, "dep", env.dep)
				sp.reportDecision(source, rt, "")
				if callLitRuleCanInjectCode(rt) {
					injected = true
				}
			} else {
				sp.reportDecision(source, rt, "call_not_found")
			}
		case *rule.InstLitRule:
			_, ok := found.literals[qualifiedName{importPath: rt.ImportPath, name: rt.TypeName}]
			if ok || injected {
				env.set.AddLitRule(source, rt)
				sp.Debug("Match literal rule", "rule", rt, "dep", env.dep)
				sp.reportDecision(source, rt, "")
				if callLitRuleCanInjectCode(rt) {
					injected = true
				}
			} else {
				sp.reportDecision(source, rt, "literal_not_found")
			}
		}
	}
}

func fileHasCodeInjectingRule(set *rule.InstRuleSet, source string) bool {
	return len(set.FileRules) > 0 ||
		len(set.FuncRules[source]) > 0 ||
		len(set.StructRules[source]) > 0 ||
		len(set.RawRules[source]) > 0 ||
		len(set.DirectiveRules[source]) > 0 ||
		len(set.DeclRules[source]) > 0 ||
		len(set.CallRules[source]) > 0
}

// preciseMatching performs AST-based matching of instrumentation rules against
// the dependency's source files. It returns the rule set with the matched rules.
//
// If a rule carries a where clause, the compiled filter is evaluated against
// each source file before the standard AST match. Only files for which the
// filter passes proceed to the type-specific matching step.
func (sp *setupPhase) preciseMatching(
	ctx context.Context,
	dep *Dependency,
	rules []rule.InstRule,
	set *rule.InstRuleSet,
) (*rule.InstRuleSet, error) {
	ruleFilters, err := compileRuleFilters(rules)
	if err != nil {
		return nil, err
	}
	return sp.preciseMatchingWithFilters(ctx, dep, ruleFilters, set, nil)
}

func (sp *setupPhase) preciseMatchingWithFilters(
	ctx context.Context,
	dep *Dependency,
	ruleFilters []ruleFilter,
	set *rule.InstRuleSet,
	trees []*dst.File,
) (*rule.InstRuleSet, error) {
	if len(dep.Sources) == 0 {
		for _, rf := range ruleFilters {
			sp.reportDecision("", rf.rule, "no_source_files")
		}
		return set, nil
	}

	env := &preciseMatchEnv{
		dep:         dep,
		ruleFilters: ruleFilters,
		// IsTest is a property of the whole compile (every file in a test build
		// shares it), so compute it once and reuse it across each file's context.
		isTest:           dep.IsTest || util.IsTestBuild(dep.Sources),
		hasCallLitRules:  hasDirectImportRules(ruleFilters),
		hasPkgNameFilter: hasPackageNameFilters(ruleFilters),
		known:            knownDirectiveNames(ruleFilters),
		set:              set,
	}

	if len(set.FileRules) == 0 && canUseFastCallLitPath(ruleFilters) {
		return sp.matchCallLitFast(ctx, env)
	}

	for i, source := range dep.Sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var tree *dst.File
		if trees != nil {
			tree = trees[i]
		}
		if err := sp.matchGeneralFile(env, source, tree); err != nil {
			return nil, err
		}
	}
	return set, nil
}

func hasPackageNameFilters(ruleFilters []ruleFilter) bool {
	for _, rf := range ruleFilters {
		if filterUsesPackageName(rf.where) {
			return true
		}
	}
	return false
}

func hasDirectImportRules(ruleFilters []ruleFilter) bool {
	for _, rf := range ruleFilters {
		if _, ok := directImportRequirement(rf.rule); ok {
			return true
		}
	}
	return false
}

type astRequirement uint8

const (
	astNotNeeded astRequirement = iota
	astWithoutComments
	astWithComments
)

func (sp *setupPhase) ruleNeedsAST(
	rf ruleFilter,
	mctx *matchContext,
	src []byte,
	imported map[string]bool,
) astRequirement {
	whereState := evalWhereNoAST(rf.where, mctx, src)
	if whereState == whereFalse {
		return astNotNeeded
	}
	if sp.decision == nil {
		if impPath, needsImport := directImportRequirement(rf.rule); needsImport &&
			imported != nil && !imported[impPath] {
			return astNotNeeded
		}
	}
	ruleReq := sp.ruleItselfNeedsAST(rf.rule, src)
	if whereState == whereUnknown {
		if sp.decision != nil || ruleReq != astNotNeeded || isCallOrLitRule(rf.rule) {
			if filterUsesDirective(rf.where) || ruleReq == astWithComments {
				return astWithComments
			}
			return astWithoutComments
		}
		return astNotNeeded
	}
	return ruleReq
}

// signatureFiltersMayMatch reports whether src can hold a function body that
// passes the signature filters of r, a rule without func. A type written in
// source holds the last identifier of the type name, whatever the import
// alias, so a file without it cannot match.
func signatureFiltersMayMatch(r *rule.InstRawRule, src []byte) bool {
	if !bytes.Contains(src, []byte("func")) {
		return false
	}
	has := func(typeName string) bool {
		name := lastTypeIdentifier(typeName)
		return name == "" || bytes.Contains(src, []byte(name))
	}
	for _, typeName := range []string{r.Result, r.LastResult, r.Param} {
		if typeName != "" && !has(typeName) {
			return false
		}
	}
	if sig := r.Signature; sig != nil {
		for _, typeName := range slices.Concat(sig.Args, sig.Returns) {
			if !has(typeName) {
				return false
			}
		}
	}
	if sig := r.SignatureContains; sig != nil {
		types := slices.Concat(sig.Args, sig.Returns)
		if len(types) > 0 && !slices.ContainsFunc(types, has) {
			return false
		}
	}
	return true
}

// lastTypeIdentifier returns the last identifier of typeName, such as Context
// for context.Context or Request for *net/http.Request. It returns "" when
// the type can match source that does not hold it: any and interface{} match
// each other.
func lastTypeIdentifier(typeName string) string {
	isIdent := func(c byte) bool {
		return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	end := len(typeName)
	for end > 0 && !isIdent(typeName[end-1]) {
		end--
	}
	start := end
	for start > 0 && isIdent(typeName[start-1]) {
		start--
	}
	switch name := typeName[start:end]; name {
	case "any", "interface":
		return ""
	default:
		return name
	}
}

func isCallOrLitRule(r rule.InstRule) bool {
	switch r.(type) {
	case *rule.InstCallRule, *rule.InstLitRule:
		return true
	default:
		return false
	}
}

func (sp *setupPhase) ruleItselfNeedsAST(r rule.InstRule, src []byte) astRequirement {
	switch rt := r.(type) {
	case *rule.InstFuncRule:
		if !bytes.Contains(src, []byte(rt.Func)) {
			return astNotNeeded
		}
		if sp.decision == nil && rt.Recv != "" && !bytes.Contains(src, []byte(strings.TrimLeft(rt.Recv, "*"))) {
			return astNotNeeded
		}
		return astWithoutComments
	case *rule.InstRawRule:
		if rt.Func == "" {
			if !signatureFiltersMayMatch(rt, src) {
				return astNotNeeded
			}
			return ignoreAwareAST(src)
		}
		if !bytes.Contains(src, []byte(rt.Func)) {
			return astNotNeeded
		}
		if sp.decision == nil && rt.Recv != "" && !bytes.Contains(src, []byte(strings.TrimLeft(rt.Recv, "*"))) {
			return astNotNeeded
		}
		return ignoreAwareAST(src)
	case *rule.InstStructRule:
		if rt.Struct.IsPattern() {
			if !bytes.Contains(src, []byte("struct")) {
				return astNotNeeded
			}
			return astWithoutComments
		}
		if !bytes.Contains(src, []byte(rt.Struct.Name)) {
			return astNotNeeded
		}
		return astWithoutComments
	case *rule.InstDeclRule:
		if !bytes.Contains(src, []byte(rt.Identifier)) {
			return astNotNeeded
		}
		return astWithoutComments
	case *rule.InstDirectiveRule:
		if !ast.ContainsIgnoringCR(src, "//"+rt.Directive) {
			return astNotNeeded
		}
		return astWithComments
	case *rule.InstCallRule, *rule.InstLitRule:
		return astNotNeeded
	default:
		return astWithoutComments
	}
}

// ignoreAwareAST returns the AST that a rule needs to see //otelc:ignore above
// a function: with comments when src can hold the directive.
func ignoreAwareAST(src []byte) astRequirement {
	if ast.ContainsIgnoringCR(src, "//"+util.DirectiveIgnore) {
		return astWithComments
	}
	return astWithoutComments
}

func (sp *setupPhase) generalFileASTRequirement(
	ruleFilters []ruleFilter,
	mctx *matchContext,
	src []byte,
	imported map[string]bool,
) astRequirement {
	req := astNotNeeded
	for _, rf := range ruleFilters {
		ruleReq := sp.ruleNeedsAST(rf, mctx, src, imported)
		if ruleReq == astWithComments {
			return astWithComments
		}
		if ruleReq == astWithoutComments {
			req = astWithoutComments
		}
	}
	return req
}

func (sp *setupPhase) matchGeneralFile(env *preciseMatchEnv, source string, tree *dst.File) error {
	src, err := os.ReadFile(source)
	if err != nil {
		return ex.Wrapf(err, "failed to read file %s", source)
	}

	if tree != nil {
		return sp.matchParsedGeneralFile(env, source, src, tree, true)
	}
	if ast.ContainsIgnoringCR(src, "//"+util.DirectivePrefix) {
		return sp.matchGeneralFileAST(env, source, src, true)
	}

	mctx := matchContext{
		IsTest:        env.isTest,
		SourceFile:    source,
		ResolvedNames: sp.resolvedNames,
	}
	var fset *token.FileSet
	var aliases map[string]string
	var imported map[string]bool
	var dotImported map[string]bool
	if env.hasCallLitRules || env.hasPkgNameFilter {
		parseMode := parser.PackageClauseOnly
		if env.hasCallLitRules {
			parseMode = parser.ImportsOnly
		}
		fset = token.NewFileSet()
		hdrFile, parseErr := parser.ParseFile(fset, filepath.Base(source), src, parseMode)
		if parseErr != nil {
			return ex.Wrapf(parseErr, "failed to parse file %s", source)
		}
		env.set.SetPackageName(hdrFile.Name.Name)
		mctx.PackageName = hdrFile.Name.Name
		if env.hasCallLitRules {
			aliases, imported, dotImported = ast.GoASTImportAliasMap(hdrFile, sp.resolvedNames)
		}
	}

	req := sp.generalFileASTRequirement(env.ruleFilters, &mctx, src, imported)
	if req != astNotNeeded {
		return sp.matchGeneralFileAST(env, source, src, req == astWithComments)
	}
	if fset == nil {
		fset = token.NewFileSet()
		hdrFile, parseErr := parser.ParseFile(fset, filepath.Base(source), src, parser.PackageClauseOnly)
		if parseErr != nil {
			return ex.Wrapf(parseErr, "failed to parse file %s", source)
		}
		env.set.SetPackageName(hdrFile.Name.Name)
		mctx.PackageName = hdrFile.Name.Name
	}
	return sp.matchGeneralFileNoAST(env, &generalFileScan{
		source:      source,
		src:         src,
		fset:        fset,
		mctx:        &mctx,
		aliases:     aliases,
		imported:    imported,
		dotImported: dotImported,
	})
}

type generalFileScan struct {
	source      string
	src         []byte
	fset        *token.FileSet
	mctx        *matchContext
	aliases     map[string]string
	imported    map[string]bool
	dotImported map[string]bool
}

func (sp *setupPhase) matchGeneralFileNoAST(env *preciseMatchEnv, scan *generalFileScan) error {
	var deferredCallLit []rule.InstRule
	var deferredMethodCall []*rule.InstCallRule
	hasTextMatch := false
	// origIndex tracks each rule's position in env.ruleFilters, so the call
	// rules this matches can be restored to that relative order below:
	// groupRules documents "then in the order setup matched them" as the
	// tie-break for equal rule order, and applyMethodCallNoAST below is
	// called, and so adds its matches, before applyCallLitNoAST regardless
	// of how method_call and function_call rules were interleaved in the
	// rule set, which the AST matching path (matchGeneralFileAST) does not
	// do: it keeps every call rule in one slice throughout.
	origIndex := make(map[rule.InstRule]int, len(env.ruleFilters))

	for i, rf := range env.ruleFilters {
		origIndex[rf.rule] = i
		if evalWhereNoAST(rf.where, scan.mctx, scan.src) == whereFalse {
			sp.reportDecision(scan.source, rf.rule, "where_mismatch")
			continue
		}
		switch rt := rf.rule.(type) {
		case *rule.InstFuncRule, *rule.InstRawRule:
			sp.reportDecision(scan.source, rf.rule, "function_not_found")
		case *rule.InstStructRule:
			sp.reportDecision(scan.source, rf.rule, "struct_not_found")
		case *rule.InstDeclRule:
			sp.reportDecision(scan.source, rf.rule, "declaration_not_found")
		case *rule.InstDirectiveRule:
			sp.reportDecision(scan.source, rf.rule, "directive_not_found")
		case *rule.InstCallRule:
			if rt.MethodCall != "" {
				deferredMethodCall = append(deferredMethodCall, rt)
				continue
			}
			if !scan.imported[rt.ImportPath] {
				sp.reportDecision(scan.source, rt, "import_not_found")
				continue
			}
			deferredCallLit = append(deferredCallLit, rt)
			if !hasTextMatch && bytes.Contains(scan.src, []byte(rt.FuncName)) {
				hasTextMatch = true
			}
		case *rule.InstLitRule:
			if !scan.imported[rt.ImportPath] {
				sp.reportDecision(scan.source, rt, "import_not_found")
				continue
			}
			deferredCallLit = append(deferredCallLit, rt)
			if !hasTextMatch && bytes.Contains(scan.src, []byte(rt.TypeName)) {
				hasTextMatch = true
			}
		case *rule.InstFileRule:
		default:
			util.ShouldNotReachHere()
		}
	}

	baseline := len(env.set.CallRules[scan.source])
	hasMethodCallMatch := false
	if len(deferredMethodCall) > 0 {
		hasMethodCallMatch = sp.applyMethodCallNoAST(env, scan, deferredMethodCall)
	}
	if len(deferredCallLit) > 0 {
		if err := sp.applyCallLitNoAST(env, scan, deferredCallLit, hasTextMatch, hasMethodCallMatch); err != nil {
			return err
		}
	}
	// Restore the relative order the two calls above disturbed: they always
	// add every method_call match before any function_call match, while
	// groupRules later expects ties on equal rule order broken by "the
	// order setup matched them" (see origIndex above).
	added := env.set.CallRules[scan.source]
	if tail := added[baseline:]; len(tail) > 1 {
		slices.SortStableFunc(tail, func(a, b *rule.InstCallRule) int {
			return cmp.Compare(origIndex[a], origIndex[b])
		})
	}
	return nil
}

// applyMethodCallNoAST attaches each method_call rule in rules whose method
// name appears in the file's bytes; a method call expression (x.Method(...))
// must spell the method identifier in source, so a file without it cannot
// match. This cannot confirm a match, since that requires resolving the
// receiver's type, which happens later during toolexec's type-check; it only
// rules out files that cannot possibly match. When another code-injecting
// rule already matched this package, rules are kept unconditionally, since
// injected code may introduce new method calls the file's own bytes do not
// contain, mirroring the same conservative keep used for function_call and
// struct_literal rules in applyCallLitNoAST. It reports whether it kept any
// rule, so applyCallLitNoAST's own forceKeep decision can account for a
// method_call rule's replace or append_args having introduced a
// function_call or struct_literal the file's own bytes do not contain yet.
func (sp *setupPhase) applyMethodCallNoAST(
	env *preciseMatchEnv, scan *generalFileScan, rules []*rule.InstCallRule,
) bool {
	forceKeep := len(env.set.FileRules) > 0
	matched := false
	for _, rt := range rules {
		if !forceKeep && !bytes.Contains(scan.src, []byte(rt.FuncName)) {
			sp.reportDecision(scan.source, rt, "call_not_found")
			continue
		}
		env.set.AddCallRule(scan.source, rt)
		sp.Debug("Match call rule", "rule", rt, "dep", env.dep)
		sp.reportDecision(scan.source, rt, "")
		matched = true
	}
	return matched
}

func (sp *setupPhase) applyCallLitNoAST(
	env *preciseMatchEnv,
	scan *generalFileScan,
	deferredCallLit []rule.InstRule,
	hasTextMatch bool,
	hasMethodCallMatch bool,
) error {
	if len(env.set.FileRules) > 0 || hasMethodCallMatch {
		for _, r := range deferredCallLit {
			switch rt := r.(type) {
			case *rule.InstCallRule:
				env.set.AddCallRule(scan.source, rt)
				sp.Debug("Match call rule", "rule", rt, "dep", env.dep)
				sp.reportDecision(scan.source, rt, "")
			case *rule.InstLitRule:
				env.set.AddLitRule(scan.source, rt)
				sp.Debug("Match literal rule", "rule", rt, "dep", env.dep)
				sp.reportDecision(scan.source, rt, "")
			}
		}
		return nil
	}
	if !hasTextMatch {
		for _, r := range deferredCallLit {
			switch r.(type) {
			case *rule.InstCallRule:
				sp.reportDecision(scan.source, r, "call_not_found")
			case *rule.InstLitRule:
				sp.reportDecision(scan.source, r, "literal_not_found")
			}
		}
		return nil
	}

	fullFile, err := parser.ParseFile(scan.fset, filepath.Base(scan.source), scan.src, 0)
	if err != nil {
		return ex.Wrapf(err, "failed to parse file %s", scan.source)
	}
	found := collectGoASTCallsAndLiterals(fullFile, scan.aliases, scan.dotImported)
	sp.applyCallLitMatches(env, scan.source, deferredCallLit, found)
	return nil
}

func (sp *setupPhase) matchGeneralFileAST(
	env *preciseMatchEnv,
	source string,
	src []byte,
	withComments bool,
) error {
	var tree *dst.File
	var err error
	if withComments {
		tree, err = ast.ParseBytesFast(source, src)
	} else {
		tree, err = ast.ParseBytesFastNoComments(source, src)
	}
	if err != nil {
		return err
	}
	return sp.matchParsedGeneralFile(env, source, src, tree, withComments)
}

func (sp *setupPhase) matchParsedGeneralFile(
	env *preciseMatchEnv,
	source string,
	src []byte,
	tree *dst.File,
	withComments bool,
) error {
	// All files in a Go package share the same declared package name, so
	// this is idempotent across iterations; SetPackageName asserts non-empty.
	env.set.SetPackageName(tree.Name.Name)

	if withComments && ast.ContainsIgnoringCR(src, "//"+util.DirectivePrefix) {
		sp.warnUnknownDirectives(source, tree, env.known)
		if ast.ContainsIgnoringCR(src, "//"+util.DirectiveIgnore) && suppressesHooks(tree) {
			env.set.AddIgnoredCallFile(source)
		}
	}

	// mctx is allocated once per source file and reused across all rules
	// evaluated against that file. All fields are constant for a given
	// source file, so no updates are needed inside the inner loop.
	mctx := matchContext{
		IsTest:        env.isTest,
		SourceFile:    source,
		PackageName:   tree.Name.Name,
		AST:           tree,
		ResolvedNames: sp.resolvedNames,
	}

	var deferredCallLit []rule.InstRule
	hasMethodCall := false
	for _, rf := range env.ruleFilters {
		// Evaluate the where filter if one is defined for this rule.
		// A nil filter means the rule applies to all files unconditionally.
		if rf.where != nil && !rf.where.Match(&mctx) {
			sp.reportDecision(source, rf.rule, "where_mismatch")
			continue
		}
		switch rt := rf.rule.(type) {
		case *rule.InstCallRule:
			if rt.MethodCall != "" {
				hasMethodCall = true
			}
			deferredCallLit = append(deferredCallLit, rt)
			continue
		case *rule.InstLitRule:
			deferredCallLit = append(deferredCallLit, rt)
			continue
		}
		if err := sp.matchOneRule(tree, source, rf.rule, env.set, env.dep); err != nil {
			return err
		}
	}

	if len(deferredCallLit) > 0 {
		sp.matchDeferredCallLitRules(env, tree, source, deferredCallLit, hasMethodCall)
	}
	return nil
}

// matchDeferredCallLitRules resolves function_call and struct_literal rules on
// the general path. If another code-injecting rule matched this file or package,
// imported call/literal rules are kept conservatively because injected code may
// introduce new calls or literals; otherwise exact AST callsite/literal
// presence is required.
func (sp *setupPhase) matchDeferredCallLitRules(
	env *preciseMatchEnv,
	tree *dst.File,
	source string,
	rules []rule.InstRule,
	hasMethodCall bool,
) {
	if hasMethodCall || fileHasCodeInjectingRule(env.set, source) {
		for _, r := range rules {
			var reason string
			switch rt := r.(type) {
			case *rule.InstCallRule:
				reason = sp.matchCallRule(tree, source, rt, env.set, env.dep)
			case *rule.InstLitRule:
				reason = sp.matchLitRule(tree, source, rt, env.set, env.dep)
			}
			sp.reportDecision(source, r, reason)
		}
		return
	}

	var imported []rule.InstRule
	for _, r := range rules {
		impPath, _ := directImportRequirement(r)
		if !ast.FileImports(tree, impPath) {
			sp.reportDecision(source, r, "import_not_found")
			continue
		}
		imported = append(imported, r)
	}
	if len(imported) == 0 {
		return
	}
	found := collectDSTCallsAndLiterals(tree, ast.ImportAliasMap(tree, sp.resolvedNames), ast.DotImportedPaths(tree))
	sp.applyCallLitMatches(env, source, imported, found)
}

func knownDirectiveNames(ruleFilters []ruleFilter) map[string]bool {
	known := make(map[string]bool, len(util.BuiltinDirectives))
	for _, name := range util.BuiltinDirectives {
		known[name] = true
	}
	for _, rf := range ruleFilters {
		if dr, ok := rf.rule.(*rule.InstDirectiveRule); ok {
			known[dr.Directive] = true
		}
	}
	return known
}

// warnUnknownDirectives logs a warning for every otelc: directive comment in
// tree that matches no name in known.
func (sp *setupPhase) warnUnknownDirectives(source string, tree *dst.File, known map[string]bool) {
	for _, name := range ast.UnknownDirectiveNames(tree, known) {
		sp.Warn("Unrecognized directive comment", "directive", name, "file", source)
	}
}

// matchOneRule performs precise AST matching for a single rule against a parsed
// source file, adding the rule to the set if it matches.
func (sp *setupPhase) matchOneRule(
	tree *dst.File,
	source string,
	r rule.InstRule,
	set *rule.InstRuleSet,
	dep *Dependency,
) error {
	reason := ""

	var rejection *string
	if sp.decision != nil {
		rejection = &reason
	}
	switch rt := r.(type) {
	case *rule.InstFuncRule:
		_, ok, err := ast.FindFuncDeclReporting(tree, rt, sp.resolvedNames, rejection)
		if err != nil {
			return err
		}
		if ok {
			set.AddFuncRule(source, rt)
			sp.Debug("Match func rule", "rule", rt, "dep", dep)
		}
	case *rule.InstStructRule:
		sp.matchStructRule(tree, source, rt, set, dep)
		return nil
	case *rule.InstRawRule:
		bodies, err := ast.FindFuncBodiesReporting(tree, rt, sp.resolvedNames, rejection)
		if err != nil {
			return err
		}
		switch {
		case slices.ContainsFunc(bodies, bodyNotIgnored):
			set.AddRawRule(source, rt)
			sp.Debug("Match raw rule", "rule", rt, "dep", dep)
		case len(bodies) > 0:
			reason = ignoredReason
		}
	case *rule.InstCallRule:
		reason = sp.matchCallRule(tree, source, rt, set, dep)
	case *rule.InstLitRule:
		reason = sp.matchLitRule(tree, source, rt, set, dep)
	case *rule.InstDirectiveRule:
		reason = sp.matchDirectiveRule(tree, source, rt, set, dep)
	case *rule.InstDeclRule:
		reason = "declaration_not_found"
		if ast.FindNamedDecl(tree, rt.Identifier, rt.Kind) != nil {
			reason = ""
			set.AddDeclRule(source, rt)
			sp.Debug("Match decl rule", "rule", rt, "dep", dep)
		}
	case *rule.InstFileRule:
		// Skip as it's already processed
	default:
		util.ShouldNotReachHere()
	}
	sp.reportDecision(source, r, reason)
	return nil
}

// ignoredReason is the match decision of a rule whose every target in a file
// has //otelc:ignore above it, or is inside such a function.
const ignoredReason = "ignored"

// bodyNotIgnored reports whether body is outside every function with
// //otelc:ignore above it. A rule changes nothing in such a function, so the
// imports of a rule that targets only such bodies must not count in the
// import cycle check.
func bodyNotIgnored(body ast.FuncBody) bool {
	return !isIgnoredFunc(body.OuterFunc())
}

// matchDirectiveRule adds r to set when tree holds its directive outside every
// function with //otelc:ignore above it, and returns the match decision.
func (sp *setupPhase) matchDirectiveRule(
	tree *dst.File,
	source string,
	r *rule.InstDirectiveRule,
	set *rule.InstRuleSet,
	dep *Dependency,
) string {
	hasDirective := func(n dst.Node) bool { return ast.NodeHasDirective(n, r.Directive) }
	if containsNode(tree, hasDirective) {
		set.AddDirectiveRule(source, r)
		sp.Debug("Match directive rule", "rule", r, "dep", dep)
		return ""
	}
	if sp.decision != nil && ast.FileHasDirective(tree, r.Directive) {
		return ignoredReason
	}
	return "directive_not_found"
}

func (sp *setupPhase) matchStructRule(
	tree *dst.File,
	source string,
	r *rule.InstStructRule,
	set *rule.InstRuleSet,
	dep *Dependency,
) {
	var matchedStructs []string
	if r.Struct.IsPattern() {
		for _, decl := range ast.FindStructTypeSpecs(tree, r.Struct.Exported) {
			if ast.IsGenericTypeSpec(decl.Spec) {
				sp.Debug("Skip generic struct for pattern rule", "rule", r, "struct", decl.Spec.Name.Name, "dep", dep)
				continue
			}
			matchedStructs = append(matchedStructs, decl.Spec.Name.Name)
		}
	} else if ast.FindStructType(tree, r.Struct.Name) != nil {
		matchedStructs = []string{r.Struct.Name}
	}
	reason := "struct_not_found"
	if len(matchedStructs) > 0 {
		reason = ""
		set.AddStructRule(source, r)
		sp.Debug("Match struct rule", "rule", r, "dep", dep, "structs", matchedStructs)
	}
	sp.reportStructDecision(source, r, reason, matchedStructs)
}

// canCallMethod reports whether dep can call the method of r, when r is a
// method_call rule. A package can only hold a value of the receiver type when
// it depends on the package of that type, or is that package. Any other rule
// can apply to dep.
func (sp *setupPhase) canCallMethod(dep *Dependency, r rule.InstRule) bool {
	cr, ok := r.(*rule.InstCallRule)
	if !ok || cr.MethodCall == "" {
		return true
	}
	return sp.imports.reaches(dep, cr.ImportPath)
}

// matchCallRule adds the call rule r to source in set. It returns the reason
// when r cannot change source, and "" otherwise.
//
// A function_call rule changes only a call written as pkg.Func(), where pkg is
// an import of the rule's package, so a file without that import has nothing
// to change. A method_call rule can match a value whose type comes from a
// package the file does not import, so it is added to every file of a package
// that canCallMethod accepts. The calls themselves are found during the
// instrument phase.
func (sp *setupPhase) matchCallRule(
	tree *dst.File,
	source string,
	r *rule.InstCallRule,
	set *rule.InstRuleSet,
	dep *Dependency,
) string {
	if r.MethodCall == "" && !ast.FileImports(tree, r.ImportPath) {
		return "import_not_found"
	}
	set.AddCallRule(source, r)
	sp.Debug("Match call rule", "rule", r, "dep", dep)
	return ""
}

// matchLitRule adds the literal rule r to source in set. It returns the reason
// when r cannot change source, and "" otherwise. A literal rule changes only a
// literal written as pkg.Type{}, where pkg is an import of the rule's package.
func (sp *setupPhase) matchLitRule(
	tree *dst.File,
	source string,
	r *rule.InstLitRule,
	set *rule.InstRuleSet,
	dep *Dependency,
) string {
	if !ast.FileImports(tree, r.ImportPath) {
		return "import_not_found"
	}
	set.AddLitRule(source, r)
	sp.Debug("Match literal rule", "rule", r, "dep", dep)
	return ""
}

func rulesFromDir(path string, skipSubmodules bool) ([]string, error) {
	var filesToProcess []string

	// Recursively traverse to each directories and include the rule files
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return ex.Wrap(err)
		}

		if skipSubmodules && d.IsDir() && p != path && util.PathExists(filepath.Join(p, goModFileName)) {
			return filepath.SkipDir
		}

		if !d.IsDir() && util.IsRuleFile(d.Name()) {
			filesToProcess = append(filesToProcess, p)
		}

		return nil
	})
	if err != nil {
		return nil, ex.Wrapf(err, "failed to walk directory %s", path)
	}

	return filesToProcess, nil
}

// customRuleFiles returns the rule files at path. path is a rule file or a
// directory that contains rule files.
func customRuleFiles(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to stat %s", path)
	}
	if info.IsDir() {
		return rulesFromDir(path, false)
	}
	return []string{path}, nil
}

// loadCustomRuleFile reads and parses the rule file at file. It returns the
// rules of the file, grouped by entry name. otelcVersion is the version of
// otelc that the rule file must support.
func loadCustomRuleFile(
	ctx context.Context,
	file, otelcVersion string,
) (map[string][]rule.InstRule, error) {
	content, err := os.ReadFile(file)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to read rule file %s", file)
	}
	rules, err := parseRuleFile(ctx, file, content, otelcVersion)
	if err != nil {
		return nil, err
	}

	grouped := make(map[string][]rule.InstRule)
	for _, r := range rules {
		grouped[r.GetName()] = append(grouped[r.GetName()], r)
	}
	return grouped, nil
}

func loadCustomRules(
	ctx context.Context,
	ruleConfig, otelcVersion string,
) ([]rule.InstRule, map[rule.InstRule]string, error) {
	rules, moduleRoots, _, err := loadCustomRulesExcluding(ctx, ruleConfig, otelcVersion, nil)
	return rules, moduleRoots, err
}

// loadCustomRulesExcluding loads custom rules from ruleConfig, skipping any
// canonical file already present in excludeFiles, and returns the canonical
// keys of all files loaded by this call.
func loadCustomRulesExcluding(
	ctx context.Context,
	ruleConfig, otelcVersion string,
	excludeFiles map[string]bool,
) ([]rule.InstRule, map[rule.InstRule]string, map[string]bool, error) {
	// Deduplicate by YAML-entry name. A single entry can expand into several
	// rules (e.g. a do: sequence with multiple modifiers), all sharing that
	// name, so each name maps to the full slice of rules it produced. When two
	// files define the same name, the last file in the list wins, and its
	// group replaces the earlier group as a unit.
	ruleSet := make(map[string][]rule.InstRule)
	ruleModuleRoots := make(map[rule.InstRule]string)
	// A file can be in the list more than one time, directly or through a
	// directory. Load each rule file only one time, and keep its rules. Each
	// time the file is in the list again, apply its rules again, so that the
	// result is the same as when the file is loaded again.
	loadedFiles := make(map[string]map[string][]rule.InstRule)
	fileModuleRoots := make(map[string]string)
	seenFiles := make(map[string]bool)
	for path := range strings.SplitSeq(ruleConfig, ",") {
		files, err := customRuleFiles(strings.TrimSpace(path))
		if err != nil {
			return nil, nil, nil, err
		}
		for _, file := range files {
			key := ruleFileKey(file)
			if excludeFiles[key] {
				continue
			}
			seenFiles[key] = true
			if _, known := fileModuleRoots[key]; !known {
				fileModuleRoots[key], err = customRuleModuleRoot(file)
				if err != nil {
					return nil, nil, nil, ex.Wrapf(err, "locating module root for custom rule %s", file)
				}
			}
			grouped, loaded := loadedFiles[key]
			if !loaded {
				grouped, err = loadCustomRuleFile(ctx, file, otelcVersion)
				if err != nil {
					return nil, nil, nil, err
				}
				loadedFiles[key] = grouped
			}
			maps.Copy(ruleSet, grouped)
			recordCustomRuleModuleRoots(ruleModuleRoots, grouped, fileModuleRoots[key])
		}
	}

	total := 0
	for _, rules := range ruleSet {
		total += len(rules)
	}
	result := make([]rule.InstRule, 0, total)
	for _, name := range slices.Sorted(maps.Keys(ruleSet)) {
		result = append(result, ruleSet[name]...)
	}
	return result, ruleModuleRoots, seenFiles, nil
}

func customRuleModuleRoot(file string) (string, error) {
	ruleDirectory := filepath.Dir(ruleFileKey(file))
	moduleRoot, err := moduleRootForPackage(ruleDirectory)
	if errors.Is(err, errNoParentGoMod) || errors.Is(err, errNoVendoredOwner) {
		moduleRoot = ruleDirectory
	} else if err != nil {
		return "", err
	}
	absolute, err := filepath.Abs(moduleRoot)
	if err != nil {
		return "", err
	}
	return absolute, nil
}

func recordCustomRuleModuleRoots(
	ruleModuleRoots map[rule.InstRule]string,
	grouped map[string][]rule.InstRule,
	moduleRoot string,
) {
	if moduleRoot == "" {
		return
	}
	for _, rules := range grouped {
		for _, r := range rules {
			ruleModuleRoots[r] = moduleRoot
		}
	}
}

func loadRulesFromToolFiles(
	ctx context.Context,
	toolFiles []string,
	otelcVersion string,
) ([]rule.InstRule, map[rule.InstRule]string, error) {
	rules, moduleRoots, _, err := loadRulesFromToolFilesWithSeen(ctx, toolFiles, otelcVersion)
	return rules, moduleRoots, err
}

// loadRulesFromToolFilesWithSeen loads rules from toolFiles and also returns
// the canonical keys of every rule file loaded so extra rules can skip them.
func loadRulesFromToolFilesWithSeen(
	ctx context.Context,
	toolFiles []string,
	otelcVersion string,
) ([]rule.InstRule, map[rule.InstRule]string, map[string]bool, error) {
	ruleSet := make([]rule.InstRule, 0)
	ruleModuleRoots := make(map[rule.InstRule]string)
	// Two imports can find the same rule file. For example, the walk of the
	// directory of "a/b" also finds the rule files of the sub-package "a/b/c".
	// Load each rule file only one time.
	seenRuleFiles := make(map[string]bool)
	walkErr := walkInstrumentation(ctx, toolFiles, func(v *instrumentationVisit) (bool, error) {
		if v.Config.Error != nil {
			return false, v.Config.Error
		}

		for _, file := range v.Config.RuleFiles {
			key := ruleFileKey(file)
			if seenRuleFiles[key] {
				continue
			}
			seenRuleFiles[key] = true

			content, readErr := os.ReadFile(file)
			if readErr != nil {
				return false, ex.Wrapf(readErr, "reading %s", file)
			}
			rules, parseErr := parseRuleFile(ctx, file, content, otelcVersion)
			if parseErr != nil {
				return false, parseErr
			}
			for _, r := range rules {
				ruleModuleRoots[r] = v.Config.ModuleDir
			}
			ruleSet = append(ruleSet, rules...)
		}
		return true, nil
	})
	if walkErr != nil {
		return nil, nil, nil, walkErr
	}

	return ruleSet, ruleModuleRoots, seenRuleFiles, nil
}

// ruleFileKey returns a key that identifies the rule file at path. Different
// paths to the same file (relative paths, symbolic links) give the same key.
// If the path cannot be resolved, the key is the cleaned path.
func ruleFileKey(path string) string {
	// Resolve symbolic links first, on the raw (possibly relative) path:
	// filepath.Abs cleans ".." components lexically, so running it before
	// EvalSymlinks would delete a ".." path segment's preceding component
	// without ever resolving the symbolic link it might have named, letting
	// two different files collide on the same key. EvalSymlinks still
	// resolves correctly on a relative path, and filepath.Abs below anchors
	// the result, covering a working directory that itself contains a
	// symbolic link.
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if abs, absErr := filepath.Abs(path); absErr == nil {
		// Abs joins a relative path using the working directory as Getwd
		// reports it, which on some platforms doesn't itself resolve every
		// symbolic link (macOS's /var -> /private/var APFS firmlink is one:
		// Getwd keeps the firmlinked form, but an explicit EvalSymlinks call
		// on the resulting absolute path still sees through it). Resolve
		// again on the now-absolute result to catch that.
		if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
			return resolved
		}
		return abs
	}
	return filepath.Clean(path)
}

func (sp *setupPhase) loadBaseRules(
	ctx context.Context,
	moduleDirs []string,
) ([]rule.InstRule, map[string]bool, error) {
	// Load rules from environment variable OTELC_RULES if specified. It has the
	// highest priority among exclusive rule sources.
	rulePath := os.Getenv(util.EnvOtelcRules)
	if rulePath != "" {
		sp.Debug("rules source: environment variable", "name", util.EnvOtelcRules, "path", rulePath)
		return sp.loadCustomRules(ctx, rulePath, nil)
	}

	// Load custom rule(s) from config file if specified
	if sp.ruleConfig != "" {
		sp.Debug("rules source: ruleConfig", "path", sp.ruleConfig)
		return sp.loadCustomRules(ctx, sp.ruleConfig, nil)
	}

	// Load rules from tool files if available
	toolFiles, err := findToolFiles(moduleDirs)
	if err != nil {
		return nil, nil, err
	}
	if len(toolFiles) > 0 {
		sp.Debug("rules source: tool files", "toolFiles", toolFiles)
		rules, moduleRoots, seenFiles, loadErr := loadRulesFromToolFilesWithSeen(ctx, toolFiles, util.Version)
		if loadErr != nil {
			return nil, nil, loadErr
		}
		for instRule, moduleRoot := range moduleRoots {
			sp.recordRuleModuleRoot(instRule, moduleRoot)
		}
		return rules, seenFiles, nil
	}

	// No tool files generated? Currently this part is un-reachable because
	// auto-pinning always generates tool files.
	return nil, nil, nil
}

func (sp *setupPhase) loadRules(ctx context.Context, moduleDirs []string) ([]rule.InstRule, error) {
	rules, baseFiles, err := sp.loadBaseRules(ctx, moduleDirs)
	if err != nil {
		return nil, err
	}

	extraRulePath := sp.extraRuleConfig
	if !sp.extraRuleConfigSet && extraRulePath == "" {
		extraRulePath = os.Getenv(util.EnvOtelcExtraRules)
	}
	if extraRulePath != "" {
		sp.Debug("rules source: extraRules", "path", extraRulePath)
		extraRules, _, extraErr := sp.loadCustomRules(ctx, extraRulePath, baseFiles)
		if extraErr != nil {
			return nil, extraErr
		}
		rules = append(rules, extraRules...)
	}

	return rules, nil
}

func (sp *setupPhase) loadCustomRules(
	ctx context.Context,
	ruleConfig string,
	excludeFiles map[string]bool,
) ([]rule.InstRule, map[string]bool, error) {
	rules, moduleRoots, seenFiles, err := loadCustomRulesExcluding(ctx, ruleConfig, util.Version, excludeFiles)
	if err != nil {
		return nil, nil, err
	}
	for instRule, moduleRoot := range moduleRoots {
		sp.recordRuleModuleRoot(instRule, moduleRoot)
	}
	return rules, seenFiles, nil
}

type ruleIndex struct {
	moduleDirs []string
	exactRules map[string][]rule.InstRule
	globRules  []targetRule
}

func (idx *ruleIndex) isEmpty() bool {
	return idx == nil || (len(idx.exactRules) == 0 && len(idx.globRules) == 0)
}

func (sp *setupPhase) loadRuleIndex(ctx context.Context, moduleDirs []string) (*ruleIndex, error) {
	allRules, err := sp.loadRules(ctx, moduleDirs)
	if err != nil {
		return nil, err
	}
	sp.loadedRules = allRules
	sp.Debug("Found available rules", "rules", allRules)
	if len(allRules) == 0 {
		return &ruleIndex{moduleDirs: moduleDirs}, nil
	}

	// Split rules into two matching tiers. Rules whose target is a single exact
	// import path are pre-indexed so each dependency resolves them with one map
	// lookup (unchanged fast path). Every other target (a glob, $root, or a
	// list) cannot be keyed, so those rules are kept in a flat slice and
	// evaluated against every dependency's import path.
	exactRules := make(map[string][]rule.InstRule)
	globRules := make([]targetRule, 0)
	for _, r := range allRules {
		target := r.GetTarget()
		if path, ok := target.Exact(); ok {
			exactRules[path] = append(exactRules[path], r)
			continue
		}
		if target.UsesRoot() {
			if len(sp.rootModulePaths) == 0 && len(sp.buildPackages) > 0 {
				sp.rootModulePaths, err = rootModulePaths(ctx, sp.buildPackages)
				if err != nil {
					return nil, err
				}
			}
			if len(sp.rootModulePaths) == 0 {
				return nil, ex.Newf("rule %q uses target %q, but no root module was found",
					r.GetName(), rule.TargetRoot)
			}
		}
		globRules = append(globRules, targetRule{target: target, rule: r})
	}
	return &ruleIndex{moduleDirs: moduleDirs, exactRules: exactRules, globRules: globRules}, nil
}

func (sp *setupPhase) matchDeps(
	ctx context.Context,
	deps []*Dependency,
	idx *ruleIndex,
) ([]*rule.InstRuleSet, error) {
	if idx.isEmpty() {
		return nil, nil
	}
	if instrument.DiffDebugEnabled() && sp.decisionMu == nil {
		sp.decisionMu = &sync.Mutex{}
	}

	exactRules := idx.exactRules
	globRules := idx.globRules

	// Match the default rules with the found dependencies
	matched := make([]*rule.InstRuleSet, 0)
	var mu sync.Mutex
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU() * matchDepsConcurrencyMultiplier)

	for _, dep := range deps {
		g.Go(func() error {
			m, err1 := sp.runMatch(gCtx, dep, exactRules, globRules)
			if err1 != nil {
				return err1
			}
			if !m.IsEmpty() {
				mu.Lock()
				matched = append(matched, m)
				mu.Unlock()
			}
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}
	if err := sortMatchedRuleSets(matched); err != nil {
		return nil, err
	}
	return matched, nil
}

// sortMatchedRuleSets gives the matched-rule file a stable order. Matching is
// concurrent, so the order in which rule sets finish is not part of the build
// input. ModulePath is the primary key; the encoded rule set breaks ties for
// separate source variants of the same package (for example, test builds).
// Only sets that share their ModulePath with another set need that tie key,
// so the expensive encoding is skipped for the vast majority of sets.
func sortMatchedRuleSets(matched []*rule.InstRuleSet) error {
	count := make(map[string]int, len(matched))
	for _, set := range matched {
		count[set.ModulePath]++
	}

	type keyedRuleSet struct {
		set *rule.InstRuleSet
		key []byte // non-nil only for sets that share their ModulePath
	}

	keyed := make([]keyedRuleSet, len(matched))
	for i, set := range matched {
		keyed[i] = keyedRuleSet{set: set}
		if count[set.ModulePath] == 1 {
			continue
		}
		key, err := json.Marshal(set)
		if err != nil {
			return ex.Wrapf(err, "failed to marshal matched rules for sorting")
		}
		keyed[i].key = key
	}

	slices.SortStableFunc(keyed, func(a, b keyedRuleSet) int {
		if cmp := strings.Compare(a.set.ModulePath, b.set.ModulePath); cmp != 0 {
			return cmp
		}
		return bytes.Compare(a.key, b.key)
	})
	for i, item := range keyed {
		matched[i] = item.set
	}
	return nil
}
