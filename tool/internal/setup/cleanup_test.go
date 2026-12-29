// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestCleanup(t *testing.T) {
	tests := []struct {
		name          string
		setup         func(t *testing.T, dir string) context.Context
		expectRemoved []string
	}{
		{
			name: "removes all artifacts when they exist",
			setup: func(t *testing.T, dir string) context.Context {
				t.Helper()
				// track otelc.runtime.go in the state manager so it is removed when Cleanup is called
				stateManager := newStateManager()
				otelcRuntimeGoPath := filepath.Join(dir, otelcRuntimeFile)
				require.NoError(t, stateManager.Track(otelcRuntimeGoPath))
				mustWriteFile(t, otelcRuntimeGoPath, "package main \n\n// dummy runtime file")
				// The instrumentation package is extracted inside .otelc-build/pkg/,
				// not at the project root. It is removed as part of .otelc-build/ cleanup.
				mustWriteFile(t, filepath.Join(dir, util.BuildTempDir, "pkg", "a.go"), "dummy")
				mustWriteFile(t, filepath.Join(dir, util.BuildTempDir, "matched.json"), "{}")
				return contextWithStateManager(t.Context(), stateManager)
			},
			expectRemoved: []string{
				otelcRuntimeFile,
				util.BuildTempDir,
			},
		},
		{
			name:  "idempotent when no artifacts exist",
			setup: func(_ *testing.T, _ string) context.Context { return t.Context() },
			expectRemoved: []string{
				otelcRuntimeFile,
				util.BuildTempDir,
			},
		},
		{
			name: "partial cleanup when only runtime file exists",
			setup: func(t *testing.T, dir string) context.Context {
				t.Helper()
				stateManager := newStateManager()
				otelcRuntimeGoPath := filepath.Join(dir, otelcRuntimeFile)
				require.NoError(t, stateManager.Track(otelcRuntimeGoPath))
				mustWriteFile(t, otelcRuntimeGoPath, "package main\n\n// dummy runtime file")
				return contextWithStateManager(t.Context(), stateManager)
			},
			expectRemoved: []string{
				otelcRuntimeFile,
				util.BuildTempDir,
			},
		},
		{
			name: "partial cleanup when only build temp dir exists",
			setup: func(t *testing.T, dir string) context.Context {
				t.Helper()
				mustWriteFile(t, filepath.Join(dir, util.BuildTempDir, "matched.json"), "{}")
				return t.Context()
			},
			expectRemoved: []string{
				otelcRuntimeFile,
				util.BuildTempDir,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Chdir(tmpDir)

			ctx := tt.setup(t, tmpDir)

			err := Cleanup(ctx, true)
			if err != nil {
				t.Fatalf("Cleanup() returned unexpected error: %v", err)
			}

			for _, path := range tt.expectRemoved {
				full := filepath.Join(tmpDir, path)
				if util.PathExists(full) {
					t.Errorf("expected %q to be removed, but it still exists", path)
				}
			}
		})
	}
}

