// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/util"
)

// profilingFlags returns the subset of root flags the profiling hooks read.
func profilingFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "profile-path"},
		&cli.StringSliceFlag{Name: "profile"},
		&cli.BoolFlag{Name: "profile-summary"},
	}
}

// runInitProfiling parses args and invokes initProfiling as the Before hook,
// returning any error it produced.
func runInitProfiling(t *testing.T, args ...string) error {
	t.Helper()
	app := &cli.Command{
		Flags:  profilingFlags(),
		Before: initProfiling,
		Action: func(context.Context, *cli.Command) error { return nil },
	}
	return app.Run(t.Context(), append([]string{"otelc"}, args...))
}

func TestInitProfiling(t *testing.T) {
	t.Run("no profile flag is a no-op", func(t *testing.T) {
		activeSession = nil
		require.NoError(t, runInitProfiling(t))
		assert.Nil(t, activeSession)
	})

	t.Run("profile without profile-path errors", func(t *testing.T) {
		activeSession = nil
		err := runInitProfiling(t, "--profile", "cpu")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "profile-path")
	})

	t.Run("invalid profile type errors", func(t *testing.T) {
		activeSession = nil
		dir := t.TempDir()
		err := runInitProfiling(t, "--profile", "bogus", "--profile-path", dir)
		require.Error(t, err)
	})

	t.Run("profile-path inside build temp errors", func(t *testing.T) {
		activeSession = nil
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		inside := filepath.Join(util.GetBuildTempDir(), "prof")
		err := runInitProfiling(t, "--profile", "cpu", "--profile-path", inside)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "build temp")
	})

	t.Run("profile-path inside the cached build dir errors", func(t *testing.T) {
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
		buildDir := t.TempDir()
		t.Setenv(util.EnvOtelcBuildDir, buildDir)
		inProject := filepath.Join(util.GetWorkTempDir(), "profiles")
		for _, path := range []string{filepath.Join(buildDir, "profiles"), inProject} {
			err := runInitProfiling(t, "--profile", "cpu", "--profile-path", path)
			require.ErrorContains(t, err, "must not be inside the build temp directory")
		}
	})

	t.Run("unresolvable profile-path reports a distinct error", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a regular file standing in for a directory component resolves as not-exist on Windows, not ENOTDIR")
		}
		activeSession = nil
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		notADir := filepath.Join(workDir, "not-a-dir")
		require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o644))
		unresolvable := filepath.Join(notADir, "profiles")
		err := runInitProfiling(t, "--profile", "cpu", "--profile-path", unresolvable)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "verify profile-path")
		assert.NotContains(t, err.Error(), "must not be inside")
	})

	t.Run("profile-path equal to build temp errors", func(t *testing.T) {
		activeSession = nil
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		buildTemp := util.GetBuildTempDir()
		err := runInitProfiling(t, "--profile", "cpu", "--profile-path", buildTemp)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "build temp")
	})

	t.Run("profile-path sharing prefix with build temp is allowed", func(t *testing.T) {
		activeSession = nil
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv(envProfilePath, "")
		t.Setenv(envEnabledProfiles, "")
		sibling := util.GetBuildTempDir() + "-profiles"

		require.NoError(t, runInitProfiling(t, "--profile", "cpu", "--profile-path", sibling))
		require.NotNil(t, activeSession)

		require.NoError(t, activeSession.stop())
		activeSession = nil
	})

	t.Run("valid profile starts a session and sets env", func(t *testing.T) {
		activeSession = nil
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
		t.Setenv(envProfilePath, "")
		t.Setenv(envEnabledProfiles, "")
		profDir := filepath.Join(t.TempDir(), "profiles")

		require.NoError(t, runInitProfiling(t, "--profile", "cpu", "--profile-path", profDir))
		require.NotNil(t, activeSession)

		// Clean up the session started above so it does not leak into other tests.
		require.NoError(t, activeSession.stop())
		activeSession = nil
	})
}

