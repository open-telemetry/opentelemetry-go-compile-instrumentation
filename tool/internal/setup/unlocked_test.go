// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/util"
)

func TestCanBuildUnlocked(t *testing.T) {
	for _, test := range []struct {
		name                                                     string
		args                                                     []string
		goflags                                                  string
		disabled, vendored, debug, inherited, workspace, noState bool
		want                                                     bool
	}{
		{name: "package", args: []string{"build", "./cmd/app"}, want: true},
		{name: "install", args: []string{"install", "./..."}, want: true},
		{name: "race", args: []string{"build", "-race", "."}, want: true},
		{name: "empty"},
		{name: "test", args: []string{"test", "."}},
		{name: "file", args: []string{"build", "main.go"}},
		{name: "overlay", args: []string{"build", "-overlay=custom.json", "."}},
		{name: "modfile", args: []string{"build", "-modfile", "custom.mod", "."}},
		{name: "goflags overlay", args: []string{"build", "."}, goflags: "-overlay=custom.json"},
		{name: "goflags modfile", args: []string{"build", "."}, goflags: "-modfile=custom.mod"},
		{name: "quoted goflags overlay", args: []string{"build", "."}, goflags: "'-overlay=custom.json'"},
		{name: "quoted goflags modfile", args: []string{"build", "."}, goflags: `"-modfile=custom.mod"`},
		{name: "quoted goflags spaces", args: []string{"build", "."}, goflags: "'-overlay=custom overlay.json'"},
		{name: "quoted goflags double dash", args: []string{"build", "."}, goflags: "'--modfile=custom.mod'"},
		{name: "overlay before CLI delimiter", args: []string{"build", "--", "."}, goflags: "'-overlay=custom.json'"},
		{name: "mod writable", args: []string{"build", "-mod=mod", "."}},
		{name: "mod vendor", args: []string{"build", "-mod=vendor", "."}},
		{name: "mod split", args: []string{"build", "-mod", "mod", "."}},
		{name: "mod double dash", args: []string{"build", "--mod=mod", "."}},
		{name: "mod empty", args: []string{"build", "-mod=", "."}},
		{name: "mod readonly", args: []string{"build", "-mod=readonly", "."}, want: true},
		{name: "mod readonly split", args: []string{"build", "-mod", "readonly", "."}, want: true},
		{name: "goflags mod writable", args: []string{"build", "."}, goflags: "-mod=mod"},
		{name: "quoted goflags mod writable", args: []string{"build", "."}, goflags: "'-mod=mod'"},
		{name: "quoted goflags mod vendor", args: []string{"build", "."}, goflags: `"-mod=vendor"`},
		{name: "quoted goflags mod readonly", args: []string{"build", "."}, goflags: "'-mod=readonly'", want: true},
		{name: "CLI overrides readonly goflags", args: []string{"build", "-mod=mod", "."}, goflags: "-mod=readonly"},
		{name: "writable goflags with readonly CLI", args: []string{"build", "-mod=readonly", "."}, goflags: "-mod=mod"},
		{name: "overlay-like output name", args: []string{"build", "-o", "-overlay=output", "."}, want: true},
		{name: "disabled", args: []string{"build", "."}, disabled: true},
		{name: "vendored", args: []string{"build", "."}, vendored: true},
		{name: "debug", args: []string{"build", "."}, debug: true},
		{name: "nested", args: []string{"build", "."}, inherited: true},
		{name: "workspace", args: []string{"build", "."}, workspace: true},
		{name: "no state", args: []string{"build", "."}, noState: true},
		{name: "cover", args: []string{"build", "-cover", "."}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			mustWriteFile(t, "main.go", "package main\nfunc main() {}\n")
			t.Setenv(envUnlockedCompile, "1")
			if test.disabled {
				t.Setenv(envUnlockedCompile, "")
			}
			t.Setenv("GOFLAGS", test.goflags)
			t.Setenv(util.EnvOtelcSessionDir, "")
			if test.inherited {
				t.Setenv(util.EnvOtelcSessionDir, t.TempDir())
			}
			state := newStateManager()
			if test.workspace {
				state.files[filepath.Join(t.TempDir(), "go.work.sum")] = true
			}
			ctx := contextWithStateManager(t.Context(), state)
			if test.noState {
				ctx = t.Context()
			}
			cmd := &cli.Command{
				SkipFlagParsing: true,
				Flags:           []cli.Flag{&cli.BoolFlag{Name: "debug", Value: test.debug}},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					assert.Equal(t, test.want, canBuildUnlocked(ctx, cmd, test.vendored))
					return nil
				},
			}
			require.NoError(t, cmd.Run(ctx, append([]string{"otelc"}, test.args...)))
		})
	}
}