func TestCleanupRestoresState(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	const originalContent = "module original.com\n\ngo 1.24.0\n"
	const modifiedContent = "module modified.com\n\ngo 1.24.0\n"

	goModPath := filepath.Join(tmpDir, "go.mod")
	otelcRuntimeGoPath := filepath.Join(tmpDir, otelcRuntimeFile)
	stateJSONContent, err := json.Marshal([]string{goModPath, "-" + otelcRuntimeGoPath})
	if err != nil {
		t.Fatalf("failed to marshal state to JSON: %v", err)
	}

	// Simulate what GoBuild does: write an otelc.runtime.go file,
	// then write a modified go.mod and a backup of the original.
	mustWriteFile(t, otelcRuntimeGoPath, "package main\n")
	mustWriteFile(t, goModPath, modifiedContent)
	mustWriteFile(
		t,
		filepath.Join(tmpDir, util.BuildTempDir, stateDir, stateSnapshotPath(goModPath)),
		originalContent,
	)
	mustWriteFile(t, filepath.Join(tmpDir, util.BuildTempDir, stateFileName), string(stateJSONContent))

	if err = Cleanup(t.Context(), true); err != nil {
		t.Fatalf("Cleanup() returned unexpected error: %v", err)
	}

	// go.mod should be restored to the original content.
	got, readErr := os.ReadFile(goModPath)
	if readErr != nil {
		t.Fatalf("failed to read go.mod after cleanup: %v", readErr)
	}
	if string(got) != originalContent {
		t.Errorf("go.mod content = %q, want %q", string(got), originalContent)
	}

	// otelc.runtime.go should be removed after cleanup.
	if util.PathExists(otelcRuntimeGoPath) {
		t.Errorf("expected otelc.runtime.go to be removed after cleanup, but it still exists at %s", otelcRuntimeGoPath)
	}

	// .otelc-build/ should be removed after restoration.
	if util.PathExists(filepath.Join(tmpDir, util.BuildTempDir)) {
		t.Error("expected .otelc-build/ to be removed after cleanup")
	}
}

func TestCleanupRestoresMultiModState(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	type fileCase struct {
		path     string
		original string
		modified string
	}

	files := []fileCase{
		{
			path:     filepath.Join(tmpDir, "go.work.sum"),
			original: "// original go.work.sum content",
			modified: "// modified go.work.sum content",
		},
		{
			path:     filepath.Join(tmpDir, "pkgA", "go.mod"),
			original: "module original.pkga.com\n\ngo 1.24.0\n",
			modified: "module modified.pkga.com\n\ngo 1.24.0\n",
		},
		{
			path:     filepath.Join(tmpDir, "pkgA", otelcRuntimeFile),
			original: "",
			modified: "package main\n",
		},
		{
			path:     filepath.Join(tmpDir, "pkgB", "go.mod"),
			original: "module original.pkgb.com\n\ngo 1.24.0\n",
			modified: "module modified.pkgb.com\n\ngo 1.24.0\n",
		},
		{
			path:     filepath.Join(tmpDir, "pkgB", otelcRuntimeFile),
			original: "",
			modified: "package main\n",
		},
	}

	mustWriteFile(t, filepath.Join(tmpDir, "go.work"), "go 1.24\n\nuse ./pkgA\nuse ./pkgB")

	statePaths := make([]string, 0, len(files))
	for _, f := range files {
		mustWriteFile(t, f.path, f.modified)
		if f.original != "" {
			statePath := filepath.Join(tmpDir, util.BuildTempDir, stateDir, stateSnapshotPath(f.path))
			mustWriteFile(t, statePath, f.original)
			statePaths = append(statePaths, f.path)
		} else {
			statePaths = append(statePaths, "-"+f.path)
		}
	}

	stateJSONContent, err := json.Marshal(statePaths)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	mustWriteFile(t, filepath.Join(tmpDir, util.BuildTempDir, stateFileName), string(stateJSONContent))

	if err = Cleanup(t.Context(), false); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	for _, f := range files {
		if f.original == "" {
			if util.PathExists(f.path) {
				t.Errorf("%s should not exist", f.path)
			}
			continue
		}

		got, readErr := os.ReadFile(f.path)
		if readErr != nil {
			t.Fatalf("read %s: %v", f.path, readErr)
		}

		if string(got) != f.original {
			t.Errorf("%s content = %q, want %q", f.path, string(got), f.original)
		}
	}
}

