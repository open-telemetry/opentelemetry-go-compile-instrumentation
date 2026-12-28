// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// fileRuleSourceImports returns the import paths declared in the source file of an InstFileRule.
// Only files matching the current build constraints are inspected; if a file does not match,
// (nil, nil) is returned. Results are cached in sp.fileImportsCache to avoid redundant parsing.
func (sp *setupPhase) fileRuleSourceImports(r *rule.InstFileRule) ([]string, error) {
	if r == nil || r.ResolvedPath == "" || r.File == "" {
		return nil, nil
	}
	filePath := filepath.Join(r.ResolvedPath, r.File)
	if sp.fileImportsCache == nil {
		sp.fileImportsCache = make(map[string][]string)
	}
	if cached, ok := sp.fileImportsCache[filePath]; ok {
		return cached, nil
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, ex.Wrapf(err, "reading source file %s for rule %q", filePath, r.Name)
	}

	match, err := ast.MatchFileConstraints(sp.getBuildContext(), r.ResolvedPath, r.File, data)
	if err != nil {
		return nil, ex.Wrapf(err, "matching build constraints for rule %q source file %s", r.Name, filePath)
	}
	if !match {
		sp.fileImportsCache[filePath] = nil
		return nil, nil
	}

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filePath, data, parser.ImportsOnly)
	if err != nil {
		return nil, ex.Wrapf(err, "parsing imports for rule %q source file %s", r.Name, filePath)
	}

	paths := make([]string, 0, len(f.Imports))
	for _, imp := range f.Imports {
		unquoted, _ := strconv.Unquote(imp.Path.Value)
		if unquoted == "" || unquoted == "C" || unquoted == "unsafe" {
			continue
		}
		paths = append(paths, unquoted)
	}

	slices.Sort(paths)
	paths = slices.Compact(paths)
	sp.fileImportsCache[filePath] = paths
	return paths, nil
}

// hookPackagePaths returns the packages that matched rules bring into the build.
// This includes function hook packages and the link targets of file rules.
// For file rules with source files, this also includes any packages imported
// by the added source file that satisfy the current build constraints.
func (sp *setupPhase) hookPackagePaths(matched []*rule.InstRuleSet) []string {
	seen := make(map[string]bool)
	paths := make([]string, 0)
	add := func(path string) {
		if path == "" || path == util.InternalPath || seen[path] {
			return
		}
		seen[path] = true
		paths = append(paths, path)
	}
	for _, m := range matched {
		for _, r := range m.AllFuncRules() {
			add(r.Path)
		}
		for _, r := range m.FileRules {
			if r.Path == util.InternalPath {
				continue
			}
			for _, path := range r.LinkPaths() {
				add(path)
			}
			srcImps, err := sp.fileRuleSourceImports(r)
			if err != nil {
				if sp.logger != nil {
					sp.Warn(
						"could not inspect file rule source imports",
						"rule", r.Name,
						"file", r.File,
						"error", err,
					)
				}
				continue
			}
			for _, imp := range srcImps {
				add(imp)
			}
		}
	}
	return paths
}

// injectedDeps returns the packages the given hook packages bring into the
// build that known does not already cover, marking each one in known.
func injectedDeps(
	ctx context.Context,
	hookPaths []string,
	known map[string]bool,
	buildFlags []string,
) ([]*Dependency, error) {
	return injectedDepsFrom(
		ctx,
		hookPaths,
		known,
		func(ctx context.Context, paths []string) ([]*packages.Package, error) {
			return loadGraphPackages(ctx, buildFlags, paths)
		},
	)
}

// injectedDepsFrom is injectedDeps with the package graph from load.
func injectedDepsFrom(
	ctx context.Context,
	hookPaths []string,
	known map[string]bool,
	load graphLoader,
) ([]*Dependency, error) {
	if len(hookPaths) == 0 {
		return nil, nil
	}

	pkgs, err := load(ctx, hookPaths)
	if err != nil {
		return nil, ex.Wrapf(err, "loading hook packages to complete the build plan")
	}

	deps := make([]*Dependency, 0)
	var loadErr error
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		// packages.Load can return a nil top-level error while reporting
		// failures on individual packages in the closure. Walking past one
		// would match rules against a graph that is silently missing part of
		// what the hook actually imports.
		if len(pkg.Errors) > 0 && loadErr == nil {
			loadErr = ex.Newf("loading package %q: %v", pkg.PkgPath, pkg.Errors[0])
		}
		// A package with no Go files of its own has nothing to rewrite, and
		// Sources[0] below would panic.
		if pkg.PkgPath == "" || known[pkg.PkgPath] || len(pkg.GoFiles) == 0 {
			return
		}
		known[pkg.PkgPath] = true
		deps = append(deps, &Dependency{
			ImportPath: pkg.PkgPath,
			Version:    findModVersion(pkg.GoFiles[0]),
			Sources:    slices.Clone(pkg.GoFiles),
			// Known limitation: the plan path reads the cgo mapping out of the
			// compile commands (see findGoSources), which go/packages does not
			// expose here. A rule targeting a cgo package reached only through a
			// hook therefore matches without one. No such rule exists today.
			CgoFiles: map[string]string{},
		})
	})
	if loadErr != nil {
		return nil, loadErr
	}
	return deps, nil
}