func TestStopProfiling(t *testing.T) {
	t.Run("no active session is a no-op", func(t *testing.T) {
		activeSession = nil
		app := &cli.Command{
			Flags:  profilingFlags(),
			Action: stopProfiling,
		}
		require.NoError(t, app.Run(t.Context(), []string{"otelc"}))
	})

	t.Run("stops an active session without summary", func(t *testing.T) {
		activeSession = nil
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
		profDir := filepath.Join(t.TempDir(), "profiles")
		require.NoError(t, runInitProfiling(t, "--profile", "cpu", "--profile-path", profDir))
		require.NotNil(t, activeSession)

		app := &cli.Command{
			Flags:  profilingFlags(),
			Action: stopProfiling,
		}
		require.NoError(t, app.Run(t.Context(), []string{"otelc"}))
		assert.Nil(t, activeSession, "session must be cleared after stop")
	})

	t.Run("stops and merges with summary", func(t *testing.T) {
		activeSession = nil
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
		profDir := filepath.Join(t.TempDir(), "profiles")
		require.NoError(t, runInitProfiling(t, "--profile", "cpu", "--profile-path", profDir))
		require.NotNil(t, activeSession)

		app := &cli.Command{
			Flags:  profilingFlags(),
			Action: stopProfiling,
		}
		require.NoError(t, app.Run(t.Context(), []string{"otelc", "--profile-summary"}))
		assert.Nil(t, activeSession)
	})
}

func TestToolexecLeavesProfilesForParent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(envProfilePath, dir)
	t.Setenv(envEnabledProfiles, "heap")
	t.Setenv("OTELC_PROFILE_SUMMARY", "1")

	// A sibling has already finished profiling.
	sibling := filepath.Join(dir, fmt.Sprintf("otelc-heap-%d.pprof", os.Getpid()+1))
	var heap bytes.Buffer
	require.NoError(t, pprof.WriteHeapProfile(&heap))
	require.NoError(t, os.WriteFile(sibling, heap.Bytes(), 0o600))

	run := func(name string) {
		t.Helper()
		app := &cli.Command{
			Flags:  rootFlags(),
			Before: initProfiling,
			After:  stopProfiling,
			Commands: []*cli.Command{{
				Name:   name,
				Action: func(context.Context, *cli.Command) error { return nil },
			}},
		}
		require.NoError(t, app.Run(t.Context(), []string{"otelc", name}))
		require.Nil(t, activeSession)
	}

	run(nameToolexec)
	own := filepath.Join(dir, fmt.Sprintf("otelc-heap-%d.pprof", os.Getpid()))
	summary := filepath.Join(dir, "otelc-heap.pprof")
	assertFileExists(t, own)
	assert.NoFileExists(t, summary)
	got, err := os.ReadFile(sibling)
	require.NoError(t, err)
	assert.Equal(t, heap.Bytes(), got)

	run("go")
	assertFileExists(t, summary)
	assert.NoFileExists(t, sibling)
	assert.NoFileExists(t, own)
}

