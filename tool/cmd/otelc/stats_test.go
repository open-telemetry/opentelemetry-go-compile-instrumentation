// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"go.opentelemetry.io/otelc/tool/util"
)

func runInitStats(t *testing.T, args ...string) error {
	t.Helper()
	app := &cli.Command{
		Flags:  []cli.Flag{&cli.BoolFlag{Name: "stats"}},
		Before: initStats,
		Action: func(context.Context, *cli.Command) error { return nil },
	}
	return app.Run(context.Background(), append([]string{"otelc"}, args...))
}

func TestInitStats(t *testing.T) {
	t.Run("without stats flag is a no-op", func(t *testing.T) {
		t.Setenv(util.EnvOtelcStats, "")
		require.NoError(t, runInitStats(t))
		assert.Empty(t, os.Getenv(util.EnvOtelcStats))
	})

	t.Run("stats flag sets env for subprocess propagation", func(t *testing.T) {
		t.Setenv(util.EnvOtelcStats, "")
		require.NoError(t, runInitStats(t, "--stats"))
		assert.Equal(t, "1", os.Getenv(util.EnvOtelcStats))
	})
}

func TestInitStatsFlagOverridesEnv(t *testing.T) {
	tests := []struct {
		name  string
		env   string
		unset bool
		args  []string
		want  bool
	}{
		{name: "flag false wins over env 1", env: "1", args: []string{"--stats=false"}, want: false},
		{name: "flag true with env unset", unset: true, args: []string{"--stats=true"}, want: true},
		{name: "flag true wins over env 0", env: "0", args: []string{"--stats=true"}, want: true},
		{name: "env 1 without flag", env: "1", want: true},
		{name: "env 0 without flag", env: "0", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcStats, tt.env)
			if tt.unset {
				require.NoError(t, os.Unsetenv(util.EnvOtelcStats))
			}
			app := &cli.Command{
				Flags:  rootFlags(),
				Before: initStats,
				Action: func(context.Context, *cli.Command) error { return nil },
			}
			require.NoError(t, app.Run(t.Context(), append([]string{"otelc"}, tt.args...)))
			assert.Equal(t, tt.want, util.StatsEnabled())
		})
	}
}