func TestCanCompileFromOverlay(t *testing.T) {
	for _, test := range []struct {
		name      string
		args      []string
		goflags   string
		inherited bool
		want      bool
	}{
		{name: "build", args: []string{"build", "."}, want: true},
		{name: "install", args: []string{"install", "./..."}, want: true},
		{name: "mod readonly", args: []string{"build", "-mod=readonly", "."}, want: true},
		{name: "mod vendor", args: []string{"build", "-mod=vendor", "."}, want: true},
		{name: "goflags mod vendor", args: []string{"build", "."}, goflags: "-mod=vendor", want: true},
		{name: "cover turned off", args: []string{"build", "-cover=false", "."}, want: true},
		{name: "cover as an output name", args: []string{"build", "-o", "-cover", "."}, want: true},
		{name: "no subcommand"},
		{name: "run", args: []string{"run", "."}},
		{name: "test", args: []string{"test", "."}},
		{name: "file target", args: []string{"build", "main.go"}},
		{name: "mod mod", args: []string{"build", "-mod=mod", "."}},
		{name: "goflags mod mod", args: []string{"build", "."}, goflags: "-mod=mod"},
		{name: "overlay", args: []string{"build", "-overlay=custom.json", "."}},
		{name: "modfile", args: []string{"build", "-modfile=custom.mod", "."}},
		{name: "cover", args: []string{"build", "-cover", "."}},
		{name: "goflags cover", args: []string{"build", "."}, goflags: "-cover"},
		{name: "covermode", args: []string{"build", "-covermode=atomic", "."}},
		{name: "coverpkg", args: []string{"build", "-coverpkg", "./...", "."}},
		{name: "nested", args: []string{"build", "."}, inherited: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			mustWriteFile(t, "main.go", "package main\nfunc main() {}\n")
			t.Setenv("GOFLAGS", test.goflags)
			t.Setenv(util.EnvOtelcSessionDir, "")
			if test.inherited {
				t.Setenv(util.EnvOtelcSessionDir, t.TempDir())
			}
			cmd := &cli.Command{
				SkipFlagParsing: true,
				Action: func(ctx context.Context, cmd *cli.Command) error {
					assert.Equal(t, test.want, canCompileFromOverlay(ctx, cmd))
					return nil
				},
			}
			require.NoError(t, cmd.Run(t.Context(), append([]string{"otelc"}, test.args...)))
		})
	}
}

// buildStderr runs GoBuild with args and returns what it writes to stderr.
func buildStderr(t *testing.T, args ...string) (string, error) {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	defer file.Close()
	original := os.Stderr
	os.Stderr = file                        //nolint:reassign // capture what the build prints
	defer func() { os.Stderr = original }() //nolint:reassign // restore the original os.Stderr

	cmd := &cli.Command{Name: "go", SkipFlagParsing: true, Action: GoBuild}
	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))
	buildErr := cmd.Run(ctx, append([]string{"otelc"}, args...))
	content, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	return string(content), buildErr
}

