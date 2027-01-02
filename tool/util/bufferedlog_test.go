// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBufferedLogWriterTruncateAndFlush(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "truncate error"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "debug.log")
			require.NoError(t, os.WriteFile(path, []byte("prior run\n"), 0o644))
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
			require.NoError(t, err)
			writer := NewBufferedLogWriter(file)
			t.Cleanup(func() { require.NoError(t, writer.Close()) })
			_, err = writer.Write([]byte("startup\n"))
			require.NoError(t, err)
			truncateErr := errors.New("truncate failed")
			called := false
			err = writer.truncateAndFlush(func(got string, size int64) error {
				called = true
				_, writeErr := file.WriteString("x")
				require.ErrorIs(t, writeErr, os.ErrClosed)
				assert.Equal(t, path, got)
				assert.Zero(t, size)
				if fail {
					return truncateErr
				}
				return os.Truncate(got, size)
			})
			require.True(t, called)
			if fail {
				require.ErrorIs(t, err, truncateErr)
			} else {
				require.NoError(t, err)
			}
			_, err = writer.Write([]byte("after lock\n"))
			require.NoError(t, err)
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			want := "startup\nafter lock\n"
			if fail {
				want = "prior run\n" + want
			}
			assert.Equal(t, want, string(content))
			require.NoError(t, writer.Close())
			_, err = writer.Write([]byte("closed"))
			require.ErrorIs(t, err, os.ErrClosed)
		})
	}
}

func TestBufferedLogWriterRetriesFailedFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "debug.log")
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	file, err := os.Open(path) // A read-only handle makes writes fail on every platform.
	require.NoError(t, err)
	writer := NewBufferedLogWriter(file)
	t.Cleanup(func() { _ = writer.Close() })
	_, err = writer.Write([]byte("startup\n"))
	require.NoError(t, err)
	require.Error(t, writer.Flush(false))
	require.Error(t, writer.Flush(false), "pending records must not be reported as flushed")

	// Recover the destination and verify subsequent records keep their order.
	require.NoError(t, file.Close())
	writer.file, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(t, err)
	_, err = writer.Write([]byte("after failure\n"))
	require.NoError(t, err)
	require.NoError(t, writer.Flush(false))
	_, err = writer.Write([]byte("after recovery\n"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "startup\nafter failure\nafter recovery\n", string(content))
}
