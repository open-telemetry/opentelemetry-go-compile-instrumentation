// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	goast "go/ast"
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
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/internal/matcher"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

const matchDepsConcurrencyMultiplier = 2

type (
	targetRule       = matcher.TargetRule
	pkgImportKey     = matcher.PkgImportKey
	matchContext     = matcher.MatchContext
	directiveFilter  = matcher.DirectiveFilter
	structFilter     = matcher.StructFilter
	astRequirement   = matcher.ASTRequirement
	qualifiedName    = matcher.QualifiedName
	fileCallLiterals = matcher.FileCallLiterals
)

const (
	astNotNeeded       = matcher.ASTNotNeeded
	astWithoutComments = matcher.ASTWithoutComments
	astWithComments    = matcher.ASTWithComments
)

type ruleFilter struct {
	rule  rule.InstRule
	where matcher.Filter
}

func toMatcherRuleFilters(rfs []ruleFilter) []matcher.RuleFilter {
	out := make([]matcher.RuleFilter, len(rfs))
	for i, rf := range rfs {
		out[i] = matcher.RuleFilter{Rule: rf.rule, Where: rf.where}
	}
	return out
}

func (sp *setupPhase) newMatcher() *matcher.Matcher {
	m := &matcher.Matcher{
		Logger:          sp.logger,
		ResolvedNames:   sp.resolvedNames,
		PkgImports:      sp.pkgImports,
		RootModulePaths: sp.rootModulePaths,
		CanCallMethod:   sp.canCallMethod,
		OnCandidate: func(r rule.InstRule) {
			sp.candidateRules.add(r)
		},
	}
	if sp.decision != nil {
		m.ReportDecision = sp.reportDecision
		m.ReportStructDecision = sp.reportStructDecision
	}
	return m
}

func checkRuleFileVersion(ctx context.Context, path string, doc rule.File, current string) error {
	return matcher.CheckRuleFileVersion(ctx, path, doc, current)
}

func parseRuleFile(ctx context.Context, file string, content []byte, otelcVersion string) ([]rule.InstRule, error) {
	return matcher.ParseRuleFile(ctx, file, content, otelcVersion)
}

func markIgnoredCallFiles(dep *Dependency, set *rule.InstRuleSet) error {
	return matcher.MarkIgnoredCallFiles(dep, set)
}

func collectPackageImports(pkgs []*packages.Package) map[pkgImportKey]map[string]struct{} {
	result := make(map[pkgImportKey]map[string]struct{})
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		if pkg.PkgPath == "" || len(pkg.Errors) > 0 || len(pkg.GoFiles) == 0 {
			return
		}
		key := pkgImportKey{
			ImportPath: pkg.PkgPath,
			IsTest:     pkg.ForTest != "",
			Dir:        filepath.Clean(filepath.Dir(pkg.GoFiles[0])),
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
	return sp.newMatcher().PackageImports(dep)
}

func (sp *setupPhase) runMatch(
	ctx context.Context,
	dep *Dependency,
	exactRules map[string][]rule.InstRule,
	globRules []targetRule,
) (*rule.InstRuleSet, error) {
	sp = sp.withMatchDiagnostics(dep)
	return sp.newMatcher().RunMatch(ctx, dep, exactRules, globRules)
}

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
	return sp.newMatcher().FilterCandidateRules(dep, rules)
}

func (sp *setupPhase) preciseMatching(
	ctx context.Context,
	dep *Dependency,
	rules []rule.InstRule,
	set *rule.InstRuleSet,
) (*rule.InstRuleSet, error) {
	return sp.newMatcher().PreciseMatching(ctx, dep, rules, set)
}

func (sp *setupPhase) ruleNeedsAST(
	rf ruleFilter,
	mctx *matchContext,
	src []byte,
	imported map[string]bool,
) astRequirement {
	return sp.newMatcher().RuleNeedsAST(matcher.RuleFilter{Rule: rf.rule, Where: rf.where}, mctx, src, imported)
}