// A failed build tells the user where its files are, but only when they are
// not in the project.
func TestGoBuildReportsCachedBuildDir(t *testing.T) {
	for _, test := range []struct {
		name                string
		args                []string
		unlocked, inProject bool
		wantReport          bool
	}{
		{name: "locked", args: []string{"build", "."}, wantReport: true},
		{name: "unlocked", args: []string{"build", "."}, unlocked: true, wantReport: true},
		{name: "files in the project", args: []string{"build", "."}, inProject: true},
		{name: "unsupported command", args: []string{"vet", "."}},
	} {
		t.Run(test.name, func(t *testing.T) {
			buildDir := cachedBuild(t)
			require.NoError(t, os.MkdirAll(buildDir, 0o755))
			if test.unlocked {
				t.Setenv(envUnlockedCompile, "1")
			}
			if test.inProject {
				t.Setenv(util.EnvOtelcBuildDir, "")
			}
			mustWriteFile(t, "go.mod", "module example.com/failed\n\ngo 1.26.0\n")
			mustWriteFile(t, "main.go", "package main\nfunc main() {}\n")
			original := runBuildCmd
			t.Cleanup(func() { runBuildCmd = original })
			runBuildCmd = func(context.Context, []string, ...string) error {
				return &ExitCodeError{Code: 3}
			}

			stderr, err := buildStderr(t, test.args...)
			require.Error(t, err)
			if !test.wantReport {
				assert.NotContains(t, stderr, buildDir)
				assert.NotContains(t, stderr, "failed build")
				return
			}
			assert.Contains(t, stderr, "the files of the failed build are in "+buildDir+";")
			exitErr, ok := errors.AsType[*ExitCodeError](err)
			require.True(t, ok)
			assert.Equal(t, 3, exitErr.Code)
		})
	}
}

// TestGoBuildCompilesCleanCheckout checks what is on disk while the go command
// compiles, because that is when it runs git status to stamp the binary.
func TestGoBuildCompilesCleanCheckout(t *testing.T) {
	const goMod = "module example.com/clean\n\ngo 1.26.0\n"
	for _, test := range []struct {
		name string
		args []string
		// wantOverlay is false when setup's edits have to be on disk.
		wantOverlay, failCompile bool
	}{
		{name: "build", args: []string{"build", "."}, wantOverlay: true},
		{name: "compile failure", args: []string{"build", "."}, wantOverlay: true, failCompile: true},
		{name: "cover", args: []string{"build", "-cover", "."}},
	} {
		t.Run(test.name, func(t *testing.T) {
			buildDir := cachedBuild(t)
			workDir := util.GetOtelcWorkDir()
			mustWriteFile(t, "go.mod", goMod)
			mustWriteFile(t, "main.go", "package main\nfunc main() {}\n")

			compileFailure := errors.New("compiler failed")
			original := runBuildCmd
			t.Cleanup(func() { runBuildCmd = original })
			called := false
			runBuildCmd = func(_ context.Context, _ []string, args ...string) error {
				called = true
				overlayFile := filepath.Join(buildDir, lockedOverlayDir, "overlay.json")
				if !test.wantOverlay {
					assert.NotContains(t, args, "-overlay="+overlayFile)
					assert.FileExists(t, util.GetWorkTemp(stateFileName), "the edits on disk can be restored")
					return nil
				}
				assert.Contains(t, args, "-overlay="+overlayFile)
				assert.NotContains(t, args, modReadonly, "the user did not ask for it")
				content, err := os.ReadFile(overlayFile)
				require.NoError(t, err)
				var overlay goOverlay
				require.NoError(t, json.Unmarshal(content, &overlay))
				assert.Contains(t, overlay.Replace, filepath.Join(workDir, "go.mod"))

				entries, err := os.ReadDir(workDir)
				require.NoError(t, err)
				var names []string
				for _, entry := range entries {
					names = append(names, entry.Name())
				}
				assert.Equal(t, []string{"go.mod", "main.go"}, names, "otelc must not have files in the project")
				module, err := os.ReadFile("go.mod")
				require.NoError(t, err)
				assert.Equal(t, goMod, string(module))
				if test.failCompile {
					return compileFailure
				}
				return nil
			}

			stderr, err := buildStderr(t, test.args...)
			require.True(t, called)
			if test.failCompile {
				require.ErrorIs(t, err, compileFailure)
				assert.DirExists(t, buildDir, "the files of a failed build stay for debugging")
			} else {
				require.NoError(t, err)
				assert.NotContains(t, stderr, "failed build")
				assert.NoDirExists(t, buildDir)
			}
			assert.NoDirExists(t, util.GetWorkTempDir())
			module, err := os.ReadFile("go.mod")
			require.NoError(t, err)
			assert.Equal(t, goMod, string(module))
		})
	}
}

