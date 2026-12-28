// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package pkgload provides utilities for loading Go packages using the go/packages API.
package pkgload

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

const CommandLineArgumentsPackage = "command-line-arguments"

// LoadOptions holds optional flags and process environment for package loads.
type LoadOptions struct {
	BuildFlags []string
	Env        []string
	Tests      bool
}

// LoadPackages wraps packages.Load with context and build flags.
func LoadPackages(
	ctx context.Context,
	mode packages.LoadMode,
	buildFlags []string,
	tests bool,
	patterns ...string,
) ([]*packages.Package, error) {
	return LoadPackagesWithOptions(ctx, mode, LoadOptions{BuildFlags: buildFlags, Tests: tests}, patterns...)
}

// LoadPackagesWithOptions wraps packages.Load with build flags and an optional
// process environment override. A nil Env inherits the current process environment.
func LoadPackagesWithOptions(
	ctx context.Context,
	mode packages.LoadMode,
	opts LoadOptions,
	patterns ...string,
) ([]*packages.Package, error) {
	dir, buildFlags, err := loadDirFromBuildFlags(opts.BuildFlags)
	if err != nil {
		return nil, err
	}
	cfg := &packages.Config{
		Mode:       mode,
		Context:    ctx,
		BuildFlags: buildFlags,
		Env:        opts.Env,
		Dir:        dir,
		Tests:      opts.Tests,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, ex.Wrapf(err, "loading packages %v", patterns)
	}
	return pkgs, nil
}

// ModuleAndWorkspace resolves, in a single `go env` call, dir's main module
// directory and whether dir is inside an active go.work workspace. It uses
// `go env GOMOD`/`GOWORK` rather than go list, which would fail the vendor
// consistency check while go.mod is mid-edit. moduleDir is empty when dir is
// outside any module.
func ModuleAndWorkspace(ctx context.Context, dir string) (string, bool, error) {
	moduleDir, workFile, err := ModuleAndWorkFile(ctx, dir)
	return moduleDir, workFile != "", err
}

// ModuleAndWorkFile is ModuleAndWorkspace, but returns the path of the active
// go.work file instead of a flag. workFile is empty when dir is not inside an
// active workspace.
//
//nolint:revive // if we add named returns then nonamedreturns will complain
func ModuleAndWorkFile(ctx context.Context, dir string) (string, string, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "GOMOD", "GOWORK")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", "", ex.Wrapf(err, "running go env GOMOD GOWORK in %s", dir)
	}
	// go env prints one line per requested var, in order: GOMOD then GOWORK.
	goModLine, goWorkLine, ok := strings.Cut(string(out), "\n")
	if !ok {
		return "", "", ex.Newf("unexpected output from go env GOMOD GOWORK in %s: %q", dir, out)
	}
	goMod := strings.TrimSpace(goModLine)
	goWork := strings.TrimSpace(goWorkLine)
	// go env GOMOD prints os.DevNull when dir is not inside a module.
	var moduleDir string
	if goMod != "" && goMod != os.DevNull {
		moduleDir = filepath.Dir(goMod)
	}
	// GOWORK is the path to the resolved go.work file, "off" when workspace
	// mode is explicitly disabled, or empty when none applies.
	if goWork == "off" {
		goWork = ""
	}
	return moduleDir, goWork, nil
}

// GOROOT returns the GOROOT of the go command that LoadPackages runs with the
// same buildFlags. It asks that command rather than using runtime.GOROOT, as
// GOTOOLCHAIN may select a toolchain other than the one that built this tool.
func GOROOT(ctx context.Context, buildFlags []string) (string, error) {
	dir, _, err := loadDirFromBuildFlags(buildFlags)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "go", "env", "GOROOT")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", ex.Wrapf(err, "running go env GOROOT in %s", dir)
	}
	goroot := strings.TrimSpace(string(out))
	if goroot == "" {
		return "", ex.Newf("go env GOROOT in %s printed nothing", dir)
	}
	return goroot, nil
}

