// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/session"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestSessionOwnership(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcSessionDir, "")
	owned := util.GetBuildTemp(util.SessionTempDir)
	require.NoError(t, os.MkdirAll(owned, 0o755))

	env := sessionEnv(nil)
	assert.Equal(t, []string{util.EnvOtelcSessionDir + "=" + owned}, env)
	require.NoError(t, cleanupOwnedSession())
	assert.NoDirExists(t, owned, "a build that owns its session cleans it")

	// A build that inherits a session neither re-exports nor cleans it.
	inherited := t.TempDir()
	t.Setenv(util.EnvOtelcSessionDir, inherited)
	assert.Empty(t, sessionEnv(nil))
	require.NoError(t, cleanupOwnedSession())
	assert.DirExists(t, inherited)
}

func TestResolutionScopeTracksModuleFiles(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	modDir := t.TempDir()
	mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com/scope\n\ngo 1.24\n")

	scope := func() string {
		t.Helper()
		require.NoError(t, writeResolutionScope(t.Context(), modDir, []string{modDir}))
		content, err := os.ReadFile(util.GetResolutionScopeFile())
		require.NoError(t, err)
		return string(content)
	}
	first := scope()
	assert.Equal(t, first, scope(), "the scope is deterministic")

	mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com/scope\n\ngo 1.25\n")
	assert.NotEqual(t, first, scope(), "an edited go.mod changes the scope")

	second := scope()
	// Pick a GOARCH other than the one the environment may already set, as
	// CI does on arm64 runners.
	otherArch := "arm64"
	if os.Getenv("GOARCH") == otherArch {
		otherArch = "amd64"
	}
	t.Setenv("GOARCH", otherArch)
	assert.NotEqual(t, second, scope(), "another GOARCH changes the scope")
}

// TestResolutionScopeTracksImplicitWorkspace covers a go.work that go finds
// in a parent directory of the module: the module's own files are the same,
// but the workspace decides which dependencies resolve, so builds with and
// without it, or with another go.work.sum, must not share memo entries.
func TestResolutionScopeTracksImplicitWorkspace(t *testing.T) {
	t.Setenv("GOWORK", "")
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcSessionDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	root := t.TempDir()
	modDir := filepath.Join(root, "mod")
	mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com/scope\n\ngo 1.24\n")

	scope := func() string {
		t.Helper()
		require.NoError(t, writeResolutionScope(t.Context(), modDir, []string{modDir}))
		content, err := os.ReadFile(util.GetResolutionScopeFile())
		require.NoError(t, err)
		return string(content)
	}
	archive := filepath.Join(t.TempDir(), "a.a")
	mustWriteFile(t, archive, "a")

	alone := scope()
	session.Open(nil).Store("example.com/a", map[string]string{"example.com/a": archive}, nil)
	_, _, ok := session.Open(nil).Lookup("example.com/a", nil)
	require.True(t, ok)

	mustWriteFile(t, filepath.Join(root, "go.work"), "go 1.24\n\nuse ./mod\n")
	inWorkspace := scope()
	assert.NotEqual(t, alone, inWorkspace, "an implicit parent go.work changes the scope")
	_, _, ok = session.Open(nil).Lookup("example.com/a", nil)
	assert.False(t, ok, "a build in the workspace must not reuse entries from a build outside it")

	mustWriteFile(t, filepath.Join(root, "go.work.sum"), "example.com/x v1.0.0 h1:abc=\n")
	assert.NotEqual(t, inWorkspace, scope(), "an edited go.work.sum changes the scope")
}

