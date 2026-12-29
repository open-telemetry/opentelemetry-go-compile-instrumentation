// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/ex"
)

// newWorkTempDir makes workDir the work directory and returns the path of
// otelc's directory in it, which does not exist yet.
func newWorkTempDir(t *testing.T, workDir string) string {
	t.Helper()
	t.Setenv(EnvOtelcWorkDir, workDir)
	t.Setenv(EnvOtelcBuildDir, "")
	return filepath.Join(workDir, BuildTempDir)
}

func TestBuildTempDirInCache(t *testing.T) {
	setUserCacheDir(t, t.TempDir())
	workTemp := newWorkTempDir(t, t.TempDir())
	assert.Equal(t, workTemp, GetBuildTempDir())
	assert.False(t, BuildDirInCache())

	cached, err := CachedBuildDir()
	require.NoError(t, err)
	assert.NoDirExists(t, cached, "naming the directory must not create it")
	t.Setenv(EnvOtelcBuildDir, cached)
	assert.True(t, BuildDirInCache())
	assert.Equal(t, cached, GetBuildTempDir())
	assert.Equal(t, filepath.Join(cached, "matched.json"), GetMatchedRuleFile())
	assert.Equal(t, filepath.Join(cached, DebugLogFilename), GetDebugLogFile())
	assert.Equal(t, filepath.Join(workTemp, "state.json"), GetWorkTemp("state.json"),
		"the state of the checkout stays in the checkout")

	require.NoError(t, EnsureBuildTempDir())
	assert.DirExists(t, cached)
	assert.NoDirExists(t, workTemp)
}

func TestEnsureBuildTempDirError(t *testing.T) {
	newWorkTempDir(t, t.TempDir())
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	t.Setenv(EnvOtelcBuildDir, filepath.Join(file, "build"))
	require.ErrorContains(t, EnsureBuildTempDir(), "failed to create build directory")
}

// A build compiles packages again when the path of their files changes, so
// builds of one project must share the directory, and other projects must not.
func TestCachedBuildDirIsStable(t *testing.T) {
	setUserCacheDir(t, t.TempDir())
	project := t.TempDir()
	dirOf := func(workDir string) string {
		t.Helper()
		t.Setenv(EnvOtelcWorkDir, workDir)
		dir, err := CachedBuildDir()
		require.NoError(t, err)
		return dir
	}
	first := dirOf(project)
	assert.NotEqual(t, first, dirOf(t.TempDir()))
	assert.Equal(t, first, dirOf(project))

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(project, link); err != nil {
		t.Skipf("cannot create a symlink: %v", err)
	}
	assert.Equal(t, first, dirOf(link))
}

func TestRemoveUnusedWorkTempDir(t *testing.T) {
	for _, test := range []struct {
		name  string
		files map[string]string
		// create runs EnsureWorkTempDir first.
		create, wantDir bool
	}{
		{name: "missing"},
		{name: "only the gitignore", create: true},
		{name: "a file of another command", create: true, files: map[string]string{"matched.json": "[]"}, wantDir: true},
		{name: "a gitignore of the user", files: map[string]string{gitignoreFilename: "debug.log\n"}, wantDir: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := newWorkTempDir(t, t.TempDir())
			if test.create {
				require.NoError(t, EnsureWorkTempDir())
			}
			for name, content := range test.files {
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
			}

			require.NoError(t, RemoveUnusedWorkTempDir())

			if !test.wantDir {
				assert.NoDirExists(t, dir)
				return
			}
			assert.FileExists(t, filepath.Join(dir, gitignoreFilename))
		})
	}
}

func TestRemoveUnusedWorkTempDirWithoutGitignore(t *testing.T) {
	dir := newWorkTempDir(t, t.TempDir())
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, RemoveUnusedWorkTempDir())
	assert.NoDirExists(t, dir)
}

