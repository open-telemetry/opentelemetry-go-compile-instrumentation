// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/internal/setup"
	"go.opentelemetry.io/otelc/tool/util"
)

const (
	debugLogFilename  = "debug.log"
	gitignoreFilename = ".gitignore"
	workDirGitignore  = "# Created by otelc.\n*\n"
	flagWorkDir       = "work-dir"
	flagTimeout       = "timeout"
	// envBuildTimeout is the user-facing env var for --timeout. It is
	// distinct from util.EnvOtelcBuildDeadline, which carries the absolute
	// deadline --timeout computes once resolved, not the duration itself.
	envBuildTimeout = "OTELC_BUILD_TIMEOUT"
)

func rootFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:      flagWorkDir,
			Aliases:   []string{"w"},
			Usage:     "The path to a directory where working files will be written",
			TakesFile: true,
			Value:     util.GetOtelcWorkDir(),
		},
		&cli.BoolFlag{
			Name:    "debug",
			Aliases: []string{"d"},
			Sources: cli.EnvVars(util.EnvOtelcDebug),
			Usage:   "Enable debug mode",
			Value:   false,
		},
		&cli.StringFlag{
			Name:      "rules",
			Usage:     "The path to the rules configuration file",
			TakesFile: true,
			Value:     "",
		},
		&cli.StringFlag{
			Name:      "extra-rules",
			Sources:   cli.EnvVars(util.EnvOtelcExtraRules),
			Usage:     "Additional rule files or directories to layer on top of the active base rule source (comma-separated)",
			TakesFile: true,
			Value:     "",
		},
		&cli.StringFlag{
			Name:      setup.FlagInstrumentationConfig,
			Usage:     "The path to the application instrumentation configuration file",
			TakesFile: true,
			OnlyOnce:  true,
		},
		&cli.StringFlag{
			Name:    "profile-path",
			Sources: cli.EnvVars(envProfilePath),
			Usage:   "Directory for profiling output",
			Hidden:  true,
		},
		&cli.StringSliceFlag{
			Name:    "profile",
			Sources: cli.EnvVars(envEnabledProfiles),
			Usage:   "Enable profiling: cpu, heap, trace (repeatable)",
			Hidden:  true,
		},
		&cli.BoolFlag{
			Name:    "profile-summary",
			Sources: cli.EnvVars("OTELC_PROFILE_SUMMARY"),
			Usage:   "Merge profile files into one per type after build completes",
			Hidden:  true,
		},
		&cli.BoolFlag{
			Name:    "stats",
			Sources: cli.EnvVars(util.EnvOtelcStats),
			Usage:   "Log per-tool wall-clock duration for toolexec commands",
			Hidden:  true,
		},
		&cli.DurationFlag{
			Name:    flagTimeout,
			Sources: cli.EnvVars(envBuildTimeout),
			Usage: "Limit the whole build (setup, the go command, and every toolexec " +
				"it spawns) to this duration; 0 disables it. For otelc go test, " +
				"this also bounds running the tests, which overlaps with -timeout " +
				"passed to go test itself.",
			Value: 0,
		},
	}
}