// A killed build leaves its state in the project, whatever directory it used
// for its other files, and the next build restores it.
func TestGoBuildRestoresKilledBuild(t *testing.T) {
	cachedBuild(t)
	const goMod = "module example.com/killed\n\ngo 1.26.0\n"
	mustWriteFile(t, "go.mod", goMod)
	mustWriteFile(t, "main.go", "package main\nfunc main() {}\n")
	killed := newStateManager()
	require.NoError(t, killed.Track("go.mod"))
	require.NoError(t, killed.Commit())
	assert.FileExists(t, util.GetWorkTemp(stateFileName))
	mustWriteFile(t, "go.mod", goMod+"\nreplace example.com/x => /gone\n")

	original := runBuildCmd
	t.Cleanup(func() { runBuildCmd = original })
	runBuildCmd = func(context.Context, []string, ...string) error { return nil }
	cmd := &cli.Command{Name: "go", SkipFlagParsing: true, Action: GoBuild}
	require.NoError(t, cmd.Run(t.Context(), []string{"otelc", "build", "."}))

	module, err := os.ReadFile("go.mod")
	require.NoError(t, err)
	assert.Equal(t, goMod, string(module))
	assert.NoDirExists(t, util.GetWorkTempDir())
}

func TestGoBuildSnapshotLifecycle(t *testing.T) {
	for _, test := range []struct {
		name                                string
		unlocked, failCompile, failSnapshot bool
	}{
		{name: "unlocked", unlocked: true},
		{name: "compile failure", unlocked: true, failCompile: true},
		{name: "snapshot failure", unlocked: true, failSnapshot: true},
		{name: "locked"},
	} {
		t.Run(test.name, func(t *testing.T) {
			clearNestedBuildEnv(t)
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv(util.EnvOtelcWorkDir, root)
			t.Setenv(util.EnvOtelcInvocationDir, "")
			t.Setenv(util.EnvOtelcSessionDir, "")
			t.Setenv(util.EnvOtelcStats, "1")
			t.Setenv(envUnlockedCompile, "")
			if test.unlocked {
				t.Setenv(envUnlockedCompile, "1")
			}
			const goMod = "module example.com/lifecycle\n\ngo 1.26.0\n"
			mustWriteFile(t, "go.mod", goMod)
			mustWriteFile(t, "main.go", "package main\nfunc main() {}\n")
			if test.failSnapshot {
				file := filepath.Join(root, "invalid-temp")
				mustWriteFile(t, file, "x")
				t.Setenv("TMPDIR", file)
				t.Setenv("TMP", file)
				t.Setenv("TEMP", file)
			}
			compileFailure := errors.New("compiler failed")
			original := runBuildCmd
			t.Cleanup(func() { runBuildCmd = original })
			called := false
			var invocation string
			runBuildCmd = func(_ context.Context, env []string, args ...string) error {
				called = true
				invocation = os.Getenv(util.EnvOtelcInvocationDir)
				if test.unlocked {
					require.DirExists(t, invocation)
					assert.Contains(t, args, "-mod=readonly")
					assert.Contains(t, args, "-overlay="+filepath.Join(invocation, "overlay.json"))
					assert.Contains(t, env, util.EnvOtelcInvocationDir+"="+invocation)
					module, readErr := os.ReadFile("go.mod")
					require.NoError(t, readErr)
					assert.Equal(t, goMod, string(module), "module must be restored before compilation")
				}
				if test.failCompile {
					return compileFailure
				}
				return nil
			}
			cmd := &cli.Command{Name: "go", SkipFlagParsing: true, Action: GoBuild}
			ctx := util.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))
			err := cmd.Run(ctx, []string{"otelc", "build", "."})
			if test.failSnapshot {
				require.Error(t, err)
				assert.False(t, called, "failed snapshot must not reach compilation")
				return
			}
			if test.failCompile {
				require.ErrorIs(t, err, compileFailure)
			} else {
				require.NoError(t, err)
			}
			assert.True(t, called)
			assert.Empty(t, os.Getenv(util.EnvOtelcInvocationDir))
			if test.unlocked {
				assert.NoDirExists(t, invocation)
			}
			module, readErr := os.ReadFile("go.mod")
			require.NoError(t, readErr)
			assert.Equal(t, goMod, string(module))
		})
	}
}

