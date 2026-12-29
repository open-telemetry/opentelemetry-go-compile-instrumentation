// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package distro

import (
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/util"
)

func TestCreateBuildTempDirWriteFails(t *testing.T) {
	dir := filepath.Join(t.TempDir(), util.BuildTempDir)

	// With a file size limit of 0, a write to a regular file fails with EFBIG
	// after the file is created (the Go runtime ignores SIGXFSZ). The limit
	// holds for the whole process, so it is restored right after the call.
	var limit syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit))
	zero := limit
	zero.Cur = 0
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &zero))
	err := createBuildTempDir(dir)
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit))

	require.ErrorContains(t, err, "failed to write")
	assert.NoFileExists(t, filepath.Join(dir, gitignoreFilename), "the partly written file is removed")
}