func main() {
	// cli/v3's Before/After run on the ctx that step derived, not on the ctx
	// app.Run was called with, so this is the only way to get a value one of
	// them computed back out to this function: captured by the After
	// closure below, read after app.Run returns.
	var deadlineCause error
	app := cli.Command{
		Name:        "otelc",
		Usage:       "OpenTelemetry Go Compile-Time Instrumentation Tool",
		HideVersion: true,
		Flags:       rootFlags(),
		Commands: []*cli.Command{
			&commandPin,
			&commandSetup,
			&commandGo,
			&commandCleanup,
			&commandRules,
			&commandToolexec,
			&commandVersion,
		},
		Before: initRoot,
		After: func(ctx context.Context, cmd *cli.Command) error {
			deadlineCause = deadlineCauseIfExceeded(ctx)
			// Deferred: stopProfiling's --profile-summary merge step runs
			// "go tool pprof" with this same ctx, which must still be live
			// for that to start even when the build itself already
			// finished within its deadline.
			defer cancelDeadline(ctx)
			return ex.Join(stopProfiling(ctx, cmd), closeLogger(ctx))
		},
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := app.Run(ctx, os.Args)
	if err = reportedErr(err, deadlineCause); err != nil {
		exit(err)
	}
}

// reportedErr returns deadlineCause in place of runErr when one was
// recorded: runErr is just the generic fallout of the context getting
// canceled (e.g. "signal: killed" from the build command), not informative
// about why, while deadlineCause names the setting to raise.
func reportedErr(runErr, deadlineCause error) error {
	if deadlineCause != nil {
		return deadlineCause
	}
	return runErr
}

// exit ends otelc after a failed command. When `otelc go` fails, the go
// command has already reported why, so otelc exits with its status and prints
// nothing more, as the go command does.
func exit(err error) {
	if exitErr, ok := errors.AsType[*setup.ExitCodeError](err); ok {
		os.Exit(exitErr.Code)
	}
	ex.Fatal(err)
}

// initRoot prepares the process before any subcommand runs.
func initRoot(ctx context.Context, cmd *cli.Command) (context.Context, error) {
	var err error
	for _, step := range []cli.BeforeFunc{initGoflags, initLogger, initProfiling, initStats, initDeadline} {
		if ctx, err = step(ctx, cmd); err != nil {
			return ctx, err
		}
	}
	return ctx, nil
}

// deadlineCancelKey holds the cancel func for the context initDeadline
// derives, so the app's After hook can release it once the command returns.
type deadlineCancelKey struct{}

// initDeadline bounds ctx to the whole build's deadline, when one applies.
//
// A deadline set by an ancestor otelc process (the go command this process
// runs under, or the otelc process that spawned a nested build) arrives in
// EnvOtelcBuildDeadline and always wins, so every process under one `otelc
// go` build shares one absolute cutoff rather than each layer restarting its
// own --timeout. Only the outermost `otelc go` invocation computes a new
// deadline from --timeout/OTELC_BUILD_TIMEOUT (0, the default, leaves ctx
// alone) and publishes it to EnvOtelcBuildDeadline, which os.Environ picks
// up for the go command it runs and, through that, for every toolexec
// process the go command spawns.
func initDeadline(ctx context.Context, cmd *cli.Command) (context.Context, error) {
	if deadline, ok := util.BuildDeadlineFromEnv(); ok {
		return withDeadline(ctx, deadline, "an ancestor otelc process already set "+util.EnvOtelcBuildDeadline)
	}
	if cmd.Args().First() != "go" {
		return ctx, nil
	}
	timeout := cmd.Duration(flagTimeout)
	if timeout <= 0 {
		return ctx, nil
	}
	deadline := time.Now().Add(timeout)
	if err := os.Setenv(util.EnvOtelcBuildDeadline, util.FormatBuildDeadline(deadline)); err != nil {
		return ctx, ex.Wrapf(err, "setting %s", util.EnvOtelcBuildDeadline)
	}
	return withDeadline(ctx, deadline, fmt.Sprintf("the %s build timeout (%s) elapsed", "--"+flagTimeout, timeout))
}

func withDeadline(ctx context.Context, deadline time.Time, cause string) (context.Context, error) {
	ctx, cancel := context.WithDeadlineCause(ctx, deadline, ex.New(cause))
	ctx = context.WithValue(ctx, deadlineCancelKey{}, cancel)
	return ctx, nil
}

// cancelDeadline releases the deadline initDeadline derived, when it derived
// one: a no-op ctx (no --timeout, no inherited deadline) holds no cancel
// func.
func cancelDeadline(ctx context.Context) {
	if cancel, ok := ctx.Value(deadlineCancelKey{}).(context.CancelFunc); ok {
		cancel()
	}
}

// deadlineCauseIfExceeded returns the cause withDeadline attached to ctx,
// naming the setting to raise, when ctx's own deadline is what ended the
// command: ctx.Err() alone only ever reports the generic
// context.DeadlineExceeded, not which configured limit triggered it.
// Otherwise (no deadline, or the command failed for an unrelated reason
// before any deadline passed) it returns nil, so the caller keeps the
// command's own error.
func deadlineCauseIfExceeded(ctx context.Context) error {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil
	}
	return context.Cause(ctx)
}