func loadDirFromBuildFlags(buildFlags []string) (string, []string, error) {
	var dir string
	filtered := make([]string, 0, len(buildFlags))
	for i := 0; i < len(buildFlags); i++ {
		flag := buildFlags[i]

		if flag == "--" {
			filtered = append(filtered, buildFlags[i:]...)
			break
		}
		if v, ok := strings.CutPrefix(flag, "-C="); ok {
			dir = v
			continue
		}
		if v, ok := strings.CutPrefix(flag, "--C="); ok {
			dir = v
			continue
		}
		if flag == "-C" || flag == "--C" {
			if i+1 >= len(buildFlags) {
				return "", nil, ex.Newf("missing value for %s", flag)
			}
			dir = buildFlags[i+1]
			i++
			continue
		}
		filtered = append(filtered, flag)
		if IsBuildFlagWithValue(flag) && i+1 < len(buildFlags) {
			i++
			filtered = append(filtered, buildFlags[i])
		}
	}
	if dir == "" {
		return "", filtered, nil
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, ex.Wrapf(err, "resolving -C directory %s", dir)
	}
	return absDir, filtered, nil
}

// IsBuildFlagWithValue reports whether name is a Go build flag token (single- or
// double-dash form without a joined "=value") that consumes a separate value argument.
func IsBuildFlagWithValue(name string) bool {
	if strings.Contains(name, "=") {
		return false
	}
	if strings.HasPrefix(name, "--") {
		name = name[1:]
	}
	switch name {
	case "-C", "-o", "-p", "-covermode", "-coverpkg",
		"-asmflags", "-buildmode", "-compiler",
		"-debug-actiongraph", "-debug-runtime-trace", "-debug-trace",
		"-gccgoflags", "-gcflags", "-installsuffix", "-ldflags",
		"-mod", "-modfile", "-overlay", "-pgo", "-pkgdir",
		"-tags", "-toolexec":
		return true
	default:
		return false
	}
}

// ResolvePackageName returns the declared package name for an import path.
// It fails when the package cannot be loaded, for example when no module in
// the build provides it.
func ResolvePackageName(ctx context.Context, importPath string, buildFlags ...string) (string, error) {
	pkgs, err := LoadPackages(ctx, packages.NeedName, buildFlags, false, importPath)
	if err != nil {
		return "", ex.Wrapf(err, "resolving the package name of %s", importPath)
	}

	if len(pkgs) == 0 {
		return "", ex.Newf("no packages found for %s", importPath)
	}

	pkg := pkgs[0]
	if len(pkg.Errors) > 0 {
		return "", ex.Wrapf(pkg.Errors[0], "resolving the package name of %s", importPath)
	}

	if pkg.Name == "" {
		return "", ex.Newf("empty package name for %s", importPath)
	}

	return pkg.Name, nil
}

// ResolveExportFiles returns importPath -> exportFile for a package and all
// transitive dependencies.
func ResolveExportFiles(ctx context.Context, importPath string, buildFlags ...string) (map[string]string, error) {
	closures, failed, err := ResolveExportClosures(ctx, []string{importPath}, buildFlags...)
	if err != nil {
		return nil, err
	}
	if loadErr, ok := failed[importPath]; ok {
		if _, isPkgErr := errors.AsType[packages.Error](loadErr); isPkgErr {
			return nil, ex.Newf("loading package %q: %v", importPath, loadErr)
		}
		return nil, ex.Newf("package %q not found or has no export file", importPath)
	}
	closure, ok := closures[importPath]
	if !ok {
		return nil, ex.Newf("package %q not found or has no export file", importPath)
	}
	return closure, nil
}

// ResolveExportFilesBatch resolves several import paths with one packages.Load
// call. It returns importPath -> exportFile for every requested package that
// loaded cleanly and for all their transitive dependencies. Load failures are
// reported per requested import path in failed, so a caller can treat one
// unresolvable candidate as non-fatal while keeping the rest.
func ResolveExportFilesBatch(
	ctx context.Context,
	importPaths []string,
	buildFlags ...string,
) (map[string]string, map[string]error, error) {
	res, err := loadExportClosures(ctx, importPaths, nil, buildFlags...)
	if err != nil {
		return nil, nil, err
	}
	// The union keeps the error-free dependencies of a root that failed too,
	// as it always has: they are resolved, only the root is not.
	resolved := make(map[string]string)
	for _, closure := range res.closures {
		maps.Copy(resolved, closure)
	}
	for _, closure := range res.partial {
		maps.Copy(resolved, closure)
	}
	return resolved, res.failed, nil
}

