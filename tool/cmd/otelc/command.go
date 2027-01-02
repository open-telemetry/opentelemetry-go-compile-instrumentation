// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"runtime"

	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/internal/setup"
	"go.opentelemetry.io/otelc/tool/util"
)

// appCommands is the otelc subcommand registry. main and the tests share it so
// a newly added command is covered by TestCommandsHaveUsage.
func appCommands() []*cli.Command {
	return []*cli.Command{
		&commandPin,
		&commandSetup,
		&commandGo,
		&commandCleanup,
		&commandRules,
		&commandToolexec,
		&commandVersion,
	}
}

//nolint:gochecknoglobals // Implementation of a CLI command
var commandCleanup = cli.Command{
	Name:        "cleanup",
	Usage:       "Remove all artifacts created by the setup and build phases",
	Description: "Remove all artifacts created by the setup and build phases",
	Before:      addLoggerPhaseAttribute,
	Action: noArgs(func(ctx context.Context, _ *cli.Command) error {
		return setup.Cleanup(ctx, true)
	}),
}

//nolint:gochecknoglobals // Implementation of a CLI command
var commandGo = cli.Command{
	Name:            "go",
	Usage:           "Invoke the go toolchain with toolexec mode",
	Description:     "Invoke the go toolchain with toolexec mode",
	ArgsUsage:       "[go toolchain flags]",
	SkipFlagParsing: true,
	Before:          addLoggerPhaseAttribute,
	Action:          helpOr(setup.GoBuild),
}

func noArgs(action cli.ActionFunc) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		if cmd.Args().Present() {
			return util.UsageErrorf("otelc %s takes no arguments, got %q", cmd.Name, cmd.Args().First())
		}
		return action(ctx, cmd)
	}
}

func helpOr(action cli.ActionFunc) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		if isHelpArg(cmd.Args().First()) {
			return cli.ShowSubcommandHelp(cmd)
		}
		return action(ctx, cmd)
	}
}

// isHelpArg reports whether arg asks for the help of a command that skips flag
// parsing.
func isHelpArg(arg string) bool {
	return arg == "-h" || arg == "-help" || arg == "--help"
}

//nolint:gochecknoglobals // Implementation of a CLI command
var commandPin = cli.Command{
	Name:        "pin",
	Usage:       "Pin instrumentation packages for the current module",
	Description: "Generate or update otel.instrumentation.go to pin instrumentation packages for the current module.",
	Flags: []cli.Flag{
		&cli.BoolFlag{
			Name:  "prune",
			Usage: "Prune invalid imports within otel.instrumentation.go",
			Value: true,
		},
		&cli.BoolFlag{
			Name:  "validate",
			Usage: "Validate that all imports in otel.instrumentation.go contain valid rules",
			Value: false,
		},
		&cli.BoolFlag{
			Name:  "generate",
			Usage: "Manages //go:generate directive in otel.instrumentation.go",
		},
	},
	Before: addLoggerPhaseAttribute,
	Action: func(ctx context.Context, cmd *cli.Command) error {
		opts := setup.PinOptions{
			Prune:    cmd.Bool("prune"),
			Generate: nil,
			Validate: cmd.Bool("validate"),
			Args:     setup.WithGoflagsModfile(ctx, cmd.Args().Slice()),
			Vendor:   true,
		}
		if cmd.IsSet("generate") {
			generate := cmd.Bool("generate")
			opts.Generate = &generate
		}

		_, err := setup.Pin(ctx, opts)
		return err
	},
}

//nolint:gochecknoglobals // Implementation of a CLI command
var commandSetup = cli.Command{
	Name:            "setup",
	Usage:           "Set up the environment for instrumentation",
	Description:     "Set up the environment for instrumentation",
	ArgsUsage:       "[go build flags and packages]",
	SkipFlagParsing: true,
	Before:          addLoggerPhaseAttribute,
	Action:          helpOr(setup.Setup),
}

// nameToolexec is the name of the hidden toolexec command.
const nameToolexec = "toolexec"

//nolint:gochecknoglobals // Implementation of a CLI command
var commandToolexec = cli.Command{
	Name:            nameToolexec,
	Usage:           "Wrap a command run by the go toolchain",
	Description:     "Wrap a command run by the go toolchain",
	SkipFlagParsing: true,
	Hidden:          true,
	Before:          addLoggerPhaseAttribute,
	Action: func(ctx context.Context, cmd *cli.Command) error {
		nested := os.Getenv(util.EnvOtelcNestedToolexec) != ""
		// Here, not in instrument.Toolexec, so os.Executable resolves to this
		// binary for the go commands it spawns. A nested invocation needs it
		// too: startup stripped -toolexec from GOFLAGS, and a compile it
		// instruments can resolve an added import with a nested build of its
		// own.
		if err := instrument.EnableNestedToolexec(); err != nil {
			return err
		}
		return instrument.Toolexec(ctx, cmd.Args().Slice(), nested)
	},
}

//nolint:gochecknoglobals // Implementation of a CLI command
var commandVersion = cli.Command{
	Name:        "version",
	Usage:       "Print the version of the tool",
	Description: "Print the version of the tool",
	Flags: []cli.Flag{
		&cli.BoolFlag{
			Name:  "verbose",
			Usage: "Print additional information about the tool",
		},
	},
	Before: addLoggerPhaseAttribute,
	Action: noArgs(func(_ context.Context, cmd *cli.Command) error {
		_, err := fmt.Fprintf(cmd.Writer, "otelc version %s", util.Version)
		if err != nil {
			return ex.Wrapf(err, "failed to print version")
		}

		if util.CommitHash != "unknown" {
			_, err = fmt.Fprintf(cmd.Writer, "+%s", util.CommitHash)
			if err != nil {
				return ex.Wrapf(err, "failed to print commit hash")
			}
		}

		if util.BuildTime != "unknown" {
			_, err = fmt.Fprintf(cmd.Writer, " (%s)", util.BuildTime)
			if err != nil {
				return ex.Wrapf(err, "failed to print build time")
			}
		}

		_, err = fmt.Fprint(cmd.Writer, "\n")
		if err != nil {
			return ex.Wrapf(err, "failed to print newline")
		}

		if cmd.Bool("verbose") {
			_, err = fmt.Fprintf(cmd.Writer, "%s\n", runtime.Version())
			if err != nil {
				return ex.Wrapf(err, "failed to print runtime version")
			}
		}

		return nil
	}),
}