// initGoflags removes the GOFLAGS entries that the go commands otelc spawns
// must not inherit, process-wide.
//
// In drop-in mode (otelc is the GOFLAGS -toolexec tool) the go children would
// inherit -toolexec and recurse; commands that need toolexec re-add it.
//
// A -json entry would make them print JSON where otelc reads text: the build
// plan would be empty and go list -f would fail. `otelc go` re-adds -json to
// the build it runs, recorded in the returned context.
//
// A -modfile entry would reach go commands that run in another directory or
// with modules off, where it fails. It is recorded in the returned context as
// well, and the commands that take build flags re-add it. A toolexec process
// keeps it, because it has no such flags to add it to.
//
// The go command also reads GOFLAGS from the file that `go env -w` writes when
// the variable is not set. The rest of otelc reads the variable only, so such a
// value is copied into it here, which keeps the flags otelc interprets, such as
// -tags, in step with the build. A toolexec process skips this lookup: it runs
// once per tool of the build, and its parent has already set the variable.
func initGoflags(ctx context.Context, cmd *cli.Command) (context.Context, error) {
	current := os.Getenv("GOFLAGS")
	goflags := current
	toolexec := cmd != nil && cmd.Args().First() == nameToolexec
	if goflags == "" {
		if !toolexec {
			goflags = util.GoEnvGoflags(ctx)
		} else if util.ExperimentalBareEnabled() {
			goflags = strings.TrimSpace(util.ReadGoEnvFile()["GOFLAGS"])
		}
	}
	if goflags == "" {
		return ctx, nil
	}
	stripped, jsonOutput := util.StripJSONFromGoflags(util.StripToolexecFromGoflags(goflags))
	if jsonOutput {
		ctx = setup.ContextWithJSONOutput(ctx)
	}
	if !toolexec {
		var modfile string
		stripped, modfile = util.StripModfileFromGoflags(stripped)
		ctx = setup.ContextWithGoflagsModfile(ctx, modfile)
	}
	// The go command treats an empty GOFLAGS like an unset one and falls back
	// to the go env file, so an empty value would let child go commands read
	// -toolexec or -json from that file again. A single space overrides the
	// file and still parses as no flags.
	if stripped == "" {
		stripped = " "
	}
	if stripped != current {
		if err := os.Setenv("GOFLAGS", stripped); err != nil {
			return ctx, ex.Wrapf(err, "stripping -toolexec, -json and -modfile from GOFLAGS")
		}
	}
	return ctx, nil
}

func resolveToolexecWorkDir(cmd *cli.Command, defaultWorkDir string) (string, bool) {
	discover := !cmd.IsSet(flagWorkDir) && os.Getenv(util.EnvOtelcWorkDir) == ""
	candidate := defaultWorkDir
	if discover {
		candidate = util.DiscoverWorkDir(defaultWorkDir)
	}
	if instrument.IsBareModeActive(candidate) {
		return "", true
	}
	if discover {
		return candidate, false
	}
	return defaultWorkDir, false
}

