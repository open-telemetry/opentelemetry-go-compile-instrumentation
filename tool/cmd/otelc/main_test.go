// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/setup"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestInitLogger(t *testing.T) {
	runWithFlags := func(t *testing.T, workDir string, debug bool) (context.Context, string) {
		t.Helper()

		ctxCh := make(chan context.Context, 1)
		app := &cli.Command{
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:      flagWorkDir,
					Aliases:   []string{"w"},
					Usage:     "The path to a directory where working files will be written",
					TakesFile: true,
					Value:     util.GetOtelcWorkDir(),
				},
				&cli.BoolFlag{Name: "debug", Sources: cli.EnvVars(util.EnvOtelcDebug)},
			},
			Before: initLogger,
			Action: func(ctx context.Context, cmd *cli.Command) error {
				ctxCh <- ctx
				return nil
			},
			After: func(ctx context.Context, cmd *cli.Command) error {
				return closeLogger(ctx)
			},
		}

		args := []string{"otelc"}
		if workDir != "" {
			args = append(args, "--"+flagWorkDir, workDir)
		}
		if debug {
			args = append(args, "--debug")
		}
		args = append(args, "setup")
		if err := app.Run(t.Context(), args); err != nil {
			t.Fatal(err)
		}

		gotCtx := <-ctxCh
		gotWorkDir := os.Getenv(util.EnvOtelcWorkDir)
		logPath := filepath.Join(gotWorkDir, util.BuildTempDir, util.DebugLogFilename)
		if _, err := os.Stat(logPath); err != nil {
			t.Fatalf("expected log file at %s: %v", logPath, err)
		}

		return gotCtx, gotWorkDir
	}

	t.Run("default level is info", func(t *testing.T) {
		t.Setenv(util.EnvOtelcDebug, "")
		t.Setenv(util.EnvOtelcWorkDir, "")
		workDir := t.TempDir()

		ctx, gotWorkDir := runWithFlags(t, workDir, false)
		if gotWorkDir != workDir {
			t.Fatalf("expected %s=%q, got %q", util.EnvOtelcWorkDir, workDir, gotWorkDir)
		}

		logger := util.LoggerFromContext(ctx)
		if logger.Enabled(t.Context(), slog.LevelDebug) {
			t.Error("expected debug logging to be disabled")
		}
	})

	t.Run("debug flag enables debug level", func(t *testing.T) {
		t.Setenv(util.EnvOtelcDebug, "")
		t.Setenv(util.EnvOtelcWorkDir, "")
		workDir := t.TempDir()

		ctx, gotWorkDir := runWithFlags(t, workDir, true)
		if gotWorkDir != workDir {
			t.Fatalf("expected %s=%q, got %q", util.EnvOtelcWorkDir, workDir, gotWorkDir)
		}

		logger := util.LoggerFromContext(ctx)
		if !logger.Enabled(t.Context(), slog.LevelDebug) {
			t.Error("expected debug logging to be enabled")
		}
	})

	t.Run("debug flag sets env for subprocess propagation", func(t *testing.T) {
		t.Setenv(util.EnvOtelcDebug, "")
		t.Setenv(util.EnvOtelcWorkDir, "")
		workDir := t.TempDir()

		_, gotWorkDir := runWithFlags(t, workDir, true)
		if gotWorkDir != workDir {
			t.Fatalf("expected %s=%q, got %q", util.EnvOtelcWorkDir, workDir, gotWorkDir)
		}
		if got := os.Getenv(util.EnvOtelcDebug); got != "1" {
			t.Errorf("expected %s=1, got %q", util.EnvOtelcDebug, got)
		}
	})

	t.Run("env var enables debug without flag", func(t *testing.T) {
		t.Setenv(util.EnvOtelcDebug, "1")
		t.Setenv(util.EnvOtelcWorkDir, "")
		workDir := t.TempDir()

		ctx, gotWorkDir := runWithFlags(t, workDir, false)
		if gotWorkDir != workDir {
			t.Fatalf("expected %s=%q, got %q", util.EnvOtelcWorkDir, workDir, gotWorkDir)
		}

		logger := util.LoggerFromContext(ctx)
		if !logger.Enabled(t.Context(), slog.LevelDebug) {
			t.Error("expected debug logging to be enabled via env var")
		}
	})

	t.Run("default work dir uses cwd as workspace root", func(t *testing.T) {
		t.Setenv(util.EnvOtelcDebug, "")
		t.Setenv(util.EnvOtelcWorkDir, "")
		workDir := t.TempDir()
		t.Chdir(workDir)

		_, gotWorkDir := runWithFlags(t, "", false)
		if gotWorkDir != workDir {
			t.Fatalf("expected %s=%q, got %q", util.EnvOtelcWorkDir, workDir, gotWorkDir)
		}
	})
}

