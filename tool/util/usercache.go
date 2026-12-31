// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.opentelemetry.io/otelc/tool/ex"
)

// maxProjectKeyBase bounds the readable part of a project key, so that paths
// built from it stay below the path length limit of Windows.
const maxProjectKeyBase = 32

// UserCacheDir returns the directory for otelc's files of the given kind that
// must not be in the user's project, such as its lock files, and creates it.
// It returns an error when the directory cannot be created or written to.
func UserCacheDir(kind string) (string, error) {
	dir, err := userCachePath(kind)
	if err != nil {
		return "", err
	}
	if err = EnsureWritableDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// userCachePath returns the path of name in otelc's part of the user cache
// directory.
func userCachePath(name string) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", ex.Wrapf(err, "locating the user cache directory")
	}
	return filepath.Join(base, OtelcToolExe, name), nil
}

// EnsureWritableDir creates dir, which only the current user can access, and
// checks that files can be created in it. The check matters on Windows, where
// a lock file in a read-only directory looks like one that is in use.
func EnsureWritableDir(dir string) error {
	return retryWhileRemoved(func() error { return createWritableDir(dir) })
}

func createWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ex.Wrapf(err, "creating directory %s", dir)
	}
	probe, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return ex.Wrapf(err, "checking that directory %s is writable", dir)
	}
	closeErr, removeErr := probe.Close(), os.Remove(probe.Name())
	if errors.Is(removeErr, fs.ErrNotExist) {
		// Another build removed the directory with the file. It was writable.
		removeErr = nil
	}
	if err = ex.Join(closeErr, removeErr); err != nil {
		return ex.Wrapf(err, "checking that directory %s is writable", dir)
	}
	return nil
}

// ProjectKey returns a file name that identifies the directory dir, for files
// about dir that are kept elsewhere. It starts with the name of dir, so that
// people can recognize it. Paths that differ only in case get the same key on
// macOS and Windows, where they usually name the same directory.
func ProjectKey(dir string) string {
	return projectKey(runtime.GOOS, dir)
}

func projectKey(goos, dir string) string {
	identity := filepath.Clean(dir)
	if goos == "darwin" || goos == "windows" {
		identity = strings.ToLower(identity)
	}
	base := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		default:
			return '_'
		}
	}, filepath.Base(identity))
	if len(base) > maxProjectKeyBase {
		base = base[:maxProjectKeyBase]
	}
	return base + "-" + ShortSHA256([]byte(identity))
}
