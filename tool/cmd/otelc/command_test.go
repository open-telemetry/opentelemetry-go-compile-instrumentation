// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/internal/setup"
	"go.opentelemetry.io/otelc/tool/util"
)

// TestCommandVersion runs the version subcommand with --verbose, exercising the
// full Action: the version line plus the Go runtime line. A single invocation
// is used because cli.Command caches parsed flag state on the shared
// package-level command, so reusing it across runs is unreliable.
func TestCommandVersion(t *testing.T) {
	var buf bytes.Buffer
	app := &cli.Command{
		Writer:   &buf,
		Commands: []*cli.Command{&commandVersion},
	}
	require.NoError(t, app.Run(context.Background(), []string{"otelc", "version", "--verbose"}))

	out := buf.String()
	assert.Contains(t, out, "otelc version")
	assert.Contains(t, out, util.Version)
	// --verbose appends the Go runtime version (e.g. "go1.25.0").
	assert.Contains(t, out, "go1.")
}

func TestCommandsRejectArguments(t *testing.T) {
	for _, c := range []*cli.Command{&commandCleanup, &commandVersion} {
		t.Run(c.Name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			cmd := *c
			cmd.Before = nil
			app := &cli.Command{Name: "otelc", Writer: &bytes.Buffer{}, Commands: []*cli.Command{&cmd}}
			err := app.Run(context.Background(), []string{"otelc", cmd.Name, "./other"})
			require.ErrorContains(t, err, "otelc "+cmd.Name+" takes no arguments")
		})
	}
}

// TestCommandToolexecNestedKeepsToolexec: a nested toolexec puts otelc back in
// GOFLAGS, which startup stripped. A compile it instruments can resolve an
// added import with a nested build of its own, and that build must run through
// otelc too.
func TestCommandToolexecNestedKeepsToolexec(t *testing.T) {
	goBin, err := exec.LookPath("go")
	require.NoError(t, err)
	exe, err := os.Executable()
	require.NoError(t, err)
	innerFlag, err := util.BuildToolexecFlag(exe)
	require.NoError(t, err)
	wantToken, err := util.QuoteGoflagsToken(innerFlag)
	require.NoError(t, err)

	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcNestedToolexec, "1")
	t.Setenv("GOFLAGS", "-mod=mod")
	toolexec := commandToolexec
	toolexec.Before = nil
	app := &cli.Command{Name: "otelc", Commands: []*cli.Command{&toolexec}}
	require.NoError(t, app.Run(context.Background(), []string{"otelc", "toolexec", goBin, "env", "GOROOT"}))

	tokens := util.SplitGoflags(os.Getenv("GOFLAGS"))
	assert.Contains(t, tokens, "-mod=mod")
	assert.Contains(t, tokens, wantToken)
}

// TestCommandSetupPassesBuildFlags: setup prepares the module for a later
// build, so it takes the same go build flags and packages as otelc go, such
// as -tags, and must not parse them as its own.
func TestCommandSetupPassesBuildFlags(t *testing.T) {
	var got []string
	setupCmd := commandSetup
	setupCmd.Before = nil
	setupCmd.Action = func(_ context.Context, cmd *cli.Command) error {
		got = cmd.Args().Slice()
		return nil
	}
	app := &cli.Command{Name: "otelc", Commands: []*cli.Command{&setupCmd}}
	require.NoError(t, app.Run(context.Background(), []string{"otelc", "setup", "-tags", "foo", "-trimpath", "./..."}))
	assert.Equal(t, []string{"-tags", "foo", "-trimpath", "./..."}, got)
}

func TestInstrumentationConfigFlagRejectsMultipleSources(t *testing.T) {
	var output bytes.Buffer
	version := commandVersion
	version.Before = nil
	version.After = nil
	app := &cli.Command{
		Name:     "otelc",
		Flags:    rootFlags(),
		Commands: []*cli.Command{&version},
		Writer:   &output,
	}
	err := app.Run(context.Background(), []string{
		"otelc",
		"--instrumentation-config", "first.yaml",
		"--instrumentation-config", "second.yaml",
		"version",
	})
	require.ErrorContains(t, err, "can't duplicate this flag")
}

func TestInstrumentationConfigFlagIsAvailableToSetup(t *testing.T) {
	var got string
	setupCommand := &cli.Command{
		Name: "setup",
		Action: func(_ context.Context, cmd *cli.Command) error {
			got = cmd.String(setup.FlagInstrumentationConfig)
			return nil
		},
	}
	app := &cli.Command{
		Name:     "otelc",
		Flags:    rootFlags(),
		Commands: []*cli.Command{setupCommand},
	}
	require.NoError(t, app.Run(context.Background(), []string{
		"otelc", "--instrumentation-config", "instrumentation.yaml", "setup",
	}))
	assert.Equal(t, "instrumentation.yaml", got)
}

func TestCommandsSkippingFlagParsingShowHelp(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, command := range []cli.Command{commandSetup, commandGo} {
		for _, arg := range []string{"-h", "-help", "--help"} {
			t.Run(command.Name+" "+arg, func(t *testing.T) {
				var buf bytes.Buffer
				sub := command
				sub.Before = nil
				app := &cli.Command{Name: "otelc", Writer: &buf, Commands: []*cli.Command{&sub}}
				require.NoError(t, app.Run(t.Context(), []string{"otelc", sub.Name, arg}))
				assert.Contains(t, buf.String(), "otelc "+sub.Name+" "+sub.ArgsUsage)
			})
		}
	}
}