func TestInitLoggerToolexecWorkDir(t *testing.T) {
	runToolexec := func(t *testing.T, extraArgs ...string) error {
		t.Helper()
		app := &cli.Command{
			Flags: []cli.Flag{
				&cli.StringFlag{
					Name:      flagWorkDir,
					Aliases:   []string{"w"},
					Usage:     "The path to a directory where working files will be written",
					TakesFile: true,
					Value:     util.GetOtelcWorkDir(),
				},
			},
			Before: initLogger,
			Commands: []*cli.Command{{
				Name:            "toolexec",
				SkipFlagParsing: true,
				Action: func(ctx context.Context, _ *cli.Command) error {
					return closeLogger(ctx)
				},
			}},
		}
		args := append([]string{"otelc"}, extraArgs...)
		args = append(args, "toolexec")
		return app.Run(t.Context(), args)
	}

	t.Run("discovers setup work dir when flag is unset", func(t *testing.T) {
		t.Setenv(util.EnvOtelcWorkDir, "")
		module := t.TempDir()
		if err := os.MkdirAll(filepath.Join(module, util.BuildTempDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(module, "go.mod"), []byte("module example.com/app\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(module)

		if err := runToolexec(t); err != nil {
			t.Fatal(err)
		}
		if got := os.Getenv(util.EnvOtelcWorkDir); got != module {
			t.Fatalf("expected %s=%q, got %q", util.EnvOtelcWorkDir, module, got)
		}
		buildDir := filepath.Join(module, util.BuildTempDir)
		if _, err := os.Stat(buildDir); err != nil {
			t.Fatalf("expected build temp dir at %s: %v", buildDir, err)
		}
		// A record-less toolexec run opens the log lazily and must not create it.
		logPath := filepath.Join(buildDir, util.DebugLogFilename)
		if _, err := os.Stat(logPath); !os.IsNotExist(err) {
			t.Fatalf("expected no %s from a record-less toolexec run, stat err: %v", util.DebugLogFilename, err)
		}
	})

	t.Run("skips filesystem setup when none is discovered", func(t *testing.T) {
		t.Setenv(util.EnvOtelcWorkDir, "")
		module := t.TempDir()
		if err := os.WriteFile(filepath.Join(module, "go.mod"), []byte("module example.com/app\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Chdir(module)

		if err := runToolexec(t); err != nil {
			t.Fatal(err)
		}
		if got := os.Getenv(util.EnvOtelcWorkDir); got != "" {
			t.Fatalf("expected %s unset, got %q", util.EnvOtelcWorkDir, got)
		}
		if _, err := os.Stat(filepath.Join(module, util.BuildTempDir)); !os.IsNotExist(err) {
			t.Fatalf("expected no %s directory, stat err: %v", util.BuildTempDir, err)
		}
	})

	t.Run("explicit flag is used without discovery", func(t *testing.T) {
		t.Setenv(util.EnvOtelcWorkDir, "")
		workDir := t.TempDir()
		cwd := t.TempDir()
		t.Chdir(cwd)

		if err := runToolexec(t, "--"+flagWorkDir, workDir); err != nil {
			t.Fatal(err)
		}
		if got := os.Getenv(util.EnvOtelcWorkDir); got != workDir {
			t.Fatalf("expected %s=%q, got %q", util.EnvOtelcWorkDir, workDir, got)
		}
	})
}

func TestInitGoflags(t *testing.T) {
	tests := []struct {
		name       string
		goflags    string
		goenvFile  string
		expected   string
		jsonOutput bool
		modfile    string
	}{
		{name: "unset", goflags: "", expected: ""},
		{name: "set with go env -w", goenvFile: "GOFLAGS=-tags=foo\n", expected: "-tags=foo"},
		{
			name:       "set with go env -w and stripped",
			goenvFile:  "GOFLAGS=-tags=foo -json '-toolexec=otelc toolexec'\n",
			expected:   "-tags=foo",
			jsonOutput: true,
		},
		{
			name:      "environment wins over go env -w",
			goflags:   "-race",
			goenvFile: "GOFLAGS=-tags=foo\n",
			expected:  "-race",
		},
		{name: "nothing to strip", goflags: "-mod=mod", expected: "-mod=mod"},
		{name: "toolexec", goflags: "-mod=mod '-toolexec=otelc toolexec'", expected: "-mod=mod"},
		{name: "json", goflags: "-json -mod=mod", expected: "-mod=mod", jsonOutput: true},
		{name: "json turned off", goflags: "-json=false", expected: " "},
		{
			name:       "only toolexec and json set with go env -w",
			goenvFile:  "GOFLAGS=-json '-toolexec=otelc toolexec'\n",
			expected:   " ",
			jsonOutput: true,
		},
		{name: "only toolexec set with go env -w", goenvFile: "GOFLAGS=-toolexec=otelc\n", expected: " "},
		{name: "modfile", goflags: "-mod=mod -modfile=alt.mod", expected: "-mod=mod", modfile: "alt.mod"},
		{
			name:      "only modfile set with go env -w",
			goenvFile: "GOFLAGS=-modfile=alt.mod\n",
			expected:  " ",
			modfile:   "alt.mod",
		},
		{
			name:       "toolexec and json",
			goflags:    "-toolexec=otelc -json -race",
			expected:   "-race",
			jsonOutput: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			goenv := filepath.Join(t.TempDir(), "env")
			require.NoError(t, os.WriteFile(goenv, []byte(tt.goenvFile), 0o600))
			t.Setenv("GOENV", goenv)
			t.Setenv("GOFLAGS", tt.goflags)

			ctx, err := initGoflags(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := os.Getenv("GOFLAGS"); got != tt.expected {
				t.Errorf("GOFLAGS = %q, want %q", got, tt.expected)
			}
			if got := setup.JSONOutputFromContext(ctx); got != tt.jsonOutput {
				t.Errorf("JSONOutputFromContext = %v, want %v", got, tt.jsonOutput)
			}
			var wantArgs []string
			if tt.modfile != "" {
				wantArgs = []string{"-modfile=" + tt.modfile}
			}
			assert.Equal(t, wantArgs, setup.WithGoflagsModfile(ctx, nil))
			// A child go command must see the stripped flags, not fall back
			// to the go env file.
			out, err := exec.CommandContext(t.Context(), "go", "env", "GOFLAGS").Output()
			require.NoError(t, err)
			assert.Equal(t, strings.TrimSpace(tt.expected), strings.TrimSpace(string(out)))
		})
	}
}

func TestInitRoot(t *testing.T) {
	run := func(t *testing.T, args ...string) (context.Context, error) {
		t.Helper()
		// CI can set the profiling variables for the whole run; keep this
		// test independent of them so it never starts a profile.
		t.Setenv(envProfilePath, "")
		t.Setenv(envEnabledProfiles, "")

		ctxCh := make(chan context.Context, 1)
		app := &cli.Command{
			Name:  "otelc",
			Flags: rootFlags(),
			Before: func(ctx context.Context, cmd *cli.Command) (context.Context, error) {
				ctx, err := initRoot(ctx, cmd)
				if err != nil {
					// After does not run when Before fails. Close the log
					// file here so the temp dir can be removed on Windows.
					_ = closeLogger(ctx)
				}
				return ctx, err
			},
			Action: func(ctx context.Context, _ *cli.Command) error {
				ctxCh <- ctx
				return nil
			},
			After: func(ctx context.Context, _ *cli.Command) error {
				return closeLogger(ctx)
			},
		}
		err := app.Run(t.Context(), append([]string{"otelc", "--" + flagWorkDir, t.TempDir()}, args...))
		if err != nil {
			return nil, err
		}
		return <-ctxCh, nil
	}

	t.Run("strips GOFLAGS and records json output", func(t *testing.T) {
		t.Setenv("GOFLAGS", "-json -mod=mod")
		t.Setenv(util.EnvOtelcWorkDir, "")

		ctx, err := run(t)
		if err != nil {
			t.Fatal(err)
		}
		if got := os.Getenv("GOFLAGS"); got != "-mod=mod" {
			t.Errorf("GOFLAGS = %q, want %q", got, "-mod=mod")
		}
		if !setup.JSONOutputFromContext(ctx) {
			t.Error("JSONOutputFromContext = false, want true")
		}
	})

	t.Run("reports a profiling error", func(t *testing.T) {
		t.Setenv("GOFLAGS", "")
		t.Setenv(util.EnvOtelcWorkDir, "")

		_, err := run(t, "--profile", "cpu")
		if err == nil || !strings.Contains(err.Error(), "--profile-path is required") {
			t.Fatalf("err = %v, want the --profile-path error", err)
		}
		if _, ok := errors.AsType[*util.UsageError](err); !ok {
			t.Fatalf("err = %v, want a *util.UsageError so it is reported without a stack trace", err)
		}
	})
}

// TestAppSurfacesDeadlineCause wires initDeadline/deadlineCauseIfExceeded/
// cancelDeadline together the same way main's app does (Before derives the
// context, Action can run past it, After reports the cause), the one path
// deadlineCauseIfExceeded exists for: a build that otelc itself stopped on
// --timeout must report why, not just the generic error its canceled
// context left the build command with.
func TestAppSurfacesDeadlineCause(t *testing.T) {
	t.Setenv(util.EnvOtelcBuildDeadline, "")

	var deadlineCause error
	app := &cli.Command{
		Name:   "otelc",
		Flags:  rootFlags(),
		Before: initDeadline,
		Action: func(ctx context.Context, _ *cli.Command) error {
			<-ctx.Done()
			return errors.New("signal: killed")
		},
		After: func(ctx context.Context, _ *cli.Command) error {
			deadlineCause = deadlineCauseIfExceeded(ctx)
			cancelDeadline(ctx)
			return nil
		},
	}

	err := app.Run(t.Context(), []string{"otelc", "--timeout", "1ms", "go"})

	if err == nil {
		t.Fatal("app.Run() = nil error, want the build's own error")
	}
	if deadlineCause == nil {
		t.Fatal("deadlineCause = nil, want the --timeout cause")
	}
	if !strings.Contains(deadlineCause.Error(), "--timeout") {
		t.Errorf("deadlineCause = %q, want it to name --timeout", deadlineCause.Error())
	}

	// This is the exact call main() makes: a non-nil deadlineCause replaces
	// the build's own generic error, so the user sees why, not
	// "signal: killed".
	finalErr := reportedErr(err, deadlineCause)
	if !errors.Is(finalErr, deadlineCause) {
		t.Errorf("reportedErr() = %v, want the deadline cause", finalErr)
	}
}

// TestAppKeepsContextLiveForTeardown mirrors main()'s exact After ordering:
// capture deadlineCause, defer cancelDeadline, then run teardown (in main,
// stopProfiling and closeLogger). A build that finishes well within its
// --timeout must not have its context already canceled by the time
// teardown runs, since stopProfiling's --profile-summary merge step starts
// a real subprocess with that same ctx.
func TestAppKeepsContextLiveForTeardown(t *testing.T) {
	t.Setenv(util.EnvOtelcBuildDeadline, "")

	var sawCanceledDuringTeardown bool
	app := &cli.Command{
		Name:   "otelc",
		Flags:  rootFlags(),
		Before: initDeadline,
		Action: func(_ context.Context, _ *cli.Command) error {
			return nil // the build finishes immediately, well inside --timeout
		},
		After: func(ctx context.Context, _ *cli.Command) error {
			_ = deadlineCauseIfExceeded(ctx)
			defer cancelDeadline(ctx)
			// Stand-in for stopProfiling: any teardown step that still
			// needs a live ctx (e.g. to start a subprocess) must run here,
			// before the deferred cancelDeadline fires.
			sawCanceledDuringTeardown = ctx.Err() != nil
			return nil
		},
	}

	if err := app.Run(t.Context(), []string{"otelc", "--timeout", "1h", "go"}); err != nil {
		t.Fatalf("app.Run() error = %v", err)
	}
	if sawCanceledDuringTeardown {
		t.Error("ctx was already canceled during teardown; cancelDeadline must run after, not before, it")
	}
}

func TestInitDeadline(t *testing.T) {
	run := func(t *testing.T, args ...string) context.Context {
		t.Helper()
		ctxCh := make(chan context.Context, 1)
		app := &cli.Command{
			Name:   "otelc",
			Flags:  rootFlags(),
			Before: initDeadline,
			Action: func(ctx context.Context, _ *cli.Command) error {
				ctxCh <- ctx
				return nil
			},
		}
		if err := app.Run(t.Context(), append([]string{"otelc"}, args...)); err != nil {
			t.Fatal(err)
		}
		return <-ctxCh
	}

	t.Run("no timeout leaves the context without a deadline", func(t *testing.T) {
		t.Setenv(util.EnvOtelcBuildDeadline, "")

		ctx := run(t, "go")

		if _, ok := ctx.Deadline(); ok {
			t.Error("ctx has a deadline, want none")
		}
		if got := os.Getenv(util.EnvOtelcBuildDeadline); got != "" {
			t.Errorf("%s = %q, want unset", util.EnvOtelcBuildDeadline, got)
		}
	})

	t.Run("a non-go subcommand ignores --timeout", func(t *testing.T) {
		t.Setenv(util.EnvOtelcBuildDeadline, "")

		ctx := run(t, "--timeout", "1h", "version")

		if _, ok := ctx.Deadline(); ok {
			t.Error("ctx has a deadline, want none")
		}
		if got := os.Getenv(util.EnvOtelcBuildDeadline); got != "" {
			t.Errorf("%s = %q, want unset", util.EnvOtelcBuildDeadline, got)
		}
	})

	t.Run("--timeout sets a deadline and publishes it for child processes", func(t *testing.T) {
		t.Setenv(util.EnvOtelcBuildDeadline, "")
		before := time.Now()

		ctx := run(t, "--timeout", "1h", "go")

		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("ctx has no deadline, want one")
		}
		if d := deadline.Sub(before); d < 59*time.Minute || d > 61*time.Minute {
			t.Errorf("deadline is %s from now, want ~1h", d)
		}
		published, ok := util.BuildDeadlineFromEnv()
		if !ok {
			t.Fatal(util.EnvOtelcBuildDeadline + " not set, want it published for child processes")
		}
		if !published.Equal(deadline) {
			t.Errorf("published deadline %s != ctx deadline %s", published, deadline)
		}
	})

	t.Run("an inherited deadline wins over --timeout", func(t *testing.T) {
		inherited := time.Now().Add(5 * time.Minute)
		t.Setenv(util.EnvOtelcBuildDeadline, util.FormatBuildDeadline(inherited))

		ctx := run(t, "--timeout", "1h", "go")

		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("ctx has no deadline, want the inherited one")
		}
		if !deadline.Equal(inherited) {
			t.Errorf("deadline = %s, want the inherited %s", deadline, inherited)
		}
	})
}

func TestReportedErr(t *testing.T) {
	runErr := errors.New("signal: killed")
	cause := errors.New("the --timeout build timeout (1ms) elapsed")

	t.Run("deadline cause wins when both are set", func(t *testing.T) {
		if got := reportedErr(runErr, cause); !errors.Is(got, cause) {
			t.Errorf("reportedErr() = %v, want the deadline cause", got)
		}
	})

	t.Run("the run error passes through when there is no deadline cause", func(t *testing.T) {
		if got := reportedErr(runErr, nil); !errors.Is(got, runErr) {
			t.Errorf("reportedErr() = %v, want the run error", got)
		}
	})

	t.Run("nil stays nil when the run succeeded and had no deadline", func(t *testing.T) {
		if got := reportedErr(nil, nil); got != nil {
			t.Errorf("reportedErr() = %v, want nil", got)
		}
	})
}

func TestDeadlineCauseIfExceeded(t *testing.T) {
	t.Run("nil for a context with no deadline at all", func(t *testing.T) {
		if got := deadlineCauseIfExceeded(context.Background()); got != nil {
			t.Errorf("deadlineCauseIfExceeded() = %v, want nil", got)
		}
	})

	t.Run("nil for a context canceled for an unrelated reason", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		if got := deadlineCauseIfExceeded(ctx); got != nil {
			t.Errorf("deadlineCauseIfExceeded() = %v, want nil for a plain cancel", got)
		}
	})

	t.Run("nil while the deadline has not actually passed yet", func(t *testing.T) {
		ctx, err := withDeadline(t.Context(), time.Now().Add(time.Hour), "should not surface")
		if err != nil {
			t.Fatalf("withDeadline() error = %v", err)
		}
		defer cancelDeadline(ctx)

		if got := deadlineCauseIfExceeded(ctx); got != nil {
			t.Errorf("deadlineCauseIfExceeded() = %v, want nil before the deadline passes", got)
		}
	})

	t.Run("surfaces the custom cause once the deadline passes", func(t *testing.T) {
		const message = "the --timeout build timeout (1ms) elapsed"
		ctx, err := withDeadline(t.Context(), time.Now().Add(time.Millisecond), message)
		if err != nil {
			t.Fatalf("withDeadline() error = %v", err)
		}
		defer cancelDeadline(ctx)
		<-ctx.Done()

		cause := deadlineCauseIfExceeded(ctx)
		if cause == nil {
			t.Fatal("deadlineCauseIfExceeded() = nil, want the cause withDeadline attached")
		}
		if cause.Error() != message {
			t.Errorf("cause = %q, want %q", cause.Error(), message)
		}
	})
}

func TestCancelDeadline(t *testing.T) {
	t.Run("no-op on a context initDeadline never touched", func(t *testing.T) {
		// Must not panic on the type assertion when no cancel func is stored.
		cancelDeadline(context.Background())
	})

	t.Run("releases the deadline initDeadline derived", func(t *testing.T) {
		ctx, err := withDeadline(t.Context(), time.Now().Add(time.Hour), "test")
		if err != nil {
			t.Fatalf("withDeadline() error = %v", err)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("ctx has no deadline, want one from withDeadline")
		}

		cancelDeadline(ctx)

		if ctxErr := ctx.Err(); ctxErr == nil {
			t.Error("ctx.Err() = nil, want context.Canceled after cancelDeadline")
		}
	})
}

func TestCloseLoggerNoWriter(t *testing.T) {
	// When initLogger never ran (e.g. it failed early), the context holds no log
	// writer and closeLogger must be a no-op rather than panic.
	if err := closeLogger(context.Background()); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}

func TestCreateBuildTempDir(t *testing.T) {
	t.Run("writes a gitignore that ignores everything", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), util.BuildTempDir)

		require.NoError(t, createBuildTempDir(dir))

		got, err := os.ReadFile(filepath.Join(dir, gitignoreFilename))
		require.NoError(t, err)
		assert.Equal(t, workDirGitignore, string(got))
	})

	t.Run("adds a gitignore to a work directory from an older otelc", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), util.BuildTempDir)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, debugLogFilename), nil, 0o644))

		require.NoError(t, createBuildTempDir(dir))

		got, err := os.ReadFile(filepath.Join(dir, gitignoreFilename))
		require.NoError(t, err)
		assert.Equal(t, workDirGitignore, string(got))
	})

	t.Run("keeps an existing gitignore", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), util.BuildTempDir)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		path := filepath.Join(dir, gitignoreFilename)
		require.NoError(t, os.WriteFile(path, []byte("debug.log\n"), 0o644))

		require.NoError(t, createBuildTempDir(dir))

		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "debug.log\n", string(got))
	})

	t.Run("work directory cannot be created", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(parent, nil, 0o644))

		require.ErrorContains(t, createBuildTempDir(filepath.Join(parent, util.BuildTempDir)),
			"failed to create work directory")
	})

	t.Run("gitignore cannot be created", func(t *testing.T) {
		// Windows lets a process create files in a read-only directory, and
		// so does root.
		if util.IsWindows() || os.Geteuid() == 0 {
			t.Skip("needs a directory the test cannot write to")
		}
		dir := filepath.Join(t.TempDir(), util.BuildTempDir)
		require.NoError(t, os.MkdirAll(dir, 0o555))

		require.ErrorContains(t, createBuildTempDir(dir), "failed to create")
		assert.NoFileExists(t, filepath.Join(dir, gitignoreFilename))
	})
}

