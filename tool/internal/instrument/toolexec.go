// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"go/build"
	"go/version"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dave/dst"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/buildserver"
	"go.opentelemetry.io/otelc/tool/internal/compileindex"
	"go.opentelemetry.io/otelc/tool/internal/configuration"
	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	toolruntime "go.opentelemetry.io/otelc/tool/internal/runtime"
	"go.opentelemetry.io/otelc/tool/internal/session"
	"go.opentelemetry.io/otelc/tool/util"
)

type instrumentPhase struct {
	diagnosticSource string
	// ignoredMatches counts the matches that rules skipped for
	// //otelc:ignore: functions, call sites, and literals. Diagnostics use it
	// to tell an ignored match from no match.
	ignoredMatches int
	logger         *slog.Logger
	// buildContext evaluates build constraints (GOOS, GOARCH, etc.) for file rules.
	// If nil, defaults to &build.Default.
	buildContext *build.Context
	// The working directory during compilation
	workDir string
	// The importcfg configuration
	importConfig imports.ImportConfig
	// The path to the importcfg file
	importConfigPath string
	// The most recently parsed file. Not necessarily instrumented: files no
	// rule changed are skipped after parsing.
	target *dst.File
	// The parser for the most recently parsed file.
	parser *ast.AstParser
	// The compiling arguments for the target file
	compileArgs []string
	// The target function to be instrumented
	targetFunc *dst.FuncDecl
	// The before trampoline function
	beforeTrampFunc *dst.FuncDecl
	// The after trampoline function
	afterTrampFunc *dst.FuncDecl
	// Variable declarations waiting to be inserted into target source file
	varDecls []dst.Decl
	// The declaration of the hook context, it should be populated later
	hookCtxDecl *dst.GenDecl
	// The methods of the hook context
	hookCtxMethods []*dst.FuncDecl
	// The trampoline jumps to be optimized
	tjumps []*tJump
	// Content identities (see InstFuncRule.Identity) of func rules already
	// applied during this package's instrumentation. Used to de-duplicate rules
	// that resolve to the same identity, which would otherwise emit duplicate
	// trampoline/HookContext declarations and fail to compile. Scoped to the
	// whole package because HookContext declarations accumulate into one globals
	// file across all instrumented source files.
	appliedFuncIdentities map[string][]*dst.FuncDecl
	// Local //go:linkname stub names already emitted in this package. Hook
	// stubs are named from the hook path and function (see hookLinkName), so
	// the same hook used in two files is declared once and both trampolines
	// call that name.
	emittedHookDecls map[string]struct{}
	// Raw-rule applications already performed in the current file, keyed by
	// the target *dst.FuncDecl or *dst.FuncLit. The inner key is
	// rawRuleDedupKey (Identity plus Pattern, Placement, and Imports).
	// Scoped to the function, not the package, because inject_code inserts
	// into a specific function body; a package may have several func init()
	// declarations across files, each of which must receive the injection.
	// instrumentFile resets it for each file.
	appliedRawIdentities map[dst.Node]map[string]struct{}
	// importNames maps an import path to a package name, resolved
	// during setup instead of guessed from the import path. importNames
	// has no entries when the table is unavailable, such as after an
	// older setup run.
	importNames map[string]string
	// Hook files already parsed via parseHookFileCached, keyed by absolute
	// file path. A hook package directory is typically shared by many func
	// rules (one file implementing dozens of before/after pairs), so caching
	// by file avoids re-parsing it once per rule.
	parsedHookFiles map[string]*dst.File
	// hookPkgTypes caches resolved go/types packages for hook packages that
	// use embedded interfaces in hook parameters, keyed by rule path.
	hookPkgTypes map[string]*hookPackageTypeInfo
	// buildUsesIgnoreDirective is true when some package in this build has a
	// //otelc:ignore comment above a call, or above a function that holds a
	// call, found during setup.
	buildUsesIgnoreDirective bool
	// resolveExportFiles looks up go list -export files for type-checking;
	// nil means pkgload.ResolveExportFilesBatch. Tests replace it.
	resolveExportFiles func(
		ctx context.Context, importPaths []string, buildFlags ...string,
	) (map[string]string, map[string]error, error)
	// resolveAddedImport resolves the export files of an import a rule added
	// to the compile; nil means pkgload.ResolveExportFiles. Tests replace it.
	resolveAddedImport func(ctx context.Context, importPath string, buildFlags ...string) (map[string]string, error)
	// currentSourceFile is the cleaned path of the file currently being
	// instrumented by instrumentFile, so sibling scans skip the in-memory AST.
	currentSourceFile string
	// genericTypeDecls caches generic type declarations loaded lazily from
	// sibling source files in the current package, keyed by type name.
	genericTypeDecls   map[string]*siblingGenericTypeDecl
	loadedGenericFiles map[string]bool
	// methodCallInfo is built lazily by ensureMethodCallInfo.
	methodCallInfo       *methodCallPackageInfo
	methodCallInfoLoaded bool
	// nosplitFileCache caches function nosplit metadata per Go file path in
	// compileArgs across files instrumented in this compile phase.
	nosplitFileCache map[string]fileNosplitSummary
	// Rules whose application required globals, recorded in application order
	// so writeGlobals can attribute the generated globals file to its contributors.
	globalsContributors []string
	// pgoProfile holds the build's PGO profile when supplied by the build
	// server, avoiding a disk read in pgoBuildFlags.
	pgoProfile       string
	pgoProfileLoaded bool
	// nested is true when this compile runs inside a nested `go list -export`
	// spawned by an outer otelc process (as passed to Toolexec before
	// EnableNestedToolexec mutates EnvOtelcNestedToolexec in-process).
	nested             bool
	bare               bool
	importConfigLoaded bool
}

func (ip *instrumentPhase) Info(msg string, args ...any)  { ip.logger.Info(msg, args...) }
func (ip *instrumentPhase) Error(msg string, args ...any) { ip.logger.Error(msg, args...) }
func (ip *instrumentPhase) Warn(msg string, args ...any)  { ip.logger.Warn(msg, args...) }
func (ip *instrumentPhase) Debug(msg string, args ...any) { ip.logger.Debug(msg, args...) }

func (ip *instrumentPhase) getBuildContext() *build.Context {
	if ip.buildContext != nil {
		return ip.buildContext
	}
	// The go command does not forward -tags to the compiler, so start from
	// build.Default and apply the tags the user passed to the build.
	bctx := build.Default
	bctx.BuildTags = util.ActiveBuildTags()
	ip.buildContext = &bctx
	return ip.buildContext
}

// debugArtifactDir returns the directory under .otelc-build holding this
// package's debug artifacts (.otelc-build/debug/<escaped-package>/).
func (ip *instrumentPhase) debugArtifactDir() string {
	modPath := util.FindFlagValue(ip.compileArgs, "-p")
	pkgDir := util.EscapePackagePath(modPath)
	return util.GetBuildTemp(filepath.Join("debug", pkgDir))
}

// keepForDebug keeps the the file to .otelc-build directory for debugging
func (ip *instrumentPhase) keepForDebug(name string) {
	if ip.bare {
		return
	}
	dest := filepath.Join(ip.debugArtifactDir(), filepath.Base(name))
	err := util.CopyFile(name, dest)
	if err != nil { // error is tolerable here as this is only for debugging
		ip.Warn("failed to save modified file", "dest", dest, "error", err)
	}
}

func stripCompleteFlag(args []string) []string {
	for i, arg := range args {
		if arg == "-complete" {
			res := slices.Clone(args)
			return slices.Delete(res, i, i+1)
		}
	}
	return args
}

// raiseLangFlag updates or inserts the -lang flag on the compile command so it
// is at least targetLang. It never lowers an existing -lang setting.
func raiseLangFlag(args []string, targetLang string) []string {
	if targetLang == "" {
		return args
	}
	if len(args) == 0 {
		return args
	}
	currentLang := util.FindFlagValue(args, "-lang")
	if currentLang != "" {
		currentNorm := currentLang
		if !strings.HasPrefix(currentNorm, "go") {
			currentNorm = "go" + currentNorm
		}
		if version.Compare(currentNorm, targetLang) >= 0 {
			return args
		}
		res := slices.Clone(args)
		for i, arg := range res {
			if arg == "-lang" && i+1 < len(res) {
				res[i+1] = targetLang
				break
			}
			if strings.HasPrefix(arg, "-lang=") {
				res[i] = "-lang=" + targetLang
				break
			}
		}
		return res
	}

	return append([]string{args[0], "-lang", targetLang}, args[1:]...)
}

// resolvePackageName reads the package clause from the compile command's own
// sources. Setup's build-plan dry run lists no readable source for the
// go-test-generated main, so setup leaves the rule set unnamed and this method
// recovers it (see #1348). Returns an empty name if the command lists no
// readable Go file.
func (ip *instrumentPhase) resolvePackageName() (string, error) {
	for _, arg := range ip.compileArgs {
		if !util.IsGoFile(arg) || !util.PathExists(arg) {
			continue
		}
		name, err := ast.ParsePackageName(arg)
		if err != nil {
			return "", ex.Wrapf(err, "parsing package clause from %s", arg)
		}
		return name, nil
	}
	return "", nil
}