func TestRemoveUnusedWorkTempDirErrors(t *testing.T) {
	// readOnly stops the test from removing what is in dir.
	readOnly := func(t *testing.T, dir string) {
		t.Helper()
		if IsWindows() || os.Geteuid() == 0 {
			t.Skip("the directory mode does not stop this user")
		}
		require.NoError(t, os.Chmod(dir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	for _, test := range []struct {
		name    string
		prepare func(t *testing.T, dir string)
		want    string
	}{
		{name: "not a directory", want: "reading work directory", prepare: func(t *testing.T, dir string) {
			if IsWindows() {
				t.Skip("Windows can report a file as a missing directory")
			}
			require.NoError(t, os.WriteFile(dir, nil, 0o644))
		}},
		{name: "gitignore is a directory", want: "reading", prepare: func(t *testing.T, dir string) {
			require.NoError(t, os.MkdirAll(filepath.Join(dir, gitignoreFilename), 0o755))
		}},
		{name: "gitignore cannot be removed", want: "removing", prepare: func(t *testing.T, dir string) {
			require.NoError(t, EnsureWorkTempDir())
			readOnly(t, dir)
		}},
		{name: "directory cannot be removed", want: "removing work directory", prepare: func(t *testing.T, dir string) {
			require.NoError(t, os.Mkdir(dir, 0o755))
			readOnly(t, filepath.Dir(dir))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := newWorkTempDir(t, t.TempDir())
			test.prepare(t, dir)
			require.ErrorContains(t, RemoveUnusedWorkTempDir(), test.want)
			assert.True(t, PathExists(dir))
		})
	}
}

func TestRetryWhileRemoved(t *testing.T) {
	t.Run("removed once", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "work")
		calls := 0
		require.NoError(t, retryWhileRemoved(func() error {
			calls++
			require.NoError(t, os.MkdirAll(dir, 0o755))
			if calls == 1 {
				// Another build is done, and removes the directory here.
				require.NoError(t, os.RemoveAll(dir))
			}
			if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o644); err != nil {
				return ex.Wrapf(err, "writing")
			}
			return nil
		}))
		assert.Equal(t, 2, calls)
		assert.FileExists(t, filepath.Join(dir, "file"))
	})
	t.Run("always missing", func(t *testing.T) {
		require.ErrorIs(t, retryWhileRemoved(func() error { return fs.ErrNotExist }), fs.ErrNotExist)
	})
	t.Run("another error", func(t *testing.T) {
		calls := 0
		require.ErrorIs(t, retryWhileRemoved(func() error {
			calls++
			return fs.ErrPermission
		}), fs.ErrPermission)
		assert.Equal(t, 1, calls)
	})
}

func TestOpenDebugLog(t *testing.T) {
	workTemp := newWorkTempDir(t, t.TempDir())
	buildDir := filepath.Join(t.TempDir(), "build")
	for _, test := range []struct{ name, buildDir, want string }{
		{name: "in the project", want: workTemp},
		{name: "outside the project", buildDir: buildDir, want: buildDir},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(EnvOtelcBuildDir, test.buildDir)
			for _, line := range []string{"first\n", "second\n"} {
				file, err := OpenDebugLog()
				require.NoError(t, err)
				_, err = file.WriteString(line)
				require.NoError(t, err)
				require.NoError(t, file.Close())
			}
			content, err := os.ReadFile(filepath.Join(test.want, DebugLogFilename))
			require.NoError(t, err)
			assert.Equal(t, "first\nsecond\n", string(content))
		})
	}
	t.Run("directory cannot be created", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o644))
		t.Setenv(EnvOtelcBuildDir, filepath.Join(file, "build"))
		_, err := OpenDebugLog()
		require.ErrorContains(t, err, "failed to create build directory")
	})
	t.Run("not a file", func(t *testing.T) {
		t.Setenv(EnvOtelcBuildDir, t.TempDir())
		require.NoError(t, os.Mkdir(GetDebugLogFile(), 0o755))
		_, err := OpenDebugLog()
		require.ErrorContains(t, err, "failed to open log file")
	})
}

func TestEnsureWorkTempDir(t *testing.T) {
	t.Run("writes a gitignore that ignores everything", func(t *testing.T) {
		dir := newWorkTempDir(t, t.TempDir())

		require.NoError(t, EnsureWorkTempDir())

		got, err := os.ReadFile(filepath.Join(dir, gitignoreFilename))
		require.NoError(t, err)
		assert.Equal(t, workDirGitignore, string(got))
	})

	t.Run("adds a gitignore to a work directory from an older otelc", func(t *testing.T) {
		dir := newWorkTempDir(t, t.TempDir())
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, DebugLogFilename), nil, 0o644))

		require.NoError(t, EnsureWorkTempDir())

		got, err := os.ReadFile(filepath.Join(dir, gitignoreFilename))
		require.NoError(t, err)
		assert.Equal(t, workDirGitignore, string(got))
	})

	t.Run("keeps an existing gitignore", func(t *testing.T) {
		dir := newWorkTempDir(t, t.TempDir())
		require.NoError(t, os.MkdirAll(dir, 0o755))
		path := filepath.Join(dir, gitignoreFilename)
		require.NoError(t, os.WriteFile(path, []byte("debug.log\n"), 0o644))

		require.NoError(t, EnsureWorkTempDir())

		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "debug.log\n", string(got))
	})

	t.Run("work directory cannot be created", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(parent, nil, 0o644))
		newWorkTempDir(t, parent)

		require.ErrorContains(t, EnsureWorkTempDir(),
			"failed to create work directory")
	})

	t.Run("gitignore cannot be created", func(t *testing.T) {
		// Windows lets a process create files in a read-only directory, and
		// so does root.
		if IsWindows() || os.Geteuid() == 0 {
			t.Skip("needs a directory the test cannot write to")
		}
		dir := newWorkTempDir(t, t.TempDir())
		require.NoError(t, os.MkdirAll(dir, 0o555))

		require.ErrorContains(t, EnsureWorkTempDir(), "failed to create")
		assert.NoFileExists(t, filepath.Join(dir, gitignoreFilename))
	})
}