func TestInitLoggerWorkDirError(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "")
	t.Setenv(util.EnvOtelcWorkDir, "")
	workDir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(workDir, nil, 0o644))

	app := &cli.Command{
		Flags:  rootFlags(),
		Before: initLogger,
		Action: func(context.Context, *cli.Command) error { return nil },
	}
	require.ErrorContains(t, app.Run(t.Context(), []string{"otelc", "--" + flagWorkDir, workDir, "setup"}),
		"failed to create work directory")
}

// TestInitLoggerKeepsWorkDirOutOfGit checks that the work directory otelc
// creates in a git checkout does not show up in git status. The go command
// stamps a binary built from a checkout with untracked files as vcs.modified.
func TestInitLoggerKeepsWorkDirOutOfGit(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "")
	t.Setenv(util.EnvOtelcWorkDir, "")
	// A global or system excludes file that already ignores .otelc-build
	// would hide a missing .gitignore.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	module := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", module}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
		return string(out)
	}
	git("init")

	app := &cli.Command{
		Flags:  rootFlags(),
		Before: initLogger,
		Action: func(context.Context, *cli.Command) error { return nil },
		After: func(ctx context.Context, _ *cli.Command) error {
			return closeLogger(ctx)
		},
	}
	require.NoError(t, app.Run(t.Context(), []string{"otelc", "--" + flagWorkDir, module, "setup"}))

	assert.FileExists(t, filepath.Join(module, util.BuildTempDir, debugLogFilename))
	assert.Empty(t, git("status", "--porcelain", "--untracked-files=all"))
}

