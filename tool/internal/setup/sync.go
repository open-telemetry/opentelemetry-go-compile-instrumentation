// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	goversion "go/version"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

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

// runModTidy runs go mod tidy in moduleDir. When tidy fails because packages
// are found in two modules, one inside the other, it requires the inner module
// at the version tidy reports and runs tidy again. See requireInnerModules.
func runModTidy(ctx context.Context, moduleDir string) error {
	cmd := exec.CommandContext(ctx, "go", "mod", "tidy")
	cmd.Dir = moduleDir
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	// Print what tidy printed, unless it is retried below.
	if err == nil {
		_, _ = os.Stderr.Write(output.Bytes())
		return nil
	}
	required, requireErr := requireInnerModules(filepath.Join(moduleDir, goModFileName), output.String())
	if requireErr != nil || len(required) == 0 {
		_, _ = os.Stderr.Write(output.Bytes())
		return errors.Join(ex.Wrapf(err, "running go mod tidy in %s", moduleDir), requireErr)
	}
	util.LoggerFromContext(ctx).InfoContext(ctx,
		"go mod tidy found packages in more than one module; requiring the inner modules",
		"modules", required)
	return util.RunCmdInDir(ctx, moduleDir, "go", "mod", "tidy")
}

// innerAmbiguousModules reads the "ambiguous import" errors in the output of
// go mod tidy. For each package found in more than one module, it returns the
// module with the longest path and the version tidy lists for it. It skips
// packages listed with a module without a version, such as a directory
// replacement.
func innerAmbiguousModules(output string) map[string]string {
	modules := make(map[string]string)
	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		if !strings.Contains(lines[i], "ambiguous import: found package ") {
			continue
		}
		// The modules follow, one per line: "\t<path> <version> (<dir>)".
		var inner, version string
		complete := true
		for i+1 < len(lines) && strings.HasPrefix(lines[i+1], "\t") {
			i++
			fields := strings.Fields(lines[i])
			if len(fields) < 3 || !strings.HasPrefix(fields[2], "(") || !semver.IsValid(fields[1]) {
				complete = false
				continue
			}
			if len(fields[0]) > len(inner) {
				inner, version = fields[0], fields[1]
			}
		}
		if complete && inner != "" {
			modules[inner] = version
		}
	}
	return modules
}

// requireInnerModules adds to the go.mod at goModFile, as indirect, each inner
// module innerAmbiguousModules finds in tidyOutput that go.mod does not
// require yet. It returns the modules it added.
//
// go mod tidy looks for an imported package in the main module's requirements
// first, and searches the whole module graph only when none of them provides
// it. That search fails when the graph holds a module that still contains the
// package and a module the package later moved into, such as a
// google.golang.org/genproto from before googleapis/rpc became a module of its
// own, required by an old dependency of the app, and the googleapis/rpc the
// instrumentation needs. Requiring the module the package moved into, at the
// version the module graph already selects, lets tidy find the package there.
// When the main module already requires it, the requirement cannot help.
func requireInnerModules(goModFile, tidyOutput string) ([]string, error) {
	inner := innerAmbiguousModules(tidyOutput)
	if len(inner) == 0 {
		return nil, nil
	}
	mf, err := parseGoMod(goModFile)
	if err != nil {
		return nil, err
	}
	var added []string
	for _, path := range slices.Sorted(maps.Keys(inner)) {
		if slices.ContainsFunc(mf.Require, func(req *modfile.Require) bool { return req.Mod.Path == path }) {
			continue
		}
		mf.AddNewRequire(path, inner[path], true)
		added = append(added, path+"@"+inner[path])
	}
	if len(added) == 0 {
		return nil, nil
	}
	return added, writeGoMod(goModFile, mf)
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
	goModFile := filepath.Join(moduleDir, goModFileName)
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