func TestGoBuildStopsWhenSessionCleanupFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows RemoveAll treats a non-directory ancestor as an absent path")
	}
	clearNestedBuildEnv(t)
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv(util.EnvOtelcWorkDir, root)
	t.Setenv(util.EnvOtelcSessionDir, "")
	mustWriteFile(t, "go.mod", "module example.com/cleanupfailure\n\ngo 1.26.0\n")
	file := filepath.Join(root, "not-a-directory")
	mustWriteFile(t, file, "x")
	t.Setenv(util.EnvOtelcInvocationDir, filepath.Join(file, "invocation"))
	cmd := &cli.Command{Name: "go", SkipFlagParsing: true, Action: GoBuild}
	err := cmd.Run(t.Context(), []string{"otelc", "build", "."})
	require.ErrorContains(t, err, "cleaning the session directory")
}

func TestSnapshotFilesystemErrors(t *testing.T) {
	t.Run("temporary directory", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "not-a-directory")
		mustWriteFile(t, file, "x")
		t.Setenv("TMPDIR", file)
		t.Setenv("TMP", file)
		t.Setenv("TEMP", file)
		snapshot, err := newSetupSnapshot()
		require.Error(t, err)
		assert.Nil(t, snapshot)
	})
	t.Run("stat", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "not-a-directory")
		mustWriteFile(t, file, "x")
		state := newStateManager()
		state.files[filepath.Join(file, "source.go")] = true
		snapshot := &setupSnapshot{invocationDir: t.TempDir()}
		require.Error(t, snapshot.writeOverlay(state))
	})
	t.Run("copy", func(t *testing.T) {
		root := t.TempDir()
		source := filepath.Join(root, "source.go")
		mustWriteFile(t, source, "package main")
		mustWriteFile(t, filepath.Join(root, "overlay"), "not-a-directory")
		state := newStateManager()
		state.files[source] = true
		snapshot := &setupSnapshot{invocationDir: root}
		require.Error(t, snapshot.writeOverlay(state))
	})
	t.Run("write overlay", func(t *testing.T) {
		snapshot := &setupSnapshot{overlayFile: t.TempDir()}
		require.Error(t, snapshot.writeOverlay(newStateManager()))
	})
}

func TestSetupSnapshotOverlay(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	// On macOS and Windows, the temporary directory can have two paths.
	root := resolveCanonicalPath(t.TempDir())
	state := newStateManager()
	changed := filepath.Join(root, "go.mod")
	deleted := filepath.Join(root, "deleted.go")
	created := filepath.Join(root, "created.go")
	absent := filepath.Join(root, "absent.go")
	mustWriteFile(t, changed, "original")
	mustWriteFile(t, deleted, "original")
	require.NoError(t, state.TrackAll(changed, deleted, created, absent))
	mustWriteFile(t, changed, "modified")
	mustWriteFile(t, created, "new")
	require.NoError(t, os.Remove(deleted))

	snapshot, err := newSetupSnapshot()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(snapshot.invocationDir)) })
	require.NoError(t, snapshot.writeOverlay(state))
	require.NoError(t, restoreBeforeCompile(state))
	// A cleanup of the shared work directory must not remove overlay inputs.
	require.NoError(t, os.RemoveAll(util.GetBuildTempDir()))
	content, err := os.ReadFile(snapshot.overlayFile)
	require.NoError(t, err)
	var overlay goOverlay
	require.NoError(t, json.Unmarshal(content, &overlay))
	require.Len(t, overlay.Replace, 3)
	assert.Empty(t, overlay.Replace[deleted])
	assert.NotContains(t, overlay.Replace, absent)
	for path, want := range map[string]string{changed: "modified", created: "new"} {
		data, readErr := os.ReadFile(overlay.Replace[path])
		require.NoError(t, readErr)
		assert.Equal(t, want, string(data))
	}
	original, err := os.ReadFile(changed)
	require.NoError(t, err)
	assert.Equal(t, "original", string(original))
	assert.NoFileExists(t, created)
}