func TestCleanupKeepsBuildDir(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	const originalContent = "module original.com\n\ngo 1.24.0\n"
	const modifiedContent = "module modified.com\n\ngo 1.24.0\n"

	goModPath := filepath.Join(tmpDir, "go.mod")
	otelcRuntimeGoPath := filepath.Join(tmpDir, otelcRuntimeFile)
	stateJSONContent, err := json.Marshal([]string{goModPath, "-" + otelcRuntimeGoPath})
	if err != nil {
		t.Fatalf("failed to marshal backup state to JSON: %v", err)
	}

	// Simulate a completed build: modified go.mod, backup, runtime file, and build artifacts.
	mustWriteFile(t, goModPath, modifiedContent)
	mustWriteFile(
		t,
		filepath.Join(tmpDir, util.BuildTempDir, stateDir, stateSnapshotPath(goModPath)),
		originalContent,
	)
	mustWriteFile(t, filepath.Join(tmpDir, util.BuildTempDir, stateFileName), string(stateJSONContent))
	mustWriteFile(t, filepath.Join(tmpDir, util.BuildTempDir, "matched.json"), "{}")
	mustWriteFile(t, otelcRuntimeGoPath, "package main \n\n// dummy runtime file")

	err = Cleanup(t.Context(), false)
	if err != nil {
		t.Fatalf("Cleanup(cleanAll=false) returned unexpected error: %v", err)
	}

	// go.mod should be restored to the original content.
	got, readErr := os.ReadFile(goModPath)
	if readErr != nil {
		t.Fatalf("failed to read go.mod after cleanup: %v", readErr)
	}
	if string(got) != originalContent {
		t.Errorf("go.mod content = %q, want %q", string(got), originalContent)
	}

	// otelc.runtime.go should be removed.
	if util.PathExists(filepath.Join(tmpDir, otelcRuntimeFile)) {
		t.Error("expected otelc.runtime.go to be removed after Cleanup(cleanAll=false)")
	}

	// .otelc-build/ should still exist (kept for debugging).
	if !util.PathExists(filepath.Join(tmpDir, util.BuildTempDir)) {
		t.Error("expected .otelc-build/ to be kept after Cleanup(cleanAll=false), but it was removed")
	}
}

func TestCleanupKeepsBuildDirNoArtifacts(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)

	// No artifacts exist — Cleanup(cleanAll=false) should not panic or fail.
	err := Cleanup(t.Context(), false)
	if err != nil {
		t.Fatalf("Cleanup(cleanAll=false) returned unexpected error: %v", err)
	}
}

func TestCleanup_RecoversAfterCrash(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)

	goMod := filepath.Join(tmp, "go.mod")
	mustWriteFile(t, goMod, "module example.com/app\n")

	dying := newStateManager()
	require.NoError(t, dying.Track(goMod))
	mustWriteFile(t, goMod, "module example.com/app\n\nreplace x => ./.otelc-build/x\n")

	// Fresh process, no state manager in the context: Cleanup must load the
	// manifest from disk, restore the tree, and discard the consumed state.
	require.NoError(t, Cleanup(t.Context(), false))

	content, err := os.ReadFile(goMod)
	require.NoError(t, err)
	assert.Equal(t, "module example.com/app\n", string(content))
	assert.False(t, util.PathExists(util.GetBuildTemp(stateFileName)), "consumed manifest must be discarded")
	assert.False(t, util.PathExists(util.GetBuildTemp(stateDir)), "consumed snapshots must be discarded")
}

func TestCleanup_KeepsSnapshotsWhenRevertFails(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)

	goMod := filepath.Join(tmp, "go.mod")
	otherFile := filepath.Join(tmp, "other.txt")
	mustWriteFile(t, goMod, "module example.com/app\n")
	mustWriteFile(t, otherFile, "keep me\n")

	dying := newStateManager()
	require.NoError(t, dying.Track(goMod))
	require.NoError(t, dying.Track(otherFile))

	// Sabotage one snapshot so Revert fails partially.
	require.NoError(t, os.Remove(filepath.Join(util.GetBuildTemp(stateDir), stateSnapshotPath(otherFile))))

	require.NoError(t, Cleanup(t.Context(), true))

	// Even with cleanAll, a failed revert must not delete the remaining
	// snapshots as they are the only path left to recovery.
	assert.True(t, util.PathExists(util.GetBuildTemp(stateFileName)),
		"manifest must survive a failed revert even with cleanAll")
	assert.True(t, util.PathExists(filepath.Join(util.GetBuildTemp(stateDir), stateSnapshotPath(goMod))),
		"snapshots must survive a failed revert even with cleanAll")
}

