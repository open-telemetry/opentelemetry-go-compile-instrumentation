// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
// //otelc:ignore comment directly above a call.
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
		if ast.FileHasIgnoredCall(tree, util.DirectiveIgnore) {
			set.AddIgnoredCallFile(source)
		}
	}
	return nil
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
		sp.Debug("Set CGO file map", "dep", dep.ImportPath, "cgoFiles", dep.CgoFiles)
	}

	if err := markIgnoredCallFiles(dep, set); err != nil {
		return nil, err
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
		return set, nil
	}

	filteredRules := sp.filterCandidateRules(dep, relevantRules)
	if len(filteredRules) == 0 {
		return set, nil
	}

	return sp.matchFilteredRules(ctx, dep, filteredRules, set)
}

func (sp *setupPhase) filterCandidateRules(
	dep *Dependency,
	rules []rule.InstRule,
) []rule.InstRule {
	filtered := make([]rule.InstRule, 0, len(rules))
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
		filtered = append(filtered, r)
	}
	return filtered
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
	treesParsed := false
	parseTrees := func() ([]*dst.File, error) {
		if treesParsed {
			return trees, nil
		}
		var err error
		trees, err = parsePackageSources(ctx, dep)
		if err != nil {
			return nil, err
		}
		treesParsed = true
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
			sp.Info("Match file rule", "rule", fr, "dep", dep)
			continue
		}
		// We can't decide whether the rule is applicable yet, add it to the
		// precise rules list to be processed later.
		preciseRules = append(preciseRules, r)
	}

	if len(preciseRules) == 0 {
		if !set.IsEmpty() && len(dep.Sources) > 0 {
			name, err := packageNameForSet(dep, trees, treesParsed)
			if err != nil {
				return nil, err
			}
			set.SetPackageName(name)
		}

		return set, nil
	}

	if !treesParsed {
		if _, err := parseTrees(); err != nil {
			return nil, err
		}
	}
	return sp.preciseMatchingWithTrees(ctx, dep, preciseRules, set, trees)
}

