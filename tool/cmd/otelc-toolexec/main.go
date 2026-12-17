// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	gitignoreFilename = ".gitignore"
	workDirGitignore  = "# Created by otelc.\n*\n"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:]); err != nil {
		ex.Fatal(err)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "toolexec" {
		args = args[1:]
	}

	if err := stripGoflags(); err != nil {
		return err
	}

	ctx, logCloser, err := initLogger(ctx)
	if err != nil {
		return err
	}
	if logCloser != nil {
		defer func() { _ = logCloser.Close() }()
	}

	if deadline, ok := util.BuildDeadlineFromEnv(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadlineCause(
			ctx,
			deadline,
			ex.New("an ancestor otelc process already set "+util.EnvOtelcBuildDeadline),
		)
		defer cancel()
	}

	nested := os.Getenv(util.EnvOtelcNestedToolexec) != ""
	if err = instrument.EnableNestedToolexec(); err != nil {
		return err
	}
	return instrument.Toolexec(ctx, args, nested)
}

func stripGoflags() error {
	current := os.Getenv("GOFLAGS")
	if current == "" {
		return nil
	}
	stripped, _ := util.StripJSONFromGoflags(util.StripToolexecFromGoflags(current))
	if stripped == "" {
		stripped = " "
	}
	if stripped != current {
		if err := os.Setenv("GOFLAGS", stripped); err != nil {
			return ex.Wrapf(err, "stripping -toolexec and -json from GOFLAGS")
		}
	}
	return nil
}

func initLogger(ctx context.Context) (context.Context, io.Closer, error) {
	workDir, err := filepath.Abs(util.GetOtelcWorkDir())
	if err != nil {
		return ctx, nil, ex.Wrapf(err, "failed to resolve work directory")
	}

	if os.Getenv(util.EnvOtelcWorkDir) == "" {
		workDir = util.DiscoverWorkDir(workDir)
		if workDir == "" {
			return ctx, nil, nil
		}
	}

	if setErr := os.Setenv(util.EnvOtelcWorkDir, workDir); setErr != nil {
		return ctx, nil, ex.Wrapf(setErr, "failed to set %s", util.EnvOtelcWorkDir)
	}

	if err = createBuildTempDir(util.GetBuildTempDir()); err != nil {
		return ctx, nil, err
	}

	level := slog.LevelInfo
	if os.Getenv(util.EnvOtelcDebug) != "" {
		level = slog.LevelDebug
	}
	opts := &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey || a.Key == slog.LevelKey {
				return slog.Attr{}
			}
			return a
		},
		Level: level,
	}

	lazy := &lazyLogFile{path: util.GetDebugLogFile()}
	ctx = util.ContextWithLogger(ctx, slog.New(slog.NewTextHandler(lazy, opts)))
	ctx = util.ContextWithLogWriter(ctx, lazy)
	return ctx, lazy, nil
}

func createBuildTempDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ex.Wrapf(err, "failed to create work directory %q", dir)
	}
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
		return ex.Wrapf(ex.Join(err, os.Remove(path)), "failed to write %q", path)
	}
	return nil
}

type lazyLogFile struct {
	mu      sync.Mutex
	path    string
	file    *os.File
	openErr error
	closed  bool
}

func (lf *lazyLogFile) Write(p []byte) (int, error) {
	lf.mu.Lock()
	defer lf.mu.Unlock()
	if lf.closed {
		return 0, os.ErrClosed
	}
	if lf.file == nil {
		if lf.openErr != nil {
			return 0, lf.openErr
		}
		file, err := os.OpenFile(lf.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			lf.openErr = ex.Wrapf(err, "failed to open log file %q", lf.path)
			return 0, lf.openErr
		}
		lf.file = file
	}
	return lf.file.Write(p)
}

func (lf *lazyLogFile) Close() error {
	lf.mu.Lock()
	defer lf.mu.Unlock()
	lf.closed = true
	if lf.file == nil {
		err := lf.openErr
		lf.openErr = nil
		return err
	}
	err := lf.file.Close()
	lf.file = nil
	return err
}
