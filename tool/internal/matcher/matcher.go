// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package matcher

import (
	"bytes"
	"cmp"
	"context"
	goast "go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// TargetRule pairs a parsed rule target with the rule it selects.
type TargetRule struct {
	Target *rule.Target
	Rule   rule.InstRule
}

// RuleIndex partitions rules into exact-target lookups and non-exact targets.
type RuleIndex struct {
	ExactRules map[string][]rule.InstRule
	GlobRules  []TargetRule
}

// NewRuleIndex partitions rules into exact-target rules and glob/$root/list rules.
func NewRuleIndex(rules []rule.InstRule) *RuleIndex {
	idx := &RuleIndex{
		ExactRules: make(map[string][]rule.InstRule),
		GlobRules:  make([]TargetRule, 0),
	}
	for _, r := range rules {
		target := r.GetTarget()
		if path, ok := target.Exact(); ok {
			idx.ExactRules[path] = append(idx.ExactRules[path], r)
			continue
		}
		idx.GlobRules = append(idx.GlobRules, TargetRule{Target: target, Rule: r})
	}
	return idx
}

// IsEmpty reports whether idx holds no rules.
func (idx *RuleIndex) IsEmpty() bool {
	return idx == nil || (len(idx.ExactRules) == 0 && len(idx.GlobRules) == 0)
}

// UsesRoot reports whether any non-exact rule target references $root.
func (idx *RuleIndex) UsesRoot() bool {
	if idx == nil {
		return false
	}
	for _, gr := range idx.GlobRules {
		if gr.Target.UsesRoot() {
			return true
		}
	}
	return false
}

// Filter is the exported alias for the runtime where.file filter interface.
type Filter = filter

// MatchContext is the exported alias for the per-file where.file evaluation context.
type MatchContext = matchContext

// StructFilter is the exported alias for the struct presence where.file filter.
type StructFilter = structFilter

// DirectiveFilter is the exported alias for the directive presence where.file filter.
type DirectiveFilter = directiveFilter

// RuleFilter pairs a rule with its pre-compiled where filter.
type RuleFilter struct {
	Rule  rule.InstRule
	Where Filter
}

// ASTRequirement describes whether a file needs an AST parse and with comments.
type ASTRequirement uint8

const (
	// ASTNotNeeded indicates no AST parse is required for the rule/file.
	ASTNotNeeded ASTRequirement = iota
	// ASTWithoutComments indicates an AST parse without comments is sufficient.
	ASTWithoutComments
	// ASTWithComments indicates an AST parse including comments is required.
	ASTWithComments
)

const ignoredReason = "ignored"

// Matcher evaluates instrumentation rules against package dependencies.
type Matcher struct {
	Logger               *slog.Logger
	ResolvedNames        map[string]string
	PkgImports           map[PkgImportKey]map[string]struct{}
	RootModulePaths      []string
	CanCallMethod        func(dep *Dependency, r rule.InstRule) bool
	OnCandidate          func(r rule.InstRule)
	ReportDecision       func(source string, r rule.InstRule, reason string)
	ReportStructDecision func(source string, r rule.InstRule, reason string, structs []string)
}

func (m *Matcher) logger() *slog.Logger {
	if m.Logger != nil {
		return m.Logger
	}
	return slog.New(slog.DiscardHandler)
}

func (m *Matcher) canCallMethod(dep *Dependency, r rule.InstRule) bool {
	if m.CanCallMethod == nil {
		return true
	}
	return m.CanCallMethod(dep, r)
}

func (m *Matcher) reportDecision(source string, r rule.InstRule, reason string) {
	if m.ReportDecision != nil {
		m.ReportDecision(source, r, reason)
	}
}

func (m *Matcher) reportStructDecision(source string, r rule.InstRule, reason string, structs []string) {
	if m.ReportStructDecision != nil {
		m.ReportStructDecision(source, r, reason, structs)
	}
}

func (m *Matcher) reportingDecisions() bool {
	return m.ReportDecision != nil
}

// MatchDependency matches dep against all rules in idx.
func (m *Matcher) MatchDependency(ctx context.Context, dep *Dependency, idx *RuleIndex) (*rule.InstRuleSet, error) {
	if idx.IsEmpty() {
		return rule.NewInstRuleSet(dep.ImportPath), nil
	}
	return m.RunMatch(ctx, dep, idx.ExactRules, idx.GlobRules)
}

// RunMatch performs precise matching of rules against dep's source code.
func (m *Matcher) RunMatch(
	ctx context.Context,
	dep *Dependency,
	exactRules map[string][]rule.InstRule,
	globRules []TargetRule,
) (*rule.InstRuleSet, error) {
	set := rule.NewInstRuleSet(dep.ImportPath)
	set.IsTest = dep.IsTest

	if len(dep.CgoFiles) > 0 {
		set.SetCgoFileMap(dep.CgoFiles)
		m.logger().DebugContext(ctx, "Set CGO and cover file map", "dep", dep.ImportPath, "cgoFiles", dep.CgoFiles)
	}

	relevantRules := exactRules[dep.ImportPath]
	if len(globRules) > 0 {
		relevantRules = m.matchGlobRules(dep, relevantRules, globRules)
	}

	if len(relevantRules) == 0 {
		if err := MarkIgnoredCallFiles(dep, set); err != nil {
			return nil, err
		}
		return set, nil
	}

	filteredRules := m.FilterCandidateRules(dep, relevantRules)
	return m.MatchFilteredRules(ctx, dep, filteredRules, set)
}

func (m *Matcher) matchGlobRules(
	dep *Dependency,
	relevantRules []rule.InstRule,
	globRules []TargetRule,
) []rule.InstRule {
	var matched []rule.InstRule
	var seen map[rule.InstRule]bool
	for _, gr := range globRules {
		if !gr.Target.Matches(dep.ImportPath, m.RootModulePaths) {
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
		if seen[gr.Rule] {
			continue
		}
		seen[gr.Rule] = true
		matched = append(matched, gr.Rule)
		m.logger().Debug("Match target", "rule", gr.Rule.GetName(), "target", gr.Target.String(), "dep", dep.ImportPath)
	}
	if matched == nil {
		return relevantRules
	}
	return matched
}

// MarkIgnoredCallFiles records source files in dep that hold a
// //otelc:ignore comment that suppresses hooks (see SuppressesHooks).
func MarkIgnoredCallFiles(dep *Dependency, set *rule.InstRuleSet) error {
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
		if SuppressesHooks(tree) {
			set.AddIgnoredCallFile(source)
		}
	}
	return nil
}

// SuppressesHooks reports whether tree holds a //otelc:ignore comment that
// turns off hooks at run time: one directly above a call, or one directly
// above a function that holds a call.
func SuppressesHooks(tree *dst.File) bool {
	return ast.FileHasIgnoredCall(tree, util.DirectiveIgnore) ||
		ast.FileHasIgnoredFunc(tree, util.DirectiveIgnore)
}

// ContainsNode reports whether a node in tree satisfies match. A function
// with //otelc:ignore above it is skipped, as no rule changes it.
func ContainsNode(tree *dst.File, match func(dst.Node) bool) bool {
	found := false
	dst.Inspect(tree, func(node dst.Node) bool {
		if found || IsIgnoredFunc(node) {
			return false
		}
		found = match(node)
		return !found
	})
	return found
}

// IsIgnoredFunc reports whether node is a function declaration with
// //otelc:ignore above it.
func IsIgnoredFunc(node dst.Node) bool {
	funcDecl, ok := node.(*dst.FuncDecl)
	return ok && funcDecl != nil && ast.FuncLeadHasDirective(funcDecl, util.DirectiveIgnore)
}

// PackageImports returns the known direct imports for dep from m.PkgImports.
func (m *Matcher) PackageImports(dep *Dependency) (map[string]struct{}, bool) {
	if m.PkgImports == nil || len(dep.Sources) == 0 {
		return nil, false
	}
	key := PkgImportKey{
		ImportPath: dep.ImportPath,
		IsTest:     dep.IsTest,
		Dir:        filepath.Clean(filepath.Dir(dep.Sources[0])),
	}
	imps, ok := m.PkgImports[key]
	return imps, ok
}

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

// FilterRulesByPkgImports drops function_call and struct_literal rules whose
// target package is not directly imported by dep when direct imports are known.
func (m *Matcher) FilterRulesByPkgImports(dep *Dependency, ruleFilters []RuleFilter) []RuleFilter {
	directImports, known := m.PackageImports(dep)
	if !known {
		return ruleFilters
	}
	kept := ruleFilters[:0]
	for _, rf := range ruleFilters {
		if impPath, needsImport := directImportRequirement(rf.Rule); needsImport {
			if _, imported := directImports[impPath]; !imported {
				m.reportDecision("", rf.Rule, "import_not_found")
				continue
			}
		}
		kept = append(kept, rf)
	}
	return kept
}

// FilterCandidateRules filters rules for dep by version constraint and receiver reachability.
func (m *Matcher) FilterCandidateRules(dep *Dependency, rules []rule.InstRule) []rule.InstRule {
	filteredRules := make([]rule.InstRule, 0, len(rules))
	for _, r := range rules {
		if !MatchVersion(dep, r) {
			m.reportDecision("", r, "version_mismatch")
			if UnresolvedVersionSkip(dep.Version, r.GetVersion()) {
				WarnUnresolvedVersionSkip(m.logger().Warn, dep.ImportPath, r.GetVersion(),
					"rule", r.GetName(),
				)
			}
			continue
		}
		if !m.canCallMethod(dep, r) {
			m.reportDecision("", r, "receiver_not_in_deps")
			continue
		}
		if m.OnCandidate != nil && (!dep.IsTest || len(dep.Sources) > 0) {
			m.OnCandidate(r)
		}
		filteredRules = append(filteredRules, r)
	}
	return filteredRules
}

// MatchFilteredRules evaluates file rules and precise rules against dep.
func (m *Matcher) MatchFilteredRules(
	ctx context.Context,
	dep *Dependency,
	filteredRules []rule.InstRule,
	set *rule.InstRuleSet,
) (*rule.InstRuleSet, error) {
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
				m.logger().DebugContext(ctx, "Skip file rule, where clause did not match", "rule", fr, "dep", dep)
				continue
			}
			set.AddFileRule(fr)
			m.reportDecision("", r, "")
			m.logger().DebugContext(ctx, "Match file rule", "rule", fr, "dep", dep)
			continue
		}
		preciseRules = append(preciseRules, r)
	}

	ruleFilters, err := CompileRuleFilters(preciseRules)
	if err != nil {
		return nil, err
	}

	ruleFilters = m.FilterRulesByPkgImports(dep, ruleFilters)

	if len(ruleFilters) == 0 {
		if err = MarkIgnoredCallFiles(dep, set); err != nil {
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

	return m.preciseMatchingWithFilters(ctx, dep, ruleFilters, set, trees)
}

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

// CompileRuleFilters compiles each rule's where clause into a RuleFilter slice.
func CompileRuleFilters(rules []rule.InstRule) ([]RuleFilter, error) {
	ruleFilters := make([]RuleFilter, 0, len(rules))
	for _, r := range rules {
		var f filter
		if where := r.GetWhere(); where != nil {
			var err error
			f, err = build(where)
			if err != nil {
				return nil, ex.Wrapf(err, "build where filter for rule %q", r.GetName())
			}
		}
		ruleFilters = append(ruleFilters, RuleFilter{Rule: r, Where: f})
	}
	return ruleFilters, nil
}

func canUseFastCallLitPath(ruleFilters []RuleFilter) bool {
	for _, rf := range ruleFilters {
		if filterNeedsAST(rf.Where) {
			return false
		}
		switch r := rf.Rule.(type) {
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

// QualifiedName identifies a package-qualified call or composite literal target.
type QualifiedName struct {
	ImportPath string
	Name       string
}

// FileCallLiterals holds qualified calls and composite literals found in a file.
type FileCallLiterals struct {
	Calls    map[QualifiedName]struct{}
	Literals map[QualifiedName]struct{}
}

// PreciseMatchEnv holds shared state while matching a single dependency's files.
type PreciseMatchEnv struct {
	Dep              *Dependency
	RuleFilters      []RuleFilter
	IsTest           bool
	HasCallLitRules  bool
	HasPkgNameFilter bool
	Known            map[string]bool
	Set              *rule.InstRuleSet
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

// CollectGoASTCallsAndLiterals collects qualified calls and literals from a go/ast file.
func CollectGoASTCallsAndLiterals(
	file *goast.File,
	aliases map[string]string,
	dotImportedPaths map[string]bool,
) FileCallLiterals {
	res := FileCallLiterals{
		Calls:    make(map[QualifiedName]struct{}),
		Literals: make(map[QualifiedName]struct{}),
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
				res.Literals[QualifiedName{ImportPath: pkgPath, Name: sel.Sel.Name}] = struct{}{}
			}
		}
		return true
	})
	return res
}

func collectGoASTCall(
	node *goast.CallExpr,
	aliases map[string]string,
	dotImportedPaths map[string]bool,
	res FileCallLiterals,
) {
	fun := goastWithoutTypeArguments(node.Fun)
	if ident, ok := fun.(*goast.Ident); ok {
		if ident.Obj == nil {
			for path := range dotImportedPaths {
				res.Calls[QualifiedName{ImportPath: path, Name: ident.Name}] = struct{}{}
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
		res.Calls[QualifiedName{ImportPath: pkgPath, Name: sel.Sel.Name}] = struct{}{}
	}
}

// CollectDSTCallsAndLiterals collects qualified calls and literals from a dst file.
func CollectDSTCallsAndLiterals(
	file *dst.File,
	aliases map[string]string,
	dotImportedPaths map[string]bool,
) FileCallLiterals {
	res := FileCallLiterals{
		Calls:    make(map[QualifiedName]struct{}),
		Literals: make(map[QualifiedName]struct{}),
	}
	dst.Inspect(file, func(n dst.Node) bool {
		switch node := n.(type) {
		case *dst.CallExpr:
			if target, ok := ast.CallTarget(node, aliases); ok {
				res.Calls[QualifiedName{ImportPath: target.ImportPath, Name: target.Name}] = struct{}{}
				break
			}
			if ident, ok := ast.WithoutTypeArguments(node.Fun).(*dst.Ident); ok && ident.Obj == nil {
				for path := range dotImportedPaths {
					res.Calls[QualifiedName{ImportPath: path, Name: ident.Name}] = struct{}{}
				}
			}
		case *dst.CompositeLit:
			if target, ok := ast.LiteralTarget(node, aliases); ok {
				res.Literals[QualifiedName{ImportPath: target.ImportPath, Name: target.Name}] = struct{}{}
			}
		}
		return true
	})
	return res
}

func (m *Matcher) matchCallLitFast(ctx context.Context, env *PreciseMatchEnv) (*rule.InstRuleSet, error) {
	for _, source := range env.Dep.Sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := m.MatchCallLitFile(env, source); err != nil {
			return nil, err
		}
	}
	return env.Set, nil
}

// MatchCallLitFile matches function_call and struct_literal rules against a single file.
func (m *Matcher) MatchCallLitFile(env *PreciseMatchEnv, source string) error {
	src, err := os.ReadFile(source)
	if err != nil {
		return ex.Wrapf(err, "failed to read file %s", source)
	}

	fset := token.NewFileSet()
	impFile, err := parser.ParseFile(fset, filepath.Base(source), src, parser.ImportsOnly)
	if err != nil {
		return ex.Wrapf(err, "failed to parse file %s", source)
	}
	env.Set.SetPackageName(impFile.Name.Name)

	if ast.ContainsIgnoringCR(src, "//"+util.DirectivePrefix) {
		dstTree, parseErr := ast.ParseBytesFast(source, src)
		if parseErr != nil {
			return parseErr
		}
		m.warnUnknownDirectives(source, dstTree, env.Known)
		if ast.ContainsIgnoringCR(src, "//"+util.DirectiveIgnore) && SuppressesHooks(dstTree) {
			env.Set.AddIgnoredCallFile(source)
		}
	}

	aliases, imported, dotImported := ast.GoASTImportAliasMap(impFile, m.ResolvedNames)
	mctx := matchContext{
		IsTest:        env.IsTest,
		SourceFile:    source,
		PackageName:   impFile.Name.Name,
		ResolvedNames: m.ResolvedNames,
	}

	surviving := m.filterCallLitCandidates(source, src, env.RuleFilters, &mctx, imported)
	if len(surviving) == 0 {
		return nil
	}

	fullFile, err := parser.ParseFile(fset, filepath.Base(source), src, 0)
	if err != nil {
		return ex.Wrapf(err, "failed to parse file %s", source)
	}
	found := CollectGoASTCallsAndLiterals(fullFile, aliases, dotImported)
	m.ApplyCallLitMatches(env, source, surviving, found)
	return nil
}

// CallLitRuleCanInjectCode reports whether r can inject new code into a file.
func CallLitRuleCanInjectCode(r rule.InstRule) bool {
	switch rt := r.(type) {
	case *rule.InstCallRule:
		return rt.Replace != "" || len(rt.AppendArgs) > 0
	case *rule.InstLitRule:
		return rt.Pointer != "" || rt.Value != "" || len(rt.Field) > 0
	default:
		return false
	}
}

func (m *Matcher) filterCallLitCandidates(
	source string,
	src []byte,
	ruleFilters []RuleFilter,
	mctx *matchContext,
	imported map[string]bool,
) []rule.InstRule {
	var eligible []rule.InstRule
	hasTextMatch := false
	for _, rf := range ruleFilters {
		if rf.Where != nil && !rf.Where.Match(mctx) {
			m.reportDecision(source, rf.Rule, "where_mismatch")
			continue
		}
		switch r := rf.Rule.(type) {
		case *rule.InstCallRule:
			if !imported[r.ImportPath] {
				m.reportDecision(source, r, "import_not_found")
				continue
			}
			eligible = append(eligible, r)
			if !hasTextMatch && bytes.Contains(src, []byte(r.FuncName)) {
				hasTextMatch = true
			}
		case *rule.InstLitRule:
			if !imported[r.ImportPath] {
				m.reportDecision(source, r, "import_not_found")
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
				m.reportDecision(source, r, "call_not_found")
			case *rule.InstLitRule:
				m.reportDecision(source, r, "literal_not_found")
			}
		}
		return nil
	}
	return eligible
}

// ApplyCallLitMatches records matched call and literal rules on env.Set.
func (m *Matcher) ApplyCallLitMatches(
	env *PreciseMatchEnv,
	source string,
	rules []rule.InstRule,
	found FileCallLiterals,
) {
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
			_, ok := found.Calls[QualifiedName{ImportPath: rt.ImportPath, Name: rt.FuncName}]
			if ok || injected {
				env.Set.AddCallRule(source, rt)
				m.logger().Debug("Match call rule", "rule", rt, "dep", env.Dep)
				m.reportDecision(source, rt, "")
				if CallLitRuleCanInjectCode(rt) {
					injected = true
				}
			} else {
				m.reportDecision(source, rt, "call_not_found")
			}
		case *rule.InstLitRule:
			_, ok := found.Literals[QualifiedName{ImportPath: rt.ImportPath, Name: rt.TypeName}]
			if ok || injected {
				env.Set.AddLitRule(source, rt)
				m.logger().Debug("Match literal rule", "rule", rt, "dep", env.Dep)
				m.reportDecision(source, rt, "")
				if CallLitRuleCanInjectCode(rt) {
					injected = true
				}
			} else {
				m.reportDecision(source, rt, "literal_not_found")
			}
		}
	}
}

// FileHasCodeInjectingRule reports whether set already holds a rule that may inject code into source.
func FileHasCodeInjectingRule(set *rule.InstRuleSet, source string) bool {
	return len(set.FileRules) > 0 ||
		len(set.FuncRules[source]) > 0 ||
		len(set.StructRules[source]) > 0 ||
		len(set.RawRules[source]) > 0 ||
		len(set.DirectiveRules[source]) > 0 ||
		len(set.DeclRules[source]) > 0 ||
		len(set.CallRules[source]) > 0
}

// PreciseMatching performs AST-based matching of rules against dep's source files.
func (m *Matcher) PreciseMatching(
	ctx context.Context,
	dep *Dependency,
	rules []rule.InstRule,
	set *rule.InstRuleSet,
) (*rule.InstRuleSet, error) {
	ruleFilters, err := CompileRuleFilters(rules)
	if err != nil {
		return nil, err
	}
	return m.preciseMatchingWithFilters(ctx, dep, ruleFilters, set, nil)
}

func (m *Matcher) preciseMatchingWithFilters(
	ctx context.Context,
	dep *Dependency,
	ruleFilters []RuleFilter,
	set *rule.InstRuleSet,
	trees []*dst.File,
) (*rule.InstRuleSet, error) {
	if len(dep.Sources) == 0 {
		for _, rf := range ruleFilters {
			m.reportDecision("", rf.Rule, "no_source_files")
		}
		return set, nil
	}

	env := &PreciseMatchEnv{
		Dep:              dep,
		RuleFilters:      ruleFilters,
		IsTest:           dep.IsTest || util.IsTestBuild(dep.Sources),
		HasCallLitRules:  hasDirectImportRules(ruleFilters),
		HasPkgNameFilter: hasPackageNameFilters(ruleFilters),
		Known:            KnownDirectiveNames(ruleFilters),
		Set:              set,
	}

	if len(set.FileRules) == 0 && canUseFastCallLitPath(ruleFilters) {
		return m.matchCallLitFast(ctx, env)
	}

	for i, source := range dep.Sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var tree *dst.File
		if trees != nil {
			tree = trees[i]
		}
		if err := m.MatchGeneralFile(env, source, tree); err != nil {
			return nil, err
		}
	}
	return set, nil
}

