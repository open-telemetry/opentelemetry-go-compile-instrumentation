// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
	"golang.org/x/tools/go/packages"
)

// rulePaths returns the deduplicated import paths referenced by matched
// file and function rules.
func rulePaths(matched []*rule.InstRuleSet) []string {
	var paths []string
	for _, ruleset := range matched {
		for _, fileRule := range ruleset.FileRules {
			paths = append(paths, fileRule.Path)
		}
		for _, funcRule := range ruleset.AllFuncRules() {
			paths = append(paths, funcRule.Path)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// candidateRulePaths returns the deduplicated import paths referenced only
// by package-level candidates.
func candidateRulePaths(matched []*rule.InstRuleSet) []string {
	var paths []string
	for _, ruleset := range matched {
		if c := ruleset.Candidates; c != nil {
			for _, fileRule := range c.FileRules {
				paths = append(paths, fileRule.Path)
			}
			for _, funcRule := range c.FuncRules {
				paths = append(paths, funcRule.Path)
			}
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// applyResolvedPaths embeds the resolved local directory of each rule's import
// path back into the rules, candidates included.
func applyResolvedPaths(matched []*rule.InstRuleSet, resolved map[string]string) {
	for _, ruleset := range matched {
		for _, fileRule := range ruleset.FileRules {
			fileRule.ResolvedPath = resolved[fileRule.Path]
		}
		for _, funcRule := range ruleset.AllFuncRules() {
			funcRule.ResolvedPath = resolved[funcRule.Path]
		}
		if c := ruleset.Candidates; c != nil {
			for _, fileRule := range c.FileRules {
				fileRule.ResolvedPath = resolved[fileRule.Path]
			}
			for _, funcRule := range c.FuncRules {
				funcRule.ResolvedPath = resolved[funcRule.Path]
			}
		}
	}
}

// resolvePaths resolves import paths to absolute filesystem paths.
// Unresolved paths are returned to the caller.
func resolvePaths(
	ctx context.Context,
	paths []string,
	dirs []string,
	readOnly bool,
) (map[string]string, []string, error) {
	resolved := make(map[string]string, len(paths))
	pending := slices.Clone(paths)
	var lastErr error

	findPackage := func(pkgs []*packages.Package, importPath string) (*packages.Package, error) {
		var found *packages.Package
		for _, pkg := range pkgs {
			if pkg.PkgPath != importPath || len(pkg.Errors) > 0 || pkg.Dir == "" {
				continue
			}
			if found != nil {
				return nil, ex.Newf("import path %q resolved to multiple packages", importPath)
			}
			found = pkg
		}
		return found, nil
	}

	for _, moduleDir := range dirs {
		if len(pending) == 0 {
			break
		}
		cfg := &packages.Config{
			Mode:    packages.NeedName | packages.NeedFiles,
			Context: ctx,
			Dir:     moduleDir,
		}

		if readOnly {
			cfg.BuildFlags = []string{"-mod=readonly"}
		}

		pkgs, loadErr := packages.Load(cfg, pending...)
		if loadErr != nil {
			lastErr = loadErr
			continue
		}

		next := pending[:0]
		for _, p := range pending {
			pkg, err := findPackage(pkgs, p)
			switch {
			case err != nil:
				return resolved, pending, err
			case pkg == nil:
				next = append(next, p)
			default:
				resolved[p] = pkg.Dir
			}
		}
		pending = next
	}

	if len(pending) == 0 {
		return resolved, nil, nil
	}

	return resolved, pending, lastErr
}

// resolveRulePaths resolves mandatory rule paths and best-effort candidate
// paths. Candidate-only paths must not introduce build prerequisites.
func resolveRulePaths(ctx context.Context, matched []*rule.InstRuleSet, moduleDirs map[string]bool) error {
	dirs := slices.Sorted(maps.Keys(moduleDirs))

	required := rulePaths(matched)
	candidates := candidateRulePaths(matched)

	resolved, pending, err := resolvePaths(ctx, required, dirs, false)
	if len(pending) > 0 {
		return ex.Wrapf(err, "failed to resolve import path %q", pending[0])
	}
	if err != nil {
		return err
	}

	// Resolve candidate-only paths best-effort. Paths already resolved as
	// mandatory paths do not need to be loaded again.
	var optional []string
	for _, p := range candidates {
		if _, ok := resolved[p]; !ok {
			optional = append(optional, p)
		}
	}

	optionalResolved, _, _ := resolvePaths(ctx, optional, dirs, true)
	for p, dir := range optionalResolved {
		resolved[p] = dir
	}

	applyResolvedPaths(matched, resolved)
	return nil
}

// store stores the matched rules to the file.
// It's the pair of the InstrumentPhase.load.
func (sp *setupPhase) store(ctx context.Context, matched []*rule.InstRuleSet, moduleDirs map[string]bool) error {
	if err := resolveRulePaths(ctx, matched, moduleDirs); err != nil {
		return ex.Wrapf(err, "resolving rule paths")
	}

	bs, err := json.Marshal(matched)
	if err != nil {
		return ex.Wrapf(err, "failed to marshal rules to JSON")
	}

	f := util.GetMatchedRuleFile()
	err = util.WriteFileAtomic(f, bs)
	if err != nil {
		return ex.Wrapf(err, "failed to write matched rules to file %s", f)
	}
	sp.Info("Stored matched sets", "path", f)
	return nil
}
