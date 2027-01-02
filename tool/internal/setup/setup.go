// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"errors"
	"fmt"
	gobuild "go/build"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/buildserver"
	"go.opentelemetry.io/otelc/tool/internal/configuration"
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	toolruntime "go.opentelemetry.io/otelc/tool/internal/runtime"
	"go.opentelemetry.io/otelc/tool/internal/session"
	"go.opentelemetry.io/otelc/tool/util"
	"golang.org/x/tools/go/packages"
)

type setupPhase struct {
	decisionMu         *sync.Mutex
	decision           func(source string, r rule.InstRule, reason string, structs []string)
	logger             *slog.Logger
	ruleConfig         string
	extraRuleConfig    string
	extraRuleConfigSet bool
	buildPackages      []*packages.Package
	buildFlags         []string
	// pgo is the build's effective -pgo value; see pgoValue.
	pgo             string
	rootModulePaths []string
	// resolvedNames maps an import path to a package name, built from
	// buildPackages and injected dependencies.
	resolvedNames map[string]string
	// injectedDepsIncomplete disables shared identity when dependency matching fails.
	injectedDepsIncomplete bool
	// pkgImports maps each package variant to its direct import paths.
	pkgImports map[pkgImportKey]map[string]struct{}

	// fileImportsCache caches discovered source imports for add_file rules during setup.
	fileImportsCache map[string][]string
	// testPackages holds the test variants and test binaries of a go test
	// build, which buildPackages leaves out.
	testPackages []*packages.Package
	// instrumentationConfigPath is the one explicit behavior-configuration
	// source for this setup invocation; it is empty when the flag is omitted.
	instrumentationConfigPath string
	applicationConfiguration  configuration.ApplicationConfiguration
	// configurationMetadata is the setup-time handoff to application config
	// validation, including selected modules that have no metadata file.
	configurationMetadata      selectedConfigurationMetadata
	validatedApplicationConfig configuration.ValidatedApplicationConfiguration
	testMode                   bool
	// ruleModuleRoots keeps instrumentation rule ownership outside the rules
	// themselves so setup can resolve module-local metadata for matched rules.
	ruleModuleRoots map[rule.InstRule]string
	// loadedRules holds all active rules loaded during loadRuleIndex,
	// independent of which packages the current build target matched.
	loadedRules []rule.InstRule
	// candidateRules holds the rules that were a candidate for at least one
	// package.
	candidateRules *candidateRules
	// graph caches the package graph loads setup shares between phases.
	graph      packageGraph
	reloadPkgs func(context.Context) ([]*packages.Package, error)
	// vendor holds the single-module vendoring state and parsed vendor/modules.txt
	// metadata for this build.
	vendor vendorState
	// imports holds the imports of every package setup loaded. A nil graph
	// knows no package.
	imports *importGraph
}

func (sp *setupPhase) getBuildContext() *gobuild.Context {
	bctx := gobuild.Default
	bctx.BuildTags = append(
		slices.Clone(gobuild.Default.BuildTags),
		util.UserBuildTags(util.SplitGoflags(os.Getenv("GOFLAGS")), sp.buildFlags)...)
	return &bctx
}
func (sp *setupPhase) Info(msg string, args ...any)  { sp.logger.Info(msg, args...) }
func (sp *setupPhase) Error(msg string, args ...any) { sp.logger.Error(msg, args...) }
func (sp *setupPhase) Warn(msg string, args ...any)  { sp.logger.Warn(msg, args...) }
func (sp *setupPhase) Debug(msg string, args ...any) { sp.logger.Debug(msg, args...) }

func setupDebugDir(pkgPath string) string {
	if pkgPath == "" {
		pkgPath = "main"
	}
	return filepath.Join(util.GetBuildTemp("debug"), util.EscapePackagePath(pkgPath))
}

func cleanupDebugArtifacts() error {
	if !instrument.DiffDebugEnabled() {
		return nil
	}
	return instrument.CleanupDebugArtifacts()
}