// packageNameForSet returns the dependency's package-clause name. When a file
// rule's where clause already parsed the package, it reads the clause from that
// tree instead of reading the first source from disk again.
func packageNameForSet(dep *Dependency, trees []*dst.File, treesParsed bool) (string, error) {
	if treesParsed && len(trees) > 0 {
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

// fileRuleApplies reports whether a file rule's where clause holds for dep. The
// rule adds one file to the whole package, so the clause is checked against the
// package rather than each file on its own. parseTrees supplies the package AST
// lazily: a pure is_test (or empty) where is decided without parsing it.
func fileRuleApplies(dep *Dependency, fr *rule.InstFileRule, parseTrees func() ([]*dst.File, error)) (bool, error) {
	where := fr.GetWhere()
	if where == nil {
		return true, nil
	}
	f, err := build(where)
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
	trees, err := parsePackageSources(ctx, dep)
	if err != nil {
		return nil, err
	}
	return sp.preciseMatchingWithTrees(ctx, dep, rules, set, trees)
}

func (sp *setupPhase) preciseMatchingWithTrees(
	ctx context.Context,
	dep *Dependency,
	rules []rule.InstRule,
	set *rule.InstRuleSet,
	trees []*dst.File,
) (*rule.InstRuleSet, error) {
	if len(dep.Sources) == 0 {
		for _, r := range rules {
			sp.reportDecision("", r, "no_source_files")
		}
		return set, nil
	}

	// Pre-build filter trees for rules that carry a where clause.
	// Filters are compiled once per rule before source-file iteration, not
	// once per source file. In practice each rule targets exactly one import
	// path, so each filter is built once across the entire matchDeps run.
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

	// IsTest is a property of the whole compile (every file in a test build
	// shares it), so compute it once and reuse it across each file's context.
	isTest := dep.IsTest || util.IsTestBuild(dep.Sources)

	known := knownDirectiveNames(rules)

	for i, source := range dep.Sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Parse the source code. Since the only purpose here is to match,
		// no node updates, we can use the fast variant.
		//
		// Contract: ParseFileFast returns (non-nil, nil) on success and
		// (nil, non-nil error) on failure. A (nil, nil) return is not
		// possible per the Go stdlib parser.ParseFile and dave/dst
		// DecorateFile contracts that ParseFileFast composes.
		tree := trees[i]
		// All files in a Go package share the same declared package name, so
		// this is idempotent across iterations; SetPackageName asserts non-empty.
		set.SetPackageName(tree.Name.Name)

		sp.warnUnknownDirectives(source, tree, known)

		// mctx is allocated once per source file and reused across all rules
		// evaluated against that file. All fields are constant for a given
		// source file, so no updates are needed inside the inner loop.
		mctx := matchContext{
			IsTest:        isTest,
			SourceFile:    source,
			AST:           tree,
			ResolvedNames: sp.resolvedNames,
		}

		for _, rf := range ruleFilters {
			// Evaluate the where filter if one is defined for this rule.
			// A nil filter means the rule applies to all files unconditionally.
			if rf.where != nil && !rf.where.Match(&mctx) {
				sp.reportDecision(source, rf.rule, "where_mismatch")
				continue
			}
			if err := sp.matchOneRule(tree, source, rf.rule, set, dep); err != nil {
				return nil, err
			}
		}
	}
	return set, nil
}

func knownDirectiveNames(rules []rule.InstRule) map[string]bool {
	known := make(map[string]bool, len(util.BuiltinDirectives))
	for _, name := range util.BuiltinDirectives {
		known[name] = true
	}
	for _, r := range rules {
		if dr, ok := r.(*rule.InstDirectiveRule); ok {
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
			sp.Info("Match func rule", "rule", rt, "dep", dep)
		}
	case *rule.InstStructRule:
		structType := ast.FindStructType(tree, rt.Struct)
		reason = "struct_not_found"
		if structType != nil {
			reason = ""
			set.AddStructRule(source, rt)
			sp.Info("Match struct rule", "rule", rt, "dep", dep)
		}
	case *rule.InstRawRule:
		_, ok, err := ast.FindFuncDeclReporting(tree, rt, sp.resolvedNames, rejection)
		if err != nil {
			return err
		}
		if ok {
			set.AddRawRule(source, rt)
			sp.Info("Match raw rule", "rule", rt, "dep", dep)
		}
	case *rule.InstCallRule:
		reason = sp.matchCallRule(tree, source, rt, set, dep)
	case *rule.InstLitRule:
		reason = sp.matchLitRule(tree, source, rt, set, dep)
	case *rule.InstDirectiveRule:
		reason = "directive_not_found"
		if ast.FileHasDirective(tree, rt.Directive) {
			reason = ""
			set.AddDirectiveRule(source, rt)
			sp.Info("Match directive rule", "rule", rt, "dep", dep)
		}
	case *rule.InstDeclRule:
		reason = "declaration_not_found"
		if ast.FindNamedDecl(tree, rt.Identifier, rt.Kind) != nil {
			reason = ""
			set.AddDeclRule(source, rt)
			sp.Info("Match decl rule", "rule", rt, "dep", dep)
		}
	case *rule.InstFileRule:
		// Skip as it's already processed
	default:
		util.ShouldNotReachHere()
	}
	sp.reportDecision(source, r, reason)
	return nil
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
	sp.Info("Match call rule", "rule", r, "dep", dep)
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
	sp.Info("Match literal rule", "rule", r, "dep", dep)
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
	for path := range strings.SplitSeq(ruleConfig, ",") {
		files, err := customRuleFiles(strings.TrimSpace(path))
		if err != nil {
			return nil, nil, err
		}
		for _, file := range files {
			key := ruleFileKey(file)
			if _, known := fileModuleRoots[key]; !known {
				fileModuleRoots[key], err = customRuleModuleRoot(file)
				if err != nil {
					return nil, nil, ex.Wrapf(err, "locating module root for custom rule %s", file)
				}
			}
			grouped, loaded := loadedFiles[key]
			if !loaded {
				grouped, err = loadCustomRuleFile(ctx, file, otelcVersion)
				if err != nil {
					return nil, nil, err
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
	return result, ruleModuleRoots, nil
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
		return nil, nil, walkErr
	}

	return ruleSet, ruleModuleRoots, nil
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

func (sp *setupPhase) loadRules(ctx context.Context, moduleDirs []string) ([]rule.InstRule, error) {
	// Load rules from environment variable OTELC_RULES if specified. It has the
	// highest priority.
	rulePath := os.Getenv(util.EnvOtelcRules)
	if rulePath != "" {
		sp.Debug("rules source: environment variable", "name", util.EnvOtelcRules, "path", rulePath)
		return sp.loadCustomRules(ctx, rulePath)
	}

	// Load custom rule(s) from config file if specified
	if sp.ruleConfig != "" {
		sp.Debug("rules source: ruleConfig", "path", sp.ruleConfig)
		return sp.loadCustomRules(ctx, sp.ruleConfig)
	}

	// Load rules from tool files if available
	toolFiles, err := findToolFiles(moduleDirs)
	if err != nil {
		return nil, err
	}
	if len(toolFiles) > 0 {
		sp.Debug("rules source: tool files", "toolFiles", toolFiles)
		rules, moduleRoots, loadErr := loadRulesFromToolFiles(ctx, toolFiles, util.Version)
		if loadErr != nil {
			return nil, loadErr
		}
		for instRule, moduleRoot := range moduleRoots {
			sp.recordRuleModuleRoot(instRule, moduleRoot)
		}
		return rules, nil
	}

	// No tool files generated? Currently this part is un-reachable because
	// auto-pinning always generates tool files.
	return nil, nil
}

func (sp *setupPhase) loadCustomRules(ctx context.Context, ruleConfig string) ([]rule.InstRule, error) {
	rules, moduleRoots, err := loadCustomRules(ctx, ruleConfig, util.Version)
	if err != nil {
		return nil, err
	}
	for instRule, moduleRoot := range moduleRoots {
		sp.recordRuleModuleRoot(instRule, moduleRoot)
	}
	return rules, nil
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
	sp.Info("Found available rules", "rules", allRules)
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
