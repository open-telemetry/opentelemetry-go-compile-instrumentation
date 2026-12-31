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
		require.Error(t, snapshot.writeOverlay(state, ""))
	})
	t.Run("copy", func(t *testing.T) {
		root := t.TempDir()
		source := filepath.Join(root, "source.go")
		mustWriteFile(t, source, "package main")
		mustWriteFile(t, filepath.Join(root, "overlay"), "not-a-directory")
		state := newStateManager()
		state.files[source] = true
		snapshot := &setupSnapshot{invocationDir: root}
		require.Error(t, snapshot.writeOverlay(state, ""))
	})
	t.Run("write overlay", func(t *testing.T) {
		snapshot := &setupSnapshot{overlayFile: t.TempDir()}
		require.Error(t, snapshot.writeOverlay(newStateManager(), ""))
	})
}

func TestSetupSnapshotOverlay(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	root := t.TempDir()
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
	require.NoError(t, snapshot.writeOverlay(state, ""))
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

	assert.Empty(t, goVersionBeforeSetup(t.Context(), nil, dir))
	assert.Equal(t, version, goVersionBeforeSetup(t.Context(), &setupSnapshot{}, dir))
	assert.Empty(t, goVersionBeforeSetup(t.Context(), &setupSnapshot{}, missing))
}

func TestSetupSnapshotMergeImportOverlay(t *testing.T) {
	t.Run("merges replacement and deletion entries", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "otelc_imports.go")
		mustWriteFile(t, src, "package app\nimport _ \"fmt\"\n")

		targetAdd := filepath.Join(dir, "app", "otelc_imports.go")
		targetDel := filepath.Join(dir, "app", "deleted.go")
		overlayFile := filepath.Join(dir, "import-overlay.json")
		raw, err := json.Marshal(goOverlay{Replace: map[string]string{
			targetAdd: src,
			targetDel: "",
		}})
		require.NoError(t, err)
		mustWriteFile(t, overlayFile, string(raw))

		snap := &setupSnapshot{invocationDir: filepath.Join(dir, "inv")}
		replace := make(map[string]string)
		require.NoError(t, snap.mergeImportOverlay(replace, overlayFile))

		val, ok := replace[targetDel]
		assert.True(t, ok)
		assert.Empty(t, val)
		require.FileExists(t, replace[targetAdd])
		got, err := os.ReadFile(replace[targetAdd])
		require.NoError(t, err)
		assert.Equal(t, "package app\nimport _ \"fmt\"\n", string(got))
	})

	t.Run("rejects missing, invalid, conflicting, and unreadable overlays", func(t *testing.T) {
		dir := t.TempDir()
		snap := &setupSnapshot{
			invocationDir: filepath.Join(dir, "inv"),
			overlayFile:   filepath.Join(dir, "inv", "overlay.json"),
		}

		err := snap.mergeImportOverlay(map[string]string{}, filepath.Join(dir, "missing.json"))
		require.ErrorContains(t, err, "reading import overlay")

		badJSON := filepath.Join(dir, "bad.json")
		mustWriteFile(t, badJSON, "{not-json")
		err = snap.mergeImportOverlay(map[string]string{}, badJSON)
		require.ErrorContains(t, err, "parsing import overlay")

		conflictOverlay := filepath.Join(dir, "conflict.json")
		raw, err := json.Marshal(goOverlay{Replace: map[string]string{"/app/a.go": "/tmp/a.go"}})
		require.NoError(t, err)
		mustWriteFile(t, conflictOverlay, string(raw))
		err = snap.mergeImportOverlay(map[string]string{"/app/a.go": "/existing"}, conflictOverlay)
		require.ErrorContains(t, err, "overlay path conflict")

		missingSrcOverlay := filepath.Join(dir, "missing-src.json")
		raw, err = json.Marshal(goOverlay{Replace: map[string]string{
			filepath.Join(dir, "app", "a.go"): filepath.Join(dir, "does-not-exist.go"),
		}})
		require.NoError(t, err)
		mustWriteFile(t, missingSrcOverlay, string(raw))
		err = snap.mergeImportOverlay(map[string]string{}, missingSrcOverlay)
		require.Error(t, err)

		state := newStateManager()
		err = snap.writeOverlay(state, badJSON)
		require.ErrorContains(t, err, "parsing import overlay")
	})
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