// ResolveExportClosures resolves several import paths with one packages.Load
// call and returns, for each loaded root (requested or expanded from a
// pattern) that loaded cleanly, its own
// importPath -> exportFile closure: the root and every transitive dependency
// that has an export file. Roots that fail to load, or that have no export
// file, are reported in failed instead. A dependency with load errors is left
// out of a closure, as ResolveExportFilesBatch always did.
func ResolveExportClosures(
	ctx context.Context,
	importPaths []string,
	buildFlags ...string,
) (map[string]map[string]string, map[string]error, error) {
	return ResolveExportClosuresWithEnv(ctx, importPaths, nil, buildFlags...)
}

// ResolveExportClosuresWithEnv is ResolveExportClosures with an optional
// process environment override for the nested go list invocation.
func ResolveExportClosuresWithEnv(
	ctx context.Context,
	importPaths []string,
	env []string,
	buildFlags ...string,
) (map[string]map[string]string, map[string]error, error) {
	res, err := loadExportClosures(ctx, importPaths, env, buildFlags...)
	if err != nil {
		return nil, nil, err
	}
	return res.closures, res.failed, nil
}

// exportClosures is the result of loadExportClosures.
type exportClosures struct {
	// closures holds the closure of every root that loaded cleanly.
	closures map[string]map[string]string
	// partial holds, for each requested root that failed, the closure of
	// its error-free dependencies.
	partial map[string]map[string]string
	// failed holds the failure of each requested root that did not load.
	failed map[string]error
}

// loadExportClosures is ResolveExportClosures that also returns the partial
// closures of the requested roots that failed.
func loadExportClosures(
	ctx context.Context,
	importPaths []string,
	env []string,
	buildFlags ...string,
) (*exportClosures, error) {
	if len(importPaths) == 0 {
		return &exportClosures{closures: map[string]map[string]string{}}, nil
	}

	mode := packages.NeedName | packages.NeedImports | packages.NeedDeps | packages.NeedExportFile
	pkgs, err := LoadPackagesWithOptions(ctx, mode, LoadOptions{BuildFlags: buildFlags, Env: env}, importPaths...)
	if err != nil {
		return nil, err
	}
	if len(pkgs) == 0 {
		return nil, ex.Newf("no packages found for %v", importPaths)
	}

	requested := make(map[string]bool, len(importPaths))
	for _, path := range importPaths {
		requested[path] = true
	}

	closures := make(map[string]map[string]string)
	partial := make(map[string]map[string]string)
	failed := make(map[string]error)
	for _, pkg := range pkgs {
		// A root a pattern expanded to was not requested by path: it still
		// contributes its closure, but never counts as a failure.
		closure := make(map[string]string)
		packages.Visit([]*packages.Package{pkg}, nil, func(p *packages.Package) {
			if len(p.Errors) == 0 && p.ExportFile != "" {
				closure[p.PkgPath] = p.ExportFile
			}
		})
		switch {
		case requested[pkg.PkgPath] && len(pkg.Errors) > 0:
			failed[pkg.PkgPath] = pkg.Errors[0]
			partial[pkg.PkgPath] = closure
		case requested[pkg.PkgPath] && pkg.ExportFile == "":
			failed[pkg.PkgPath] = ex.Newf("package %q has no export file", pkg.PkgPath)
			partial[pkg.PkgPath] = closure
		default:
			closures[pkg.PkgPath] = closure
		}
	}
	return &exportClosures{closures: closures, partial: partial, failed: failed}, nil
}