func truncateDebugLog(ctx context.Context) error {
	if writer, ok := util.LogWriterFromContext(ctx).(*util.BufferedLogWriter); ok {
		return writer.Flush(!unlockedCompileEnabled())
	}
	if unlockedCompileEnabled() {
		return nil
	}
	err := os.Truncate(util.GetDebugLogFile(), 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// keepForDebug copies the file to the build temp directory for debugging.
// Error is tolerated as it's not critical.
func keepForDebug(ctx context.Context, srcPath, pkgPath string) {
	logger := util.LoggerFromContext(ctx)
	var targetDir string
	switch {
	case pkgPath != "":
		targetDir = setupDebugDir(pkgPath)
	case filepath.Clean(filepath.Dir(srcPath)) == filepath.Clean(util.GetOtelcWorkDir()):
		targetDir = setupDebugDir("main")
	default:
		targetDir = setupDebugDir(filepath.Base(filepath.Dir(srcPath)))
	}
	dstPath := filepath.Join(targetDir, filepath.Base(srcPath))
	if err := util.CopyFile(srcPath, dstPath); err != nil {
		logger.WarnContext(ctx, "failed to record added file", "path", srcPath, "error", err)
	}
}

// This function can be used to check if the setup has been completed.
func isSetup() bool {
	// TODO: Implement Task
	return false
}

// Go subcommands that otelc wraps with toolexec instrumentation.
const (
	subcmdBuild   = "build"
	subcmdInstall = "install"
	subcmdRun     = "run"
	subcmdTest    = "test"

	goModFileName = "go.mod"
	vendorDirName = "vendor"
	flagMod       = "-mod"
	flagModfile   = "-modfile"
	flagOverlay   = "-overlay"
	flagToolexec  = "-toolexec"
)

// FlagInstrumentationConfig selects the application behavior configuration
// file consumed during setup.
const FlagInstrumentationConfig = "instrumentation-config"

// Go command flags that the argument scanners treat specially.
const (
	// flagArgs separates the go command's own arguments from the ones it
	// passes through to the test binary.
	flagArgs          = "-args"
	flagArgsDashDash  = "--args"
	delimiterDashDash = "--"
	// flagJSON makes the go command report its output as JSON events.
	flagJSON = "-json"
	// flagGcflags is forwarded to `go list` only with a package pattern; see
	// forwardedValueFlag.
	flagGcflags = "-gcflags"
	// Coverage flags affect the archives selected by nested builds; see
	// nestedCoverFlags.
	flagCover     = "-cover"
	flagCovermode = "-covermode"
	flagCoverpkg  = "-coverpkg"
	// flagExec names the program that go run and go test run the binary with.
	flagExec = "-exec"
)

// isGoFileTarget reports whether a build target names a Go source file. The go
// command takes an argument ending in .go for a file only when a file of that
// name exists, and otherwise for a package path such as github.com/nats-io/nats.go
// (golang.org/issue/34653). dir is the -C directory, see buildDir, which a
// relative target is resolved against.
func isGoFileTarget(dir, target string) bool {
	if filepath.Ext(target) != ".go" {
		return false
	}
	if dir != "" && !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	info, err := os.Stat(target)
	return err == nil && !info.IsDir()
}

func lastFileTargetIndex(subcommand string, args []string) int {
	last := -1
	dir := buildDir(subcommand, args)
	for _, arg := range classifyArgs(subcommand, args) {
		if arg.Kind == ArgTarget && isGoFileTarget(dir, arg.Raw) {
			last = arg.Index
		}
	}
	return last
}

// getBuildPackages loads all packages from the otelc go build/install/test or otelc setup command arguments.
// If no package patterns are found in args, defaults to loading the current directory package.
// subcommand is the go subcommand args from "build", "install", or "test".
// The args parameter should be the go build/install/test command arguments (e.g., ["-a", "./cmd"]).
// It returns two lists:
//   - the build packages: the real packages the go command builds. A test load
//     also returns test packages ("p [p.test]" variants, external "p_test"
//     packages, and the synthesized "p.test" binaries). They are excluded,
//     because otelc.runtime.go for one of them would declare "package p_test"
//     next to "p.go" and fail the build. Outside a test load, packages with
//     only _test.go files are excluded too, because the go command does not
//     build them.
//   - all packages: the build packages plus those test packages. Only this list
//     sees them, because they carry imports that only _test.go files use.
//
// Returns an error if package loading fails or if invalid patterns are provided.
// For example:
//   - args ["-a", "./cmd"] returns packages for "./cmd"
//   - args ["-a", "cmd"] returns packages for the "cmd" package in the module
//   - args ["-a", ".", "./cmd"] returns packages for both "." and "./cmd"
//   - args [] returns packages for "."
//
//nolint:revive // needed to balance confusing-results and nonamedreturns linters
func getBuildPackages(
	ctx context.Context,
	subcommand string,
	args []string,
) ([]*packages.Package, []*packages.Package, error) {
	// NeedForTest marks the test packages, so loadBuildPackages can split them
	// from the real build packages.
	mode := packages.NeedName | packages.NeedFiles | packages.NeedModule |
		packages.NeedImports | packages.NeedDeps | packages.NeedForTest
	buildPkgs, allPkgs, err := loadBuildPackages(ctx, mode, subcommand, args)
	if err != nil {
		return nil, nil, err
	}
	if len(allPkgs) == 0 {
		if _, planErr := findDeps(ctx, subcommand, args, false); planErr != nil {
			return nil, nil, planErr
		}
		return nil, nil, ex.New("no valid packages found in build targets")
	}
	return buildPkgs, allPkgs, nil
}

// loadBuildPackages loads the build packages of getBuildPackages with the
// given load mode.
//
//nolint:revive // needed to balance confusing-results and nonamedreturns linters
func loadBuildPackages(
	ctx context.Context,
	mode packages.LoadMode,
	subcommand string,
	args []string,
) ([]*packages.Package, []*packages.Package, error) {
	logger := util.LoggerFromContext(ctx)
	tests := subcommand == subcmdTest

	pkgTargets, fileTargets, err := splitBuildTargets(subcommand, args)
	if err != nil {
		return nil, nil, err
	}
	buildFlags := extractBuildFlags(subcommand, args)

	var pkgs []*packages.Package
	loadErr := session.WithLoadSlot(ctx, func(ctx context.Context) error {
		var targetErr error
		switch {
		case len(fileTargets) > 0:
			pkgs, targetErr = pkgload.LoadPackages(ctx, mode, buildFlags, tests, fileTargets...)
			if targetErr == nil && countNonTestPackages(pkgs) > 1 {
				targetErr = ex.New("multiple packages found for file targets")
			}
		case len(pkgTargets) > 0:
			pkgs, targetErr = pkgload.LoadPackages(ctx, mode, buildFlags, tests, pkgTargets...)
		default:
			pkgs, targetErr = pkgload.LoadPackages(ctx, mode, buildFlags, tests, ".")
		}
		return targetErr
	})
	if loadErr != nil {
		return nil, nil, loadErr
	}

	testBinaries := testBinaryIDs(pkgs)

	buildPkgs := make([]*packages.Package, 0, len(pkgs))
	allPkgs := make([]*packages.Package, 0, len(pkgs))
	for _, pkg := range pkgs {
		// file-based builds use synthetic "command-line-arguments" packages
		if len(pkg.Errors) > 0 || (pkg.Module == nil && pkg.PkgPath != pkgload.CommandLineArgumentsPackage) {
			logger.DebugContext(ctx, "skipping package", "name", pkg.Name, "errors", pkg.Errors, "args", args)
			continue
		}

		allPkgs = append(allPkgs, pkg)
		if pkg.ForTest != "" || testBinaries[pkg.ID] {
			continue
		}
		// A package with only _test.go files has no GoFiles. Only go test builds
		// it. Outside a test load, the go command skips it or reports the error.
		if !tests && len(pkg.GoFiles) == 0 {
			logger.DebugContext(ctx, "skipping package with only _test.go files", "package", pkg.PkgPath)
			continue
		}
		buildPkgs = append(buildPkgs, pkg)
	}

	return buildPkgs, allPkgs, nil
}

// testBinaryIDs returns the IDs of the synthesized test binaries in a load.
// A test load sets ForTest on every test package it adds. The synthesized
// test binaries ("p.test") have no marker of their own, but each one is the
// ForTest value of a test package plus a ".test" suffix.
func testBinaryIDs(pkgs []*packages.Package) map[string]bool {
	testBinaries := make(map[string]bool, len(pkgs))
	for _, pkg := range pkgs {
		if pkg.ForTest != "" {
			testBinaries[pkg.ForTest+".test"] = true
		}
	}
	return testBinaries
}

// countNonTestPackages counts the packages of a load that are not test
// variants. A test load of file targets returns the package itself, its test
// variant ("p [p.test]") and the synthesized test binary ("p.test"), which are
// all one package as far as the file targets are concerned.
func countNonTestPackages(pkgs []*packages.Package) int {
	testBinaries := testBinaryIDs(pkgs)
	n := 0
	for _, pkg := range pkgs {
		if pkg.ForTest == "" && !testBinaries[pkg.ID] {
			n++
		}
	}
	return n
}

//nolint:revive // if we add named returns then nonamedreturns will complain
func splitBuildTargets(subcommand string, args []string) ([]string, []string, error) {
	classified := classifyArgs(subcommand, args)
	var pkgs, files []string
	changeDir := buildDir(subcommand, args)

	for i, a := range classified {
		if (a.Kind == ArgBuildFlag || a.Kind == ArgTestFlag) && !a.HasValue && takesValue(a.FlagName) {
			if i == len(classified)-1 ||
				(i+1 < len(classified) && classified[i+1].Kind != ArgBuildFlagValue && classified[i+1].Kind != ArgTestFlagValue) {
				return nil, nil, ex.Newf("flag %q requires a value", a.Raw)
			}
		}

		if a.Kind == ArgTarget {
			if isGoFileTarget(changeDir, a.Raw) {
				files = append(files, a.Raw)
			} else {
				pkgs = append(pkgs, a.Raw)
			}
		}
	}

	if len(files) > 0 && len(pkgs) > 0 {
		return nil, nil, ex.New("cannot mix .go files and packages")
	}

	if len(files) > 0 {
		// All named .go files must live in one directory; compare each against
		// the first.
		dir, err := filepath.Abs(filepath.Dir(files[0]))
		if err != nil {
			return nil, nil, ex.Wrapf(err, "failed to get absolute path for directory containing files")
		}

		for _, f := range files[1:] {
			fdir, err2 := filepath.Abs(filepath.Dir(f))
			if err2 != nil {
				return nil, nil, ex.Wrapf(err2, "failed to get absolute path for directory containing file %s", f)
			}

			if fdir != dir {
				return nil, nil, ex.New("named files must all be in one directory")
			}
		}
	}

	return pkgs, files, nil
}

func rootModulePaths(ctx context.Context, pkgs []*packages.Package) ([]string, error) {
	roots := make(map[string]bool)
	for _, pkg := range pkgs {
		if pkg.Module != nil && pkg.Module.Path != "" {
			roots[pkg.Module.Path] = true
			continue
		}
		pkgDir := pkgload.PackageDir(pkg)
		if pkgDir == "" {
			continue
		}
		mod, err := pkgload.ResolveModule(ctx, pkgDir)
		if err != nil {
			return nil, err
		}
		if mod.Path != "" {
			roots[mod.Path] = true
		}
	}
	return slices.Sorted(maps.Keys(roots)), nil
}

// generateRuntimePerPackage generates the injected hook code (otelc.runtime.go)
// for every buildable package.
func (sp *setupPhase) generateRuntimePerPackage(
	ctx context.Context,
	pkgs []*packages.Package,
	matched []*rule.InstRuleSet,
) error {
	// What each hook package imports. A package a hook imports must not
	// import that hook back, or the build has an import cycle.
	imports, err := sp.hookImports(ctx, matched)
	if err != nil {
		return err
	}
	scope := sp.newRuntimeScope(ctx, pkgs, matched, imports)

	for _, pkg := range pkgs {
		pkgDir := pkgload.PackageDir(pkg)
		if pkgDir == "" {
			sp.Warn("skipping package without Go files", "package", pkg.PkgPath)
			continue
		}

		importPath := sp.runtimeImportPath(ctx, pkg, pkgDir)
		importedByHooks := make(map[string]bool)
		for hookPath, deps := range imports {
			if deps[importPath] {
				importedByHooks[hookPath] = true
			}
		}

		pkgMatched := runtimeRuleSets{pkg: matched}
		if scope != nil {
			pkgMatched = scope.ruleSets(pkg, importPath)
		}

		// Introduce additional hook code by generating otelc.runtime.go
		if err = sp.addDeps(ctx, pkgMatched.pkg, runtimePackage{
			dir:             pkgDir,
			importPath:      importPath,
			debugPath:       pkg.PkgPath,
			name:            pkg.Name,
			importedByHooks: importedByHooks,
			testRuleSets:    pkgMatched.test,
			testMode:        sp.testMode,
			fileTarget:      pkg.PkgPath == pkgload.CommandLineArgumentsPackage,
		}); err != nil {
			return ex.Wrapf(err, "adding deps for package at %s", pkgDir)
		}
	}

	return nil
}

// runtimeImportPath returns the import path of the package that receives a
// generated runtime file. A file target loads one synthetic
// "command-line-arguments" package, so the real path comes from the module that
// owns the directory. If the lookup fails, runtimeImportPath returns the
// synthetic path, and a build outside a module continues to work.
func (sp *setupPhase) runtimeImportPath(ctx context.Context, pkg *packages.Package, pkgDir string) string {
	if pkg.PkgPath != pkgload.CommandLineArgumentsPackage {
		return pkg.PkgPath
	}

	importPath, err := resolveImportPath(ctx, sp.buildFlags, pkgDir)
	if err != nil {
		// Expected outside a module, so this is not a warning on its own.
		sp.Debug("cannot derive the import path of a file target", "dir", pkgDir, "error", err)
		return pkg.PkgPath
	}

	return importPath
}

// resolveImportPath returns the canonical import path of the package in pkgDir.
// resolveImportPath loads pkgDir as a package pattern, so the result is the real
// import path and not the synthetic path that a file target carries.
//
// The build flags are the ones of the build, unchanged. Build tags can exclude
// every file in pkgDir, and relative -modfile or -overlay values resolve against
// the -C directory of the build, so pkgDir cannot replace that directory.
func resolveImportPath(ctx context.Context, buildFlags []string, pkgDir string) (string, error) {
	pkgs, err := pkgload.LoadPackages(ctx, packages.NeedName, buildFlags, false, pkgDir)
	if err != nil {
		return "", err
	}
	if len(pkgs) == 0 || len(pkgs[0].Errors) > 0 || pkgs[0].PkgPath == "" {
		return "", ex.Newf("cannot resolve the import path of the package in %s", pkgDir)
	}

	return pkgs[0].PkgPath, nil
}

func isOtelcToolexec(value string) bool {
	const minWords = 2
	words := util.SplitGoflags(value)
	return len(words) >= minWords && util.UnquoteGoflagsToken(words[len(words)-1]) == "toolexec"
}

func checkUserToolexec(ctx context.Context, cmd *cli.Command) error {
	command, subcommand, args := "otelc "+cmd.Name, subcmdBuild, cmd.Args().Slice()
	if cmd.Name == "go" {
		subcommand, args = cmd.Args().First(), cmd.Args().Tail()
		command += " " + subcommand
	}

	found, value := false, ""
	for _, a := range classifyArgs(subcommand, args) {
		if a.FlagName == flagToolexec && (a.Kind == ArgBuildFlag || a.Kind == ArgBuildFlagValue) {
			found, value = true, a.Value
		}
	}
	if found {
		return util.UsageErrorf(
			"%s cannot use %s=%s from the command line, because otelc must be the only %s of the build. "+
				"Remove it from the command line",
			command, flagToolexec, value, flagToolexec,
		)
	}

	value, missingValue := GoflagsToolexecFromContext(ctx)
	if missingValue {
		return util.UsageErrorf(
			"%s cannot use %s without a value from GOFLAGS (the environment variable or go env -w). "+
				"Remove it from GOFLAGS",
			command, flagToolexec,
		)
	}
	if value != "" && !isOtelcToolexec(value) {
		return util.UsageErrorf(
			"%s cannot use %s=%s from GOFLAGS (the environment variable or go env -w), "+
				"because otelc must be the only %s of the build. Remove it from GOFLAGS",
			command, flagToolexec, value, flagToolexec,
		)
	}
	return nil
}

// Setup prepares the environment for further instrumentation. It runs
// under the build lock; when invoked from GoBuild the surrounding lock is
// reused via the context marker instead of re-acquired.
func Setup(ctx context.Context, cmd *cli.Command) error {
	if err := checkUserToolexec(ctx, cmd); err != nil {
		return err
	}
	dir := commandBuildDir(cmd)
	return withBuildLock(ctx, dir, func(ctx context.Context) error {
		if err := checkGoToolchainVersion(ctx, dir, runtime.Version(), selectedGoVersion); err != nil {
			return err
		}
		return setupLocked(ctx, cmd)
	})
}

func (sp *setupPhase) matchAllDeps(
	ctx context.Context,
	deps []*Dependency,
	moduleDirs []string,
	buildFlags []string,
) ([]*rule.InstRuleSet, error) {
	sp.candidateRules = newCandidateRules()

	// Prepare rules once for both the initial and injected dependencies.
	idx, err := sp.loadRuleIndex(ctx, moduleDirs)
	if err != nil {
		return nil, ex.Wrapf(err, "loading hook rules")
	}

	matched, err := sp.matchDeps(ctx, deps, idx)
	if err != nil {
		return nil, ex.Wrapf(err, "matching dependencies to hook rules")
	}

	// Resolve rule import paths before matching injected dependencies so add_file
	// sources can be located and parsed for dependencies that must enter the build graph.
	if err = resolveRulePaths(ctx, matched, moduleDirs, buildFlags...); err != nil {
		return nil, ex.Wrapf(err, "resolving rule paths")
	}

	// The hook packages the pass above selected get blank-imported into the
	// application below, which compiles their dependencies too. The build plan
	// never saw those, so match them now.
	injected, err := sp.matchInjectedDeps(ctx, matched, deps, idx, buildFlags)
	if err != nil {
		return nil, err
	}
	// matchDeps already gives every batch a stable order, and the batches
	// are concatenated in a fixed sequence, so the combined slice is
	// deterministic without re-sorting it here. Re-sorting would re-encode
	// every set that shares a ModulePath a second time.
	matched = append(matched, injected...)

	matched = append(matched, matchRuntimeGLS(deps)...)

	if err = sp.checkRequiredRules(matched); err != nil {
		return nil, err
	}

	// Compact Info summary for the per-(file, rule) Debug matching records:
	// one line to gauge the setup shape without the full per-item log.
	sp.Info("Matched rules to dependencies",
		"dependencies", len(deps), "availableRules", len(sp.loadedRules), "ruleSets", len(matched))
	return matched, nil
}

func (sp *setupPhase) recordRuleModuleRoot(instRule rule.InstRule, moduleRoot string) {
	if sp.ruleModuleRoots == nil {
		sp.ruleModuleRoots = make(map[rule.InstRule]string)
	}
	sp.ruleModuleRoots[instRule] = moduleRoot
}

func (sp *setupPhase) setInstrumentationConfigPath(path string) error {
	if path == "" {
		return nil
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return ex.Wrapf(err, "resolve application configuration path %q", path)
	}
	sp.instrumentationConfigPath = absolute
	return nil
}

func (sp *setupPhase) loadConfiguredApplication(path string) error {
	if err := sp.setInstrumentationConfigPath(path); err != nil {
		return err
	}
	return sp.loadApplicationConfiguration()
}

func (sp *setupPhase) validateAndStoreSelectedConfigurationMetadata(matched []*rule.InstRuleSet) error {
	metadata, err := sp.validateSelectedConfigurationMetadata(matched, configuration.CatalogDefinitions)
	if err != nil {
		return ex.Wrapf(err, "validating selected instrumentation configuration metadata")
	}
	sp.configurationMetadata = metadata
	return nil
}

// buildDeps returns the dependencies of the build. Auto-pin, which also
// generates or updates the otel.instrumentation.go file, returns them when it
// runs. Otherwise they come from the build plan.
func (sp *setupPhase) buildDeps(
	ctx context.Context,
	moduleDirs []string,
	subcommand string,
	args []string,
	pkgs []*packages.Package,
) ([]*Dependency, bool, error) {
	// When instrumentation imports are already pinned and vendored, skip autoPin
	// so otelc does not edit go.mod, run go mod tidy (which fails offline), or
	// break vendor/modules.txt consistency. Rules are still loaded read-only.
	depsUpdated := false
	if !sp.vendor.vendored && sp.ruleConfig == "" && os.Getenv(util.EnvOtelcRules) == "" {
		pinResult, err := autoPin(ctx, moduleDirs, subcommand, args, pkgs)
		if err != nil {
			return nil, false, err
		}
		if pinResult.DepsUpdated {
			sp.reloadPkgs = buildPackagesReloader(subcommand, args)
		}
		if pinResult.AllDeps != nil {
			return pinResult.AllDeps, pinResult.DepsUpdated, nil
		}
		depsUpdated = pinResult.DepsUpdated
	}
	deps, err := findDeps(ctx, subcommand, args, len(sp.buildPackages) > 0)
	return deps, depsUpdated, err
}

func setupLocked(ctx context.Context, cmd *cli.Command) error {
	subcommand, args, err := setupCommandArgs(ctx, cmd)
	if err != nil {
		return err
	}

	logger := util.LoggerFromContext(ctx)

	// Force -mod=mod when vendor/ exists without pinned and vendored
	// instrumentation imports, so otelc edits to go.mod do not trip Go's vendor
	// consistency check and vendor/ stays untouched. When tool-file imports are
	// all vendored, preserve -mod=vendor for offline builds. Must run before
	// isSetup() and getBuildPackages().
	vs := getVendorState(ctx, buildDir(subcommand, args))
	ctx = contextWithVendorState(ctx, vs)
	if vs.needsModMod() {
		var modErr error
		args, modErr = forceModuleMode(ctx, subcommand, args)
		if modErr != nil {
			return modErr
		}
	} else if vs.vendored {
		logger.InfoContext(ctx, "vendored project with pinned instrumentations detected; preserving -mod=vendor")
	}

	ctx, err = contextWithModfile(ctx, subcommand, args)
	if err != nil {
		return err
	}

	if isSetup() {
		logger.InfoContext(ctx, "Setup has already been completed, skipping setup.")
		return nil
	}

	sp := &setupPhase{
		logger:             logger,
		ruleConfig:         cmd.String("rules"),
		extraRuleConfig:    cmd.String("extra-rules"),
		extraRuleConfigSet: cmd.IsSet("extra-rules"),
		buildFlags:         extractBuildFlags(subcommand, args),
		pgo:                pgoValue(subcommand, args),
		testMode:           subcommand == subcmdTest,
		vendor:             vs,
	}
	if err = sp.loadConfiguredApplication(cmd.String(FlagInstrumentationConfig)); err != nil {
		return err
	}

	// Introduce additional hook code by generating otelc.runtime.go
	// Use GetPackage to determine the build target directory
	buildPkgs, allPkgs, err := getBuildPackages(ctx, subcommand, args)
	if err != nil {
		return err
	}
	sp.buildPackages = buildPkgs
	sp.resolvedNames = pkgload.CollectPackageNames(allPkgs)
	sp.pkgImports = collectPackageImports(allPkgs)
	sp.testPackages = testPackages(buildPkgs, allPkgs)
	sp.imports = &importGraph{}
	sp.imports.add(allPkgs)

	// Find the module directories for the build packages
	moduleDirs, findModErr := pkgload.FindModuleDirs(ctx, buildPkgs)
	if findModErr != nil {
		return findModErr
	}

	// Ensure a state manager is available in the context
	ctx = ensureStateManager(ctx)

	deps, _, err := sp.buildDeps(ctx, moduleDirs, subcommand, args, allPkgs)
	if err != nil {
		return err
	}

	// Match the hook code with these dependencies, including dependencies
	// introduced by the generated runtime imports.
	matched, err := sp.matchAllDeps(ctx, deps, moduleDirs, sp.buildFlags)
	if err != nil {
		return err
	}

	if err = sp.checkRuleImportCycles(ctx, matched, allPkgs); err != nil {
		return err
	}

	if err = sp.validateAddFileLinknames(ctx, matched, allPkgs); err != nil {
		return err
	}

	if err = sp.validateAndStoreSelectedConfigurationMetadata(matched); err != nil {
		return err
	}
	if err = sp.validateAndStoreApplicationConfiguration(); err != nil {
		return err
	}

	sp.warnIfNoInstrumentationMatched(matched)

	return sp.storeBuildArtifacts(ctx, buildPkgs, matched, deps, moduleDirs)
}

func buildPackagesReloader(subcommand string, args []string) func(context.Context) ([]*packages.Package, error) {
	return func(ctx context.Context) ([]*packages.Package, error) {
		_, allPkgs, err := getBuildPackages(ctx, subcommand, args)
		return allPkgs, err
	}
}

func (sp *setupPhase) storeBuildArtifacts(
	ctx context.Context,
	buildPkgs []*packages.Package,
	matched []*rule.InstRuleSet,
	deps []*Dependency,
	moduleDirs []string,
) error {
	digestRes, err := sp.computeRulesDigest(ctx, matched, moduleDirs, toolruntime.RuntimeGLSSource)
	if err != nil {
		return ex.Wrapf(err, "computing rules digest")
	}

	// Generate otelc.runtime.go for all packages
	if err = sp.generateRuntimePerPackage(ctx, buildPkgs, matched); err != nil {
		return err
	}

	// Write the matched ruleset to matched.json for further instrument phase,
	// with one rule set for each package compile.
	if err = sp.store(mergeRuleSets(matched, deps)); err != nil {
		return err
	}
	if err = sp.writeRulesDigest(digestRes); err != nil {
		return err
	}
	sp.recordResolutionScope(ctx, moduleDirs)
	return nil
}

func setupCommandArgs(ctx context.Context, cmd *cli.Command) (string, []string, error) {
	args := cmd.Args().Slice()
	if cmd.Name == "go" {
		goSubcommandName, goArgs := goSubcommand(args)
		return goSubcommandName, WithGoflagsModfile(ctx, goArgs), nil
	}
	if err := truncateDebugLog(ctx); err != nil {
		util.LoggerFromContext(ctx).WarnContext(ctx, "failed to truncate debug log", "error", err)
	}
	if err := cleanupOwnedSession(); err != nil {
		return "", nil, ex.Wrapf(err, "cleaning the session directory")
	}
	if err := cleanupDebugArtifacts(); err != nil {
		// Clean up debug artifacts from previous runs for standalone `otelc setup`,
		// as it prepares the environment for a subsequent toolexec build.
		return "", nil, ex.Wrapf(err, "cleaning debug artifacts")
	}
	return subcmdBuild, WithGoflagsModfile(ctx, args), nil
}

// recordResolutionScope writes the export memo's resolution scope. The memo
// only saves work, so a scope that cannot be computed or written disables it
// for this build instead of failing the build: no scope file means no memo.
func (sp *setupPhase) recordResolutionScope(ctx context.Context, moduleDirs []string) {
	buildDir, err := buildCommandDir(sp.buildFlags)
	if err == nil {
		err = writeResolutionScope(ctx, buildDir, moduleDirs)
	}
	if err == nil {
		return
	}
	sp.Warn("cannot record the resolution scope; the export memo is off for this build", "error", err)
	rmErr := os.Remove(util.GetResolutionScopeFile())
	if rmErr == nil || os.IsNotExist(rmErr) {
		return
	}
	// A scope from an earlier setup is still readable, but it carries that
	// setup's generation token: session.Open rejects a scope whose token does
	// not match the current setup_generation, so the stale scope is not
	// trusted. The processes this build starts inherit a disabled session as
	// well.
	sp.Warn("cannot remove a stale resolution scope", "error", rmErr)
	if setErr := os.Setenv(util.EnvOtelcSessionDir, util.SessionOff); setErr != nil {
		sp.Warn("cannot turn the session off", "error", setErr)
	}
}

func ensureStateManager(ctx context.Context) context.Context {
	if stateManager, found := stateManagerFromContext(ctx); !found {
		return contextWithStateManager(ctx, stateManager)
	}
	return ctx
}

// checkRequiredRules fails setup when a required rule matched nothing although
// its target package is in the build at a version inside the rule's range.
func (sp *setupPhase) checkRequiredRules(matched []*rule.InstRuleSet) error {
	seen := matchedRules(matched)

	// A set, so an entry with several rules that missed is reported once.
	missing := make(map[string]struct{})
	for _, loadedRule := range sp.loadedRules {
		if !loadedRule.IsRequired() || seen[loadedRule] || !sp.candidateRules.contains(loadedRule) {
			continue
		}
		desc := fmt.Sprintf("%s (target %s)", loadedRule.GetName(), loadedRule.GetTarget())
		missing[desc] = struct{}{}
	}
	if len(missing) == 0 {
		return nil
	}
	return ex.Newf("required rules matched nothing in their target package: %s",
		strings.Join(slices.Sorted(maps.Keys(missing)), ", "))
}

func matchedRules(matched []*rule.InstRuleSet) map[rule.InstRule]bool {
	seen := make(map[rule.InstRule]bool)
	for _, ruleSet := range matched {
		for r := range ruleSet.AllRules() {
			seen[r] = true
		}
	}
	return seen
}

// warnIfNoInstrumentationMatched reports the combined result. An individual
// matching pass may legitimately find no instrumentation rules.
func (sp *setupPhase) warnIfNoInstrumentationMatched(matched []*rule.InstRuleSet) {
	hasNonInternal := false
	for _, m := range matched {
		if !m.IsInternal() {
			hasNonInternal = true
			break
		}
	}
	if !hasNonInternal {
		_, _ = fmt.Fprintf(os.Stderr, "Warning: no instrumentation will be applied\n")
		sp.Warn("no instrumentation rules matched any dependencies")
	}
}

// extractBuildFlags extracts flags that affect the build context from the arguments.
// These flags need to be forwarded to `go list` when resolving import archives.
// Returns a slice of flag arguments preserving their original form.
// Only patterned -gcflags values are forwarded: unpatterned values apply to the
// outer command's targets, not the imports resolved by the nested go command.
//
// For boolean flags, the last occurrence wins. This correctly handles cases like:
//   - GOFLAGS=-race with -race=false on CLI (result: -race=false)
//   - -race -race=false (result: -race=false)
//   - -race=false -race (result: -race)
func extractBuildFlags(subcommand string, args []string) []string {
	if subcommand == "" {
		subcommand = subcmdBuild
	}
	classified := classifyArgs(subcommand, args)
	var valueFlags []string
	type boolFlagValue struct {
		set   bool
		value bool
	}
	boolFlagState := make(map[string]boolFlagValue) // Track final state of boolean flags

	for i, a := range classified {
		if a.Kind != ArgBuildFlag {
			continue
		}

		if isBuildContextFlagWithValue(a.FlagName) {
			tokens := forwardedValueFlag(classified, i)
			valueFlags = append(valueFlags, tokens...)
			// cmd/go sets -cover when it parses either flag. Preserve that
			// ordering before moving boolean flags after value flags.
			if len(tokens) > 0 && (a.FlagName == flagCovermode || a.FlagName == flagCoverpkg) {
				boolFlagState[flagCover] = boolFlagValue{set: true, value: true}
			}
			continue
		}

		if isBuildContextBoolFlag(a.FlagName) {
			if a.HasValue {
				if enabled, err := strconv.ParseBool(a.Value); err == nil {
					boolFlagState[a.FlagName] = boolFlagValue{set: true, value: enabled} // Last value wins
				}
			} else {
				boolFlagState[a.FlagName] = boolFlagValue{set: true, value: true}
			}
			continue
		}
	}

	// Collect boolean flags that are enabled (in deterministic order)
	var enabledBoolFlags []string
	for flag, state := range boolFlagState {
		if state.set {
			if state.value {
				enabledBoolFlags = append(enabledBoolFlags, flag)
			} else {
				enabledBoolFlags = append(enabledBoolFlags, flag+"=false")
			}
		}
	}
	slices.Sort(enabledBoolFlags)

	return append(valueFlags, enabledBoolFlags...)
}

// forwardedValueFlag returns the tokens of the value flag at classified[i] as
// the user wrote them, in its joined or separated form, or nil when it has no
// value or must not be forwarded. cmd/go applies a -gcflags value without a
// package pattern only to the packages named on its own command line: the
// targets of this build, but the added import in a nested `go list`.
func forwardedValueFlag(classified []ClassifiedArg, i int) []string {
	a := classified[i]
	tokens := []string{a.Raw}
	value := a.Value
	if !a.HasValue {
		if i+1 >= len(classified) || classified[i+1].Kind != ArgBuildFlagValue {
			return nil
		}
		value = classified[i+1].Raw
		tokens = append(tokens, value)
	}
	if a.FlagName == flagGcflags && !util.HasPackagePattern(value) {
		return nil
	}
	return tokens
}

// coverPkgWork selects the packages of the main modules for coverage, as
// cmd/go does when -cover is given without -coverpkg.
const coverPkgWork = "-coverpkg=work"

// nestedCoverFlags returns the flags that make a nested `go list -export`
// select the same packages for coverage as the build. Without -coverpkg,
// cmd/go covers the main module packages and the packages named on its command
// line. The nested command names the added import, so it would cover that
// import, which the build did not, and the link fails with a fingerprint
// mismatch. goflags are the GOFLAGS tokens and forwarded the flags that
// extractBuildFlags returned; a forwarded flag overrides GOFLAGS.
func nestedCoverFlags(goflags, forwarded []string) []string {
	cover, coverPkg := false, false
	applyFlag := func(name, value string, hasValue bool) {
		switch name {
		case flagCover:
			cover = !hasValue
			if hasValue {
				cover, _ = strconv.ParseBool(value)
			}
		case flagCovermode:
			// GOFLAGS or CLI can enable coverage without an explicit -cover.
			cover = true
		case flagCoverpkg:
			coverPkg = true
		}
	}
	for _, tok := range goflags {
		name, value, hasValue := strings.Cut(util.UnquoteGoflagsToken(tok), "=")
		applyFlag(flagName(name), value, hasValue)
	}
	for _, arg := range classifyArgs(subcmdBuild, forwarded) {
		if arg.Kind != ArgBuildFlag {
			continue
		}
		applyFlag(arg.FlagName, arg.Value, arg.HasValue)
	}
	if !cover || coverPkg {
		return nil
	}
	return []string{coverPkgWork}
}

// absChangeDir returns args with a relative -C directory made absolute. The
// toolexec processes run in other directories, so they would resolve a
// relative -C against the wrong one when they load packages. It relies on
// classifyArgs so that a value of another flag, such as -tags -C, is left alone.
func absChangeDir(subcommand string, args []string) ([]string, error) {
	result := slices.Clone(args)
	for _, a := range classifyArgs(subcommand, args) {
		if a.FlagName != "-C" || a.Value == "" {
			continue
		}
		prefix := ""
		switch {
		case a.Kind == ArgBuildFlagValue:
		case a.Kind == ArgBuildFlag && a.HasValue:
			name, _, _ := strings.Cut(a.Raw, "=")
			prefix = name + "="
		default:
			continue
		}
		dir, err := filepath.Abs(a.Value)
		if err != nil {
			return nil, ex.Wrapf(err, "resolving -C directory %s", a.Value)
		}
		result[a.Index] = prefix + dir
	}
	return result, nil
}

// toolexecInsertArg builds the -toolexec=... argument for execPath. Split out
// from buildWithToolexec so the error path (reachable only when execPath
// contains both quote characters) is testable without depending on
// os.Executable.
func toolexecInsertArg(execPath string) (string, error) {
	insert, err := util.BuildToolexecFlag(execPath)
	if err != nil {
		// BuildToolexecFlag's own error already names execPath, so there
		// is nothing to add here, matching nestedToolexecGoflagsToken
		// and the #1231 convention.
		return "", err
	}
	return insert, nil
}

// leadingDirFlag returns the value of a leading -C flag, which the go command
// requires to be the first flag on its command line, and the number of
// arguments the flag takes. It returns "" and 0 when args do not start with -C.
func leadingDirFlag(args []string) (string, int) {
	// A separate -C takes two arguments: the flag and its value.
	const separateFlagArgs = 2
	if len(args) == 0 {
		return "", 0
	}
	switch {
	case (args[0] == "-C" || args[0] == "--C") && len(args) > 1:
		return args[1], separateFlagArgs
	case strings.HasPrefix(args[0], "-C="):
		return strings.TrimPrefix(args[0], "-C="), 1
	case strings.HasPrefix(args[0], "--C="):
		return strings.TrimPrefix(args[0], "--C="), 1
	}
	return "", 0
}

// commandBuildDir returns the -C directory of the go command that cmd runs
// (otelc go) or prepares (otelc setup), or "" when it has none.
func commandBuildDir(cmd *cli.Command) string {
	args := cmd.Args().Slice()
	if cmd.Name == "go" {
		args = cmd.Args().Tail()
	}
	dir, _ := leadingDirFlag(args)
	return dir
}

// addBuildFlags inserts flags after a leading -C, which the go command requires
// to be the first flag on its command line.
func addBuildFlags(args []string, flags ...string) []string {
	_, insertAt := leadingDirFlag(args)

	result := make([]string, 0, len(args)+len(flags))
	result = append(result, args[:insertAt]...)
	result = append(result, flags...)
	return append(result, args[insertAt:]...)
}

// toolexecBuildArgs assembles the argv for the instrumented build: the
// original go subcommand, optional goFlags, the -toolexec flag pointing at execPath, and
// the caller's remaining arguments. Kept free of side effects so it can be
// tested directly; buildWithToolexec cannot be, since it would spawn a go
// build whose -toolexec target is the test binary itself.
func toolexecBuildArgs(args []string, execPath string, vendored bool, goFlags ...string) ([]string, error) {
	insert, err := toolexecInsertArg(execPath)
	if err != nil {
		return nil, err
	}
	const additionalCount = 2
	newArgs := make([]string, 0, len(args)+additionalCount+len(goFlags)) // Avoid in-place modification
	// Add "go build"
	newArgs = append(newArgs, "go")
	newArgs = append(newArgs, args[:1]...)
	// Add the rest
	subcommand := args[0]
	restArgs := args[1:]
	if vendored {
		restArgs = rewriteModVendor(subcommand, restArgs)
	}
	if _, fileTargets, err2 := splitBuildTargets(subcommand, restArgs); err2 == nil && len(fileTargets) > 0 {
		// add otelc.runtime.go manually to command line for file targets
		dir := filepath.Dir(fileTargets[0])
		otelcRuntimePath := filepath.Join(dir, otelcRuntimeFile)
		// File targets are relative to the -C directory when there is one.
		onDisk := otelcRuntimePath
		if base := buildDir(subcommand, restArgs); base != "" && !filepath.IsAbs(onDisk) {
			onDisk = filepath.Join(base, onDisk)
		}
		if util.PathExists(onDisk) {
			// Keep the runtime file next to the file targets. In go test,
			// a file path after a flag is passed to the test binary instead.
			insertAt := lastFileTargetIndex(subcommand, restArgs) + 1
			restArgs = slices.Insert(restArgs, insertAt, otelcRuntimePath)
		}
	}
	// Add goFlags and -toolexec after a leading -C/--C. The go command rejects -C
	// when any other flag comes before it.
	restArgs = addBuildFlags(restArgs, slices.Concat(goFlags, []string{insert})...)
	return append(newArgs, restArgs...), nil
}

// runBuildCmd runs the assembled go build. It is a variable so tests can
// replace it: the -toolexec target is os.Executable(), which under `go test`
// is the test binary, so really running the command would make the test
// binary its own toolexec target and re-invoke itself without bound.
//
//nolint:gochecknoglobals // test seam
var runBuildCmd = util.RunCmdWithEnv

// executablePath resolves the path to the current executable. It is a variable
// so tests can simulate paths that trigger quoting errors.
//
//nolint:gochecknoglobals // test seam
var executablePath = os.Executable

type jsonOutputKey struct{}

// ContextWithJSONOutput records that GOFLAGS turned on -json before otelc
// removed it from GOFLAGS (see util.StripJSONFromGoflags). The instrumented
// build then passes -json on its own command line, so it still reports its
// output as JSON.
func ContextWithJSONOutput(ctx context.Context) context.Context {
	return context.WithValue(ctx, jsonOutputKey{}, true)
}

// JSONOutputFromContext reports whether ctx carries ContextWithJSONOutput.
func JSONOutputFromContext(ctx context.Context) bool {
	jsonOutput, _ := ctx.Value(jsonOutputKey{}).(bool)
	return jsonOutput
}

// buildWithToolexec builds the project with the toolexec mode. vendored is
// passed in by GoBuild: Setup already forced GOFLAGS=-mod=mod, but a CLI
// -mod=vendor beats GOFLAGS, so it still has to be neutralized in the build
// args and forwarded flags below.
func buildWithToolexec(ctx context.Context, cmd *cli.Command, vendored bool, extraFlags ...string) error {
	args := cmd.Args().Slice()
	args = append(args[:1:1], WithGoflagsModfile(ctx, args[1:])...)
	logger := util.LoggerFromContext(ctx)

	// Add -toolexec=otelc to the original build command and run it
	execPath, err := executablePath()
	if err != nil {
		return ex.Wrapf(err, "failed to get executable path")
	}
	var goFlags []string
	if cmd.Bool("debug") {
		// Keep Go's temporary work directory only for debugging.
		goFlags = append(goFlags, "-work")
	}
	if JSONOutputFromContext(ctx) {
		// Ahead of the user's flags, so a -json=false there still wins, as it
		// does over GOFLAGS.
		goFlags = append(goFlags, flagJSON)
	}
	goFlags = append(goFlags, extraFlags...)
	newArgs, err := toolexecBuildArgs(args, execPath, vendored, goFlags...)
	if err != nil {
		return err
	}
	logger.InfoContext(ctx, "Running go build with toolexec", "args", newArgs)

	// Tell the sub-process the working directory
	env := os.Environ()
	pwd := util.GetOtelcWorkDir()
	util.Assert(pwd != "", "invalid working directory")
	env = append(env, fmt.Sprintf("%s=%s", util.EnvOtelcWorkDir, pwd))
	// Tell otelc invocations started under the go command (for example from
	// a test) which build locks and work dir this invocation holds.
	env = append(env, nestedBuildEnv(ctx)...)
	env = sessionEnv(env)

	// Extract and forward build flags that affect the build context
	// This ensures `go list` resolves archives matching the current build
	subcommand := args[0]
	restArgs := args[1:]
	forwardArgs, err := absChangeDir(subcommand, restArgs)
	if err != nil {
		return err
	}
	buildFlags := extractBuildFlags(subcommand, forwardArgs)
	if vendored {
		buildFlags = rewriteModVendor(subcommand, buildFlags)
	}
	buildFlags = append(buildFlags, nestedCoverFlags(util.SplitGoflags(os.Getenv("GOFLAGS")), buildFlags)...)
	buildFlags = append(buildFlags, extraFlags...)
	buildFlagsPrefix := util.EnvOtelcBuildFlags + "="
	env = slices.DeleteFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, buildFlagsPrefix)
	})
	if len(buildFlags) > 0 {
		encoded := util.EncodeBuildFlags(buildFlags)
		env = append(env, fmt.Sprintf("%s=%s", util.EnvOtelcBuildFlags, encoded))
		logger.DebugContext(ctx, "forwarding build flags", "flags", buildFlags)
	}

	// The build uses the go command's own GOCACHE. The otelc marker in every
	// tool ID (see instrument.markedToolVersion) keeps instrumented artifacts
	// apart from plain ones and from other otelc configurations in that cache.
	// Programs started by go run and go test inherit the build server environment.
	env, closeBuildServer := startBuildServerForBuild(ctx, env, execPath, buildFlags)
	defer closeBuildServer()

	if subcommand == subcmdRun {
		return runProgram(ctx, env, newArgs)
	}
	return util.WrapExitCode(runBuildCmd(ctx, env, newArgs...))
}