func initLogger(ctx context.Context, cmd *cli.Command) (context.Context, error) {
	workDir, err := filepath.Abs(cmd.String(flagWorkDir))
	if err != nil {
		return ctx, ex.Wrapf(err, "failed to resolve work directory %q", cmd.String(flagWorkDir))
	}

	// Bare -toolexec (GOFLAGS drop-in): no parent set OTELC_WORK_DIR, and the
	// toolchain may run us from the package source dir (asm runs in the
	// read-only module cache). Discover the dir from `otelc setup` rather than
	// trusting cwd; skip filesystem setup when none is found instead of
	// creating .otelc-build in an arbitrary location.
	if cmd.Args().First() == nameToolexec {
		resolved, bare := resolveToolexecWorkDir(cmd, workDir)
		if bare {
			return util.ContextWithLogger(ctx, slog.New(slog.DiscardHandler)), nil
		}
		workDir = resolved
		if workDir == "" {
			return ctx, nil
		}
	}

	if setErr := os.Setenv(util.EnvOtelcWorkDir, workDir); setErr != nil {
		return ctx, ex.Wrapf(setErr, "failed to set %s", util.EnvOtelcWorkDir)
	}

	if !needsBuildTempDir(cmd.Args()) {
		return ctx, nil
	}

	buildTempDir := util.GetBuildTempDir()
	if err = createBuildTempDir(buildTempDir); err != nil {
		return ctx, err
	}

	logFilename := util.GetDebugLogFile()

	level := slog.LevelInfo
	if cmd.Bool("debug") {
		level = slog.LevelDebug
		if setErr := os.Setenv(util.EnvOtelcDebug, "1"); setErr != nil {
			return ctx, ex.Wrapf(setErr, "set %s", util.EnvOtelcDebug)
		}
	}

	// Log timestamps and levels are omitted: they add noise when correlating
	// with Go toolchain output and the log file is for human debugging only.
	opts := &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey || a.Key == slog.LevelKey {
				return slog.Attr{}
			}
			return a
		},
		Level: level,
	}

	var handler slog.Handler
	var logCloser io.Closer
	if cmd.Args().First() == nameToolexec {
		// One build spawns hundreds of toolexec processes, most of which
		// emit no record at the enabled level. Open the log on the first
		// record instead of paying for a file handle in every process.
		lazy := &lazyLogFile{path: logFilename}
		logCloser = lazy
		handler = slog.NewTextHandler(lazy, opts)
	} else {
		logFile, openErr := os.OpenFile(logFilename, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if openErr != nil {
			return ctx, ex.Wrapf(openErr, "failed to open log file %q", logFilename)
		}
		buffered := util.NewBufferedLogWriter(logFile)
		handler = slog.NewTextHandler(buffered, opts)
		logCloser = buffered
	}

	logger := slog.New(handler)
	ctx = util.ContextWithLogger(ctx, logger)
	// closeLogger is safe to call from the After hook: cli/v3 After is a defer
	// closure that captures the ctx variable by reference, so the updated ctx
	// from Before is visible when After runs.
	ctx = util.ContextWithLogWriter(ctx, logCloser)

	return ctx, nil
}

// needsBuildTempDir reports whether the otelc command line in args reads or
// writes .otelc-build/. Every other command must leave the filesystem alone:
// a drop-in toolexec build uses the nearest .otelc-build/ (see
// util.DiscoverWorkDir), so a stray one hides the directory `otelc setup`
// wrote. cleanup removes the directory, and a log file open in it would
// prevent that on Windows.
func needsBuildTempDir(args cli.Args) bool {
	next := args.Get(1)
	switch args.First() {
	case nameToolexec:
		return true
	case "pin", "setup":
		return next != "help" && !isHelpArg(next)
	case "go":
		// The go subcommands that otelc go runs. Anything else, including
		// help, fails or prints help without building.
		switch next {
		case "build", "install", "run", "test":
			return true
		}
		return false
	default:
		return false
	}
}

// createBuildTempDir creates the work directory with a .gitignore that ignores
// everything in it. The directory is usually inside the user's git checkout and
// stays after the build. Without the .gitignore, git lists it as untracked, and
// the go command stamps binaries built from the checkout afterwards with
// vcs.modified=true. A .gitignore that already exists is left as it is.
func createBuildTempDir(dir string) error {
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

func closeLogger(ctx context.Context) error {
	writer := util.LogWriterFromContext(ctx)
	if writer == nil {
		return nil
	}
	return writer.Close()
}

func addLoggerPhaseAttribute(ctx context.Context, cmd *cli.Command) (context.Context, error) {
	logger := util.LoggerFromContext(ctx)
	logger = logger.With("phase", cmd.Name)
	return util.ContextWithLogger(ctx, logger), nil
}