// mustWriteFile creates a file with the given content, creating parent dirs as needed.
func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("failed to create dirs for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write file %s: %v", path, err)
	}
}

// leaveInterruptedBuild mimics a build that is killed after it changed go.mod
// and generated a tool file: the manifest and the snapshots stay behind.
func leaveInterruptedBuild(t *testing.T, dir string) string {
	t.Helper()

	goMod := filepath.Join(dir, "go.mod")
	toolFile := filepath.Join(dir, toolFileCanonical)
	mustWriteFile(t, goMod, "module example.com/app\n\ngo 1.25.0\n")

	dying := newStateManager()
	require.NoError(t, dying.TrackAll(goMod, toolFile))
	mustWriteFile(t, goMod, "module example.com/app\n\ngo 1.25.0\n\nreplace x => ./.otelc-build/x\n")
	mustWriteFile(t, toolFile, "package tools\n")
	return goMod
}

func TestRestoreInterruptedBuild(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	goMod := leaveInterruptedBuild(t, tmp)
	toolFile := filepath.Join(tmp, toolFileCanonical)

	require.NoError(t, restoreInterruptedBuild(t.Context()))

	content, err := os.ReadFile(goMod)
	require.NoError(t, err)
	assert.Equal(t, "module example.com/app\n\ngo 1.25.0\n", string(content))
	assert.NoFileExists(t, toolFile)
	assert.NoFileExists(t, util.GetBuildTemp(stateFileName))
	assert.NoDirExists(t, util.GetBuildTemp(stateDir))
}

func TestRestoreInterruptedBuildWithoutManifest(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	goMod := filepath.Join(tmp, "go.mod")
	mustWriteFile(t, goMod, "module example.com/app\n")

	require.NoError(t, restoreInterruptedBuild(t.Context()))

	content, err := os.ReadFile(goMod)
	require.NoError(t, err)
	assert.Equal(t, "module example.com/app\n", string(content))
}

func TestRestoreInterruptedBuildInvalidManifest(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	mustWriteFile(t, util.GetBuildTemp(stateFileName), "{not json")

	err := restoreInterruptedBuild(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to decode state JSON")
}

func TestRestoreInterruptedBuildKeepsStateWhenRestoreFails(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	goMod := filepath.Join(tmp, "go.mod")
	mustWriteFile(t, goMod, "module example.com/app\n\nreplace x => ./y\n")
	// The manifest names go.mod, but its snapshot is gone.
	mustWriteFile(t, util.GetBuildTemp(stateFileName), `["`+filepath.ToSlash(goMod)+`"]`)

	err := restoreInterruptedBuild(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "restoring the files of an interrupted build")
	assert.FileExists(t, util.GetBuildTemp(stateFileName))
}

func TestRunGoBuildRestoresInterruptedBuild(t *testing.T) {
	setupTestModule(t, nil)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	goMod := leaveInterruptedBuild(t, cwd)

	cmd := &cli.Command{
		Name:            "go",
		SkipFlagParsing: true,
		Action:          GoBuild,
	}
	// A package that does not exist makes Setup fail before it tracks any
	// file, so only the restore of the interrupted build can change go.mod.
	require.Error(t, cmd.Run(t.Context(), []string{"go", "build", "./nonexistent_pkg"}))

	content, readErr := os.ReadFile(goMod)
	require.NoError(t, readErr)
	assert.Equal(t, "module example.com/app\n\ngo 1.25.0\n", string(content))
}

func TestRestoreInterruptedBuildWhenStateCannotBeDiscarded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions do not prevent removal on Windows")
	}
	tmp := t.TempDir()
	t.Chdir(tmp)
	goMod := leaveInterruptedBuild(t, tmp)
	// The files are restored, but the manifest cannot be removed from a
	// read-only build directory. That is only worth a warning.
	buildDir := filepath.Dir(util.GetBuildTemp(stateFileName))
	require.NoError(t, os.Chmod(buildDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(buildDir, 0o755) })

	require.NoError(t, restoreInterruptedBuild(t.Context()))

	content, err := os.ReadFile(goMod)
	require.NoError(t, err)
	assert.Equal(t, "module example.com/app\n\ngo 1.25.0\n", string(content))
}

