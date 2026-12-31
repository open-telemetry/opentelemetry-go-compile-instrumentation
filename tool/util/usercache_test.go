// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setUserCacheDir makes os.UserCacheDir return a directory below home.
func setUserCacheDir(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("LocalAppData", home)
}

func TestUserCacheDir(t *testing.T) {
	home := t.TempDir()
	setUserCacheDir(t, home)

	dir, err := UserCacheDir("locks")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(dir, home), dir)
	assert.Equal(t, "locks", filepath.Base(dir))
	assert.Equal(t, "otelc", filepath.Base(filepath.Dir(dir)))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "the writability check must leave nothing behind")
}

func TestUserCacheDirErrors(t *testing.T) {
	t.Run("not set", func(t *testing.T) {
		for _, name := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
			t.Setenv(name, "")
		}
		_, err := UserCacheDir("locks")
		require.ErrorContains(t, err, "locating the user cache directory")
	})
	t.Run("cannot be created", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o644))
		setUserCacheDir(t, file)
		_, err := UserCacheDir("locks")
		require.ErrorContains(t, err, "creating directory")
	})
	t.Run("not writable", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("the directory mode does not stop this user")
		}
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		require.ErrorContains(t, EnsureWritableDir(dir), "is writable")
	})
}

func TestProjectKey(t *testing.T) {
	root := t.TempDir()
	key := ProjectKey(filepath.Join(root, "my app"))
	assert.True(t, strings.HasPrefix(key, "my_app-"), key)
	assert.Equal(t, key, ProjectKey(filepath.Join(root, "my app")+string(filepath.Separator)))
	assert.NotEqual(t, key, ProjectKey(filepath.Join(root, "other", "my app")), "the whole path must count")

	for goos, ignoresCase := range map[string]bool{"darwin": true, "windows": true, "linux": false} {
		lower, upper := projectKey(goos, filepath.Join(root, "my app")), projectKey(goos, filepath.Join(root, "MY APP"))
		assert.Equal(t, ignoresCase, lower == upper, "%s: %s and %s", goos, lower, upper)
	}

	long := ProjectKey(filepath.Join(root, strings.Repeat("x", 200)))
	assert.LessOrEqual(t, len(long), maxProjectKeyBase+1+16)

	for _, r := range ProjectKey(string(filepath.Separator)) {
		assert.False(t, os.IsPathSeparator(uint8(r)), "the key must be a single path element")
	}
}