// ensurePackageName fills in a rule set that setup left unnamed. It must run
// before instrument(), because file rules need the name and compileArgs still
// holds only the original sources at that point.
func (ip *instrumentPhase) ensurePackageName(matched *rule.InstRuleSet) error {
	if matched.PackageName != "" {
		return nil
	}
	name, err := ip.resolvePackageName()
	if err != nil {
		return err
	}
	if name != "" {
		matched.SetPackageName(name)
		ip.Debug("Resolved package name from compile command", "package", name)
	}
	return nil
}

func (ip *instrumentPhase) ensureImportConfig() error {
	if ip.importConfigLoaded || ip.importConfigPath == "" {
		return nil
	}
	cfg, err := imports.ParseImportCfg(ip.importConfigPath)
	if err != nil {
		return err
	}
	ip.importConfig = cfg
	ip.importConfigLoaded = true
	return nil
}

func (ip *instrumentPhase) loadCompileRuleSets(
	ctx context.Context,
	pkgPath string,
) ([]*rule.InstRuleSet, bool, error) {
	if resp := ip.loadCompileStateFromServer(ctx, pkgPath); resp != nil {
		return resp.RuleSets, !resp.Matched, nil
	}
	var allSet []*rule.InstRuleSet
	var err error
	if res, ok := compileindex.Lookup(pkgPath); ok {
		if res.Excluded {
			return nil, true, nil
		}
		ip.Debug("Load package rule shard", "package", pkgPath)
		allSet = res.Sets
		ip.buildUsesIgnoreDirective = res.BuildUsesIgnoreDirective
	} else if !util.PathExists(util.GetMatchedRuleFile()) && isBareToolexec() {
		ip.bare = true
		ip.buildUsesIgnoreDirective = true
		return ip.loadBareCompileRuleSets(ctx, pkgPath)
	} else {
		allSet, err = ip.load()
		if err != nil {
			return nil, false, err
		}
		ip.buildUsesIgnoreDirective = rule.AnySetHasIgnoredCallFiles(allSet)
	}
	ip.importNames, err = loadImportNames()
	if err != nil {
		return nil, false, err
	}
	return allSet, false, nil
}

func interceptCompile(ctx context.Context, args []string) ([]string, error) {
	return interceptCompileWithNested(ctx, args, false)
}

func interceptCompileWithNested(ctx context.Context, args []string, nested bool) ([]string, error) {
	// Read compilation output directory
	target := util.FindFlagValue(args, "-o")
	util.Assert(target != "", "missing -o flag value")

	// Extract -importcfg flag
	importCfgPath := util.FindFlagValue(args, "-importcfg")

	ip := &instrumentPhase{
		logger:           util.LoggerFromContext(ctx),
		workDir:          filepath.Dir(target),
		compileArgs:      args,
		importConfigPath: importCfgPath,
		nested:           nested,
	}

	allSet, excluded, err := ip.loadCompileRuleSets(ctx, util.FindFlagValue(args, "-p"))
	if err != nil || excluded {
		return args, err
	}

	// Check if the current compile command matches the rules.
	matched := ip.match(allSet, args)
	if matched.IsEmpty() {
		return ip.compileArgs, nil
	}

	if err = ip.ensureImportConfig(); err != nil {
		return nil, err
	}

	if err = ip.ensurePackageName(matched); err != nil {
		return nil, err
	}

	ip.Debug("Instrument package", "rules", matched, "args", args)
	// Okay, this package should be instrumented.
	if err = ip.instrument(ctx, matched); err != nil {
		return nil, ex.Wrapf(err, "instrumenting package %s", matched.ModulePath)
	}

	ruleCount := 0
	for range matched.AllRules() {
		ruleCount++
	}
	ip.Info("Instrumented package", "package", matched.ModulePath, "rules", ruleCount)

	// Strip -complete flag as we may insert some hook points that are
	// not ready yet, i.e. they don't have function body
	ip.compileArgs = stripCompleteFlag(ip.compileArgs)
	if reqLang := matched.MaxRequiredLang(); reqLang != "" {
		ip.compileArgs = raiseLangFlag(ip.compileArgs, reqLang)
	}
	ip.Debug("Run instrumented command", "args", ip.compileArgs)

	return ip.compileArgs, nil
}

// updateImportConfig updates the importcfg file with new imports that were added during instrumentation.
func (ip *instrumentPhase) updateImportConfig(ctx context.Context, newImports map[string]string) error {
	if ip.importConfigPath == "" {
		// No importcfg file, skip (shouldn't happen in normal builds)
		return nil
	}

	// Initialize PackageFile map if nil
	if ip.importConfig.PackageFile == nil {
		ip.importConfig.PackageFile = make(map[string]string)
	}

	missing := ip.missingImports(newImports)
	if len(missing) == 0 {
		return nil
	}
	if ip.bare {
		return ip.bareMissingImportsError(missing)
	}

	pgoFlags, pgoErr := ip.pgoBuildFlags()
	if pgoErr != nil {
		return pgoErr
	}
	// Resolve package archive location, passing build flags to match the current build context
	buildFlags := append(util.GetBuildFlags(), pgoFlags...)
	memo := session.Open(buildFlags)
	var candidates, memoHits, goListCalls int
	start := time.Now()
	defer func() {
		if candidates == 0 || !util.StatsEnabled() {
			return
		}
		ip.Info("rule-added import resolution",
			"resolve_phase", "compile",
			"candidates", candidates,
			"memo_hits", memoHits,
			"go_list_calls", goListCalls,
			"duration", time.Since(start),
		)
	}()
	var updated bool
	candidates = len(missing)

	serverUpdated, serverErr := ip.resolveImportsViaServer(ctx, missing, len(pgoFlags) > 0, &memoHits, &goListCalls)
	switch {
	case serverErr == nil:
		updated = serverUpdated
	case !errors.Is(serverErr, buildserver.ErrUnavailable):
		return serverErr
	default:
		for _, importPath := range missing {
			// A memo entry exists only after a resolution of this import
			// succeeded, so skipping the chain check on a hit cannot hide a
			// cycle. No single-flight lock here: this compile may run under a
			// link that holds it.
			archives, _, hit := memo.Lookup(importPath, ip.importConfig.PackageFile)
			if hit && archives != nil {
				memoHits++
			} else {
				restore, nestErr := ip.enterNestedResolution(importPath)
				if nestErr != nil {
					return nestErr
				}
				goListCalls++
				archives, nestErr = ip.compileExportFiles(ctx, importPath, buildFlags...)
				restore()
				if nestErr != nil {
					return wrapCompileImportError(nestErr, importPath)
				}
				memo.Store(importPath, archives, nil)
			}
			if ip.mergeImportArchives(archives) {
				updated = true
			}
		}
	}

	if !updated {
		return nil
	}

	if err := ip.importConfig.WriteFile(ip.importConfigPath); err != nil {
		return err
	}

	ip.Info("Updated importcfg", "path", ip.importConfigPath)

	// Track added imports for the link phase
	if err := trackAddedImports(ip.importConfig.PackageFile); err != nil {
		ip.Warn("failed to track added imports for link phase", "error", err)
		// Non-fatal: link phase may still work if imports were already present
	}

	return nil
}

func (ip *instrumentPhase) bareMissingImportsError(missing []string) error {
	return ex.Newf(
		"bare toolexec cannot resolve rule-added imports %v for package %q: "+
			"use otelc go, pass -overlay=, or pin hook imports",
		missing,
		util.FindFlagValue(ip.compileArgs, "-p"),
	)
}

// missingImports returns the sorted, deduplicated rule-added imports not yet
// present in importConfig.PackageFile.
func (ip *instrumentPhase) missingImports(newImports map[string]string) []string {
	missing := make([]string, 0, len(newImports))
	for _, importPath := range newImports {
		if importPath == unsafePackageName || importPath == "C" {
			// unsafe is built-in, C is the cgo pseudo-package; neither has an archive file
			continue
		}
		if _, exists := ip.importConfig.PackageFile[importPath]; exists {
			continue
		}
		missing = append(missing, importPath)
	}
	slices.Sort(missing)
	return slices.Compact(missing)
}

func (ip *instrumentPhase) mergeImportArchives(archives map[string]string) bool {
	var updated bool
	for pkg, archive := range archives {
		if _, exists := ip.importConfig.PackageFile[pkg]; !exists {
			ip.Debug("Adding import to importcfg", "package", pkg, "archive", archive)
			ip.importConfig.PackageFile[pkg] = archive
			updated = true
		}
	}
	return updated
}

// compileExportFiles resolves an import a rule added to this compile.
func (ip *instrumentPhase) compileExportFiles(
	ctx context.Context, importPath string, buildFlags ...string,
) (map[string]string, error) {
	if ip.resolveAddedImport != nil {
		return ip.resolveAddedImport(ctx, importPath, buildFlags...)
	}
	return pkgload.ResolveExportFiles(ctx, importPath, buildFlags...)
}