// TestResolutionScopeFollowsBuildDirectory covers one module built from two
// child directories with their own go.work: the module root resolves no
// workspace, so only the build directory tells the two builds apart.
func TestResolutionScopeFollowsBuildDirectory(t *testing.T) {
	t.Setenv("GOWORK", "")
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcSessionDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	modDir := t.TempDir()
	mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com/scope\n\ngo 1.24\n")
	for _, sub := range []string{"a", "b"} {
		mustWriteFile(t, filepath.Join(modDir, sub, "go.work"),
			"go 1.24\n\nuse ..\n\nreplace example.com/dep => ../dep"+sub+"\n")
	}

	scope := func(buildDir string) string {
		t.Helper()
		require.NoError(t, writeResolutionScope(t.Context(), buildDir, []string{modDir}))
		content, err := os.ReadFile(util.GetResolutionScopeFile())
		require.NoError(t, err)
		return string(content)
	}
	assert.NotEqual(t, scope(filepath.Join(modDir, "a")), scope(filepath.Join(modDir, "b")),
		"builds run from directories with different go.work files must not share a scope")
}

func TestBuildCommandDir(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	dir1, dir2 := t.TempDir(), t.TempDir()

	for _, tt := range []struct {
		name  string
		flags []string
		want  string
	}{
		{name: "no change-dir uses cwd", flags: nil, want: wd},
		{name: "no change-dir among other flags", flags: []string{"-tags=x", "-trimpath"}, want: wd},
		{name: "separate -C", flags: []string{"-tags=x", "-C", dir1}, want: dir1},
		{name: "joined -C=", flags: []string{"-C=" + dir1}, want: dir1},
		{name: "separate --C", flags: []string{"--C", dir1}, want: dir1},
		{name: "joined --C=", flags: []string{"--C=" + dir1}, want: dir1},
		{name: "last change-dir wins", flags: []string{"-C", dir1, "--C=" + dir2}, want: dir2},
		{name: "last change-dir wins reversed", flags: []string{"--C", dir2, "-C=" + dir1}, want: dir1},
		{name: "-tags value -C=other is not a change-dir", flags: []string{"-tags", "-C=other"}, want: wd},
		{name: "-tags value --C=other is not a change-dir", flags: []string{"-tags", "--C=other"}, want: wd},
		{name: "-tags value -C is not a change-dir", flags: []string{"-tags", "-C", "-trimpath"}, want: wd},
		{name: "-ldflags value starting with -C", flags: []string{"-ldflags", "-Cfoo", "-C", dir1}, want: dir1},
		{name: "-gcflags value --C=x before a real -C", flags: []string{"-gcflags", "--C=x", "-C=" + dir2}, want: dir2},
		{name: "-o value -C=other is not a change-dir", flags: []string{"-o", "-C=other"}, want: wd},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, dirErr := buildCommandDir(tt.flags)
			require.NoError(t, dirErr)
			assert.Equal(t, tt.want, got)
		})
	}

	rel, err := buildCommandDir([]string{"-C", "sub"})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(wd, "sub"), rel, "a relative change-dir is made absolute")
}

func TestResolutionScopeErrors(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	modDir := t.TempDir()
	mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com/scope\n\ngo 1.24\n")
	missing := filepath.Join(t.TempDir(), "missing")

	// go env cannot run in a directory that does not exist, so the scope
	// cannot know the workspace and must not be written.
	require.Error(t, writeResolutionScope(t.Context(), missing, []string{modDir}))
	require.Error(t, writeResolutionScope(t.Context(), modDir, []string{missing}))
	assert.NoFileExists(t, util.GetResolutionScopeFile())

	t.Run("unavailable executable", func(t *testing.T) {
		originalExe := executablePath
		t.Cleanup(func() { executablePath = originalExe })
		executablePath = func() (string, error) { return missing, nil }

		err := writeResolutionScope(t.Context(), modDir, []string{modDir})
		require.ErrorIs(t, err, os.ErrNotExist)
		assert.NoFileExists(t, util.GetResolutionScopeFile())
	})

	// A scope file that cannot be written is an error, not a silent skip.
	require.NoError(t, os.MkdirAll(util.GetResolutionScopeFile(), 0o755))
	require.Error(t, writeResolutionScope(t.Context(), modDir, []string{modDir}))
}