func TestRunGoBuildStopsWhenInterruptedBuildCannotBeRestored(t *testing.T) {
	setupTestModule(t, nil)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	goMod := filepath.Join(cwd, "go.mod")
	before, err := os.ReadFile(goMod)
	require.NoError(t, err)
	// The manifest names go.mod, but its snapshot is gone.
	mustWriteFile(t, util.GetBuildTemp(stateFileName), `["`+filepath.ToSlash(goMod)+`"]`)

	cmd := &cli.Command{
		Name:            "go",
		SkipFlagParsing: true,
		Action:          GoBuild,
	}
	err = cmd.Run(t.Context(), []string{"go", "build", "./..."})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "restoring the files of an interrupted build")
	after, readErr := os.ReadFile(goMod)
	require.NoError(t, readErr)
	assert.Equal(t, string(before), string(after))
}

func TestCleanup_ReturnsRevertErrorWhenKeepingBuildDir(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)

	goMod := filepath.Join(tmp, "go.mod")
	otherFile := filepath.Join(tmp, "other.txt")
	mustWriteFile(t, goMod, "module example.com/app\n")
	mustWriteFile(t, otherFile, "keep me\n")

	dying := newStateManager()
	require.NoError(t, dying.Track(goMod))
	require.NoError(t, dying.Track(otherFile))
	require.NoError(t, os.Remove(filepath.Join(util.GetBuildTemp(stateDir), stateSnapshotPath(otherFile))))

	origStderr := os.Stderr
	r, w, pipeErr := os.Pipe()
	require.NoError(t, pipeErr)
	os.Stderr = w                             //nolint:reassign // capture cleanup warning emitted to stderr
	defer func() { os.Stderr = origStderr }() //nolint:reassign // restore original os.Stderr

	cleanupErr := Cleanup(t.Context(), false)
	require.NoError(t, w.Close())
	stderrBytes, readErr := io.ReadAll(r)
	require.NoError(t, readErr)

	require.Error(t, cleanupErr)
	assert.Contains(t, string(stderrBytes), "state could not be fully reverted")
	assert.True(t, util.PathExists(util.GetBuildTemp(stateFileName)),
		"manifest must survive a failed revert")
}

func TestRunGoBuildReturnsErrorWhenRestoreFails(t *testing.T) {
	setupTestModule(t, nil)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	goMod := filepath.Join(cwd, "go.mod")
	snapshotFile := filepath.Join(util.GetBuildTemp(stateDir), stateSnapshotPath(goMod))

	origRunBuildCmd := runBuildCmd
	t.Cleanup(func() { runBuildCmd = origRunBuildCmd })
	runBuildCmd = func(_ context.Context, _ []string, _ ...string) error {
		return os.Remove(snapshotFile)
	}

	cmd := &cli.Command{
		Name:            "go",
		SkipFlagParsing: true,
		Action: func(ctx context.Context, c *cli.Command) error {
			// -cover compiles with setup's edits on disk, so Cleanup(ctx, false) restores them before return.
			_, buildErr := runGoBuild(ctx, c, nil)
			return buildErr
		},
	}
	err = cmd.Run(t.Context(), []string{"go", "build", "-cover", "."})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reverting modified project files")
}

// disableGoTelemetry turns off the telemetry of the go commands a test runs with
// home as its home directory. A go command starts a process that writes
// telemetry files there and can outlive it, and removing home then fails.
func disableGoTelemetry(t *testing.T, home string) {
	t.Helper()
	// os.UserConfigDir must not return the directory of the real user.
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("AppData", filepath.Join(home, "config"))
	config, err := os.UserConfigDir()
	require.NoError(t, err)
	inHome, err := filepath.Rel(home, config)
	require.NoError(t, err)
	require.True(t, filepath.IsLocal(inHome), config)
	// This is the file that go telemetry off writes.
	mode := filepath.Join(config, "go", "telemetry", "mode")
	require.NoError(t, os.MkdirAll(filepath.Dir(mode), 0o755))
	mustWriteFile(t, mode, "off")
}