// With -C, the go command looks files up below the directory with its symlinks
// resolved, while setup tracks them below the path the user typed.
func TestSetupSnapshotOverlayResolvesSymlinks(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "link")
	if err = os.Symlink(root, link); err != nil {
		t.Skipf("cannot create a symlink: %v", err)
	}
	mustWriteFile(t, filepath.Join(root, "go.mod"), "original")
	state := newStateManager()
	require.NoError(t, state.TrackAll(filepath.Join(link, "go.mod"), filepath.Join(link, "created.go")))
	mustWriteFile(t, filepath.Join(root, "created.go"), "new")

	snapshot, err := newLockedSnapshot()
	require.NoError(t, err)
	require.NoError(t, snapshot.writeOverlay(state))
	content, err := os.ReadFile(snapshot.overlayFile)
	require.NoError(t, err)
	var overlay goOverlay
	require.NoError(t, json.Unmarshal(content, &overlay))
	for _, name := range []string{"go.mod", "created.go"} {
		assert.FileExists(t, overlay.Replace[filepath.Join(link, name)])
		assert.Equal(t, overlay.Replace[filepath.Join(link, name)], overlay.Replace[filepath.Join(root, name)])
	}
}

func TestNewLockedSnapshotRemovesOldOverlay(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcInvocationDir, "")
	old := util.GetBuildTemp(filepath.Join(lockedOverlayDir, "overlay", "old.go"))
	require.NoError(t, os.MkdirAll(filepath.Dir(old), 0o755))
	mustWriteFile(t, old, "package old")

	snapshot, err := newLockedSnapshot()
	require.NoError(t, err)
	assert.Equal(t, util.GetBuildTemp(filepath.Join(lockedOverlayDir, "overlay.json")), snapshot.overlayFile)
	assert.NoFileExists(t, old)

	// Setup does not track any file when it has nothing to change.
	require.NoError(t, snapshot.writeOverlay(newStateManager()))
	assert.FileExists(t, snapshot.overlayFile)
}

func TestRestoreBeforeCompileFailure(t *testing.T) {
	for _, failure := range []string{"restore", "discard"} {
		t.Run(failure, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			path := filepath.Join(t.TempDir(), "go.mod")
			mustWriteFile(t, path, "original")
			state := newStateManager()
			require.NoError(t, state.Track(path))
			mustWriteFile(t, path, "modified")
			if failure == "restore" {
				require.NoError(t, os.Remove(filepath.Join(util.GetBuildTemp(stateDir), stateSnapshotPath(path))))
			} else {
				require.NoError(t, os.Remove(util.GetBuildTemp(stateFileName)))
				mustWriteFile(t, filepath.Join(util.GetBuildTemp(stateFileName), "block-discard"), "x")
			}
			require.Error(t, restoreBeforeCompile(state))
			if failure == "restore" {
				assert.FileExists(t, util.GetBuildTemp(stateFileName))
			}
		})
	}
}