func TestResolvedGoWork(t *testing.T) {
	t.Setenv("GOWORK", "")
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "go.work"), "go 1.24\n")
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))

	got, err := resolvedGoWork(t.Context(), sub)
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(filepath.Join(root, "go.work"))
	require.NoError(t, err)
	gotResolved, err := filepath.EvalSymlinks(got)
	require.NoError(t, err)
	assert.Equal(t, want, gotResolved, "go.work in a parent directory applies")

	t.Setenv("GOWORK", "off")
	got, err = resolvedGoWork(t.Context(), sub)
	require.NoError(t, err)
	assert.Equal(t, "off", got)
}

// TestRecordResolutionScopeDisablesMemoOnFailure covers a scope that cannot
// be computed: the build goes on, and no scope file is left behind, which
// keeps the memo off instead of reusing a scope from an earlier setup.
func TestRecordResolutionScopeDisablesMemoOnFailure(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcSessionDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(util.GetResolutionScopeFile(), []byte("stale"), 0o644))

	var logs bytes.Buffer
	sp := &setupPhase{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	sp.recordResolutionScope(t.Context(), []string{filepath.Join(t.TempDir(), "missing")})

	assert.NoFileExists(t, util.GetResolutionScopeFile())
	assert.Nil(t, session.Open(nil), "without a scope the memo is off")
	assert.Contains(t, logs.String(), "export memo is off")
}

// TestRecordResolutionScopeDisablesMemoWhenStaleScopeStays covers a scope
// that can be neither replaced nor removed, here because the build temp dir
// is read-only: the stale scope from an earlier setup must not let the memo
// run against the wrong inputs. Directory permissions do not stop removal on
// Windows or for root, so the test skips there.
func TestRecordResolutionScopeDisablesMemoWhenStaleScopeStays(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions do not stop file removal here")
	}
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcSessionDir, "")
	tempDir := util.GetBuildTempDir()
	require.NoError(t, os.MkdirAll(tempDir, 0o755))
	// An earlier setup's scope, carrying that setup's token.
	require.NoError(t, os.WriteFile(util.GetSetupGenerationFile(), []byte("earlier"), 0o644))
	require.NoError(t, os.WriteFile(util.GetResolutionScopeFile(), []byte("stale earlier"), 0o644))
	// This setup records its own token, then cannot replace the scope. The
	// stale scope's mtime is made newer than everything this setup wrote, so
	// only the token can tell it is stale.
	require.NoError(t, writeSetupGeneration())
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(util.GetResolutionScopeFile(), future, future))
	require.NoError(t, os.Chmod(tempDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(tempDir, 0o755) })

	var logs bytes.Buffer
	sp := &setupPhase{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	sp.recordResolutionScope(t.Context(), []string{filepath.Join(t.TempDir(), "missing")})

	require.FileExists(t, util.GetResolutionScopeFile(), "the stale scope could not be removed")
	assert.Contains(t, logs.String(), "cannot remove a stale resolution scope")
	assert.Equal(t, util.SessionOff, os.Getenv(util.EnvOtelcSessionDir),
		"processes this build starts must inherit a disabled session")

	// Even a process that does not inherit the disabled session, such as a
	// bare -toolexec run, ignores the stale scope.
	t.Setenv(util.EnvOtelcSessionDir, t.TempDir())
	assert.Nil(t, session.Open(nil), "a scope from an earlier setup must not open the memo, whatever its mtime")
}

// TestResolutionScopeCarriesSetupGeneration checks the scope a setup writes
// opens the memo, and the scope of an earlier setup does not once a new
// setup has recorded its generation, with no file times involved.
func TestResolutionScopeCarriesSetupGeneration(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcSessionDir, t.TempDir())
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	modDir := t.TempDir()
	mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com/scope\n\ngo 1.24\n")

	require.NoError(t, writeSetupGeneration())
	require.NoError(t, writeResolutionScope(t.Context(), modDir, []string{modDir}))
	require.NotNil(t, session.Open(nil), "the scope this setup wrote is current")

	require.NoError(t, writeSetupGeneration())
	assert.Nil(t, session.Open(nil), "a new setup's generation makes the earlier scope stale")
}