func hasPackageNameFilters(ruleFilters []RuleFilter) bool {
	for _, rf := range ruleFilters {
		if filterUsesPackageName(rf.Where) {
			return true
		}
	}
	return false
}

func hasDirectImportRules(ruleFilters []RuleFilter) bool {
	for _, rf := range ruleFilters {
		if _, ok := directImportRequirement(rf.Rule); ok {
			return true
		}
	}
	return false
}

// RuleNeedsAST determines the AST parse level required to evaluate rf against src.
func (m *Matcher) RuleNeedsAST(
	rf RuleFilter,
	mctx *MatchContext,
	src []byte,
	imported map[string]bool,
) ASTRequirement {
	whereState := evalWhereNoAST(rf.Where, mctx, src)
	if whereState == whereFalse {
		return ASTNotNeeded
	}
	if !m.reportingDecisions() {
		if impPath, needsImport := directImportRequirement(rf.Rule); needsImport &&
			imported != nil && !imported[impPath] {
			return ASTNotNeeded
		}
	}
	ruleReq := m.RuleItselfNeedsAST(rf.Rule, src)
	if whereState == whereUnknown {
		if m.reportingDecisions() || ruleReq != ASTNotNeeded || isCallOrLitRule(rf.Rule) {
			if filterUsesDirective(rf.Where) || ruleReq == ASTWithComments {
				return ASTWithComments
			}
			return ASTWithoutComments
		}
		return ASTNotNeeded
	}
	return ruleReq
}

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

