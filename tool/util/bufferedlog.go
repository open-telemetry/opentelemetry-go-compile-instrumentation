// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"sync"
)

// BufferedLogWriter preserves startup records until the build holds its lock.
// After Flush or Close, records no longer wait in memory.
type BufferedLogWriter struct {
	mu      sync.Mutex
	file    *os.File
	path    string
	pending bytes.Buffer
	direct  bool
	closed  bool
}

func NewBufferedLogWriter(file *os.File) *BufferedLogWriter {
	return &BufferedLogWriter{file: file, path: file.Name()}
}

func (w *BufferedLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.direct {
		return w.file.Write(p)
	}
	return w.pending.Write(p)
}

// Flush optionally truncates the log before it writes the startup records.
// The caller must hold the build lock when truncate is true.
// A failed truncation does not prevent the flush or subsequent direct writes.
func (w *BufferedLogWriter) Flush(truncate bool) error {
	if truncate {
		return w.truncateAndFlush(os.Truncate)
	}
	return w.truncateAndFlush(nil)
}

func (w *BufferedLogWriter) truncateAndFlush(truncate func(string, int64) error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return os.ErrClosed
	}
	if w.direct {
		return nil
	}
	var truncateErr error
	if truncate != nil {
		// Windows rejects truncation while an append-only handle remains open.
		if w.file != nil {
			if err := w.file.Close(); err != nil {
				return err
			}
			w.file = nil
		}
		// The build that held the lock before can have removed the file.
		if truncateErr = truncate(w.path, 0); errors.Is(truncateErr, fs.ErrNotExist) {
			truncateErr = nil
		}
	}
	return errors.Join(truncateErr, w.flush())
}

func (w *BufferedLogWriter) flush() error {
	if w.file == nil {
		file, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		w.file = file
	}
	w.direct = true
	_, err := w.pending.WriteTo(w.file)
	return err
}

func (w *BufferedLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	flushErr := w.flush()
	if w.file == nil {
		return flushErr
	}
	return errors.Join(flushErr, w.file.Close())
}