// startBuildServerForBuild starts a per-build in-memory server serving this
// invocation's setup artifacts and coalescing `go list -export` calls. Always
// starts a fresh server so nested `otelc go` invocations with their own
// work-dir never query an outer build's server. Logs errors at debug level.
func startBuildServerForBuild(
	ctx context.Context,
	env []string,
	execPath string,
	buildFlags []string,
) ([]string, func()) {
	logger := util.LoggerFromContext(ctx)
	if slices.Contains(env, util.EnvOtelcBuildServer+"="+util.OtelcBuildServerOff) {
		return append(stripBuildServerEnv(env), util.EnvOtelcBuildServer+"="+util.OtelcBuildServerOff), func() {}
	}
	env = stripBuildServerEnv(env)

	cfg, err := buildserver.LoadConfigFromDisk(instrument.RulesDigestFromDiskForFlags(buildFlags))
	if err != nil {
		logger.DebugContext(ctx, "skipping build server startup", "error", err)
		return env, func() {}
	}
	cfg.InvocationDir = filepath.Clean(util.GetInvocationDir())
	cfg.BaseBuildFlags = buildFlags
	srv, err := buildserver.Start(ctx, cfg)
	if err != nil {
		logger.DebugContext(ctx, "failed to start build server; falling back to disk", "error", err)
		return env, func() {}
	}

	serverEnv := append(slices.Clone(env), srv.Env()...)
	resolveEnv, err := nestedResolveEnv(serverEnv, execPath)
	if err != nil {
		logger.DebugContext(ctx, "failed to configure build server nested env; falling back to disk", "error", err)
		if closeErr := srv.Close(ctx); closeErr != nil {
			logger.DebugContext(ctx, "failed to close build server", "error", closeErr)
		}
		return env, func() {}
	}
	srv.SetResolveEnv(resolveEnv)
	logger.DebugContext(ctx, "started build server", "addr", srv.Addr())
	return serverEnv, func() {
		if closeErr := srv.Close(ctx); closeErr != nil {
			logger.DebugContext(ctx, "failed to close build server", "error", closeErr)
		}
	}
}

