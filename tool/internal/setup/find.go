// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/mod/module"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/session"
	"go.opentelemetry.io/otelc/tool/util"
)

const maxBuildPlanBufferSize = 10 * 1024 * 1024 // 10MB

const (
	bannerBorder = "#"
	bannerPrefix = "# "
)

//nolint:gochecknoglobals // allows us to mock exec.CommandContext in tests
var execCommandContext = exec.CommandContext

type Dependency struct {
	ImportPath string
	Version    string
	Sources    []string
	CgoFiles   map[string]string
	// IsTest reports whether the compile is part of a test binary. It is read
	// from the compile command, because the generated _testmain.go does not
	// exist yet when the build plan is listed and so is not in Sources.
	IsTest bool

	MainImportPath string
}

func (d *Dependency) String() string {
	if d.Version == "" {
		return fmt.Sprintf("{%s: %v}", d.ImportPath, d.Sources)
	}
	return fmt.Sprintf("{%s@%s: %v}", d.ImportPath, d.Version, d.Sources)
}

func parsePackageBanner(previous, line string) (string, bool) {
	importPath, ok := strings.CutPrefix(line, bannerPrefix)
	if !ok || previous != bannerBorder {
		return "", false
	}
	importPath, _, _ = strings.Cut(importPath, " [")
	return importPath, true
}

// parseCdDir extracts the directory path from a "cd" command line.
func parseCdDir(line string) (string, bool) {
	const prefix = "cd "
	if !strings.HasPrefix(strings.ToLower(line), prefix) {
		return "", false
	}
	dir := strings.TrimSpace(line[len(prefix):])
	if dir == "" {
		return "", false
	}
	return dir, true
}