// IsDeterministicLoadFailure reports whether err is a load failure that go
// list reports the same way for the rest of the session: the package does not
// exist, or no file of it builds for this target. Any other failure, compiler
// errors included, may not repeat.
//
// The error kind cannot tell the two apart: go/packages reports a failed
// nested compile as a ListError too, the same kind as a missing package. The
// messages cmd/go and this package use for the deterministic cases can.
func IsDeterministicLoadFailure(err error) bool {
	msg := err.Error()
	for _, pattern := range deterministicFailurePatterns() {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	return false
}

// IsLoadFailure reports whether err means a requested package could not be
// loaded, rather than that the loader itself could not run.
func IsLoadFailure(err error) bool {
	return IsDeterministicLoadFailure(err) || strings.Contains(err.Error(), "no packages found")
}

// deterministicFailurePatterns are the messages of the failures
// IsDeterministicLoadFailure reports.
func deterministicFailurePatterns() []string {
	return []string{
		"no required module provides package",
		"updates to go.mod needed",
		"cannot find module providing package",
		"cannot find package",
		"is not in std",
		"is not in GOROOT",
		"malformed import path",
		"build constraints exclude all Go files",
		"no Go files in",
		"has no export file",
	}
}

// stdVendorPrefix starts the package path of each package vendored in the
// standard library.
const stdVendorPrefix = "vendor/"

// CollectPackageNames walks pkgs and their transitive imports, mapping
// each import path to its declared package name. Load pkgs with
// packages.NeedImports and packages.NeedDeps, or the walk finds no
// transitive packages.
//
// The walk visits each package once, not each import path once. A test
// variant such as "p [p.test]" has the same PkgPath as p, but it also has
// the imports of p's _test.go files.
func CollectPackageNames(pkgs []*packages.Package) map[string]string {
	result := make(map[string]string)
	AddPackageNames(result, pkgs)
	return result
}

// AddPackageNames adds the names that [CollectPackageNames] finds in pkgs to
// names.
//
// A package vendored in the standard library, such as
// vendor/golang.org/x/net/http/httpguts, is also added under the path without
// "vendor/", because that is the path the standard library sources import. That
// extra entry never replaces a name already known for the path, so a package
// that the build loads under the same path keeps its own name.
func AddPackageNames(names map[string]string, pkgs []*packages.Package) {
	stdVendored := make(map[string]string)
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		if pkg.Name == "" {
			return
		}
		names[pkg.PkgPath] = pkg.Name
		if importPath, ok := strings.CutPrefix(pkg.PkgPath, stdVendorPrefix); ok {
			stdVendored[importPath] = pkg.Name
		}
	})
	for importPath, name := range stdVendored {
		if _, known := names[importPath]; !known {
			names[importPath] = name
		}
	}
}

// PackageDir returns the directory of pkg. A package with only _test.go files
// has no GoFiles, so PackageDir falls back to the directory that go list
// reports. Load pkg with packages.NeedFiles, or that directory is empty.
func PackageDir(pkg *packages.Package) string {
	if len(pkg.GoFiles) > 0 {
		return filepath.Dir(pkg.GoFiles[0])
	}
	return pkg.Dir
}

// ResolveModule returns the module for a given package directory.
//
// The module comes from the go.mod that encloses pkgDir, so errors in the
// package itself do not make it wrong. That matters for a build of named
// files: go build accepts a file whose build constraints the plain load here
// excludes, such as one marked //go:build ignore or one that needs a tag the
// build passes with -tags, and the load still reports the module.
func ResolveModule(ctx context.Context, pkgDir string) (*packages.Module, error) {
	pkgs, err := LoadPackages(ctx, packages.NeedModule, nil, false, pkgDir)
	if err != nil {
		return nil, err
	}
	if len(pkgs) == 0 {
		return nil, ex.Newf("no packages found for directory: %s", pkgDir)
	}

	pkg := pkgs[0]
	if pkg.Module == nil || pkg.Module.Dir == "" {
		return nil, ex.Newf(
			"failed to load module information for package in directory %s: module=%v, errors=%v",
			pkgDir,
			pkg.Module,
			pkg.Errors,
		)
	}

	return pkg.Module, nil
}

// resolveModuleDir returns the module directory for a given package directory.
func resolveModuleDir(ctx context.Context, pkgDir string) (string, error) {
	mod, err := ResolveModule(ctx, pkgDir)
	if err != nil {
		return "", err
	}
	return mod.Dir, nil
}

func FindModuleDirs(ctx context.Context, pkgs []*packages.Package) ([]string, error) {
	logger := util.LoggerFromContext(ctx)

	seen := make(map[string]struct{})
	moduleDirs := make([]string, 0)
	for _, pkg := range pkgs {
		// file-based builds use synthetic "command-line-arguments" packages
		if pkg.Module == nil && pkg.PkgPath != CommandLineArgumentsPackage {
			logger.WarnContext(ctx, "skipping package without module", "package", pkg.PkgPath)
			continue
		}

		var moduleDir string
		if pkg.Module != nil {
			moduleDir = pkg.Module.Dir
		} else {
			pkgDir := PackageDir(pkg)
			if pkgDir == "" {
				return nil, ex.Newf("cannot find the directory of package %s", pkg.PkgPath)
			}

			modDir, err := resolveModuleDir(ctx, pkgDir)
			if err != nil {
				return nil, err
			}

			moduleDir = modDir
		}

		if _, ok := seen[moduleDir]; !ok {
			seen[moduleDir] = struct{}{}
			moduleDirs = append(moduleDirs, moduleDir)
		}
	}

	slices.Sort(moduleDirs)
	return moduleDirs, nil
}
