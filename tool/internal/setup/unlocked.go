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
	"strconv"
	"strings"

	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/util"
)

const envUnlockedCompile = "OTELC_UNLOCKED_COMPILE"

type goOverlay struct {
	Replace map[string]string `json:"Replace"`
}

// lockedOverlayDir is the directory, among the files of one build, that holds
// the overlay of a build that compiles under the lock.
const lockedOverlayDir = "compile-overlay"

// setupSnapshot holds copies of the files setup changed and the overlay file
// that makes the go command read them, so the originals can be back on disk
// while it compiles.
//
// For a build that compiles outside the lock, it also owns the extracted
// bundle and all per-build metadata. It then lives outside .otelc-build so
// cleanup and another tool version cannot remove inputs still in use by an
// unlocked compiler.
type setupSnapshot struct {
	invocationDir string
	overlayFile   string
}

func unlockedCompileEnabled() bool {
	return os.Getenv(envUnlockedCompile) == "1"
}

// canCompileFromOverlay reports whether the go command that cmd runs can read
// setup's edits from an overlay instead of from disk. It must be called before
// setup, which can add -mod=mod to GOFLAGS.
//
// go run and go test are left out because the go command does not stamp their
// binaries with the state of the checkout.
func canCompileFromOverlay(ctx context.Context, cmd *cli.Command) bool {
	return acceptsOverlay(ctx, cmd, "readonly", "vendor")
}

// acceptsOverlay reports whether otelc can add an -overlay to the go command
// that cmd runs. modModes are the values of an explicit -mod flag that the
// caller supports.
func acceptsOverlay(ctx context.Context, cmd *cli.Command, modModes ...string) bool {
	// The export memo that an outer build shares with this one keys its
	// entries by the build flags, so an overlay would prevent the sharing.
	if util.InheritedSession() {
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
			// The go command reads only the last -overlay it gets, and otelc
			// does not support a -modfile that is in one.
			return false
		case flagMod:
			if (arg.HasValue || arg.Kind == ArgBuildFlagValue) && !slices.Contains(modModes, arg.Value) {
				return false
			}
		case flagCover, flagCovermode, flagCoverpkg:
			// The go command gives the cover tool the paths on disk, also of
			// files that only exist in the overlay.
			if enabled, err := strconv.ParseBool(arg.Value); err != nil || enabled {
				return false
			}
		}
	}
	// The go command compiles the files named on its command line, and
	// otelc.runtime.go must be on disk to be one of them.
	_, fileTargets, err := splitBuildTargets(args[0], args[1:])
	return err == nil && len(fileTargets) == 0
}

// canBuildUnlocked reports whether the build can also release the build lock
// before it compiles from the overlay.
func canBuildUnlocked(ctx context.Context, cmd *cli.Command, vendored bool) bool {
	if !unlockedCompileEnabled() || vendored || cmd.Bool("debug") || !acceptsOverlay(ctx, cmd, "readonly") {
		return false
	}
	state, found := stateManagerFromContext(ctx)
	return found && !state.tracksWorkspace()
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
// before setup edits the module. It returns "" when the build cannot compile
// from an overlay or the version cannot be read, which makes it compile with
// setup's edits on disk.
func goVersionBeforeSetup(ctx context.Context, overlay bool, dir string) string {
	if !overlay {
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
// disk, still selects before, the Go version it selected before setup. A
// compile from an overlay restores the original go.mod first, and the go
// command selects its toolchain from that file before it reads -overlay. When
// setup's edits select another Go, for example by raising the go line above
// the local Go, only a compile with the edited go.mod on disk, under the lock,
// runs the Go it asks for.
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
			"compiling with the edited go.mod on disk: setup changed the selected Go version",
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

// newLockedSnapshot returns a snapshot for a build that keeps the build lock
// while it compiles. Its files are among the other files of the build, at a
// path that stays the same, so a build can reuse the compiled packages of the
// previous one.
func newLockedSnapshot() (*setupSnapshot, error) {
	dir := util.GetInvocationTemp(lockedOverlayDir)
	if err := os.RemoveAll(dir); err != nil {
		return nil, ex.Wrapf(err, "removing the overlay of an earlier build")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, ex.Wrapf(err, "creating a directory for the overlay")
	}
	return &setupSnapshot{invocationDir: dir, overlayFile: filepath.Join(dir, "overlay.json")}, nil
}

// writeOverlay uses the same file-copy and snapshot naming helpers as Track.
// Copies are invocation-owned, including changed files inside the bundle:
// Revert may restore those files before the compiler starts reading them.
//
// The go command looks a path up in the overlay as a string. With -C, it uses
// the directory with its symlinks resolved, while setup tracks the files below
// the directory as the user typed it, so the overlay has both paths.
func (s *setupSnapshot) writeOverlay(state *stateManager) error {
	replace := make(map[string]string, len(state.files))
	add := func(path, content string) {
		replace[path] = content
		replace[filepath.Join(resolveCanonicalPath(filepath.Dir(path)), filepath.Base(path))] = content
	}
	for path, existed := range state.files {
		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			if existed {
				add(path, "")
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
		add(path, dst)
	}
	content, err := json.Marshal(goOverlay{Replace: replace})
	if err != nil {
		return ex.Wrap(err)
	}
	return util.WriteFileAtomic(s.overlayFile, content)
}

// restoreBeforeCompile puts the files setup changed back before the go command
// compiles from their copies in an overlay. It must succeed before the module
// lock is released. Unlike Cleanup, it propagates errors and retains recovery
// state on failure.
func restoreBeforeCompile(state *stateManager) error {
	if err := state.Revert(); err != nil {
		return err
	}
	return state.Discard()
}

// compileLocked compiles under the build lock, with setup's edits in an overlay
// and the files of the user back on disk: the go command runs git status to
// stamp the binary with the state of the checkout. It reports whether nothing
// is left to restore. forceMod is set when setup added -mod=mod to GOFLAGS.
func compileLocked(
	ctx context.Context,
	forceMod bool,
	compile func(ctx context.Context, extraFlags ...string) error,
) (bool, error) {
	snapshot, err := newLockedSnapshot()
	if err != nil {
		return false, err
	}
	state, _ := stateManagerFromContext(ctx)
	if err = snapshot.writeOverlay(state); err != nil {
		return false, err
	}

	flags := []string{flagOverlay + "=" + snapshot.overlayFile}
	if forceMod {
		// With -mod=mod, the go command rewrites go.mod, for example to drop an
		// "// indirect" comment, and it fails when go.mod is in the overlay.
		// Setup already tidied the module, so nothing has to change.
		flags = append(flags, modReadonly)
	}
	if state.tracksWorkspace() {
		// In a workspace, the go command can add checksums to go.work.sum while
		// it compiles, also with -mod=readonly. Keep the state, so that the
		// caller restores the file once more.
		if err = state.Revert(); err != nil {
			return false, ex.Wrapf(err, "restoring the module before the compile")
		}
		return false, compile(ctx, flags...)
	}
	if err = restoreBeforeCompile(state); err != nil {
		return false, err
	}
	return true, compile(ctx, flags...)
}

func (s *setupSnapshot) compileWith(
	compile func(ctx context.Context, extraFlags ...string) error,
) func(context.Context) error {
	return func(ctx context.Context) error {
		// Setup already tidied the module. Do not allow the unlocked Go command
		// to write module metadata if it discovers another dependency.
		return compile(ctx, modReadonly, flagOverlay+"="+s.overlayFile)
	}
}