// RuleItselfNeedsAST determines the AST parse level required to evaluate r against src.
func (m *Matcher) RuleItselfNeedsAST(r rule.InstRule, src []byte) ASTRequirement {
	switch rt := r.(type) {
	case *rule.InstFuncRule:
		if !bytes.Contains(src, []byte(rt.Func)) {
			return ASTNotNeeded
		}
		if !m.reportingDecisions() && rt.Recv != "" && !bytes.Contains(src, []byte(strings.TrimLeft(rt.Recv, "*"))) {
			return ASTNotNeeded
		}
		return ASTWithoutComments
	case *rule.InstRawRule:
		if rt.Func == "" {
			if !signatureFiltersMayMatch(rt, src) {
				return ASTNotNeeded
			}
			return ignoreAwareAST(src)
		}
		if !bytes.Contains(src, []byte(rt.Func)) {
			return ASTNotNeeded
		}
		if !m.reportingDecisions() && rt.Recv != "" && !bytes.Contains(src, []byte(strings.TrimLeft(rt.Recv, "*"))) {
			return ASTNotNeeded
		}
		return ignoreAwareAST(src)
	case *rule.InstStructRule:
		if rt.Struct.IsPattern() {
			if !bytes.Contains(src, []byte("struct")) {
				return ASTNotNeeded
			}
			return ASTWithoutComments
		}
		if !bytes.Contains(src, []byte(rt.Struct.Name)) {
			return ASTNotNeeded
		}
		return ASTWithoutComments
	case *rule.InstDeclRule:
		if !bytes.Contains(src, []byte(rt.Identifier)) {
			return ASTNotNeeded
		}
		return ASTWithoutComments
	case *rule.InstDirectiveRule:
		if !ast.ContainsIgnoringCR(src, "//"+rt.Directive) {
			return ASTNotNeeded
		}
		return ASTWithComments
	case *rule.InstCallRule, *rule.InstLitRule:
		return ASTNotNeeded
	default:
		return ASTWithoutComments
	}
}

