// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"fmt"
	goversion "go/version"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

type goflagsModfileKey struct{}

// ContextWithGoflagsModfile records the -modfile value that otelc removed from
// GOFLAGS (see util.StripModfileFromGoflags).
func ContextWithGoflagsModfile(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, goflagsModfileKey{}, path)
}

// WithGoflagsModfile returns args with the -modfile that GOFLAGS set. It comes
// ahead of the user's flags, so a -modfile there still wins, as it does over
// GOFLAGS.
func WithGoflagsModfile(ctx context.Context, args []string) []string {
	path, _ := ctx.Value(goflagsModfileKey{}).(string)
	if path == "" {
		return args
	}
	return addBuildFlags(args, flagModfile+"="+path)
}

type goflagsToolexecKey struct{}

type goflagsToolexec struct {
	value        string
	missingValue bool
}

func ContextWithGoflagsToolexec(ctx context.Context, value string, missingValue bool) context.Context {
	return context.WithValue(ctx, goflagsToolexecKey{}, goflagsToolexec{value: value, missingValue: missingValue})
}

func GoflagsToolexecFromContext(ctx context.Context) (string, bool) {
	toolexec, _ := ctx.Value(goflagsToolexecKey{}).(goflagsToolexec)
	return toolexec.value, toolexec.missingValue
}

type modfileKey struct{}

// contextWithModfile records the build's -modfile, resolved against its -C
// directory. The last flag wins, and an empty value selects go.mod again.
func contextWithModfile(ctx context.Context, subcommand string, args []string) (context.Context, error) {
	path := ""
	for _, a := range classifyArgs(subcommand, args) {
		if a.FlagName == flagModfile && ((a.Kind == ArgBuildFlag && a.HasValue) || a.Kind == ArgBuildFlagValue) {
			path = a.Value
		}
	}
	if path != "" && !filepath.IsAbs(path) {
		dir, err := resolveChangeDir(buildDir(subcommand, args))
		if err != nil {
			return nil, err
		}
		path = filepath.Join(dir, path)
	}
	return context.WithValue(ctx, modfileKey{}, path), nil
}

// resolveChangeDir returns the absolute path for chdir, or the current directory if chdir is empty.
func resolveChangeDir(chdir string) (string, error) {
	if chdir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", ex.Wrapf(err, "getting the build directory")
		}
		return wd, nil
	}
	abs, err := filepath.Abs(chdir)
	if err != nil {
		return "", ex.Wrapf(err, "resolving -C directory %s", chdir)
	}
	return abs, nil
}

// modfileFlag returns the -modfile flag for a go command that setup runs. The
// value is empty, which selects go.mod, when the build sets none or the command
// is for another module than the main one.
func modfileFlag(ctx context.Context, mainModule bool) string {
	path, _ := ctx.Value(modfileKey{}).(string)
	if !mainModule {
		path = ""
	}
	return flagModfile + "=" + path
}

// modFilePath returns the -modfile path when the build sets one, moduleDir/go.mod otherwise.
func modFilePath(ctx context.Context, moduleDir string) string {
	if path, _ := ctx.Value(modfileKey{}).(string); path != "" {
		return path
	}
	return filepath.Join(moduleDir, goModFileName)
}

// sumFilePath returns the go.sum of modFilePath, named the way the go command names it.
func sumFilePath(ctx context.Context, moduleDir string) string {
	return strings.TrimSuffix(modFilePath(ctx, moduleDir), ".mod") + ".sum"
}

func parseGoMod(gomod string) (*modfile.File, error) {
	data, err := os.ReadFile(gomod)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to read go.mod file")
	}
	modFile, err := modfile.Parse(gomod, data, nil)
	if err != nil {
		return nil, ex.Wrapf(err, "failed to parse go.mod file")
	}
	return modFile, nil
}

func writeGoMod(gomod string, modfile *modfile.File) error {
	data, err := modfile.Format()
	if err != nil {
		return ex.Wrapf(err, "failed to format go.mod file")
	}
	const perm = 0o644
	return util.WriteFileAtomic(gomod, data, perm)
}

// maxTidyRetries bounds how many times runModTidy requires inner modules and
// runs go mod tidy again. A retry can report packages the previous run could
// not reach, such as the imports of a package in a module it just required.
const maxTidyRetries = 5