// While the go command compiles, the files on disk are those of the user, and
// it reads setup's edits from the overlay.
func TestCompileLockedRestoresBeforeCompile(t *testing.T) {
	for _, test := range []struct {
		name, tracked string
		forceMod      bool
		// wantRestored is false when the caller must restore once more.
		wantRestored bool
	}{
		{name: "module", tracked: "go.mod", wantRestored: true},
		{name: "vendored module", tracked: "go.mod", forceMod: true, wantRestored: true},
		{name: "workspace", tracked: goWorkSumFile},
	} {
		t.Run(test.name, func(t *testing.T) {
			cachedBuild(t)
			mustWriteFile(t, test.tracked, "original")
			path, err := filepath.Abs(test.tracked)
			require.NoError(t, err)
			state := newStateManager()
			require.NoError(t, state.Track(path))
			mustWriteFile(t, path, "modified")
			read := func(name string) string {
				t.Helper()
				content, readErr := os.ReadFile(name)
				require.NoError(t, readErr)
				return string(content)
			}

			compileFailure := errors.New("compiler failed")
			restored, err := compileLocked(contextWithStateManager(t.Context(), state), test.forceMod,
				func(_ context.Context, flags ...string) error {
					assert.Equal(t, "original", read(path))
					overlayFile, found := strings.CutPrefix(flags[0], flagOverlay+"=")
					require.True(t, found, flags)
					var overlay goOverlay
					require.NoError(t, json.Unmarshal([]byte(read(overlayFile)), &overlay))
					assert.Equal(t, "modified", read(overlay.Replace[path]))
					assert.Equal(t, test.forceMod, slices.Contains(flags, modReadonly))
					// The go command can add checksums to go.work.sum.
					if !test.wantRestored {
						mustWriteFile(t, path, "changed by the go command")
					}
					return compileFailure
				})
			require.ErrorIs(t, err, compileFailure)
			assert.Equal(t, test.wantRestored, restored)
			if !test.wantRestored {
				require.NoError(t, state.Revert())
			}
			assert.Equal(t, "original", read(path))
		})
	}
}

func TestGoBuildFailsWithoutBuildDir(t *testing.T) {
	cachedBuild(t)
	mustWriteFile(t, "go.mod", "module example.com/app\n\ngo 1.26.0\n")
	file, err := filepath.Abs("go.mod")
	require.NoError(t, err)
	t.Setenv(util.EnvOtelcBuildDir, filepath.Join(file, "build"))
	original := runBuildCmd
	t.Cleanup(func() { runBuildCmd = original })
	runBuildCmd = func(context.Context, []string, ...string) error {
		t.Error("the go command must not run")
		return nil
	}
	stderr, err := buildStderr(t, "build", ".")
	require.ErrorContains(t, err, "failed to create build directory")
	assert.NotContains(t, stderr, "failed build", "there is no directory to report")
}

// A compile with a wrong go.mod on disk would record a wrong stamp, so
// compileLocked must stop when it cannot prepare the files.
func TestCompileLockedStopsBeforeCompile(t *testing.T) {
	for _, test := range []struct {
		name, tracked           string
		noOverlayDir, noOverlay bool
	}{
		{name: "overlay directory cannot be created", tracked: "go.mod", noOverlayDir: true},
		{name: "overlay cannot be written", tracked: "go.mod", noOverlay: true},
		{name: "module cannot be restored", tracked: "go.mod"},
		{name: "workspace cannot be restored", tracked: goWorkSumFile},
	} {
		t.Run(test.name, func(t *testing.T) {
			cachedBuild(t)
			mustWriteFile(t, test.tracked, "original")
			path, err := filepath.Abs(test.tracked)
			require.NoError(t, err)
			state := newStateManager()
			require.NoError(t, state.Track(path))
			mustWriteFile(t, path, "modified")
			switch {
			case test.noOverlayDir:
				t.Setenv(util.EnvOtelcBuildDir, filepath.Join(path, "build"))
			case test.noOverlay:
				// go.mod is a file, so nothing can be below it.
				state.files[filepath.Join(path, "child.go")] = true
			default:
				require.NoError(t, os.Remove(filepath.Join(util.GetWorkTemp(stateDir), stateSnapshotPath(path))))
			}

			restored, err := compileLocked(contextWithStateManager(t.Context(), state), false,
				func(context.Context, ...string) error {
					t.Error("the compile must not run")
					return nil
				})
			require.Error(t, err)
			assert.False(t, restored, "the caller must still restore the files")
			assert.FileExists(t, util.GetWorkTemp(stateFileName))
		})
	}
}