func wrapCompileImportError(err error, importPath string) error {
	if strings.Contains(err.Error(), "import lookup disabled by -mod=vendor") {
		return ex.Wrapf(
			err,
			"resolving %q (run 'otelc pin' or 'go mod vendor' to vendor missing instrumentation packages)",
			importPath,
		)
	}
	return ex.Wrapf(err, "resolving %q", importPath)
}

// pgoBuildFlags returns the -pgo flag that makes a nested go list compile the
// added imports with the profile whose path storePGOProfile recorded during
// setup, when this compile uses one.
func (ip *instrumentPhase) pgoBuildFlags() ([]string, error) {
	if ip.pgoProfileLoaded {
		return pgoFlagsForProfile(ip.compileArgs, ip.pgoProfile), nil
	}
	return pgoBuildFlagsFor(ip.compileArgs)
}

// pgoBuildFlagsFor returns the -pgo flag that makes a nested go list compile
// the added imports of the command in args with the profile whose path
// storePGOProfile recorded during setup, when that command uses one. Without
// it the nested build compiles them unprofiled, and the link rejects the
// mix of export data with a fingerprint mismatch.
//
// A compile command decides from -pgoprofile, which the toolchain adds
// exactly when it profiles that compile. A link command never carries
// -pgoprofile: the profile shapes compile actions, not the link. Link-side
// resolution therefore follows the profile setup recorded, which setup
// rewrites before every build, empty when the build uses none.
func pgoBuildFlagsFor(args []string) ([]string, error) {
	if !util.IsLinkCommandWithArgs(args) && util.FindFlagValue(args, "-pgoprofile") == "" {
		return nil, nil
	}
	f := util.GetPGOProfileFile()
	profilePath, err := os.ReadFile(f)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, ex.Wrapf(err, "failed to read PGO profile from file %s", f)
	}
	return pgoFlagsForProfile(args, string(profilePath)), nil
}

func pgoFlagsForProfile(args []string, profile string) []string {
	if profile == "" || (!util.IsLinkCommandWithArgs(args) && util.FindFlagValue(args, "-pgoprofile") == "") {
		return nil
	}
	// go/packages passes -pgo=off. A later flag overrides it.
	return []string{"-pgo=" + profile}
}

// resolution is a compile waiting on a nested build to resolve an import a rule
// added to it.
type resolution struct {
	pkg   string
	added string
}

// maxResolutionChain bounds how deep added imports may nest. Realistic rules
// close onto a waiting package within two levels; anything past this bound is
// an adversarial rule set evading cycle detection.
const maxResolutionChain = 32

// validateResolutionChain validates that none of the added imports form a
// cycle or exceed maxResolutionChain against EnvOtelcNestedResolving, and
// returns the encoded chain to propagate to the build server's nested go list.
func (ip *instrumentPhase) validateResolutionChain(added []string) (string, error) {
	prev := os.Getenv(util.EnvOtelcNestedResolving)
	base := parseResolutionChain(prev)
	pkg := util.FindFlagValue(ip.compileArgs, "-p")
	var lastEncoded string
	for _, imp := range added {
		chain, err := extendResolutionChain(base, pkg, imp)
		if err != nil {
			return "", err
		}
		lastEncoded = encodeResolutionChain(chain)
	}
	return lastEncoded, nil
}

// enterNestedResolution records, for the nested build about to resolve added,
// that the package being compiled waits on it. It fails when added is a
// package already waiting further up the chain: the nested build would compile
// it again, add the same import, and never end. Go cannot catch this itself,
// because a nested build only sees each package's original imports. It also
// fails when the chain grows past maxResolutionChain, which rules could
// otherwise do without ever closing a cycle. The returned function restores
// the previous chain.
func (ip *instrumentPhase) enterNestedResolution(added string) (func(), error) {
	prev, hadPrev := os.LookupEnv(util.EnvOtelcNestedResolving)
	chain, err := extendResolutionChain(parseResolutionChain(prev), util.FindFlagValue(ip.compileArgs, "-p"), added)
	if err != nil {
		return nil, err
	}

	if err = os.Setenv(util.EnvOtelcNestedResolving, encodeResolutionChain(chain)); err != nil {
		return nil, ex.Wrapf(err, "setting %s", util.EnvOtelcNestedResolving)
	}
	return func() {
		// The variable name is fixed and valid, so this cannot meaningfully
		// fail; if it did, a leaked chain can only cause a spurious cycle error
		// later in this same process, never unbounded nesting.
		if hadPrev {
			_ = os.Setenv(util.EnvOtelcNestedResolving, prev)
		} else {
			_ = os.Unsetenv(util.EnvOtelcNestedResolving)
		}
	}, nil
}

// extendResolutionChain checks one added import before a nested build starts.
func extendResolutionChain(base []resolution, pkg, added string) ([]resolution, error) {
	chain := append(slices.Clone(base), resolution{pkg: pkg, added: added})
	for _, r := range chain {
		if r.pkg == added {
			return nil, ex.Newf("rules add an import cycle: %s", describeResolutionChain(chain))
		}
	}
	if len(chain) > maxResolutionChain {
		return nil, ex.Newf(
			"rules add imports nested deeper than %d: %s",
			maxResolutionChain,
			describeResolutionChain(chain),
		)
	}
	return chain, nil
}

func parseResolutionChain(s string) []resolution {
	if s == "" {
		return nil
	}
	entries := strings.Split(s, ",")
	chain := make([]resolution, 0, len(entries))
	for _, entry := range entries {
		pkg, added, _ := strings.Cut(entry, ">")
		chain = append(chain, resolution{pkg: pkg, added: added})
	}
	return chain
}

// encodeResolutionChain encodes chain as comma-separated "pkg>added" entries.
// No escaping is needed: cmd/go rejects ",", ">", and spaces in import paths
// ("malformed import path ... invalid char"), so the separators cannot occur
// inside either field. Keep it that way rather than switching to an escaped
// format such as JSON.
func encodeResolutionChain(chain []resolution) string {
	entries := make([]string, len(chain))
	for i, r := range chain {
		entries[i] = r.pkg + ">" + r.added
	}
	return strings.Join(entries, ",")
}

func describeResolutionChain(chain []resolution) string {
	steps := make([]string, len(chain))
	for i, r := range chain {
		steps[i] = r.pkg + " adds " + r.added
	}
	return strings.Join(steps, "; ")
}

// trackAddedImports saves the resolved package files to a per-process tracking file.
// During the link phase, all per-process files will be merged.
// Each compile process writes to its own file to avoid inter-process race conditions.
func trackAddedImports(packages map[string]string) error {
	if len(packages) == 0 {
		return nil
	}

	// Write to process-specific file (no locking needed)
	filePath := util.GetAddedImportsFileForProcess()

	data, err := json.MarshalIndent(packages, "", "  ")
	if err != nil {
		return ex.Wrapf(err, "marshaling added imports")
	}

	if err = os.WriteFile(filePath, data, 0o600); err != nil {
		return ex.Wrapf(err, "writing imports file")
	}

	return nil
}

// addedImportFiles returns the per-process import tracking files written during
// compilation. It scans the build temp directory instead of globbing so that a
// workspace whose path contains glob meta-characters (for example square
// brackets) still resolves its files.
func addedImportFiles() ([]string, error) {
	dir := util.GetInvocationDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, ex.Wrapf(err, "reading build temp directory %q", dir)
	}

	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "added_imports.") || !strings.HasSuffix(name, ".json") {
			continue
		}
		files = append(files, filepath.Join(dir, name))
	}
	return files, nil
}

// CleanupImportTrackingFiles removes import tracking files from previous builds.
// Should be called at the start of a new build to clean up stale files from prior runs.
// This is exported for use by the setup phase.
func CleanupImportTrackingFiles() {
	files, err := addedImportFiles()
	if err != nil {
		return
	}

	for _, file := range files {
		_ = os.Remove(file) // Best effort cleanup
	}
}

// CleanupDebugArtifacts removes debug artifacts from previous builds.
// Should be called at the start of a build under debug mode to clean up
// stale diffs and debug files from prior runs.
// This is exported for use by the setup phase.
func CleanupDebugArtifacts() error {
	return os.RemoveAll(util.GetBuildTemp("debug"))
}

// loadAddedImports discovers and merges all per-process import tracking files.
func loadAddedImports(ctx context.Context) (map[string]string, error) {
	logger := util.LoggerFromContext(ctx)

	// Find all per-process import files
	files, err := addedImportFiles()
	if err != nil {
		return nil, err
	}

	if len(files) == 0 {
		// No imports were added during compilation
		return make(map[string]string), nil
	}

	// Merge all files
	merged := make(map[string]string)
	for _, filePath := range files {
		data, readErr := os.ReadFile(filePath)
		if readErr != nil {
			// Log warning but continue with other files
			logger.WarnContext(
				ctx,
				"failed to read import file",
				"path",
				filePath,
				"error",
				readErr,
			)
			continue
		}

		var imports map[string]string
		if unmarshalErr := json.Unmarshal(data, &imports); unmarshalErr != nil {
			logger.WarnContext(
				ctx,
				"failed to parse import file",
				"path",
				filePath,
				"error",
				unmarshalErr,
			)
			continue
		}

		// Merge into result
		maps.Copy(merged, imports)
	}

	return merged, nil
}