// runModTidy runs go mod tidy in moduleDir. When tidy fails because packages
// are found in two modules, one inside the other, it requires the inner module
// at the version tidy reports and runs tidy again. See requireInnerModules.
// When tidy still fails, go.mod is left as it was before the first run.
//
// Tidy runs as it does without this handling, printing to os.Stderr. Only
// after it fails does runModTidy run it again to read its errors.
func runModTidy(ctx context.Context, moduleDir string) error {
	goModFile := modFilePath(ctx, moduleDir)
	beforeGoVersion := ""
	if mf, parseErr := parseGoMod(goModFile); parseErr == nil {
		if mf.Go != nil {
			beforeGoVersion = mf.Go.Version
		} else {
			// A go.mod without a go directive defaults to Go 1.16.
			beforeGoVersion = "1.16"
		}
	}
	// original is go.mod before the first edit, nil until then.
	var original []byte
	// added are the modules runModTidy required, and requiredAll the
	// path@version of each requirement it wrote.
	added := make(map[string]bool)
	var requiredAll []string
	giveUp := func(err error) error {
		return restoreGoMod(os.Stderr, goModFile, original, requiredAll, err)
	}
	for retry := 0; ; retry++ {
		err := util.RunCmdInDir(ctx, moduleDir, "go", "mod", "tidy", modfileFlag(ctx, true))
		if err == nil {
			return preserveGodebugDefaults(ctx, goModFile, beforeGoVersion)
		}
		if ctx.Err() != nil || retry == maxTidyRetries {
			return giveUp(err)
		}
		output, rerunErr := tidyErrors(ctx, moduleDir)
		if rerunErr == nil {
			return preserveGodebugDefaults(ctx, goModFile, beforeGoVersion)
		}
		if ctx.Err() != nil || len(innerAmbiguousModules(output)) == 0 {
			return giveUp(err)
		}
		before, readErr := os.ReadFile(goModFile)
		if readErr != nil {
			return giveUp(ex.Wrapf(err, "reading %s: %v", goModFile, readErr))
		}
		required, requireErr := requireInnerModules(goModFile, output, added)
		if original == nil && len(required) > 0 {
			original = before
		}
		requiredAll = append(requiredAll, required...)
		if requireErr != nil {
			return giveUp(ex.Wrapf(err, "requiring inner modules: %v", requireErr))
		}
		if len(required) == 0 {
			return giveUp(err)
		}
		// The errors of this run are already on stderr. Say that they are
		// handled.
		_, _ = fmt.Fprintf(os.Stderr, "Requiring %s for the ambiguous imports above and running go mod tidy again\n",
			strings.Join(required, ", "))
		util.LoggerFromContext(ctx).InfoContext(ctx,
			"go mod tidy found packages in more than one module; requiring the inner modules",
			"modules", required)
	}
}

// preserveGodebugDefaults writes "godebug default=go<beforeGoVersion>" when
// go mod tidy raised the module's go directive to 1.23 or newer and the
// module does not already declare a godebug default. This keeps runtime
// GODEBUG defaults (such as httpmuxgo121 and containermaxprocs) matching the
// module's original go line instead of silently flipping them (#2143).
func preserveGodebugDefaults(ctx context.Context, goModFile, beforeGoVersion string) error {
	if beforeGoVersion == "" {
		return nil
	}
	after, err := parseGoMod(goModFile)
	if err != nil || after.Go == nil {
		return err
	}
	beforeGo := "go" + beforeGoVersion
	afterGo := "go" + after.Go.Version
	if !goversion.IsValid(beforeGo) || goversion.Compare(afterGo, beforeGo) <= 0 {
		return nil
	}
	// "godebug default=" was introduced in Go 1.23.
	if goversion.Compare(afterGo, "go1.23") < 0 {
		return nil
	}
	for _, gd := range after.Godebug {
		if gd.Key == "default" {
			return nil
		}
	}
	if err = after.AddGodebug("default", beforeGo); err != nil {
		return ex.Wrapf(err, "adding godebug default=%s to %s", beforeGo, goModFile)
	}
	if err = writeGoMod(goModFile, after); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(os.Stderr, "Preserved GODEBUG defaults (godebug default=%s)\n", beforeGo)
	util.LoggerFromContext(ctx).InfoContext(ctx,
		"preserved GODEBUG defaults after go version bump",
		"default", beforeGo,
		"old", beforeGoVersion,
		"new", after.Go.Version)
	return nil
}