// nestedResolveEnv constructs the environment for `go list -export` spawned by
// the build server: the build's env plus -toolexec in GOFLAGS and
// OTELC_NESTED_TOOLEXEC=1, matching EnableNestedToolexec.
func nestedResolveEnv(buildEnv []string, execPath string) ([]string, error) {
	resolveEnv := slices.Clone(buildEnv)
	var currentGoflags string
	for _, kv := range resolveEnv {
		if v, ok := strings.CutPrefix(kv, "GOFLAGS="); ok {
			currentGoflags = v
		}
	}
	goflags, err := instrument.NestedToolexecGoflags(execPath, currentGoflags)
	if err != nil {
		return nil, err
	}
	resolveEnv = slices.DeleteFunc(resolveEnv, func(kv string) bool {
		return strings.HasPrefix(kv, "GOFLAGS=") || strings.HasPrefix(kv, util.EnvOtelcNestedToolexec+"=")
	})
	resolveEnv = append(resolveEnv, "GOFLAGS="+goflags, util.EnvOtelcNestedToolexec+"=1")
	return resolveEnv, nil
}

func stripBuildServerEnv(env []string) []string {
	return slices.DeleteFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, util.EnvOtelcBuildServer+"=") ||
			strings.HasPrefix(kv, util.EnvOtelcBuildServerAuth+"=") ||
			strings.HasPrefix(kv, util.EnvOtelcBuildServerDir+"=")
	})
}