func TestIsSubPath(t *testing.T) {
	base := filepath.Join(string(filepath.Separator), "path", "to", ".otelc-build")

	tests := []struct {
		name     string
		target   string
		base     string
		expected bool
	}{
		{
			name:     "exact base path",
			target:   base,
			base:     base,
			expected: true,
		},
		{
			name:     "child path inside base",
			target:   filepath.Join(base, "sub", "dir"),
			base:     base,
			expected: true,
		},
		{
			name:     "sibling path with shared prefix",
			target:   base + "-profiles",
			base:     base,
			expected: false,
		},
		{
			name:     "nested path under sibling with shared prefix",
			target:   filepath.Join(base+"-profiles", "sub", "dir"),
			base:     base,
			expected: false,
		},
		{
			name:     "target with trailing separator equal to base",
			target:   base + string(filepath.Separator),
			base:     base,
			expected: true,
		},
		{
			name:     "directory whose name starts with two dots",
			target:   filepath.Join(base, "..profiles"),
			base:     base,
			expected: true,
		},
		{
			name:     "parent directory",
			target:   filepath.Dir(base),
			base:     base,
			expected: false,
		},
		{
			name:     "completely different path",
			target:   filepath.Join(string(filepath.Separator), "other", "dir"),
			base:     base,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := isSubPath(tt.target, tt.base)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestIsSubPath_IncompatiblePathsError(t *testing.T) {
	base := filepath.Join(string(filepath.Separator), "path", "to", ".otelc-build")

	_, err := isSubPath("relative/path", base)
	require.Error(t, err)
}

func TestIsSubPath_ResolutionErrorFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a regular file standing in for a directory component resolves as not-exist on Windows, not ENOTDIR")
	}
	dir := t.TempDir()
	// A regular file where a directory component is expected: EvalSymlinks on
	// anything beneath it fails with ENOTDIR, not ErrNotExist.
	notADir := filepath.Join(dir, "not-a-dir")
	require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o644))
	target := filepath.Join(notADir, "profiles")

	_, err := isSubPath(target, dir)
	require.Error(t, err)
}

func TestIsSubPath_BaseResolutionErrorFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a regular file standing in for a directory component resolves as not-exist on Windows, not ENOTDIR")
	}
	dir := t.TempDir()
	notADir := filepath.Join(dir, "not-a-dir")
	require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o644))
	base := filepath.Join(notADir, "build-temp")
	target := filepath.Join(dir, "profiles")

	_, err := isSubPath(target, base)
	require.Error(t, err)
}

// TestIsSubPath_ResolvesSymlinkedAncestor covers a real symbolic link
// standing in for macOS's /var -> /private/var firmlink: os.Getwd() (which
// feeds base through GetBuildTempDir) can return the unresolved form, while
// an absolute --profile-path the user passes spells the same real directory
// through the resolved form, or vice versa. filepath.Rel alone (what
// isSubPath used before) treats these as unrelated siblings and misses the
// containment, which is exactly the case this guard exists to catch.
func TestIsSubPath_ResolvesSymlinkedAncestor(t *testing.T) {
	root := t.TempDir()
	realBuildTemp := filepath.Join(root, "real", ".otelc-build")
	require.NoError(t, os.MkdirAll(realBuildTemp, 0o755))
	linkedRoot := filepath.Join(root, "linked")
	require.NoError(t, os.Symlink(filepath.Join(root, "real"), linkedRoot))
	linkedBuildTemp := filepath.Join(linkedRoot, ".otelc-build")

	t.Run("base through the link, target through the real path, target not yet created", func(t *testing.T) {
		target := filepath.Join(realBuildTemp, "profiles")
		assert.True(t, mustIsSubPath(t, target, linkedBuildTemp))
	})

	t.Run("base through the real path, target through the link, target not yet created", func(t *testing.T) {
		target := filepath.Join(linkedBuildTemp, "profiles")
		assert.True(t, mustIsSubPath(t, target, realBuildTemp))
	})

	t.Run("target through the link, fully existing", func(t *testing.T) {
		assert.True(t, mustIsSubPath(t, linkedBuildTemp, realBuildTemp))
	})

	t.Run("sibling reached through the same link is still rejected", func(t *testing.T) {
		sibling := filepath.Join(root, "real", ".otelc-build-profiles", "x")
		assert.False(t, mustIsSubPath(t, sibling, linkedBuildTemp))
	})
}

// mustIsSubPath calls isSubPath and fails the test if it returns an error,
// so callers that only care about the containment result can assert on it
// directly.
func mustIsSubPath(t *testing.T, target, base string) bool {
	t.Helper()
	got, err := isSubPath(target, base)
	require.NoError(t, err)
	return got
}