// tidyErrors runs go mod tidy in moduleDir again and returns what it prints to
// standard error, and its error. Tidy writes to a temporary file rather than
// a pipe, so a process it leaves running cannot hold up the build.
func tidyErrors(ctx context.Context, moduleDir string) (string, error) {
	f, err := os.CreateTemp("", "otelc-tidy-*.log")
	if err != nil {
		return "", ex.Wrap(err)
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}()
	runErr := util.RunCmdInDirWithStderr(ctx, moduleDir, f, "go", "mod", "tidy", modfileFlag(ctx, true))
	output, readErr := os.ReadFile(f.Name())
	if readErr != nil {
		return "", ex.Join(runErr, readErr)
	}
	return string(output), runErr
}

// restoreGoMod writes original back to goModFile when runModTidy edited it,
// and then tells w which requirements it took out. It returns err, with the
// write error added when the write fails.
func restoreGoMod(w io.Writer, goModFile string, original []byte, required []string, err error) error {
	if original == nil {
		return err
	}
	const perm = 0o644
	if writeErr := util.WriteFileAtomic(goModFile, original, perm); writeErr != nil {
		return ex.Wrapf(err, "restoring %s: %v", goModFile, writeErr)
	}
	_, _ = fmt.Fprintf(w, "go mod tidy still fails after requiring %s; go.mod is restored\n",
		strings.Join(required, ", "))
	return err
}

// innerModule is the module with the longest path among the modules go mod
// tidy found a package in: the module the package moved into.
type innerModule struct {
	version string
	// outer are the other modules the package was found in.
	outer []string
}

// innerAmbiguousModules reads the "ambiguous import" errors in the output of
// go mod tidy and returns the inner module of each package, by path. It skips
// a package when fewer than two modules are listed for it, or when a module
// is listed without a version, as the go command lists the main module. It
// also skips the check go mod tidy -compat makes for older Go versions, whose
// "ambiguous import" line names no importing package.
func innerAmbiguousModules(output string) map[string]innerModule {
	modules := make(map[string]innerModule)
	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		if !strings.Contains(lines[i], ": ambiguous import: found package ") ||
			!strings.HasSuffix(lines[i], " in multiple modules:") {
			continue
		}
		// The modules follow, one per line: "\t<path> <version> (<dir>)".
		var found []string
		versions := make(map[string]string)
		complete := true
		for i+1 < len(lines) && strings.HasPrefix(lines[i+1], "\t") {
			i++
			fields := strings.Fields(lines[i])
			if len(fields) < 3 || !strings.HasPrefix(fields[2], "(") || !semver.IsValid(fields[1]) {
				complete = false
				continue
			}
			found = append(found, fields[0])
			versions[fields[0]] = fields[1]
		}
		if !complete || len(found) < 2 {
			continue
		}
		slices.SortFunc(found, func(a, b string) int { return len(b) - len(a) })
		inner := modules[found[0]]
		inner.version = versions[found[0]]
		for _, outer := range found[1:] {
			if !slices.Contains(inner.outer, outer) {
				inner.outer = append(inner.outer, outer)
			}
		}
		modules[found[0]] = inner
	}
	return modules
}

// requireInnerModules requires in the go.mod at goModFile each inner module
// innerAmbiguousModules finds in tidyOutput, at the version listed, as
// indirect when go.mod does not require it yet. It returns the modules it
// required.
//
// go mod tidy looks for an imported package in the main module's requirements
// first, and searches the whole module graph only when none of them provides
// it. That search fails when the graph holds a module that still contains the
// package and a module the package later moved into, such as a
// google.golang.org/genproto from before googleapis/rpc became a module of its
// own, required by an old dependency of the app, and the googleapis/rpc the
// instrumentation needs. Requiring the module the package moved into, at the
// version the module graph already selects, lets tidy find the package there.
//
// It changes nothing for a package when go.mod requires one of the other
// modules, other than the modules in added: the app then gets the package from
// that module, and requiring the inner one too would make the import
// ambiguous. It also changes nothing when go.mod already requires the inner
// module at the version listed or later. added holds the modules required by
// earlier calls, and requireInnerModules adds the ones it requires.
func requireInnerModules(goModFile, tidyOutput string, added map[string]bool) ([]string, error) {
	inner := innerAmbiguousModules(tidyOutput)
	if len(inner) == 0 {
		return nil, nil
	}
	mf, err := parseGoMod(goModFile)
	if err != nil {
		return nil, err
	}
	requires := func(paths ...string) *modfile.Require {
		for _, req := range mf.Require {
			if slices.Contains(paths, req.Mod.Path) {
				return req
			}
		}
		return nil
	}
	// The modules the app requires itself, before this call adds any. A
	// module required for another package is not the app's choice: with
	// packages split over three nested modules, requiring the middle one
	// would otherwise keep the innermost one from being required.
	appRequires := make(map[string]bool)
	for _, req := range mf.Require {
		if !added[req.Mod.Path] {
			appRequires[req.Mod.Path] = true
		}
	}
	var required, newModules []string
	for _, path := range slices.Sorted(maps.Keys(inner)) {
		mod := inner[path]
		if slices.ContainsFunc(mod.outer, func(outer string) bool { return appRequires[outer] }) {
			continue
		}
		switch current := requires(path); {
		case current == nil:
			mf.AddNewRequire(path, mod.version, true)
			newModules = append(newModules, path)
		case semver.Compare(current.Mod.Version, mod.version) < 0:
			if err = mf.AddRequire(path, mod.version); err != nil {
				return nil, ex.Wrapf(err, "requiring %s@%s", path, mod.version)
			}
		default:
			continue
		}
		required = append(required, path+"@"+mod.version)
	}
	if len(required) == 0 {
		return nil, nil
	}
	if err = writeGoMod(goModFile, mf); err != nil {
		return nil, err
	}
	for _, path := range newModules {
		added[path] = true
	}
	return required, nil
}