func (sp *setupPhase) ruleItselfNeedsAST(r rule.InstRule, src []byte) astRequirement {
	return sp.newMatcher().RuleItselfNeedsAST(r, src)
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

func (sp *setupPhase) matchGeneralFile(env *preciseMatchEnv, source string, tree *dst.File) error {
	return sp.newMatcher().MatchGeneralFile(env.toMatcher(), source, tree)
}

func (env *preciseMatchEnv) toMatcher() *matcher.PreciseMatchEnv {
	return &matcher.PreciseMatchEnv{
		Dep:              env.dep,
		RuleFilters:      toMatcherRuleFilters(env.ruleFilters),
		IsTest:           env.isTest,
		HasCallLitRules:  env.hasCallLitRules,
		HasPkgNameFilter: env.hasPkgNameFilter,
		Known:            env.known,
		Set:              env.set,
	}
}

func (sp *setupPhase) matchOneRule(
	tree *dst.File,
	source string,
	r rule.InstRule,
	set *rule.InstRuleSet,
	dep *Dependency,
) error {
	return sp.newMatcher().MatchOneRule(tree, source, r, set, dep)
}

func (sp *setupPhase) applyCallLitMatches(
	env *preciseMatchEnv,
	source string,
	rules []rule.InstRule,
	found fileCallLiterals,
) {
	sp.newMatcher().ApplyCallLitMatches(env.toMatcher(), source, rules, found)
}

func (sp *setupPhase) matchDeferredCallLitRules(
	env *preciseMatchEnv,
	tree *dst.File,
	source string,
	rules []rule.InstRule,
	hasMethodCall bool,
) {
	sp.newMatcher().MatchDeferredCallLitRules(env.toMatcher(), tree, source, rules, hasMethodCall)
}

func collectGoASTCallsAndLiterals(
	file *goast.File,
	aliases map[string]string,
	dotImportedPaths map[string]bool,
) fileCallLiterals {
	return matcher.CollectGoASTCallsAndLiterals(file, aliases, dotImportedPaths)
}

func collectDSTCallsAndLiterals(
	file *dst.File,
	aliases map[string]string,
	dotImportedPaths map[string]bool,
) fileCallLiterals {
	return matcher.CollectDSTCallsAndLiterals(file, aliases, dotImportedPaths)
}

func callLitRuleCanInjectCode(r rule.InstRule) bool {
	return matcher.CallLitRuleCanInjectCode(r)
}

func fileHasCodeInjectingRule(set *rule.InstRuleSet, source string) bool {
	return matcher.FileHasCodeInjectingRule(set, source)
}

func knownDirectiveNames(ruleFilters []ruleFilter) map[string]bool {
	return matcher.KnownDirectiveNames(toMatcherRuleFilters(ruleFilters))
}

func (sp *setupPhase) canCallMethod(dep *Dependency, r rule.InstRule) bool {
	cr, ok := r.(*rule.InstCallRule)
	if !ok || cr.MethodCall == "" {
		return true
	}
	return sp.imports.reaches(dep, cr.ImportPath)
}

func rulesFromDir(path string, skipSubmodules bool) ([]string, error) {
	return matcher.RulesFromDir(path, skipSubmodules)
}

func customRuleFiles(path string) ([]string, error) {
	return matcher.CustomRuleFiles(path)
}

func loadCustomRuleFile(ctx context.Context, file, otelcVersion string) (map[string][]rule.InstRule, error) {
	return matcher.LoadCustomRuleFile(ctx, file, otelcVersion)
}

func ruleFileKey(path string) string {
	return matcher.RuleFileKey(path)
}

func loadCustomRules(
	ctx context.Context,
	ruleConfig, otelcVersion string,
) ([]rule.InstRule, map[rule.InstRule]string, error) {
	rules, moduleRoots, _, err := loadCustomRulesExcluding(ctx, ruleConfig, otelcVersion, nil)
	return rules, moduleRoots, err
}

func loadCustomRulesExcluding(
	ctx context.Context,
	ruleConfig, otelcVersion string,
	excludeFiles map[string]bool,
) ([]rule.InstRule, map[rule.InstRule]string, map[string]bool, error) {
	ruleSet := make(map[string][]rule.InstRule)
	ruleModuleRoots := make(map[rule.InstRule]string)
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

func loadRulesFromToolFilesWithSeen(
	ctx context.Context,
	toolFiles []string,
	otelcVersion string,
) ([]rule.InstRule, map[rule.InstRule]string, map[string]bool, error) {
	ruleSet := make([]rule.InstRule, 0)
	ruleModuleRoots := make(map[rule.InstRule]string)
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

func (sp *setupPhase) loadBaseRules(
	ctx context.Context,
	moduleDirs []string,
) ([]rule.InstRule, map[string]bool, error) {
	rulePath := os.Getenv(util.EnvOtelcRules)
	if rulePath != "" {
		sp.Debug("rules source: environment variable", "name", util.EnvOtelcRules, "path", rulePath)
		return sp.loadCustomRules(ctx, rulePath, nil)
	}

	if sp.ruleConfig != "" {
		sp.Debug("rules source: ruleConfig", "path", sp.ruleConfig)
		return sp.loadCustomRules(ctx, sp.ruleConfig, nil)
	}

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

	idx := matcher.NewRuleIndex(allRules)
	if idx.UsesRoot() {
		if err = sp.ensureRootModulePaths(ctx, idx); err != nil {
			return nil, err
		}
	}
	return &ruleIndex{moduleDirs: moduleDirs, exactRules: idx.ExactRules, globRules: idx.GlobRules}, nil
}

func (sp *setupPhase) ensureRootModulePaths(ctx context.Context, idx *matcher.RuleIndex) error {
	if len(sp.rootModulePaths) == 0 && len(sp.buildPackages) > 0 {
		var err error
		sp.rootModulePaths, err = rootModulePaths(ctx, sp.buildPackages)
		if err != nil {
			return err
		}
	}
	if len(sp.rootModulePaths) > 0 {
		return nil
	}
	for _, gr := range idx.GlobRules {
		if gr.Target.UsesRoot() {
			return ex.Newf("rule %q uses target %q, but no root module was found",
				gr.Rule.GetName(), rule.TargetRoot)
		}
	}
	return nil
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

func sortMatchedRuleSets(matched []*rule.InstRuleSet) error {
	count := make(map[string]int, len(matched))
	for _, set := range matched {
		count[set.ModulePath]++
	}

	type keyedRuleSet struct {
		set *rule.InstRuleSet
		key []byte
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
