// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"encoding/json"
	"errors"
	goversion "go/version"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

const envUnlockedCompile = "OTELC_UNLOCKED_COMPILE"

type goOverlay struct {
	Replace map[string]string `json:"Replace"`
}

// setupSnapshot owns both the extracted bundle and all per-build metadata.
// It lives outside .otelc-build so cleanup and another tool version cannot
// remove inputs still in use by an unlocked compiler.
type setupSnapshot struct {
	invocationDir string
	overlayFile   string
}

func unlockedCompileEnabled() bool {
	return os.Getenv(envUnlockedCompile) == "1"
}

func canBuildUnlocked(ctx context.Context, cmd *cli.Command, vendored bool) bool {
	if !unlockedCompileEnabled() || vendored || cmd.Bool("debug") || util.InheritedSession() {
		return false
	}
	args := cmd.Args().Slice()
	if len(args) == 0 || (args[0] != subcmdBuild && args[0] != subcmdInstall) {
		return false
	}
	goflags := util.SplitGoflags(os.Getenv("GOFLAGS"))
	for index, token := range goflags {
		goflags[index] = util.UnquoteGoflagsToken(token)
	}
	flags := slices.Concat(goflags, WithGoflagsModfile(ctx, args[1:]))
	for _, arg := range classifyArgs(args[0], flags) {
		switch arg.FlagName {
		case flagOverlay, flagModfile:
			return false
		case flagMod:
			if (arg.HasValue || arg.Kind == ArgBuildFlagValue) && arg.Value != "readonly" {
				return false
			}
		}
	}
	if _, fileTargets, err := splitBuildTargets(args[0], args[1:]); err != nil || len(fileTargets) > 0 {
		return false
	}
	state, found := stateManagerFromContext(ctx)
	if !found {
		return false
	}
	for path := range state.files {
		if filepath.Base(path) == "go.work.sum" {
			return false
		}
	}
	return true
}

// goVersionFunc reports the Go version the go command selects in dir.
type goVersionFunc func(ctx context.Context, dir string) (string, error)

// checkGoToolchainVersion rejects builds where the selected Go toolchain speaks
// a newer language version than the Go version otelc itself was built with,
// because otelc parses target sources with its own compiled go/parser.
func checkGoToolchainVersion(
	ctx context.Context,
	dir, builtVersion string,
	goVersion goVersionFunc,
) error {
	builtLang := goversion.Lang(builtVersion)
	if builtLang == "" {
		return nil
	}
	selectedVersion, err := goVersion(ctx, dir)
	if err != nil {
		util.LoggerFromContext(ctx).DebugContext(ctx, "reading the selected Go version", "error", err)
		return nil
	}
	selectedLang := goversion.Lang(selectedVersion)
	if selectedLang == "" || goversion.Compare(selectedLang, builtLang) <= 0 {
		return nil
	}
	return ex.Newf(
		"otelc was built with %s and cannot parse %s sources; rebuild or reinstall otelc with %s or newer",
		builtVersion, selectedVersion, selectedLang,
	)
}

// selectedGoVersion runs go env GOVERSION in dir. The go command selects its
// toolchain from GOTOOLCHAIN and the go and toolchain lines of the go.mod or
// go.work it finds there, and switches to it before printing the version.
// -json=false keeps the output a bare version when GOFLAGS sets -json.
func selectedGoVersion(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json=false", "GOVERSION")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", ex.Wrapf(err, "running go env GOVERSION in %q", dir)
	}
	return strings.TrimSpace(string(out)), nil
}

// goVersionBeforeSetup returns the Go version the go command selects in dir
// before setup edits the module. It returns "" when the build has no snapshot
// to compile from or the version cannot be read, which keeps the compile
// under the lock.
func goVersionBeforeSetup(ctx context.Context, snapshot *setupSnapshot, dir string) string {
	if snapshot == nil {
		return ""
	}
	version, err := selectedGoVersion(ctx, dir)
	if err != nil {
		util.LoggerFromContext(ctx).DebugContext(ctx, "reading the Go version before setup", "error", err)
		return ""
	}
	return version
}