// interceptLink updates the link-time importcfg with packages added during compilation.
func interceptLink(ctx context.Context, args []string) ([]string, error) {
	if isBareToolexec() {
		return appendToolIdentityLinkerFlags(args), nil
	}
	logger := util.LoggerFromContext(ctx)
	args, err := appendConfigurationSnapshotLinkerFlag(args)
	if err != nil {
		return nil, err
	}
	args = appendToolIdentityLinkerFlags(args)

	// Extract -importcfg flag for link
	importCfgPath := util.FindFlagValue(args, "-importcfg")
	if importCfgPath == "" {
		// No importcfg, nothing to update
		return args, nil
	}

	// Load imports that were added during compilation. A failure is not
	// fatal: matched.json still says which imports rules add, and
	// resolveRuleAddedImports recovers them below.
	addedImports, err := loadAddedImports(ctx)
	if err != nil {
		logger.WarnContext(ctx, "failed to load added imports for link phase", "error", err)
		addedImports = nil
	}

	// Parse the link importcfg
	linkConfig, err := imports.ParseImportCfg(importCfgPath)
	if err != nil {
		return nil, err
	}

	if linkConfig.PackageFile == nil {
		linkConfig.PackageFile = make(map[string]string)
	}

	// Add missing packages from compilation phase
	var updated bool
	for pkg, archive := range addedImports {
		if _, exists := linkConfig.PackageFile[pkg]; !exists {
			logger.DebugContext(ctx, "Adding package to link importcfg", "package", pkg, "archive", archive)
			linkConfig.PackageFile[pkg] = archive
			updated = true
		}
	}

	// The merge above depends on a side effect of compile actions that a
	// build cache hit skips: a cached compile writes no tracking file, so on
	// a warm GOCACHE the link misses the imports rules added to the cached
	// packages. matched.json survives that, because setup rewrites it
	// deterministically before every build, so recover the imports from it
	// and resolve whatever the link does not list yet.
	ruleUpdated, err := resolveRuleAddedImports(ctx, args, &linkConfig)
	if err != nil {
		return nil, err
	}
	updated = updated || ruleUpdated

	if !updated {
		return args, nil
	}

	if err = linkConfig.WriteFile(importCfgPath); err != nil {
		return nil, err
	}

	logger.InfoContext(ctx, "Updated link importcfg", "path", importCfgPath, "added", len(addedImports))

	// Note: We don't clean up tracking files here because multi-link builds
	// (e.g., go build ./cmd/...) need the files available for all link steps.
	// Cleanup happens at the start of the next build via CleanupImportTrackingFiles.

	return args, nil
}

// appendConfigurationSnapshotLinkerFlag gives the normalized configuration
// its own link action input. The snapshot is also part of RulesDigest, which
// invalidates instrumented compile archives when selected configuration or
// metadata changes.
func appendConfigurationSnapshotLinkerFlag(args []string) ([]string, error) {
	statePath := util.GetApplicationConfigurationStateFile()
	snapshotPath := util.GetApplicationConfigurationFile()
	state, err := os.ReadFile(statePath)
	if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
		_, snapshotErr := os.Stat(snapshotPath)
		if os.IsNotExist(snapshotErr) || errors.Is(snapshotErr, syscall.ENOTDIR) {
			return args, nil
		}
		if snapshotErr != nil {
			return nil, ex.Wrapf(snapshotErr, "checking application configuration snapshot")
		}
		return nil, ex.New("application configuration snapshot state is missing")
	}
	if err != nil {
		return nil, ex.Wrapf(err, "reading application configuration snapshot state")
	}
	snapshot, snapshotErr := os.ReadFile(snapshotPath)
	if os.IsNotExist(snapshotErr) || errors.Is(snapshotErr, syscall.ENOTDIR) {
		snapshot = nil
	} else if snapshotErr != nil {
		return nil, ex.Wrapf(snapshotErr, "reading application configuration snapshot")
	}
	present, err := configuration.VerifyApplicationSnapshotState(state, snapshot)
	if err != nil {
		return nil, err
	}
	if !present {
		return args, nil
	}
	return appendLinkerVariableFlag(args, util.ConfigurationSnapshotLinkerVariable, string(snapshot)), nil
}

// appendToolIdentityLinkerFlags stamps the compile-time otelc name and
// version into pkg/hook via linker -X flags, overwriting any existing values
// so the active otelc/distribution owns the reported tool identity.
func appendToolIdentityLinkerFlags(args []string) []string {
	return appendToolIdentityLinkerFlagsWithVersion(args, util.Version)
}

func appendToolIdentityLinkerFlagsWithVersion(args []string, version string) []string {
	updated := appendLinkerVariableFlag(args, util.ToolNameLinkerVariable, util.DefaultToolName)
	if version != "" {
		updated = appendLinkerVariableFlag(updated, util.ToolVersionLinkerVariable, version)
	}
	return updated
}

func appendLinkerVariableFlag(args []string, linkerVariable, val string) []string {
	value := linkerVariable + "=" + val
	updated := slices.Clone(args)
	found := false
	for i := 1; i < len(updated); i++ {
		if updated[i] == "-X" && i+1 < len(updated) {
			if name, _, ok := strings.Cut(updated[i+1], "="); ok && name == linkerVariable {
				updated[i+1] = value
				found = true
				continue
			}
		}
		if setting, ok := strings.CutPrefix(updated[i], "-X="); ok {
			if name, _, hasSetting := strings.Cut(setting, "="); hasSetting && name == linkerVariable {
				updated[i] = "-X=" + value
				found = true
			}
		}
	}
	if found {
		return updated
	}
	// The Go linker stops parsing options at the first positional argument
	// (the main package archive). Insert new -X flags immediately after the
	// linker executable so they always precede all positional arguments and
	// never split a trailing "-flag value" pair.
	insertAt := min(1, len(updated))
	return slices.Insert(updated, insertAt, "-X", value)
}

// exportClosureResolver resolves the export closures of rule-added imports;
// pkgload.ResolveExportClosures in production.
type exportClosureResolver func(
	ctx context.Context, roots []string, buildFlags ...string,
) (map[string]map[string]string, map[string]error, error)

type linkResolveResult struct {
	closures    map[string]map[string]string
	failed      map[string]error
	cacheHits   int
	goListCalls int
}

type linkClosureResolver func(
	ctx context.Context, roots []string, buildFlags ...string,
) (linkResolveResult, error)

// linkResolution carries the state of one link's rule-added import recovery
// across its passes.
type linkResolution struct {
	resolve    linkClosureResolver
	memo       *session.Memo
	buildFlags []string
	// failed holds the candidates already found unresolvable during this
	// link, so later passes never list them again.
	failed map[string]bool
	// Counters for the OTELC_STATS line.
	candidates  int
	memoHits    int
	goListCalls int
}

// resolveRuleAddedImports completes the link importcfg with the imports that
// instrumentation rules can add, resolved the same way the compile phase
// resolves them: a nested go list -export that shares the build cache keys.
// Resolved closures go to the session's export memo, so another link of the
// same session that needs the same imports reads them instead of running go
// list again. It reports whether the import config changed.
func resolveRuleAddedImports(ctx context.Context, linkArgs []string, linkConfig *imports.ImportConfig) (bool, error) {
	if client := buildserver.ClientFromContext(ctx); client != nil {
		return resolveRuleAddedImportsCore(ctx, linkArgs, linkConfig, func(
			ctx context.Context, roots []string, buildFlags ...string,
		) (linkResolveResult, error) {
			usePGO := slices.ContainsFunc(buildFlags, func(f string) bool {
				return strings.HasPrefix(f, "-pgo=")
			})
			res, err := resolveLinkExportsViaServer(ctx, client, roots, usePGO, linkConfig.PackageFile)
			if errors.Is(err, buildserver.ErrUnavailable) {
				closures, failed, fallbackErr := pkgload.ResolveExportClosures(ctx, roots, buildFlags...)
				return linkResolveResult{
					closures:    closures,
					failed:      failed,
					goListCalls: res.goListCalls + 1,
				}, fallbackErr
			}
			return res, err
		})
	}
	return resolveRuleAddedImportsWith(ctx, linkArgs, linkConfig, pkgload.ResolveExportClosures)
}

// resolveRuleAddedImportsWith is resolveRuleAddedImports with the nested
// go list supplied by resolve.
func resolveRuleAddedImportsWith(
	ctx context.Context,
	linkArgs []string,
	linkConfig *imports.ImportConfig,
	resolve exportClosureResolver,
) (bool, error) {
	return resolveRuleAddedImportsCore(ctx, linkArgs, linkConfig, func(
		ctx context.Context, roots []string, buildFlags ...string,
	) (linkResolveResult, error) {
		closures, failed, err := resolve(ctx, roots, buildFlags...)
		return linkResolveResult{closures: closures, failed: failed, goListCalls: 1}, err
	})
}