// newWorkDirTestApp returns an app with the real commands that must not touch
// the work directory.
func newWorkDirTestApp() *cli.Command {
	setupCmd, goCmd, pinCmd, rulesCmd, versionCmd := commandSetup, commandGo, commandPin, commandRules, commandVersion
	lintCmd := commandRulesLint
	rulesCmd.Commands = []*cli.Command{&lintCmd}
	return &cli.Command{
		Name:     "otelc",
		Writer:   io.Discard,
		Flags:    rootFlags(),
		Before:   initLogger,
		Commands: []*cli.Command{&setupCmd, &goCmd, &pinCmd, &rulesCmd, &versionCmd},
		After: func(ctx context.Context, _ *cli.Command) error {
			return closeLogger(ctx)
		},
	}
}

func TestCommandsWithoutArtifactsLeaveNoWorkDir(t *testing.T) {
	tests := [][]string{
		{},
		{"help"},
		{"version"},
		{"rules"},
		{"rules", "lint"},
		{"go", "--help"},
		{"go", "help"},
		{"go"},
		{"go", "vet"},
		{"setup", "-h"},
		{"setup", "help"},
		{"pin", "help"},
	}
	for _, args := range tests {
		t.Run(strings.Join(append([]string{"otelc"}, args...), " "), func(t *testing.T) {
			t.Setenv(util.EnvOtelcDebug, "")
			t.Setenv(util.EnvOtelcWorkDir, "")
			module := t.TempDir()
			sub := filepath.Join(module, "sub")
			require.NoError(t, os.MkdirAll(filepath.Join(module, util.BuildTempDir), 0o755))
			require.NoError(t, os.Mkdir(sub, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(sub, "otelc.yaml"), nil, 0o644))
			t.Chdir(sub)

			// Only the work directory matters here: a bare or unknown go
			// subcommand fails by design.
			_ = newWorkDirTestApp().Run(t.Context(), append([]string{"otelc"}, args...))

			assert.NoDirExists(t, filepath.Join(sub, util.BuildTempDir))
			assert.Equal(t, module, util.DiscoverWorkDir(sub),
				"a drop-in build in the subdirectory must still find the directory setup wrote")
		})
	}
}