func ignoreAwareAST(src []byte) ASTRequirement {
	if ast.ContainsIgnoringCR(src, "//"+util.DirectiveIgnore) {
		return ASTWithComments
	}
	return ASTWithoutComments
}

func (m *Matcher) generalFileASTRequirement(
	ruleFilters []RuleFilter,
	mctx *matchContext,
	src []byte,
	imported map[string]bool,
) ASTRequirement {
	req := ASTNotNeeded
	for _, rf := range ruleFilters {
		ruleReq := m.RuleNeedsAST(rf, mctx, src, imported)
		if ruleReq == ASTWithComments {
			return ASTWithComments
		}
		if ruleReq == ASTWithoutComments {
			req = ASTWithoutComments
		}
	}
	return req
}

// MatchGeneralFile matches all rules in env against source.
func (m *Matcher) MatchGeneralFile(env *PreciseMatchEnv, source string, tree *dst.File) error {
	src, err := os.ReadFile(source)
	if err != nil {
		return ex.Wrapf(err, "failed to read file %s", source)
	}

	if tree != nil {
		return m.matchParsedGeneralFile(env, source, src, tree, true)
	}
	if ast.ContainsIgnoringCR(src, "//"+util.DirectivePrefix) {
		return m.matchGeneralFileAST(env, source, src, true)
	}

	mctx := matchContext{
		IsTest:        env.IsTest,
		SourceFile:    source,
		ResolvedNames: m.ResolvedNames,
	}
	var fset *token.FileSet
	var aliases map[string]string
	var imported map[string]bool
	var dotImported map[string]bool
	if env.HasCallLitRules || env.HasPkgNameFilter {
		parseMode := parser.PackageClauseOnly
		if env.HasCallLitRules {
			parseMode = parser.ImportsOnly
		}
		fset = token.NewFileSet()
		hdrFile, parseErr := parser.ParseFile(fset, filepath.Base(source), src, parseMode)
		if parseErr != nil {
			return ex.Wrapf(parseErr, "failed to parse file %s", source)
		}
		env.Set.SetPackageName(hdrFile.Name.Name)
		mctx.PackageName = hdrFile.Name.Name
		if env.HasCallLitRules {
			aliases, imported, dotImported = ast.GoASTImportAliasMap(hdrFile, m.ResolvedNames)
		}
	}

	req := m.generalFileASTRequirement(env.RuleFilters, &mctx, src, imported)
	if req != ASTNotNeeded {
		return m.matchGeneralFileAST(env, source, src, req == ASTWithComments)
	}
	if fset == nil {
		fset = token.NewFileSet()
		hdrFile, parseErr := parser.ParseFile(fset, filepath.Base(source), src, parser.PackageClauseOnly)
		if parseErr != nil {
			return ex.Wrapf(parseErr, "failed to parse file %s", source)
		}
		env.Set.SetPackageName(hdrFile.Name.Name)
		mctx.PackageName = hdrFile.Name.Name
	}
	return m.matchGeneralFileNoAST(env, &generalFileScan{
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

func (m *Matcher) matchGeneralFileNoAST(env *PreciseMatchEnv, scan *generalFileScan) error {
	var deferredCallLit []rule.InstRule
	hasMethodCall := false
	hasTextMatch := false

	for _, rf := range env.RuleFilters {
		if evalWhereNoAST(rf.Where, scan.mctx, scan.src) == whereFalse {
			m.reportDecision(scan.source, rf.Rule, "where_mismatch")
			continue
		}
		switch rt := rf.Rule.(type) {
		case *rule.InstFuncRule, *rule.InstRawRule:
			m.reportDecision(scan.source, rf.Rule, "function_not_found")
		case *rule.InstStructRule:
			m.reportDecision(scan.source, rf.Rule, "struct_not_found")
		case *rule.InstDeclRule:
			m.reportDecision(scan.source, rf.Rule, "declaration_not_found")
		case *rule.InstDirectiveRule:
			m.reportDecision(scan.source, rf.Rule, "directive_not_found")
		case *rule.InstCallRule:
			if rt.MethodCall != "" {
				hasMethodCall = true
				deferredCallLit = append(deferredCallLit, rt)
				continue
			}
			if !scan.imported[rt.ImportPath] {
				m.reportDecision(scan.source, rt, "import_not_found")
				continue
			}
			deferredCallLit = append(deferredCallLit, rt)
			if !hasTextMatch && bytes.Contains(scan.src, []byte(rt.FuncName)) {
				hasTextMatch = true
			}
		case *rule.InstLitRule:
			if !scan.imported[rt.ImportPath] {
				m.reportDecision(scan.source, rt, "import_not_found")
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

	if len(deferredCallLit) == 0 {
		return nil
	}
	return m.applyCallLitNoAST(env, scan, deferredCallLit, hasMethodCall, hasTextMatch)
}

func (m *Matcher) applyCallLitNoAST(
	env *PreciseMatchEnv,
	scan *generalFileScan,
	deferredCallLit []rule.InstRule,
	hasMethodCall, hasTextMatch bool,
) error {
	if hasMethodCall || len(env.Set.FileRules) > 0 {
		for _, r := range deferredCallLit {
			switch rt := r.(type) {
			case *rule.InstCallRule:
				env.Set.AddCallRule(scan.source, rt)
				m.logger().Debug("Match call rule", "rule", rt, "dep", env.Dep)
				m.reportDecision(scan.source, rt, "")
			case *rule.InstLitRule:
				env.Set.AddLitRule(scan.source, rt)
				m.logger().Debug("Match literal rule", "rule", rt, "dep", env.Dep)
				m.reportDecision(scan.source, rt, "")
			}
		}
		return nil
	}
	if !hasTextMatch {
		for _, r := range deferredCallLit {
			switch r.(type) {
			case *rule.InstCallRule:
				m.reportDecision(scan.source, r, "call_not_found")
			case *rule.InstLitRule:
				m.reportDecision(scan.source, r, "literal_not_found")
			}
		}
		return nil
	}

	fullFile, err := parser.ParseFile(scan.fset, filepath.Base(scan.source), scan.src, 0)
	if err != nil {
		return ex.Wrapf(err, "failed to parse file %s", scan.source)
	}
	found := CollectGoASTCallsAndLiterals(fullFile, scan.aliases, scan.dotImported)
	m.ApplyCallLitMatches(env, scan.source, deferredCallLit, found)
	return nil
}

func (m *Matcher) matchGeneralFileAST(
	env *PreciseMatchEnv,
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
	return m.matchParsedGeneralFile(env, source, src, tree, withComments)
}

func (m *Matcher) matchParsedGeneralFile(
	env *PreciseMatchEnv,
	source string,
	src []byte,
	tree *dst.File,
	withComments bool,
) error {
	env.Set.SetPackageName(tree.Name.Name)

	if withComments && ast.ContainsIgnoringCR(src, "//"+util.DirectivePrefix) {
		m.warnUnknownDirectives(source, tree, env.Known)
		if ast.ContainsIgnoringCR(src, "//"+util.DirectiveIgnore) && SuppressesHooks(tree) {
			env.Set.AddIgnoredCallFile(source)
		}
	}

	mctx := matchContext{
		IsTest:        env.IsTest,
		SourceFile:    source,
		PackageName:   tree.Name.Name,
		AST:           tree,
		ResolvedNames: m.ResolvedNames,
	}

	var deferredCallLit []rule.InstRule
	hasMethodCall := false
	for _, rf := range env.RuleFilters {
		if rf.Where != nil && !rf.Where.Match(&mctx) {
			m.reportDecision(source, rf.Rule, "where_mismatch")
			continue
		}
		switch rt := rf.Rule.(type) {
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
		if err := m.MatchOneRule(tree, source, rf.Rule, env.Set, env.Dep); err != nil {
			return err
		}
	}

	if len(deferredCallLit) > 0 {
		m.MatchDeferredCallLitRules(env, tree, source, deferredCallLit, hasMethodCall)
	}
	return nil
}

// MatchDeferredCallLitRules resolves deferred call and literal rules against tree.
func (m *Matcher) MatchDeferredCallLitRules(
	env *PreciseMatchEnv,
	tree *dst.File,
	source string,
	rules []rule.InstRule,
	hasMethodCall bool,
) {
	if hasMethodCall || FileHasCodeInjectingRule(env.Set, source) {
		for _, r := range rules {
			var reason string
			switch rt := r.(type) {
			case *rule.InstCallRule:
				reason = m.matchCallRule(tree, source, rt, env.Set, env.Dep)
			case *rule.InstLitRule:
				reason = m.matchLitRule(tree, source, rt, env.Set, env.Dep)
			}
			m.reportDecision(source, r, reason)
		}
		return
	}

	var imported []rule.InstRule
	for _, r := range rules {
		impPath, _ := directImportRequirement(r)
		if !ast.FileImports(tree, impPath) {
			m.reportDecision(source, r, "import_not_found")
			continue
		}
		imported = append(imported, r)
	}
	if len(imported) == 0 {
		return
	}
	found := CollectDSTCallsAndLiterals(tree, ast.ImportAliasMap(tree, m.ResolvedNames), ast.DotImportedPaths(tree))
	m.ApplyCallLitMatches(env, source, imported, found)
}

// KnownDirectiveNames returns the built-in directive names plus those declared by directive rules.
func KnownDirectiveNames(ruleFilters []RuleFilter) map[string]bool {
	known := make(map[string]bool, len(util.BuiltinDirectives))
	for _, name := range util.BuiltinDirectives {
		known[name] = true
	}
	for _, rf := range ruleFilters {
		if dr, ok := rf.Rule.(*rule.InstDirectiveRule); ok {
			known[dr.Directive] = true
		}
	}
	return known
}

func (m *Matcher) warnUnknownDirectives(source string, tree *dst.File, known map[string]bool) {
	for _, name := range ast.UnknownDirectiveNames(tree, known) {
		m.logger().Warn("Unrecognized directive comment", "directive", name, "file", source)
	}
}

// MatchOneRule performs precise AST matching for a single rule against tree.
func (m *Matcher) MatchOneRule(
	tree *dst.File,
	source string,
	r rule.InstRule,
	set *rule.InstRuleSet,
	dep *Dependency,
) error {
	reason := ""

	var rejection *string
	if m.reportingDecisions() {
		rejection = &reason
	}
	switch rt := r.(type) {
	case *rule.InstFuncRule:
		_, ok, err := ast.FindFuncDeclReporting(tree, rt, m.ResolvedNames, rejection)
		if err != nil {
			return err
		}
		if ok {
			set.AddFuncRule(source, rt)
			m.logger().Debug("Match func rule", "rule", rt, "dep", dep)
		}
	case *rule.InstStructRule:
		m.matchStructRule(tree, source, rt, set, dep)
		return nil
	case *rule.InstRawRule:
		bodies, err := ast.FindFuncBodiesReporting(tree, rt, m.ResolvedNames, rejection)
		if err != nil {
			return err
		}
		switch {
		case slices.ContainsFunc(bodies, bodyNotIgnored):
			set.AddRawRule(source, rt)
			m.logger().Debug("Match raw rule", "rule", rt, "dep", dep)
		case len(bodies) > 0:
			reason = ignoredReason
		}
	case *rule.InstCallRule:
		reason = m.matchCallRule(tree, source, rt, set, dep)
	case *rule.InstLitRule:
		reason = m.matchLitRule(tree, source, rt, set, dep)
	case *rule.InstDirectiveRule:
		reason = m.matchDirectiveRule(tree, source, rt, set, dep)
	case *rule.InstDeclRule:
		reason = "declaration_not_found"
		if ast.FindNamedDecl(tree, rt.Identifier, rt.Kind) != nil {
			reason = ""
			set.AddDeclRule(source, rt)
			m.logger().Debug("Match decl rule", "rule", rt, "dep", dep)
		}
	case *rule.InstFileRule:
	default:
		util.ShouldNotReachHere()
	}
	m.reportDecision(source, r, reason)
	return nil
}

func bodyNotIgnored(body ast.FuncBody) bool {
	return !IsIgnoredFunc(body.OuterFunc())
}

func (m *Matcher) matchDirectiveRule(
	tree *dst.File,
	source string,
	r *rule.InstDirectiveRule,
	set *rule.InstRuleSet,
	dep *Dependency,
) string {
	hasDirective := func(n dst.Node) bool { return ast.NodeHasDirective(n, r.Directive) }
	if ContainsNode(tree, hasDirective) {
		set.AddDirectiveRule(source, r)
		m.logger().Debug("Match directive rule", "rule", r, "dep", dep)
		return ""
	}
	if m.reportingDecisions() && ast.FileHasDirective(tree, r.Directive) {
		return ignoredReason
	}
	return "directive_not_found"
}

func (m *Matcher) matchStructRule(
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
				m.logger().Debug(
					"Skip generic struct for pattern rule",
					"rule", r,
					"struct", decl.Spec.Name.Name,
					"dep", dep,
				)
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
		m.logger().Debug("Match struct rule", "rule", r, "dep", dep, "structs", matchedStructs)
	}
	m.reportStructDecision(source, r, reason, matchedStructs)
}

func (m *Matcher) matchCallRule(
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
	m.logger().Debug("Match call rule", "rule", r, "dep", dep)
	return ""
}

func (m *Matcher) matchLitRule(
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
	m.logger().Debug("Match literal rule", "rule", r, "dep", dep)
	return ""
}