// keepsGoVersion reports whether the go command in dir, with setup's edits on
// disk, still selects before, the Go version it selected before setup. An
// unlocked compile restores the original go.mod first, and the go command
// selects its toolchain from that file before it reads -overlay. When setup's
// edits select another Go, for example by raising the go line above the
// local Go, only the locked compile runs the Go the edited go.mod asks for.
func keepsGoVersion(ctx context.Context, dir, before string, goVersion goVersionFunc) bool {
	if before == "" {
		return false
	}
	after, err := goVersion(ctx, dir)
	if err != nil {
		util.LoggerFromContext(ctx).DebugContext(ctx, "reading the Go version after setup", "error", err)
		return false
	}
	if after != before {
		util.LoggerFromContext(ctx).InfoContext(ctx,
			"compiling under the build lock: setup changed the selected Go version",
			"before", before, "after", after)
		return false
	}
	return true
}

func newSetupSnapshot() (*setupSnapshot, error) {
	dir, err := os.MkdirTemp("", "otelc-invocation-")
	if err != nil {
		return nil, ex.Wrap(err)
	}
	return &setupSnapshot{invocationDir: dir, overlayFile: filepath.Join(dir, "overlay.json")}, nil
}

// writeOverlay uses the same file-copy and snapshot naming helpers as Track.
// Copies are invocation-owned, including changed files inside the bundle:
// Revert may restore those files before the compiler starts reading them.
func (s *setupSnapshot) writeOverlay(state *stateManager, importOverlayPath string) error {
	replace := make(map[string]string, len(state.files))
	for path, existed := range state.files {
		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			if existed {
				replace[path] = ""
			}
			continue
		}
		if err != nil {
			return ex.Wrap(err)
		}
		dst := filepath.Join(s.invocationDir, "overlay", stateSnapshotPath(path), filepath.Base(path))
		if err = util.CopyFile(path, dst); err != nil {
			return err
		}
		replace[path] = dst
	}
	if err := s.mergeImportOverlay(replace, importOverlayPath); err != nil {
		return err
	}
	content, err := json.Marshal(goOverlay{Replace: replace})
	if err != nil {
		return ex.Wrap(err)
	}
	return util.WriteFileAtomic(s.overlayFile, content)
}

func (s *setupSnapshot) mergeImportOverlay(replace map[string]string, importOverlayPath string) error {
	if importOverlayPath == "" {
		return nil
	}
	data, err := os.ReadFile(importOverlayPath)
	if err != nil {
		return ex.Wrapf(err, "reading import overlay %s", importOverlayPath)
	}
	var importOverlay goOverlay
	if err = json.Unmarshal(data, &importOverlay); err != nil {
		return ex.Wrapf(err, "parsing import overlay %s", importOverlayPath)
	}
	for from, to := range importOverlay.Replace {
		if _, exists := replace[from]; exists {
			return ex.Newf("overlay path conflict for %s", from)
		}
		if to == "" {
			replace[from] = ""
			continue
		}
		dst := filepath.Join(s.invocationDir, "overlay", stateSnapshotPath(from), filepath.Base(from))
		if err = util.CopyFile(to, dst); err != nil {
			return err
		}
		replace[from] = dst
	}
	return nil
}

// restoreBeforeCompile must succeed before the module lock is released.
// Unlike Cleanup, it propagates errors and retains recovery state on failure.
func restoreBeforeCompile(state *stateManager) error {
	if err := state.Revert(); err != nil {
		return err
	}
	return state.Discard()
}

func (s *setupSnapshot) compileWith(
	compile func(ctx context.Context, extraFlags ...string) error,
) func(context.Context) error {
	return func(ctx context.Context) error {
		// Setup already tidied the module. Do not allow the unlocked Go command
		// to write module metadata if it discovers another dependency.
		return compile(ctx, "-mod=readonly", "-overlay="+s.overlayFile)
	}
}