func resolveRuleAddedImportsCore(
	ctx context.Context,
	linkArgs []string,
	linkConfig *imports.ImportConfig,
	resolve linkClosureResolver,
) (bool, error) {
	pgoFlags, err := pgoBuildFlagsFor(linkArgs)
	if err != nil {
		return false, err
	}
	buildFlags := append(util.GetBuildFlags(), pgoFlags...)
	ruleImports := parseLinkRuleImports(ctx, linkArgs)
	lr := &linkResolution{
		resolve:    resolve,
		memo:       session.Open(buildFlags),
		buildFlags: buildFlags,
		failed:     make(map[string]bool),
	}
	start := time.Now()
	defer func() {
		if !util.StatsEnabled() {
			return
		}
		util.LoggerFromContext(ctx).InfoContext(ctx, "rule-added import resolution",
			"resolve_phase", "link",
			"candidates", lr.candidates,
			"memo_hits", lr.memoHits,
			"go_list_calls", lr.goListCalls,
			"failed", len(lr.failed),
			"duration", time.Since(start),
		)
	}()
	var updated bool
	// One pass sees only the rule sets whose targets the importcfg lists
	// already. A pass that adds a package makes another set reachable: an
	// add_file on A imports B, and a matched rule on B imports C, which joins
	// the link only after B does. Repeat until a pass adds nothing. Every
	// adding pass grows the importcfg, so the rule-added candidates bound the
	// loop. A chain of d hops needs d passes that each add one level plus one
	// pass that adds nothing, and the compile side accepts at most
	// maxResolutionChain hops: enterNestedResolution fails only past that
	// many chain entries. The one extra pass makes the link accept exactly
	// the chains the compile accepted, so a link that still exhausts the
	// loop follows a chain no compile accepted.
	for range maxResolutionChain + 1 {
		pass, passErr := lr.pass(ctx, ruleImports, linkConfig)
		if passErr != nil {
			return updated, passErr
		}
		if !pass {
			return updated, nil
		}
		updated = true
	}
	return updated, ex.Newf(
		"rules add imports nested deeper than %d",
		maxResolutionChain,
	)
}

// pass resolves one round of rule-added imports the link importcfg does not
// list yet and reports whether it added any. ruleImports holds the candidates
// parsed once per link, so a pass pays only the missing-check, the memo
// lookups and, for what the memo lacks, one nested load.
func (lr *linkResolution) pass(
	ctx context.Context,
	ruleImports *linkRuleImports,
	linkConfig *imports.ImportConfig,
) (bool, error) {
	candidates := ruleImports.candidates(linkConfig)
	if len(candidates) == 0 {
		return false, nil
	}

	missing := make([]string, 0, len(candidates))
	for path := range candidates {
		if path == unsafePackageName || path == "C" {
			// unsafe is built-in, C is the cgo pseudo-package; neither has an archive file
			continue
		}
		if _, exists := linkConfig.PackageFile[path]; !exists && !lr.failed[path] {
			missing = append(missing, path)
		}
	}
	if len(missing) == 0 {
		return false, nil
	}
	lr.candidates += len(missing)
	// Sorting keeps the go list output and the importcfg edits stable.
	slices.Sort(missing)

	closures := make(map[string]map[string]string, len(missing))
	failed := make(map[string]error)
	misses := lr.lookup(missing, linkConfig, closures, failed)
	if len(misses) > 0 {
		if err := lr.resolveMisses(ctx, misses, linkConfig, closures, failed); err != nil {
			return false, err
		}
	}

	logger := util.LoggerFromContext(ctx)
	for path, loadErr := range failed {
		// A candidate the rules declare but that this build never compiles can
		// be unresolvable, for example a hook package that only builds on
		// another platform. Skip it: the link fails with go's own error when
		// the import was genuinely needed.
		logger.WarnContext(ctx, "skipping unresolvable rule-added import for the link",
			"import", path, "error", loadErr)
		lr.failed[path] = true
	}

	var updated bool
	for _, root := range missing {
		for pkg, archive := range closures[root] {
			if _, exists := linkConfig.PackageFile[pkg]; exists {
				continue
			}
			logger.DebugContext(ctx, "Adding rule-added package to link importcfg", "package", pkg, "archive", archive)
			linkConfig.PackageFile[pkg] = archive
			updated = true
		}
	}
	return updated, nil
}

// lookup fills closures and failed from the memo and returns the roots the
// memo cannot answer.
func (lr *linkResolution) lookup(
	roots []string,
	linkConfig *imports.ImportConfig,
	closures map[string]map[string]string,
	failed map[string]error,
) []string {
	var misses []string
	for _, root := range roots {
		closure, failure, ok := lr.memo.Lookup(root, linkConfig.PackageFile)
		switch {
		case !ok:
			misses = append(misses, root)
			continue
		case failure != "":
			failed[root] = ex.New(failure)
		default:
			closures[root] = closure
		}
		lr.memoHits++
	}
	return misses
}

// resolveMisses resolves the roots the memo could not answer with one nested
// go list, under the memo's single-flight lock so concurrent links of the
// session resolve each root once, and stores the results.
func (lr *linkResolution) resolveMisses(
	ctx context.Context,
	misses []string,
	linkConfig *imports.ImportConfig,
	closures map[string]map[string]string,
	failed map[string]error,
) error {
	release, err := lr.memo.Lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	// Another link may have resolved them while this one waited.
	misses = lr.lookup(misses, linkConfig, closures, failed)
	if len(misses) == 0 {
		return nil
	}
	resolved, resolveFailed, err := lr.resolveBatch(ctx, misses)
	if err != nil {
		return err
	}
	for _, root := range misses {
		if loadErr, bad := resolveFailed[root]; bad {
			failed[root] = loadErr
			// A failure that may not repeat is not stored, so a later link
			// resolves the root again; this link still skips it.
			if pkgload.IsDeterministicLoadFailure(loadErr) {
				lr.memo.Store(root, nil, loadErr)
			}
			continue
		}
		if closure, ok := resolved[root]; ok {
			closures[root] = closure
			lr.memo.Store(root, closure, nil)
		}
	}
	return nil
}

// resolveBatch runs one nested go list for the roots. When that load fails as
// a whole, as it does when go list cannot resolve one root's module (for
// example "updates to go.mod needed") and so returns no packages for any of
// them, it splits the roots in two halves and resolves each half the same
// way. A root whose load fails alone lands in the failed map, so one
// unresolvable candidate does not fail the whole link, including when it is
// the only root left after the others are memoized. Splitting costs about two
// loads per halving for each failing root, instead of one load per root.
// An error is returned when the context is done, and when a load fails with
// an error that is not a candidate load failure, which aborts the link.
func (lr *linkResolution) resolveBatch(
	ctx context.Context,
	roots []string,
) (map[string]map[string]string, map[string]error, error) {
	var res linkResolveResult
	err := session.WithLoadSlot(ctx, func(ctx context.Context) error {
		var loadErr error
		res, loadErr = lr.resolve(ctx, roots, lr.buildFlags...)
		return loadErr
	})
	lr.memoHits += res.cacheHits
	lr.goListCalls += res.goListCalls
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, ctxErr
	}
	if err == nil {
		return res.closures, res.failed, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		!pkgload.IsLoadFailure(err) {
		return nil, nil, err
	}
	if len(roots) == 1 {
		return nil, map[string]error{roots[0]: err}, nil
	}

	resolved := make(map[string]map[string]string, len(roots))
	resolveFailed := make(map[string]error)
	const halves = 2
	mid := len(roots) / halves
	for _, half := range [][]string{roots[:mid], roots[mid:]} {
		one, oneFailed, halfErr := lr.resolveBatch(ctx, half)
		if halfErr != nil {
			return nil, nil, halfErr
		}
		maps.Copy(resolved, one)
		maps.Copy(resolveFailed, oneFailed)
	}
	return resolved, resolveFailed, nil
}

// linkRuleImports holds the rule-added import candidates of one link,
// parsed once: matched.json's rule sets with the imports each of them can
// add to its target package's compile, plus the names a main rule set's
// rules give the linked binary. Every recovery pass filters the result
// against the importcfg it runs with, so an extra pass pays only the
// missing-check and the nested load, never the matched.json read, the
// unmarshal, and the add_file source parses again.
type linkRuleImports struct {
	// binary is the name go gives the binary the link builds; empty when
	// the command names no output.
	binary string
	// namedBinary reports whether some main rule set names binary.
	namedBinary bool
	// sets holds one entry per rule set in matched.json.
	sets []linkRuleSet
}