func TestNeedsBuildTempDir(t *testing.T) {
	tests := []struct {
		args []string
		want bool
	}{
		{args: []string{"go", "build"}, want: true},
		{args: []string{"go", "install"}, want: true},
		{args: []string{"go", "run", "."}, want: true},
		{args: []string{"go", "test", "-h"}, want: true},
		{args: []string{"setup"}, want: true},
		{args: []string{"setup", "./..."}, want: true},
		{args: []string{"pin"}, want: true},
		{args: []string{"pin", "--prune=false"}, want: true},
		{args: []string{"go", "help"}},
		{args: []string{"go", "help", "build"}},
		{args: []string{"go", "version"}},
		{args: []string{"go"}},
		{args: []string{"setup", "help"}},
		{args: []string{"pin", "-h"}},
		{args: []string{nameToolexec, "compile"}, want: true},
		{args: []string{"go", "-help"}},
		{args: []string{"cleanup"}},
		{args: []string{"unknown"}},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			var got bool
			app := &cli.Command{
				SkipFlagParsing: true,
				Action: func(_ context.Context, cmd *cli.Command) error {
					got = needsBuildTempDir(cmd.Args())
					return nil
				},
			}
			require.NoError(t, app.Run(t.Context(), append([]string{"otelc"}, tt.args...)))
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCleanupSubcommand(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, "")
	workDir := t.TempDir()

	// Pre-create the workspace structure that setup would leave behind.
	buildTemp := filepath.Join(workDir, util.BuildTempDir)
	if err := os.MkdirAll(buildTemp, 0o755); err != nil {
		t.Fatal(err)
	}

	app := &cli.Command{
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:      flagWorkDir,
				Aliases:   []string{"w"},
				Usage:     "The path to a directory where working files will be written",
				TakesFile: true,
				Value:     util.GetOtelcWorkDir(),
			},
		},
		Before:   initLogger,
		Commands: []*cli.Command{&commandCleanup},
		After: func(ctx context.Context, _ *cli.Command) error {
			return closeLogger(ctx)
		},
	}
	args := []string{"otelc", "--" + flagWorkDir, workDir, "cleanup"}
	if err := app.Run(t.Context(), args); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(buildTemp); !os.IsNotExist(err) {
		t.Errorf("expected %s to be removed, stat err: %v", buildTemp, err)
	}
}