// findCommands scans the build plan log and returns relevant commands
// (package banners, cd, cgo, cover, and compile) for processing by findDeps.
func findCommands(buildPlanLog *os.File) ([]string, error) {
	scanner, err := util.NewFileScanner(buildPlanLog, maxBuildPlanBufferSize)
	if err != nil {
		return nil, err
	}

	var commands []string
	var previous string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if util.IsWindows() {
			line = strings.ReplaceAll(line, `\\`, `\`)
		}
		line = filepath.ToSlash(line)

		if importPath, ok := parsePackageBanner(previous, line); ok {
			commands = append(commands, bannerPrefix+importPath)
		}
		previous = line

		args := util.SplitCompileCmds(line)
		if _, ok := parseCdDir(line); ok || util.IsCgoCommand(line) ||
			util.IsCompileCommandWithArgs(args) || isCoverCommand(args) {
			commands = append(commands, line)
		}
	}
	if err = scanner.Err(); err != nil {
		return nil, ex.Wrapf(err, "failed to parse build plan log")
	}
	return commands, nil
}

// hasOutputFlag reports whether args already sets Go's -o output flag.
func hasOutputFlag(subcommand string, args []string) bool {
	for _, arg := range classifyArgs(subcommand, args) {
		if arg.Kind == ArgBuildFlag && arg.FlagName == "-o" {
			return true
		}
	}
	return false
}

// disableJSONOutput keeps the build plan on stderr as shell commands.
// Retain the flag position: removing a flag after go test's package list
// could turn a test-binary argument into another package target.
func disableJSONOutput(subcommand string, args []string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for _, arg := range classifyArgs(subcommand, args) {
		if arg.Kind == ArgBuildFlag && arg.FlagName == flagJSON {
			out[arg.Index] = "-json=false"
		}
	}
	return out
}

type buildPlanExitError struct {
	code   int
	output string
	err    error
}

func (e *buildPlanExitError) Error() string { return e.err.Error() }
func (e *buildPlanExitError) Unwrap() error { return e.err }

// listBuildPlan lists the build plan by running `go build -a -x -n`
// and then filtering the commands (cd, cgo, cover, compile) from the build plan log.
// When discardOutput is true and planVerb is build, -o os.DevNull is added
// (unless the caller already passed -o) so dry runs do not fail on layouts
// like ./app where a directory matches the default executable name.
func listBuildPlan(ctx context.Context, subcommand string, cmdArgs []string, discardOutput bool) ([]string, error) {
	const buildPlanLogName = "build-plan.log"

	logger := util.LoggerFromContext(ctx)

	// Create a build plan log file in the temporary directory
	buildPlanLog, err := os.Create(util.GetBuildTemp(buildPlanLogName))
	if err != nil {
		return nil, ex.Wrapf(err, "failed to create build plan log file")
	}
	defer buildPlanLog.Close()
	// The dry run lists the compile commands the toolchain would issue. `go test`
	// needs its own plan because only it surfaces the test-augmented, external
	// test, and test-main compiles that is_test gates on. `go install` shares
	// `go build`'s compile plan, so it stays on the build verb.
	planVerb := subcmdBuild
	if subcommand == subcmdTest {
		planVerb = subcmdTest
	}
	// The full command is: "go build/test [-C dir] -a -x -n [-o os.DevNull] {...}"
	planArgs := disableJSONOutput(subcommand, cmdArgs)
	planFlags := []string{"-a", "-x", "-n"}
	// The dry run never writes an artifact, so discarding output avoids
	// failing when a package directory matches the default executable name
	// (for example, ./app). os.DevNull also preserves non-main library plans,
	// unlike -o <dir>/ which fails with "no main packages to build".
	if discardOutput && planVerb == subcmdBuild && !hasOutputFlag(subcommand, planArgs) {
		planFlags = append(planFlags, "-o", os.DevNull)
	}
	args := make([]string, 0, len(planArgs)+len(planFlags)+1)
	args = append(args, planVerb)
	args = append(args, addBuildFlags(planArgs, planFlags...)...)
	logger.InfoContext(ctx, "go build command", "args", args)

	cmd := execCommandContext(ctx, "go", args...)
	// The plan is on stderr. Stdout is kept out of the user's output: go test
	// writes a "[no test files]" line there for each package without tests,
	// and the real run writes it again. Some failures, such as a test setup
	// failure, are reported on stdout, so it is kept for the error.
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = buildPlanLog
	// @@Note that dir should not be set, as the dry build should be run in the
	// same directory as the original build command
	cmd.Dir = ""
	err = cmd.Run()
	if err != nil {
		// Read the build plan log to see what went wrong
		logContent, _ := os.ReadFile(util.GetBuildTemp(buildPlanLogName))
		output := string(logContent) + stdout.String()
		wrapped := ex.Wrapf(err, "failed to run build plan: \n%s", output)
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() > 0 {
			return nil, &buildPlanExitError{
				code:   exitErr.ExitCode(),
				output: output,
				err:    wrapped,
			}
		}
		return nil, wrapped
	}

	// Find compile commands from build plan log
	compileCmds, err := findCommands(buildPlanLog)
	if err != nil {
		return nil, err
	}
	logger.DebugContext(ctx, "Found compile commands", "compileCmds", compileCmds)
	return compileCmds, nil
}

const (
	cgoSuffix      = ".cgo1.go"
	coverSuffix    = ".cover.go"
	coverCgoSuffix = ".cover.cgo1.go"
	goSuffix       = ".go"
)

func isCoverCommand(args []string) bool {
	return len(args) > 0 && strings.TrimSuffix(filepath.Base(args[0]), ".exe") == "cover" &&
		slices.Contains(args, "-outfilelist")
}

func coverSourceDir(args []string, objDir string) (string, bool) {
	i := 1
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		switch args[i] {
		case "-pkgcfg", "-mode", "-var", "-outfilelist":
		default:
			return "", false
		}
		i += 2
	}
	if i >= len(args) {
		return "", false
	}
	objDir = util.NormalizePath(objDir)
	sourceDir := ""
	for _, input := range args[i:] {
		if !filepath.IsAbs(input) {
			input = filepath.Join(objDir, input)
		}
		dir := util.NormalizePath(filepath.Dir(input))
		if dir == objDir {
			continue
		}
		if sourceDir != "" && sourceDir != dir {
			return "", false
		}
		sourceDir = dir
	}
	return sourceDir, sourceDir != ""
}

func resolveGeneratedFile(file, sourceDir string) (string, error) {
	baseName := filepath.Base(file)
	if name, ok := strings.CutSuffix(baseName, coverCgoSuffix); ok {
		if abs, err := resolveCgoFile(name+cgoSuffix, sourceDir); err == nil {
			return abs, nil
		}
		return resolveCgoFile(file, sourceDir)
	}
	name, ok := strings.CutSuffix(baseName, coverSuffix)
	if !ok {
		return resolveCgoFile(file, sourceDir)
	}
	if sourceDir == "" {
		return "", ex.Newf("sourceDir cannot be empty, file: %q", file)
	}
	abs := filepath.Join(sourceDir, name+goSuffix)
	if !util.PathExists(abs) {
		return "", ex.Newf("file %s does not exist", abs)
	}
	return abs, nil
}

// resolveCgoFile maps a CGO-generated file back to its original source.
func resolveCgoFile(cgoFile, sourceDir string) (string, error) {
	if cgoFile == "" || sourceDir == "" {
		return "", ex.Newf("cgoFile and sourceDir cannot be empty, cgoFile: %q, sourceDir: %q", cgoFile, sourceDir)
	}
	baseName := filepath.Base(cgoFile)
	if !strings.HasSuffix(baseName, cgoSuffix) {
		return "", ex.Newf("file %s is not a CGO (%s) generated file", cgoFile, cgoSuffix)
	}
	originalBase := strings.TrimSuffix(baseName, cgoSuffix) + goSuffix
	abs := filepath.Join(sourceDir, originalBase)
	if !util.PathExists(abs) {
		return "", ex.Newf("file %s does not exist", abs)
	}
	return abs, nil
}

var versionRegexp = regexp.MustCompile(`@v\d+\.\d+\.\d+([-+][^/]*)?/`)

func findModVersion(path string) string {
	version := versionRegexp.FindString(filepath.ToSlash(path))
	if version == "" {
		return ""
	}
	raw := version[1 : len(version)-1]
	if unescaped, err := module.UnescapeVersion(raw); err == nil {
		return unescaped
	}
	return raw
}

// findGoSources extracts Go source files from compile command arguments,
// resolving CGO files using the provided objDir->sourceDir mapping. The build
// plan prints source paths relative to the directory of the last cd line, dir,
// which is not ours when the build runs with -C.
func findGoSources(ctx context.Context, args []string, dir string, cgoObjDirs map[string]string) (*Dependency, error) {
	return findPackageSources(ctx, args, dir, cgoObjDirs, nil)
}

func expandPlanPath(dir, path string) string {
	if dir == "" || filepath.IsAbs(path) {
		return path
	}
	if suffix, ok := strings.CutPrefix(path, "."); ok {
		return filepath.Clean(dir + suffix)
	}
	return filepath.Join(dir, path)
}

func findPackageSources(
	ctx context.Context, args []string, dir string, cgoObjDirs map[string]string, coverObjDirs map[string]bool,
) (*Dependency, error) {
	logger := util.LoggerFromContext(ctx)

	dep := &Dependency{
		ImportPath: util.FindFlagValue(args, "-p"),
		Sources:    make([]string, 0),
		CgoFiles:   make(map[string]string),
		IsTest:     util.IsTestBuild(args),
	}
	util.Assert(dep.ImportPath != "", "import path is empty")

	// Find the go files belong to the package as dependency sources
	for _, arg := range args {
		if !util.IsGoFile(arg) {
			continue
		}
		path := expandPlanPath(dir, arg)
		if dir != "" && !filepath.IsAbs(arg) && !util.PathExists(path) {
			path = filepath.Join(dir, arg)
		}
		if !util.PathExists(path) {
			// Try to resolve as CGO or cover generated file
			objDir := util.NormalizePath(filepath.Dir(arg))
			sourceDir, ok := cgoObjDirs[objDir]
			if !ok {
				logger.DebugContext(ctx, "Skip generated file - unknown objdir", "file", arg, "objDir", objDir)
				continue
			}
			resolve := resolveCgoFile
			if coverObjDirs[objDir] {
				resolve = resolveGeneratedFile
			}
			originalAbsFile, err := resolve(arg, sourceDir)
			if err != nil {
				logger.DebugContext(ctx, "Skip generated file", "file", arg, "error", err)
				continue
			}
			dep.CgoFiles[originalAbsFile] = filepath.Base(arg)
			dep.Sources = append(dep.Sources, originalAbsFile)
			logger.DebugContext(ctx, "Resolved generated source", "generated", arg, "original", originalAbsFile)
			continue
		}

		// This is a Go source file, add it to the dependency sources
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, ex.Wrapf(err, "failed to get absolute path of source file %s", arg)
		}
		dep.Sources = append(dep.Sources, abs)
	}
	// We need to skip it as it is not part of the instrumentation target
	if len(dep.Sources) > 0 {
		dep.Version = findModVersion(dep.Sources[0])
	}
	return dep, nil
}

func depKey(dep *Dependency) string {
	parts := append([]string{dep.ImportPath}, dep.Sources...)
	for _, source := range slices.Sorted(maps.Keys(dep.CgoFiles)) {
		parts = append(parts, "\x01"+source, dep.CgoFiles[source])
	}
	return strings.Join(parts, "\x00")
}

// findDeps finds dependencies by listing the build plan.
func findDeps(ctx context.Context, subcommand string, cmdArgs []string, discardOutput bool) ([]*Dependency, error) {
	logger := util.LoggerFromContext(ctx)

	var buildPlan []string
	err := session.WithLoadSlot(ctx, func(ctx context.Context) error {
		var planErr error
		buildPlan, planErr = listBuildPlan(ctx, subcommand, cmdArgs, discardOutput)
		return planErr
	})
	if err != nil {
		return nil, err
	}

	var (
		deps         []*Dependency
		cgoObjDirs   = make(map[string]string)
		coverObjDirs = make(map[string]bool)
		currentDir   string
		currentPath  string
		// A package can be compiled more than once with the same sources,
		// e.g. once with and once without a PGO profile when only some of the
		// main packages have a default.pgo. Keep one of them.
		seen = make(map[string]bool)
	)

	vs := getVendorState(ctx, buildDir(subcommand, cmdArgs))

	for _, cmd := range buildPlan {
		if dir, ok := parseCdDir(cmd); ok {
			currentDir = dir
			continue
		}
		if importPath, ok := parsePackageBanner(bannerBorder, cmd); ok {
			currentPath = importPath
			continue
		}

		args := util.SplitCompileCmds(cmd)
		switch {
		case util.IsCompileCommandWithArgs(args):
			dep, err1 := findPackageSources(ctx, args, currentDir, cgoObjDirs, coverObjDirs)
			if err1 != nil {
				return nil, err1
			}
			if dep.Version == "" && len(dep.Sources) > 0 {
				dep.Version = vs.packageVersion(dep.ImportPath, dep.Sources[0])
			}
			if dep.ImportPath == mainPackagePath && len(dep.Sources) > 0 {
				dep.MainImportPath = currentPath
			}
			key := depKey(dep)
			if seen[key] {
				continue
			}
			seen[key] = true
			deps = append(deps, dep)
			logger.DebugContext(ctx, "Found dependency", "dep", dep)
		case util.IsCgoCommand(cmd) && currentDir != "":
			objDir := util.FindFlagValue(args, "-objdir")
			util.Assert(objDir != "", "sanity check")
			cgoObjDirs[util.NormalizePath(objDir)] = currentDir
			logger.DebugContext(ctx, "Found CGO objdir mapping", "objDir", objDir, "sourceDir", currentDir)
		case isCoverCommand(args) && currentDir != "":
			objDir := util.NormalizePath(currentDir)
			coverObjDirs[objDir] = true
			if _, exists := cgoObjDirs[objDir]; exists {
				continue
			}
			if sourceDir, ok := coverSourceDir(args, currentDir); ok {
				cgoObjDirs[objDir] = sourceDir
				logger.DebugContext(ctx, "Found cover objdir mapping", "objDir", objDir, "sourceDir", sourceDir)
			}
		}
	}
	return deps, nil
}