func GoBuild(ctx context.Context, cmd *cli.Command) (err error) {
	// Validate the invocation before taking the build lock: a bad command
	// line must fail immediately, not wait behind a running build.
	if !cmd.Args().Present() {
		return util.UsageErrorf(
			"no command provided. Only 'go build', 'go install', 'go run' and 'go test' are supported",
		)
	}

	switch cmd.Args().First() {
	case subcmdBuild, subcmdInstall, subcmdRun, subcmdTest:
		// supported
	default:
		return util.UsageErrorf(
			"unsupported command: %s. Only 'go build', 'go install', 'go run' and 'go test' are supported",
			cmd.Args().First(),
		)
	}
	if err = checkUserToolexec(ctx, cmd); err != nil {
		return err
	}

	// Serialize with other otelc invocations in this module before touching
	// any shared state (tracking files, go.mod, .otelc-build contents).
	// A build that can compile from a snapshot of its setup returns the
	// compile step, which runs after the lock is released.
	var snapshot *setupSnapshot
	if os.Getenv(util.EnvOtelcInvocationDir) == "" &&
		canBuildUnlocked(contextWithStateManager(ctx, newStateManager()), cmd, false) {
		snapshot, err = newSetupSnapshot()
		if err != nil {
			return err
		}
		defer func() {
			err = ex.Join(err, os.RemoveAll(snapshot.invocationDir))
		}()
		if err = os.Setenv(util.EnvOtelcInvocationDir, snapshot.invocationDir); err != nil {
			return err
		}
		defer func() {
			err = ex.Join(err, os.Unsetenv(util.EnvOtelcInvocationDir))
		}()
	}

	var compile func(context.Context) error
	err = withBuildLock(ctx, commandBuildDir(cmd), func(ctx context.Context) error {
		var buildErr error
		compile, buildErr = runGoBuild(ctx, cmd, snapshot)
		return buildErr
	})
	if err != nil {
		if bpErr, ok := errors.AsType[*buildPlanExitError](err); ok {
			_, _ = os.Stderr.WriteString(bpErr.output)
			return &ExitCodeError{Code: bpErr.code}
		}
		return err
	}
	if compile == nil {
		return nil
	}
	return compile(ctx)
}