// linkRuleSet is one rule set's parsed contribution to a link.
type linkRuleSet struct {
	// modulePath is the package the set instrumented; "main" for every
	// main package, which all compile with -p main.
	modulePath string
	// imports are the paths the set's rules can add to its target's
	// compile: the imports the rules declare plus those of the add_file
	// sources they insert.
	imports map[string]struct{}
	// dirs are the names of the source directories the set's rules name
	// as their targets; only a main set names the linked binary this way.
	dirs map[string]struct{}
}

// parseLinkRuleImports reads matched.json, which setup wrote before the
// build, and collects the import paths instrumentation rules can add to a
// package's compile: the imports every rule declares, plus the imports of
// the source files add_file rules insert. The answer never depends on a
// compile running, which is what keeps a warm build cache recoverable.
func parseLinkRuleImports(ctx context.Context, linkArgs []string) *linkRuleImports {
	logger := util.LoggerFromContext(ctx)

	content, err := os.ReadFile(util.GetMatchedRuleFile())
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logger.WarnContext(ctx, "failed to read matched rules for link imports", "error", err)
		}
		return &linkRuleImports{}
	}
	var sets []*rule.InstRuleSet
	if err = json.Unmarshal(content, &sets); err != nil {
		logger.WarnContext(ctx, "failed to parse matched rules for link imports", "error", err)
		return &linkRuleImports{}
	}

	// The same constraint context the compile phase applies: build.Default
	// with the tags the user passed to the build, so add_file sources the
	// active constraints exclude are skipped exactly as the compile skips
	// them. See instrumentPhase.getBuildContext.
	bctx := build.Default
	bctx.BuildTags = util.ActiveBuildTags()

	parsed := &linkRuleImports{binary: linkedBinaryName(linkArgs)}
	for _, set := range sets {
		entry := linkRuleSet{modulePath: set.ModulePath}
		entry.imports = make(map[string]struct{})
		collectRuleSetImports(ctx, &bctx, entry.imports, set)
		if set.ModulePath == "main" {
			entry.dirs = mainSetPackageDirs(set)
			if _, named := entry.dirs[parsed.binary]; named {
				parsed.namedBinary = true
			}
		}
		parsed.sets = append(parsed.sets, entry)
	}
	return parsed
}

// candidates returns the rule-added imports of the rule sets whose target
// packages take part in the link described by linkConfig: a link importcfg
// lists every package the binary links, so the imports of another binary's
// rules are never resolved for this one. Main packages are the exception:
// no link importcfg lists the path "main", so a main set is kept by the
// binary name below instead. The result stays a superset of what the link
// needs: a rule can declare an import the build never uses, and
// resolveRuleAddedImports skips unresolvable candidates.
func (l *linkRuleImports) candidates(linkConfig *imports.ImportConfig) map[string]struct{} {
	paths := make(map[string]struct{})
	for _, set := range l.sets {
		if _, linked := linkConfig.PackageFile[set.modulePath]; linked {
			maps.Copy(paths, set.imports)
			continue
		}
		if set.modulePath != "main" {
			// The target package takes no part in this link: another binary's
			// rules, or a package this build never compiled.
			continue
		}
		// Every main package compiles with -p main, so its rule set carries
		// the path "main", which no link importcfg lists; the importcfg
		// names the linked root by its import path instead.

		// The link -o output name closes that gap: go names a binary after the
		// last element of its main package's import path, with a ".test" suffix
		// for test binaries, and that element is also the directory the set's
		// matched rules name. Keep only the sets of the linked binary. A set
		// that names no source, such as one with only file rules or the
		// generated test main's, applies to every main package, so it stays.
		// When no set names the binary, the -o name is custom or names a
		// package whose directory differs from the last element of its import
		// path, and every main set stays so recovery never drops an import the
		// link needs.
		if l.namedBinary && len(set.dirs) > 0 {
			if _, named := set.dirs[l.binary]; !named {
				continue
			}
		}
		maps.Copy(paths, set.imports)
	}
	return paths
}

// collectRuleSetImports adds to paths every import a rule set can add to
// its target package's compile: the imports each rule declares, plus the
// imports of the source files the set's add_file rules insert.
func collectRuleSetImports(
	ctx context.Context,
	bctx *build.Context,
	paths map[string]struct{},
	set *rule.InstRuleSet,
) {
	addImportsOf(paths, set.RawRules)
	addImportsOf(paths, set.FuncRules)
	addImportsOf(paths, set.StructRules)
	addImportsOf(paths, set.CallRules)
	addImportsOf(paths, set.LitRules)
	addImportsOf(paths, set.DirectiveRules)
	addImportsOf(paths, set.DeclRules)
	for _, fileRule := range set.FileRules {
		for _, path := range fileRuleImports(ctx, bctx, fileRule) {
			paths[path] = struct{}{}
		}
	}
}

// linkedBinaryName returns the name go gives the binary a link builds: the
// base of the link -o value with the ".exe" suffix Windows adds and the
// ".test" suffix go appends to test binaries removed. go derives the name
// from the last element of the linked main package's import path. An empty
// result means the command names no output.
func linkedBinaryName(linkArgs []string) string {
	out := util.FindFlagValue(linkArgs, "-o")
	if out == "" {
		return ""
	}
	name := strings.TrimSuffix(filepath.Base(out), ".exe")
	return strings.TrimSuffix(name, ".test")
}

// mainSetPackageDirs returns the names of the directories a main rule set's
// rules name as their target's source files. Setup keys every precisely
// matched rule by its target package's source file, so the directory of
// those files is the main package the set instrumented. A set that names no
// source, such as one with only file rules, applies to every main package
// and yields no name.
func mainSetPackageDirs(set *rule.InstRuleSet) map[string]struct{} {
	dirs := make(map[string]struct{})
	addSourceDirs(dirs, set.RawRules)
	addSourceDirs(dirs, set.FuncRules)
	addSourceDirs(dirs, set.StructRules)
	addSourceDirs(dirs, set.CallRules)
	addSourceDirs(dirs, set.LitRules)
	addSourceDirs(dirs, set.DirectiveRules)
	addSourceDirs(dirs, set.DeclRules)
	return dirs
}

// addSourceDirs adds to dirs the directory name of every file a file-keyed
// rule map keys its rules by.
func addSourceDirs[T any](dirs map[string]struct{}, rules map[string][]T) {
	for file := range rules {
		dirs[filepath.Base(filepath.Dir(file))] = struct{}{}
	}
}

// addImportsOf adds the declared imports of every rule in a file-keyed rule
// map. It is generic because every rule kind embeds InstBaseRule and promotes
// its Base accessor.
func addImportsOf[T interface{ Base() *rule.InstBaseRule }](
	paths map[string]struct{},
	rules map[string][]T,
) {
	for _, fileRules := range rules {
		for _, r := range fileRules {
			for _, path := range r.Base().Imports {
				paths[path] = struct{}{}
			}
		}
	}
}

// fileRuleImports returns the import paths an add_file rule's source declares.
// The source joins a target package's compile only through toolexec, so its
// imports are as invisible to go's build graph as the imports rules declare.
// The source must satisfy the active build constraints, the same check the
// compile applies: a source the constraints exclude is never added to a
// compile, so its imports are not candidates either. An "ignore" tag counts
// as satisfied, because otelc compiles files ordinary builds ignore.
func fileRuleImports(ctx context.Context, bctx *build.Context, fileRule *rule.InstFileRule) []string {
	if fileRule.Path != util.InternalPath && fileRule.ResolvedPath == "" {
		return nil
	}
	paths, err := imports.FileRuleImports(bctx, fileRule)
	if err != nil {
		util.LoggerFromContext(ctx).WarnContext(ctx,
			"failed to scan add_file rule source for link imports", "file", fileRule.File, "error", err)
	}
	return paths
}

const vetToolName = "vet"

func interceptVet(ctx context.Context, args []string) ([]string, error) {
	if len(args) == 0 {
		return args, nil
	}

	configPath := args[len(args)-1]
	if filepath.Base(configPath) != "vet.cfg" {
		util.LoggerFromContext(ctx).DebugContext(
			ctx,
			"vet invocation missing expected vet.cfg argument",
			"args",
			args,
		)
		return args, nil
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, ex.Wrapf(err, "reading vet config")
	}

	var config map[string]json.RawMessage
	if err = json.Unmarshal(data, &config); err != nil {
		return nil, ex.Wrapf(err, "parsing vet config")
	}

	// A config without GoFiles has no source list to rewrite, so leave the
	// command alone rather than failing the build. Indexing a missing key
	// yields a nil RawMessage, which Unmarshal reports as malformed JSON.
	raw, ok := config["GoFiles"]
	if !ok {
		return args, nil
	}

	var goFiles []string
	if err = json.Unmarshal(raw, &goFiles); err != nil {
		return nil, ex.Wrapf(err, "parsing GoFiles from vet config")
	}

	var updated bool
	for i, file := range goFiles {
		if !isGeneratedSource(file) {
			continue
		}
		vetFile := generatedVetSourcePath(file)
		if _, statErr := os.Stat(vetFile); statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			return nil, ex.Wrapf(statErr, "checking preserved generated source")
		}
		goFiles[i] = vetFile
		updated = true
	}
	if !updated {
		return args, nil
	}

	config["GoFiles"], err = json.Marshal(goFiles)
	if err != nil {
		return nil, ex.Wrapf(err, "encoding GoFiles for vet config")
	}
	data, err = json.Marshal(config)
	if err != nil {
		return nil, ex.Wrapf(err, "encoding vet config")
	}
	if err = os.WriteFile(configPath, data, 0o600); err != nil {
		return nil, ex.Wrapf(err, "writing vet config")
	}

	return args, nil
}