// cachedBuild makes the test a build that keeps its files outside the project.
// The work directory is an empty temporary directory. It returns the directory of
// the build files.
func cachedBuild(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	setUserCacheDir(t, home)
	disableGoTelemetry(t, home)
	workDir := t.TempDir()
	t.Chdir(workDir)
	clearNestedBuildEnv(t)
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv(util.EnvOtelcSessionDir, "")
	t.Setenv(util.EnvOtelcInvocationDir, "")
	t.Setenv(envUnlockedCompile, "")
	buildDir, err := util.CachedBuildDir()
	require.NoError(t, err)
	t.Setenv(util.EnvOtelcBuildDir, buildDir)
	return buildDir
}

func TestCleanupRemovesBothBuildDirs(t *testing.T) {
	buildDir := cachedBuild(t)
	// otelc cleanup is another process, which does not know the directory.
	t.Setenv(util.EnvOtelcBuildDir, "")
	mustWriteFile(t, "go.mod", "module example.com/app\n")
	state := newStateManager()
	require.NoError(t, state.Track("go.mod"))
	require.NoError(t, state.Commit())
	mustWriteFile(t, "go.mod", "module example.com/changed\n")
	require.NoError(t, os.MkdirAll(buildDir, 0o755))
	mustWriteFile(t, filepath.Join(buildDir, "matched.json"), "[]")

	require.NoError(t, Cleanup(t.Context(), true))

	assert.NoDirExists(t, buildDir)
	assert.NoDirExists(t, util.GetWorkTempDir())
	content, err := os.ReadFile("go.mod")
	require.NoError(t, err)
	assert.Equal(t, "module example.com/app\n", string(content))
}

func TestCleanupWarnsWhenBuildDirCannotBeRemoved(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the directory mode does not stop this user")
	}
	buildDir := cachedBuild(t)
	kept := filepath.Join(buildDir, "kept")
	require.NoError(t, os.MkdirAll(kept, 0o755))
	mustWriteFile(t, filepath.Join(kept, "file"), "x")
	require.NoError(t, os.Chmod(kept, 0o555))
	t.Cleanup(func() { _ = os.Chmod(kept, 0o755) })
	require.NoError(t, os.MkdirAll(util.GetWorkTempDir(), 0o755))

	var log bytes.Buffer
	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.NewTextHandler(&log, nil)))
	require.NoError(t, Cleanup(ctx, true))

	assert.Contains(t, log.String(), "failed to remove build temp dir")
	assert.DirExists(t, buildDir)
	assert.NoDirExists(t, util.GetWorkTempDir(), "the other directory must still be removed")
}

func TestRemoveCachedBuildDir(t *testing.T) {
	for _, test := range []struct {
		name                string
		inProject, unlocked bool
		wantKept            bool
	}{
		{name: "outside the project"},
		{name: "in the project", inProject: true, wantKept: true},
		{name: "unlocked builds can still use it", unlocked: true, wantKept: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cachedBuild(t)
			if test.inProject {
				t.Setenv(util.EnvOtelcBuildDir, "")
			}
			if test.unlocked {
				t.Setenv(envUnlockedCompile, "1")
			}
			require.NoError(t, util.EnsureBuildTempDir())
			log, err := os.Create(util.GetDebugLogFile())
			require.NoError(t, err)
			writer := util.NewBufferedLogWriter(log)
			t.Cleanup(func() { require.NoError(t, writer.Close()) })

			removeCachedBuildDir(util.ContextWithLogWriter(t.Context(), writer))

			assert.Equal(t, test.wantKept, util.PathExists(util.GetBuildTempDir()))
		})
	}
}