func runGoBuild(ctx context.Context, cmd *cli.Command, snapshot *setupSnapshot) (func(context.Context) error, error) {
	var cleanErr error
	compile, buildErr := runGoBuildLocked(ctx, cmd, snapshot, &cleanErr)
	return compile, ex.Join(buildErr, cleanErr)
}

func runGoBuildLocked(
	ctx context.Context,
	cmd *cli.Command,
	snapshot *setupSnapshot,
	cleanErr *error,
) (func(context.Context) error, error) {
	if err := truncateDebugLog(ctx); err != nil {
		util.LoggerFromContext(ctx).WarnContext(ctx, "failed to truncate debug log", "error", err)
	}
	if err := restoreInterruptedBuild(ctx); err != nil {
		return nil, err
	}
	ctx = contextWithStateManager(ctx, newStateManager())
	logger := util.LoggerFromContext(ctx)

	// Clean up import tracking files from previous builds at the start
	// to prevent stale data from affecting this build.
	instrument.CleanupImportTrackingFiles()
	if err := cleanupOwnedSession(); err != nil {
		return nil, ex.Wrapf(err, "cleaning the session directory")
	}
	if err := cleanupDebugArtifacts(); err != nil {
		return nil, ex.Wrapf(err, "cleaning debug artifacts")
	}

	reverted := false
	defer func() {
		if reverted {
			return
		}
		// Restore backed-up go.mod/go.sum but keep .otelc-build/ for debugging.
		// Users can run `otelc cleanup` to remove it explicitly. Deferred
		// inside the locked body so the restore always runs under the lock.
		if err := Cleanup(ctx, false); err != nil {
			*cleanErr = err
		}
	}()

	statsEnabled := util.StatsEnabled()

	// Setup forces GOFLAGS=-mod=mod when vendor/ exists without pinned and
	// vendored instrumentation imports. forceMod is computed here too so
	// buildWithToolexec rewrites an explicit CLI -mod=vendor only in that mode,
	// preserving -mod=vendor when all tool-file imports are vendored.
	dir := buildDir(cmd.Args().First(), cmd.Args().Tail())
	vs := getVendorState(ctx, dir)
	ctx = contextWithVendorState(ctx, vs)
	forceMod := vs.needsModMod()
	goVersion := goVersionBeforeSetup(ctx, snapshot, dir)

	setupStart := time.Now()
	err := Setup(ctx, cmd)
	if err != nil {
		return nil, err
	}
	if statsEnabled {
		logger.InfoContext(ctx, "setup stats", "duration", time.Since(setupStart))
	}
	logger.InfoContext(ctx, "Setup completed successfully")

	compile := func(ctx context.Context, extraFlags ...string) error {
		buildStart := time.Now()
		if buildErr := buildWithToolexec(ctx, cmd, forceMod, extraFlags...); buildErr != nil {
			return buildErr
		}
		if statsEnabled {
			logger.InfoContext(ctx, "build stats", "duration", time.Since(buildStart))
		}
		logger.InfoContext(ctx, "Instrumentation completed successfully")
		return nil
	}

	if snapshot == nil || !canBuildUnlocked(ctx, cmd, vs.active()) ||
		!keepsGoVersion(ctx, dir, goVersion, selectedGoVersion) {
		return nil, compile(ctx)
	}
	state, _ := stateManagerFromContext(ctx)
	if err = snapshot.writeOverlay(state); err != nil {
		return nil, err
	}
	if err = restoreBeforeCompile(state); err != nil {
		return nil, err
	}
	reverted = true
	return snapshot.compileWith(compile), nil
}

// hookImports maps each hook package to every package it imports, directly or
// through a chain. A package on a hook's list cannot import that hook back.
func (sp *setupPhase) hookImports(
	ctx context.Context,
	matched []*rule.InstRuleSet,
) (map[string]map[string]bool, error) {
	hookPaths := sp.hookPackagePaths(matched)
	if len(hookPaths) == 0 {
		return map[string]map[string]bool{}, nil
	}

	pkgs, err := sp.loadGraph(ctx, sp.buildFlags, hookPaths)
	if err != nil {
		return nil, ex.Wrapf(err, "loading hook packages to find their imports")
	}

	result := make(map[string]map[string]bool, len(pkgs))
	var loadErr error
	for _, hook := range pkgs {
		deps := make(map[string]bool)
		packages.Visit([]*packages.Package{hook}, nil, func(p *packages.Package) {
			if len(p.Errors) > 0 && loadErr == nil {
				loadErr = ex.Newf("loading package %q: %v", p.PkgPath, p.Errors[0])
			}
			deps[p.PkgPath] = true
		})
		result[hook.PkgPath] = deps
	}
	if loadErr != nil {
		return nil, loadErr
	}
	return result, nil
}