func TestKeepsGoVersion(t *testing.T) {
	for _, test := range []struct {
		name, before, after string
		err                 error
		want                bool
	}{
		{name: "unchanged", before: "go1.26.10", after: "go1.26.10", want: true},
		{name: "go line raised above local Go", before: "go1.25.0", after: "go1.26.0"},
		{name: "toolchain line added", before: "go1.26.10", after: "go1.26.11"},
		{name: "version before setup unknown", after: "go1.26.10"},
		{name: "version after setup unknown", before: "go1.26.10", err: errors.New("go env failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			var gotDir string
			goVersion := func(_ context.Context, dir string) (string, error) {
				gotDir = dir
				return test.after, test.err
			}
			assert.Equal(t, test.want, keepsGoVersion(t.Context(), "module", test.before, goVersion))
			if test.before != "" {
				assert.Equal(t, "module", gotDir)
			}
		})
	}
}

func TestSelectedGoVersion(t *testing.T) {
	version := runtime.Version()
	if !strings.HasPrefix(version, "go1.") || strings.ContainsAny(version, " -") {
		t.Skipf("toolchain %q cannot be selected by GOTOOLCHAIN", version)
	}
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "go.mod"), "module example.com/app\n\ngo 1.25.0\n")
	t.Setenv("GOTOOLCHAIN", version)
	t.Setenv("GOFLAGS", "")

	got, err := selectedGoVersion(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, version, got)

	// -json in GOFLAGS would make go env print JSON.
	t.Setenv("GOFLAGS", "-json")
	got, err = selectedGoVersion(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, version, got)

	missing := filepath.Join(dir, "missing")
	_, err = selectedGoVersion(t.Context(), missing)
	require.Error(t, err)

	assert.Empty(t, goVersionBeforeSetup(t.Context(), false, dir))
	assert.Equal(t, version, goVersionBeforeSetup(t.Context(), true, dir))
	assert.Empty(t, goVersionBeforeSetup(t.Context(), true, missing))
}

func TestCheckGoToolchainVersion(t *testing.T) {
	stub := func(version string, err error) goVersionFunc {
		return func(_ context.Context, _ string) (string, error) {
			return version, err
		}
	}

	tests := []struct {
		name     string
		built    string
		selected string
		selErr   error
		wantErr  string
	}{
		{
			name:     "same minor version different patch allowed",
			built:    "go1.26.0",
			selected: "go1.26.10",
		},
		{
			name:     "older selected toolchain allowed",
			built:    "go1.27.5",
			selected: "go1.26.10",
		},
		{
			name:     "newer selected prerelease rejected",
			built:    "go1.26.10",
			selected: "go1.28rc1",
			wantErr:  "otelc was built with go1.26.10 and cannot parse go1.28rc1 sources; rebuild or reinstall otelc with go1.28 or newer",
		},
		{
			name:     "newer selected release rejected",
			built:    "go1.27.5",
			selected: "go1.28.0",
			wantErr:  "otelc was built with go1.27.5 and cannot parse go1.28.0 sources; rebuild or reinstall otelc with go1.28 or newer",
		},
		{
			name:     "unparsable built version skipped",
			built:    "devel go1.26-abc",
			selected: "go1.28.0",
		},
		{
			name:     "unparsable selected version skipped",
			built:    "go1.26.10",
			selected: "devel go1.28-abc",
		},
		{
			name:     "selected version lookup error skipped",
			built:    "go1.26.10",
			selected: "",
			selErr:   assert.AnError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkGoToolchainVersion(t.Context(), t.TempDir(), tc.built, stub(tc.selected, tc.selErr))
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.wantErr)
		})
	}
}