const (
	coverToolName         = "cover"
	otelcRuntimeCoverFile = "otelc.runtime.cover.go"
)

func interceptCover(ctx context.Context, args []string) ([]string, error) {
	rewritten, err := skipRuntimeFileInCover(args)
	if err != nil {
		util.LoggerFromContext(ctx).DebugContext(ctx,
			"running cover unchanged", "args", args, "error", err)
		return args, nil
	}
	return rewritten, nil
}

func skipRuntimeFileInCover(args []string) ([]string, error) {
	if !slices.ContainsFunc(args[1:], isOtelcRuntimeFile) {
		return args, nil
	}
	listFlag := -1
	i := 1
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		switch args[i] {
		case "-pkgcfg", "-mode", "-var", "-outfilelist":
		default:
			return nil, ex.Newf("unexpected cover flag %q", args[i])
		}
		if i+1 >= len(args) {
			return nil, ex.Newf("cover flag %q has no value", args[i])
		}
		if args[i] == "-outfilelist" {
			listFlag = i + 1
		}
		i += 2
	}
	inputs := args[i:]
	if listFlag < 0 {
		return nil, ex.New("cover command has no -outfilelist flag")
	}
	if len(inputs) == 1 {
		return nil, ex.New("otelc runtime file is the only cover input")
	}

	listPath := args[listFlag]
	data, err := os.ReadFile(listPath)
	if err != nil {
		return nil, ex.Wrapf(err, "reading cover output list")
	}
	outputs := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(outputs) != len(inputs)+1 {
		return nil, ex.Newf("cover output list has %d entries for %d inputs", len(outputs), len(inputs))
	}

	keptInputs := make([]string, 0, len(inputs)-1)
	keptOutputs := slices.Clone(outputs[:1])
	for k, input := range inputs {
		output := outputs[k+1]
		if !isOtelcRuntimeFile(input) {
			keptInputs = append(keptInputs, input)
			keptOutputs = append(keptOutputs, output)
			continue
		}
		if filepath.Base(output) != otelcRuntimeCoverFile {
			return nil, ex.Newf("unexpected cover output %q for %q", output, input)
		}
		src, readErr := os.ReadFile(input)
		if readErr != nil {
			return nil, ex.Wrapf(readErr, "reading %s", input)
		}
		content := append([]byte("//line "+input+":1:1\n"), src...)
		if writeErr := util.WriteFileAtomic(output, content); writeErr != nil {
			return nil, ex.Wrapf(writeErr, "writing %s", output)
		}
	}

	newListPath := filepath.Join(filepath.Dir(listPath), "otelc."+filepath.Base(listPath))
	newList := strings.Join(keptOutputs, "\n") + "\n"
	if err = util.WriteFileAtomic(newListPath, []byte(newList)); err != nil {
		return nil, ex.Wrapf(err, "writing cover output list")
	}

	rewritten := slices.Clone(args[:i])
	rewritten[listFlag] = newListPath
	return append(rewritten, keptInputs...), nil
}

func isOtelcRuntimeFile(path string) bool {
	return filepath.Base(path) == util.OtelcRuntimeFile
}

func isGeneratedSource(path string) bool {
	return strings.HasSuffix(path, ".cgo1.go") || strings.HasSuffix(path, ".cover.go")
}

func generatedVetSourcePath(path string) string {
	if strings.HasSuffix(path, ".cgo1.go") {
		return cgoVetSourcePath(path)
	}
	return strings.TrimSuffix(path, ".go") + ".otelc.vet.go"
}

func cgoVetSourcePath(path string) string {
	return strings.TrimSuffix(path, ".cgo1.go") + ".otelc.vet.go"
}

// toolVersionLine appends an otelc marker to a `tool -V=full` line so the tool
// ID (and every build cache key derived from it) differs from a plain build.
// The rules hash is included so editing the config invalidates cached
// artifacts too. For devel toolchains, Go uses only the content ID in the
// trailing `buildID=...` field, so append the marker to that field's value.
func toolVersionLine(line, rulesHash, identity string) string {
	hasBuildID := strings.Contains(line, " buildID=")
	marker := "otelc@" + identity
	if rulesHash != "" {
		if hasBuildID {
			marker += "+" + rulesHash
		} else {
			marker += "/" + rulesHash
		}
	}
	if hasBuildID {
		return line + "+" + marker
	}
	return line + " " + marker
}

func rulesDigest(content []byte, tags []string, cgoEnabled bool, glsSource, injectedHash []byte) string {
	content = WithoutWorkDirPaths(content)
	// Build tags decide which add_file rule files apply, so a tagged build
	// must not reuse artifacts compiled without those tags.
	if len(tags) > 0 {
		content = append(content, "\ntags="+strings.Join(tags, ",")...)
	}
	content = append(content, "\ncgo="+strconv.FormatBool(cgoEnabled)...)
	// Internal file rules (runtime_gls.go) leave ResolvedPath empty so
	// matched.json stays work-dir independent; include the embedded GLS source
	// hash so edits to it still invalidate the build cache.
	glsSum := sha256.Sum256(glsSource)
	content = append(content, "\ngls="+hex.EncodeToString(glsSum[:])...)
	// go never sees the packages rules add, so their hash stands in. The
	// tool ID is shared by every compile, so an edit to one injected
	// package rebuilds the whole instrumented build, not only the
	// packages that import it. Missing an edit would put stale code in
	// the binary, so the coarser invalidation is the accepted cost.
	if len(injectedHash) > 0 {
		content = append(content, "\ninjected="+string(injectedHash)...)
	}
	return util.ShortSHA256(content)
}

// markedToolVersion turns a tool's raw `-V=full` output into the line otelc
// reports in its place: the version with an otelc marker, plus the current
// rules digest when one exists.
func markedToolVersion(ctx context.Context, rawOutput, identity string) string {
	return toolVersionLine(strings.TrimSpace(rawOutput), RulesDigestWithContext(ctx), identity)
}

// readTrustedRulesDigest validates the stored digest and its optional matched.json binding.
// Paired with setup.writeRulesDigest: "<digest> <matched-sha256-prefix>".
func readTrustedRulesDigest(readMatched func() ([]byte, error)) string {
	raw, err := os.ReadFile(util.GetRulesDigestFile())
	if err != nil {
		return ""
	}
	const boundDigestFields = 2
	fields := strings.Fields(string(raw))
	switch len(fields) {
	case 1:
		if len(fields[0]) == 16 && isLowerHex(fields[0]) {
			return fields[0]
		}
	case boundDigestFields:
		mBytes, mErr := readMatched()
		if mErr != nil {
			return ""
		}
		if len(fields[0]) == 16 && isLowerHex(fields[0]) && util.ShortSHA256(mBytes) == fields[1] {
			return fields[0]
		}
	}
	return ""
}

// RulesDigest returns the build server's digest, with disk fallback.
// The digest identifies the rules and build inputs in tool IDs and export memos.
// RulesDigestFromDisk validates the stored digest or hashes the setup artifacts.
func RulesDigest() string {
	return RulesDigestWithContext(context.Background())
}

// RulesDigestWithContext is RulesDigest with an explicit context for the
// build server lookup.
func RulesDigestWithContext(ctx context.Context) string {
	if client := buildserver.ClientFromContext(ctx); client != nil {
		id, err := client.ToolID(ctx)
		if err == nil {
			return id
		}
		util.LoggerFromContext(ctx).
			DebugContext(ctx, "build server tool ID lookup failed; falling back to disk", "error", err)
	}
	return RulesDigestFromDisk()
}

// RulesDigestFromDisk reads the rules digest directly from the invocation
// directory, bypassing any inherited build server.
func RulesDigestFromDisk() string {
	return RulesDigestFromDiskForFlags(util.GetBuildFlags())
}

// RulesDigestFromDiskForFlags reads the rules digest directly from the
// invocation directory using buildFlags (combined with GOFLAGS) to compute the
// effective build tags. Callers outside a toolexec subprocess (where
// OTELC_BUILD_FLAGS is only in the child env) use this so their ToolID matches
// a disk-fallback toolexec process identically.
func RulesDigestFromDiskForFlags(buildFlags []string) string {
	tags := slices.Clone(util.UserBuildTags(util.SplitGoflags(os.Getenv("GOFLAGS")), buildFlags))
	slices.Sort(tags)
	tags = slices.Compact(tags)
	var content []byte
	var matchedErr error
	matchedLoaded := false
	readMatched := func() ([]byte, error) {
		if !matchedLoaded {
			content, matchedErr = os.ReadFile(util.GetMatchedRuleFile())
			matchedLoaded = true
		}
		return content, matchedErr
	}

	if trusted := readTrustedRulesDigest(readMatched); trusted != "" {
		if len(tags) > 0 {
			return util.ShortSHA256([]byte(trusted + "\ntags=" + strings.Join(tags, ",")))
		}
		return trusted
	}
	mBytes, mErr := readMatched()
	if mErr != nil {
		return ""
	}
	var injected []byte
	if inj, injErr := os.ReadFile(util.GetInjectedHashFile()); injErr == nil {
		injected = inj
	}
	return rulesDigest(mBytes, tags, build.Default.CgoEnabled, toolruntime.RuntimeGLSSource, injected)
}