// versionSnapshot records go directive and direct dep versions before tidy.
type versionSnapshot struct {
	goVersion string
	deps      map[string]string
}

func snapshotVersion(mf *modfile.File) versionSnapshot {
	snap := versionSnapshot{
		deps: make(map[string]string),
	}
	if mf.Go != nil {
		snap.goVersion = mf.Go.Version
	}
	for _, req := range mf.Require {
		if !req.Indirect {
			snap.deps[req.Mod.Path] = req.Mod.Version
		}
	}
	return snap
}

func warnVersion(ctx context.Context, goModPath string, before versionSnapshot) error {
	logger := util.LoggerFromContext(ctx)

	after, err := parseGoMod(goModPath)
	if err != nil {
		return ex.Wrapf(err, "unable to check for version bumps after go mod tidy")
	}

	// The notices go to stderr, like the go command's own diagnostics. Stdout
	// carries the output of the build, such as the JSON events of go test -json.
	//
	// Go directives use Go toolchain syntax ("1.21"), not module semver.
	if after.Go != nil && before.goVersion != "" {
		if goversion.Compare("go"+after.Go.Version, "go"+before.goVersion) > 0 {
			_, _ = fmt.Fprintf(os.Stderr, "Bumped go version (%s -> %s)\n", before.goVersion, after.Go.Version)
			logger.WarnContext(ctx, "bumped go version", "old", before.goVersion, "new", after.Go.Version)
		}
	}

	for _, req := range after.Require {
		if oldVer, tracked := before.deps[req.Mod.Path]; tracked {
			if semver.Compare(req.Mod.Version, oldVer) > 0 {
				_, _ = fmt.Fprintf(os.Stderr, "Bumped dependency %s (%s -> %s)\n",
					req.Mod.Path, oldVer, req.Mod.Version)
				logger.WarnContext(ctx, "bumped dependency",
					"module", req.Mod.Path,
					"old", oldVer,
					"new", req.Mod.Version)
			}
		}
	}
	return nil
}

func syncDeps(ctx context.Context, moduleDir string) error {
	goModFile := modFilePath(ctx, moduleDir)
	modfile, err := parseGoMod(goModFile)
	if err != nil {
		return err
	}

	before := snapshotVersion(modfile)

	// Run "go mod tidy" to sync the dependencies. We may have added new dependencies
	// to otel.instrumentation.go that need to be pinned.
	if err = runModTidy(ctx, moduleDir); err != nil {
		return ex.Wrapf(err, "running go mod tidy in %s", moduleDir)
	}

	// Compare after tidy because MVS may raise existing consumer versions.
	if err = warnVersion(ctx, goModFile, before); err != nil {
		return err
	}

	// Keep the file for debugging
	keepForDebug(ctx, goModFile, "")

	return nil
}

func syncVendor(ctx context.Context, moduleDir string) error {
	logger := util.LoggerFromContext(ctx)
	_, _ = fmt.Fprintf(
		os.Stderr,
		"Warning: running go mod vendor in %s; any manual edits in vendor/ will be overwritten\n",
		moduleDir,
	)
	logger.WarnContext(ctx, "running go mod vendor; manual edits in vendor/ will be overwritten", "dir", moduleDir)
	if err := util.RunCmdInDir(ctx, moduleDir, "go", "mod", "vendor"); err != nil {
		return ex.Wrapf(err, "running go mod vendor in %s", moduleDir)
	}
	return nil
}
