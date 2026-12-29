// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"go.opentelemetry.io/otelc/tool/ex"
)

const (
	gitignoreFilename = ".gitignore"
	workDirGitignore  = "# Created by otelc.\n*\n"
)

// GetWorkTempDir returns the directory for otelc's files in the user's
// project, $OTELC_WORK_DIR/.otelc-build. It holds the files a later otelc
// command must find, such as the original go.mod of a build that was killed.
func GetWorkTempDir() string {
	return filepath.Join(GetOtelcWorkDir(), BuildTempDir)
}

// GetWorkTemp returns the path of name in GetWorkTempDir.
func GetWorkTemp(name string) string {
	return filepath.Join(GetWorkTempDir(), name)
}

// GetBuildTempDir returns the directory for the files a build writes and
// nobody needs once it is done: $OTELC_BUILD_DIR, else GetWorkTempDir.
func GetBuildTempDir() string {
	if dir := os.Getenv(EnvOtelcBuildDir); dir != "" {
		return dir
	}
	return GetWorkTempDir()
}

// GetBuildTemp returns the path of name in GetBuildTempDir.
func GetBuildTemp(name string) string {
	return filepath.Join(GetBuildTempDir(), name)
}

// BuildDirInCache reports whether the build writes its files outside the
// user's project.
func BuildDirInCache() bool {
	return GetBuildTempDir() != GetWorkTempDir()
}

// CachedBuildDir returns the directory outside the user's project for the
// build files of builds with the current work directory. It is the same for
// every such build, because the go command recompiles a package when the path
// of a file in it changes. It does not create the directory.
func CachedBuildDir() (string, error) {
	workDir := GetOtelcWorkDir()
	if resolved, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = resolved
	}
	return userCachePath(filepath.Join("work", ProjectKey(workDir)))
}

// EnsureBuildTempDir creates GetBuildTempDir.
func EnsureBuildTempDir() error {
	if BuildDirInCache() {
		dir := GetBuildTempDir()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return ex.Wrapf(err, "failed to create build directory %q", dir)
		}
		return nil
	}
	return EnsureWorkTempDir()
}

// EnsureWorkTempDir creates GetWorkTempDir with a .gitignore that ignores
// everything in it. The directory is usually inside the user's git checkout and
// can stay after the build. Without the .gitignore, git lists it as untracked,
// and the go command stamps binaries built from the checkout afterwards with
// vcs.modified=true. A .gitignore that already exists is left as it is.
func EnsureWorkTempDir() error {
	dir := GetWorkTempDir()
	return retryWhileRemoved(func() error { return createWorkTempDir(dir) })
}

// OpenDebugLog creates GetBuildTempDir and opens the debug log file in it for
// appending.
func OpenDebugLog() (*os.File, error) {
	path := GetDebugLogFile()
	var file *os.File
	err := retryWhileRemoved(func() error {
		err := EnsureBuildTempDir()
		if err != nil {
			return err
		}
		if file, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err != nil {
			return ex.Wrapf(err, "failed to open log file %q", path)
		}
		return nil
	})
	return file, err
}

// retryWhileRemoved runs create, which creates a directory and a file in it.
// It runs create again when the directory is gone before the file is there: a
// build removes its directories when it is done, and another invocation that
// waits for the build lock has already started to use them.
func retryWhileRemoved(create func() error) error {
	const attempts = 10
	var err error
	for range attempts {
		if err = create(); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return err
}

func createWorkTempDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ex.Wrapf(err, "failed to create work directory %q", dir)
	}

	// O_EXCL lets exactly one of several concurrent otelc processes write the
	// file. The others see it exists and leave it alone.
	path := filepath.Join(dir, gitignoreFilename)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return ex.Wrapf(err, "failed to create %q", path)
	}
	_, err = f.WriteString(workDirGitignore)
	if err = ex.Join(err, f.Close()); err != nil {
		// A partly written file would be kept by every later run.
		return ex.Wrapf(ex.Join(err, os.Remove(path)), "failed to write %q", path)
	}
	return nil
}

// RemoveUnusedWorkTempDir removes GetWorkTempDir when it holds nothing but the
// .gitignore that EnsureWorkTempDir wrote. An empty one would hide the
// directory `otelc setup` wrote in a parent directory (see DiscoverWorkDir).
func RemoveUnusedWorkTempDir() error {
	dir := GetWorkTempDir()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ex.Wrapf(err, "reading work directory %q", dir)
	}
	path := filepath.Join(dir, gitignoreFilename)
	switch {
	case len(entries) == 0:
	case len(entries) == 1 && entries[0].Name() == gitignoreFilename:
		content, readErr := os.ReadFile(path)
		if readErr != nil {
			return ex.Wrapf(readErr, "reading %q", path)
		}
		if string(content) != workDirGitignore {
			return nil
		}
		if err = os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return ex.Wrapf(err, "removing %q", path)
		}
	default:
		return nil
	}
	// This fails when another invocation has just written a file there. It
	// then writes the .gitignore again when it needs the directory.
	if err = os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return ex.Wrapf(err, "removing work directory %q", dir)
	}
	return nil
}