// injectionPass is the pair of operations one pass performs. They are supplied
// by the caller so the loop can be exercised without loading or matching real
// packages.
type injectionPass struct {
	load  func(ctx context.Context, hookPaths []string, known map[string]bool) ([]*Dependency, error)
	match func(ctx context.Context, deps []*Dependency) ([]*rule.InstRuleSet, error)
}

// runInjectionPasses repeats load-then-match until a pass turns up nothing new.
func (sp *setupPhase) runInjectionPasses(
	ctx context.Context,
	matched []*rule.InstRuleSet,
	known map[string]bool,
	pass injectionPass,
) ([]*rule.InstRuleSet, error) {
	extra := make([]*rule.InstRuleSet, 0)
	for {
		injected, err := pass.load(ctx, sp.hookPackagePaths(matched), known)
		if err != nil {
			return nil, err
		}
		if len(injected) == 0 {
			return extra, nil
		}

		more, err := pass.match(ctx, injected)
		if err != nil {
			return nil, err
		}
		if len(more) == 0 {
			return extra, nil
		}

		extra = append(extra, more...)
		// Only a rule matched in this pass can name a hook package that has not
		// been walked yet, so the next pass starts from what this one found.
		matched = more
	}
}

// matchInjectedDeps matches rules against the packages that only enter the
// build because otelc put them there, and returns the extra rule sets.
//
// The build plan comes from a dry run of the application as written. Matching
// then decides which hook packages otelc.runtime.go will blank-import, and that
// import drags each hook package's own dependencies into the build. Those
// packages were never in the plan, so a rule targeting one of them has nothing
// to match against.
//
// Nothing reports this. The build succeeds, matched.json is a valid non-empty
// list, and the rule is simply absent from it.
//
// Instrumentation for a third-party library does not hit this, because the
// application imports the library being instrumented, so the plan already
// covers it. It bites a hook package whose rules target its own module, which
// the application has no reason to import.
func (sp *setupPhase) matchInjectedDeps(
	ctx context.Context,
	matched []*rule.InstRuleSet,
	deps []*Dependency,
	idx *ruleIndex,
	buildFlags []string,
) ([]*rule.InstRuleSet, error) {
	known := make(map[string]bool, len(deps))
	for _, dep := range deps {
		known[dep.ImportPath] = true
	}

	load := sp.injectedGraphLoader(buildFlags)
	pass := injectionPass{
		load: func(ctx context.Context, hookPaths []string, known map[string]bool) ([]*Dependency, error) {
			injected, err := injectedDepsFrom(ctx, hookPaths, known, load)
			if err != nil {
				sp.injectedDepsIncomplete = true
				// Completing the plan is an improvement on it, not a
				// precondition for building, so a closure that will not resolve
				// leaves the build running on the plan otelc already has. That
				// tradeoff is only honest if it is visible on the console: this
				// is the same silent miss the rest of this change fixes.
				_, _ = fmt.Fprintf(os.Stderr,
					"Warning: could not resolve the packages otelc injects into the build; "+
						"rules targeting them will not be applied: %v\n", err)
				sp.Warn("could not resolve the packages otelc injects into the build; "+
					"rules targeting them will not be applied", "error", err)
				return nil, nil
			}
			if len(injected) > 0 {
				for _, dep := range injected {
					if dep.Version == "" && len(dep.Sources) > 0 {
						dep.Version = sp.vendor.packageVersion(dep.ImportPath, dep.Sources[0])
					}
				}
				sp.Info("Matching dependencies otelc injects into the build", "count", len(injected))
			}
			return injected, nil
		},
		match: func(ctx context.Context, injected []*Dependency) ([]*rule.InstRuleSet, error) {
			more, err := sp.matchDeps(ctx, injected, idx)
			if err != nil {
				return nil, ex.Wrapf(err, "matching injected dependencies to hook rules")
			}
			if len(more) > 0 {
				var moduleDirs []string
				if idx != nil {
					moduleDirs = idx.moduleDirs
				}
				if err = resolveRulePaths(ctx, more, moduleDirs, buildFlags...); err != nil {
					return nil, ex.Wrapf(err, "resolving injected rule paths")
				}
			}
			return more, nil
		},
	}

	extra, err := sp.runInjectionPasses(ctx, matched, known, pass)
	if err != nil {
		return nil, err
	}
	return extra, nil
}

func (sp *setupPhase) injectedGraphLoader(
	buildFlags []string,
) func(context.Context, []string) ([]*packages.Package, error) {
	// The graph of the build packages does not hold the injected packages,
	// so each load adds its packages to it for canCallMethod.
	graphLoad := sp.graphLoader(buildFlags)
	return func(ctx context.Context, paths []string) ([]*packages.Package, error) {
		pkgs, err := graphLoad(ctx, paths)
		if err != nil {
			return pkgs, err
		}
		sp.recordInjectedPackages(pkgs)
		return pkgs, nil
	}
}

func (sp *setupPhase) recordInjectedPackages(pkgs []*packages.Package) {
	if sp.imports != nil {
		sp.imports.add(pkgs)
	}
	if sp.resolvedNames == nil {
		sp.resolvedNames = make(map[string]string)
	}
	maps.Copy(sp.resolvedNames, pkgload.CollectPackageNames(pkgs))
	if sp.pkgImports == nil {
		sp.pkgImports = make(map[pkgImportKey]map[string]struct{})
	}
	for key, imps := range collectPackageImports(pkgs) {
		if existing := sp.pkgImports[key]; existing != nil {
			maps.Copy(existing, imps)
		} else {
			sp.pkgImports[key] = imps
		}
	}
}