// WithoutWorkDirPaths gives invocation-owned files stable names in cache
// identities. File contents are hashed separately; only their temporary root
// is ignored. Include the separator so similarly named user paths stay intact.
// Normalize JSON-escaped paths too, since Windows paths are escaped in rules.
func WithoutWorkDirPaths(content []byte) []byte {
	dir := util.GetInvocationDir() + string(filepath.Separator)
	placeholder := []byte("<otelc-build>/")
	escaped, err := json.Marshal(dir)
	if err == nil {
		content = bytes.ReplaceAll(content, escaped[1:len(escaped)-1], placeholder)
	}
	return bytes.ReplaceAll(content, []byte(dir), placeholder)
}

// interceptToolVersion handles the `tool -V=full` probe go uses to compute
// tool IDs, printing the tool's own version line with an otelc marker added.
func interceptToolVersion(ctx context.Context, args []string) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // args come from the go toolchain
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return ex.Wrapf(err, "running %v", args)
	}

	identity, err := OtelcIdentity(executablePath)
	if err != nil {
		return err
	}
	var line string
	if isBareToolexec() {
		digest, digestErr := bareRulesDigest(ctx)
		if digestErr != nil {
			return digestErr
		}
		line = toolVersionLine(strings.TrimSpace(string(out)), digest, identity)
	} else {
		line = markedToolVersion(ctx, string(out), identity)
	}
	// The line goes to stdout: it is the answer go itself is waiting for.
	_, err = os.Stdout.WriteString(line + "\n")
	if err != nil {
		return ex.Wrapf(err, "writing tool version")
	}
	return nil
}

// Toolexec is the entry point of the toolexec command. It intercepts all the
// commands(link, compile, asm, etc) during build process. Our responsibility is
// to find out the compile command we are interested in and run it with the
// instrumented code, and ensure the link command has all necessary dependencies.
// nested (see EnvOtelcNestedToolexec) means this runs inside a go command
// another otelc spawned, such as the `go list -export` that resolves an import
// a rule added. Those invocations instrument compiles and run every other
// command unchanged.
func Toolexec(ctx context.Context, args []string, nested bool) error {
	if len(args) == 0 {
		return ex.New("no tool command specified")
	}

	// Use slice-based detection to correctly handle tool paths with spaces
	// (common on Windows, e.g., "C:\Program Files\Go\pkg\tool\...")

	// go derives each tool's ID (an input to every build cache key) from
	// `tool -V=full` run through toolexec. Answer it with an otelc marker
	// appended so instrumented artifacts never share cache entries with plain
	// builds; instrumentation changes compile output without changing any
	// input go hashes.
	if len(args) == 2 && args[1] == "-V=full" { //nolint:gosec // false positive: args[1] is guarded by len(args) == 2
		return interceptToolVersion(ctx, args)
	}

	// A nested build answers `-V=full` the same way as the outer one, so both
	// share cache keys, and it must compile the same instrumented output: a
	// plain compile there would be stored under the key of the instrumented
	// one, and a package compiled against it would not match the archive the
	// outer build links. A cycle of added imports would nest forever, and
	// enterNestedResolution stops it.
	var err error
	switch {
	case !nested:
		args, err = interceptToolCommand(ctx, args)
	case util.IsCompileCommandWithArgs(args):
		args, err = interceptCompileWithNested(ctx, args, true)
	}
	if err != nil {
		return err
	}

	// Run the command
	if !util.StatsEnabled() {
		return util.WrapExitCode(util.RunCmd(ctx, args...))
	}
	tool := filepath.Base(args[0])
	pkg := util.FindFlagValue(args, "-p")
	start := time.Now()
	err = util.RunCmd(ctx, args...)
	elapsed := time.Since(start)
	util.LoggerFromContext(ctx).InfoContext(ctx, "toolexec stats",
		"tool", tool,
		"package", pkg,
		"duration", elapsed,
	)
	return util.WrapExitCode(err)
}

// interceptToolCommand rewrites the compile, link, vet, and cover commands otelc
// cares about; every other tool invocation is returned unchanged.
func interceptToolCommand(ctx context.Context, args []string) ([]string, error) {
	// Intercept compile commands for instrumentation
	if util.IsCompileCommandWithArgs(args) {
		return interceptCompile(ctx, args)
	}
	// Intercept link commands to update importcfg with added dependencies
	if util.IsLinkCommandWithArgs(args) {
		return interceptLink(ctx, args)
	}
	if len(args) > 0 && strings.TrimSuffix(filepath.Base(args[0]), ".exe") == vetToolName {
		return interceptVet(ctx, args)
	}
	if len(args) > 0 && strings.TrimSuffix(filepath.Base(args[0]), ".exe") == coverToolName {
		return interceptCover(ctx, args)
	}
	return args, nil
}

// nestedToolexecGoflagsToken builds the GOFLAGS-safe -toolexec token for
// execPath. Split out from EnableNestedToolexec so the error paths (only
// reachable when execPath itself contains quote characters) are testable
// without depending on os.Executable.
func nestedToolexecGoflagsToken(execPath string) (string, error) {
	// Quoted twice on purpose: the inner quote keeps a spaced path intact when
	// cmd/go splits the -toolexec value, the outer one keeps the whole flag a
	// single token when cmd/go splits GOFLAGS.
	innerFlag, err := util.BuildToolexecFlag(execPath)
	if err != nil {
		// BuildToolexecFlag's own error is already stackful and already names
		// execPath, so there is nothing to add here; see #1231.
		return "", err
	}
	toolexecFlag, err := util.QuoteGoflagsToken(innerFlag)
	if err != nil {
		// Reachable whenever the finished flag holds both quote characters:
		// the inner quoting supplies one kind to keep a spaced path together,
		// and a quote already in execPath supplies the other. GOFLAGS is split
		// by cmd/internal/quoted.Split, which has no escape syntax, so such a
		// token simply cannot be represented there.
		return "", ex.Wrapf(err, "otelc's own path %q cannot be passed to nested "+
			"go commands through GOFLAGS, because quoting it there would need "+
			"both quote characters and GOFLAGS has no way to escape either; "+
			"reinstall otelc under a path without quote characters", execPath)
	}
	return toolexecFlag, nil
}

// executablePath resolves the path to the current executable. It is a variable
// so tests can simulate paths that trigger quoting errors.
//
//nolint:gochecknoglobals // test seam
var executablePath = os.Executable

// NestedToolexecGoflags returns the GOFLAGS value needed by nested go commands
// (such as `go list -export`) so they run through execPath as -toolexec and
// strip unpatterned -gcflags.
func NestedToolexecGoflags(execPath, currentGoflags string) (string, error) {
	toolexecFlag, err := nestedToolexecGoflagsToken(execPath)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(util.StripUnpatternedGcflagsFromGoflags(currentGoflags) + " " + toolexecFlag), nil
}

// EnableNestedToolexec sets GOFLAGS so nested go commands run through this
// executable in nested mode and share the build's cache keys.
// The build server configures its own environment through setup.nestedResolveEnv.
// Only the real otelc binary can call this function because nested commands
// execute the path from os.Executable.
//
// A -gcflags value without a package pattern applies only to a go command's
// command-line packages. The outer build applied it to its targets, whereas
// nested `go list -export` targets the added import, so strip such values here.
//
// Nested mode assumes its go commands are `go list -export` spawned from
// updateImportConfig or exportDataFiles: those run compile (instrumented),
// asm, cgo, pack, and from Go 1.28 export (passed through), and answer
// -V=full probes, but never link or vet. A new go command spawned
// during the instrumentation phase must be audited for the tools it runs
// before it can rely on nested mode.
func EnableNestedToolexec() error {
	execPath, err := executablePath()
	if err != nil {
		return ex.Wrapf(err, "resolving otelc executable path")
	}
	goflags, err := NestedToolexecGoflags(execPath, os.Getenv("GOFLAGS"))
	if err != nil {
		return err
	}
	if err = os.Setenv("GOFLAGS", goflags); err != nil {
		return ex.Wrapf(err, "setting GOFLAGS for nested go commands")
	}
	if err = os.Setenv(util.EnvOtelcNestedToolexec, "1"); err != nil {
		return ex.Wrapf(err, "setting %s", util.EnvOtelcNestedToolexec)
	}
	return nil
}

func isLowerHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