// TestRootCommandFlagNamesUnique replicates the duplicate flag name check that
// urfave/cli v3.14.0+ performs at startup: no flag Name may collide with an
// Alias or another flag Name within the same command. Checking it directly
// catches such a regression even while the module still pins an older cli
// version that tolerates the collision.
func TestRootCommandFlagNamesUnique(t *testing.T) {
	app := &cli.Command{
		Name:  "otelc",
		Flags: rootFlags(),
		Commands: []*cli.Command{
			&commandPin,
			&commandSetup,
			&commandGo,
			&commandCleanup,
			&commandToolexec,
			&commandVersion,
		},
	}
	err := app.Walk(func(cmd *cli.Command) error {
		seen := make(map[string]struct{})
		for _, f := range cmd.Flags {
			for _, name := range f.Names() {
				if _, dup := seen[name]; dup {
					return fmt.Errorf("flag %q defined multiple times in command %q", name, cmd.Name)
				}
				seen[name] = struct{}{}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRootHelpTimeoutPlaceholder(t *testing.T) {
	var buf bytes.Buffer
	app := &cli.Command{Name: "otelc", Writer: &buf, Flags: rootFlags()}
	require.NoError(t, app.Run(t.Context(), []string{"otelc", "--help"}))
	assert.Contains(t, buf.String(), "--timeout duration")
}

// TestExit runs exit in a child process of the test binary, because exit ends
// the process.
func TestExit(t *testing.T) {
	switch os.Getenv("OTELC_TEST_EXIT") {
	case "go run":
		exit(ex.Wrapf(&setup.ExitCodeError{Code: 3}, "running the program"))
	case "other":
		exit(ex.New("setup failed"))
	case "usage":
		goCmd := &cli.Command{Name: "go", SkipFlagParsing: true, Action: setup.GoBuild}
		exit(goCmd.Run(t.Context(), []string{"go", "vet"}))
	}
	t.Setenv(envProfilePath, "")
	t.Setenv(envEnabledProfiles, "")

	for _, tt := range []struct {
		mode     string
		code     int
		output   string
		noOutput string
	}{
		{mode: "go run", code: 3},
		{mode: "other", code: 1, output: "setup failed"},
		// A bad command line is the user's mistake: report it without a stack trace.
		{mode: "usage", code: 1, output: "unsupported command: vet", noOutput: "Stack:"},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestExit$")
			cmd.Env = append(os.Environ(), "OTELC_TEST_EXIT="+tt.mode)
			out, err := cmd.CombinedOutput()

			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, tt.code, exitErr.ExitCode())
			if tt.output == "" {
				assert.Empty(t, string(out), "go run has already reported the failure")
			} else {
				assert.Contains(t, string(out), tt.output)
			}
			if tt.noOutput != "" {
				assert.NotContains(t, string(out), tt.noOutput)
			}
		})
	}
}

func TestExtraRulesEmptyFlagOverridesEnv(t *testing.T) {
	appDir := t.TempDir()
	goMod := filepath.Join(appDir, "go.mod")
	require.NoError(t, os.WriteFile(goMod, []byte("module example.com/app\n\ngo 1.25.0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644))
	t.Chdir(appDir)

	workDir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, workDir)
	t.Setenv(util.EnvOtelcRules, "")
	t.Setenv(util.EnvOtelcExtraRules, filepath.Join(appDir, "missing.yml"))
	t.Setenv("GOWORK", "off")

	newApp := func() *cli.Command {
		setupCmd := commandSetup
		return &cli.Command{
			Name:     "otelc",
			Flags:    rootFlags(),
			Commands: []*cli.Command{&setupCmd},
		}
	}

	// Without --extra-rules=, OTELC_EXTRA_RULES=missing.yml is used and fails.
	err := newApp().Run(t.Context(), []string{"otelc", "--" + flagWorkDir, workDir, "setup", "."})
	require.ErrorContains(t, err, "missing.yml")

	// With --extra-rules=, the explicit empty flag disables OTELC_EXTRA_RULES.
	err = newApp().Run(t.Context(), []string{"otelc", "--" + flagWorkDir, workDir, "--extra-rules=", "setup", "."})
	require.NoError(t, err)
}

func TestInitLoggerBareMode(t *testing.T) {
	runToolexecInit := func(t *testing.T, extraArgs ...string) context.Context {
		t.Helper()
		ctxCh := make(chan context.Context, 1)
		app := &cli.Command{
			Flags:  rootFlags(),
			Before: initLogger,
			Commands: []*cli.Command{
				{
					Name:            nameToolexec,
					SkipFlagParsing: true,
					Action: func(ctx context.Context, _ *cli.Command) error {
						ctxCh <- ctx
						return nil
					},
				},
			},
			After: func(ctx context.Context, _ *cli.Command) error {
				return closeLogger(ctx)
			},
		}
		args := append([]string{"otelc"}, extraArgs...)
		args = append(args, nameToolexec, "compile", "-V=full")
		require.NoError(t, app.Run(t.Context(), args))
		return <-ctxCh
	}

	t.Run("zero filesystem writes and discard logger even with OTELC_DEBUG=1", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		t.Setenv(util.EnvOtelcDebug, "1")
		t.Setenv(util.EnvOtelcWorkDir, "")
		t.Setenv(util.EnvOtelcInvocationDir, "")
		t.Setenv(util.EnvOtelcBuildServer, "")

		ctx := runToolexecInit(t)
		assert.Empty(t, os.Getenv(util.EnvOtelcWorkDir))
		assert.False(t, util.PathExists(filepath.Join(dir, util.BuildTempDir)))

		logger := util.LoggerFromContext(ctx)
		assert.False(t, logger.Enabled(t.Context(), slog.LevelInfo))
		assert.False(t, logger.Enabled(t.Context(), slog.LevelError))
	})

	t.Run("empty .otelc-build directory still uses bare mode without writing debug.log", func(t *testing.T) {
		dir := t.TempDir()
		buildDir := filepath.Join(dir, util.BuildTempDir)
		require.NoError(t, os.MkdirAll(buildDir, 0o755))
		t.Chdir(dir)
		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		t.Setenv(util.EnvOtelcDebug, "1")
		t.Setenv(util.EnvOtelcWorkDir, "")
		t.Setenv(util.EnvOtelcInvocationDir, "")
		t.Setenv(util.EnvOtelcBuildServer, "")

		ctx := runToolexecInit(t)
		assert.Empty(t, os.Getenv(util.EnvOtelcWorkDir))
		assert.False(t, util.PathExists(filepath.Join(buildDir, debugLogFilename)))
		assert.False(t, util.PathExists(filepath.Join(buildDir, gitignoreFilename)))
		assert.False(t, util.LoggerFromContext(ctx).Enabled(t.Context(), slog.LevelInfo))
	})

	t.Run("prepared matched.json disables bare mode and initializes logger", func(t *testing.T) {
		dir := t.TempDir()
		buildDir := filepath.Join(dir, util.BuildTempDir)
		require.NoError(t, os.MkdirAll(buildDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(buildDir, "matched.json"), []byte("[]"), 0o600))
		t.Chdir(dir)
		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		t.Setenv(util.EnvOtelcWorkDir, "")
		t.Setenv(util.EnvOtelcInvocationDir, "")
		t.Setenv(util.EnvOtelcBuildServer, "")

		ctx := runToolexecInit(t)
		assert.NotEmpty(t, os.Getenv(util.EnvOtelcWorkDir))
		assert.True(t, util.LoggerFromContext(ctx).Enabled(t.Context(), slog.LevelInfo))
	})
}

func BenchmarkOtelcStartup(b *testing.B) {
	ctx := b.Context()
	bin := filepath.Join(b.TempDir(), "otelc")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}

	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		b.Fatalf("go build otelc failed: %v\n%s", err, out)
	}

	info, err := os.Stat(bin)
	if err != nil {
		b.Fatalf("stat otelc binary failed: %v", err)
	}

	depsOut, err := exec.CommandContext(ctx, "go", "list", "-deps", ".").Output()
	if err != nil {
		b.Fatalf("go list -deps failed: %v", err)
	}
	depCount := 0
	for line := range bytes.Lines(depsOut) {
		if len(bytes.TrimSpace(line)) > 0 {
			depCount++
		}
	}

	const warmupRuns = 3
	for range warmupRuns {
		if err = exec.CommandContext(ctx, bin, "version").Run(); err != nil {
			b.Fatalf("warmup otelc version failed: %v", err)
		}
	}

	b.ResetTimer()
	for b.Loop() {
		if err = exec.CommandContext(ctx, bin, "version").Run(); err != nil {
			b.Fatalf("otelc version failed: %v", err)
		}
	}

	b.ReportMetric(float64(info.Size()), "binary-bytes")
	b.ReportMetric(float64(depCount), "dep-pkgs")
}
