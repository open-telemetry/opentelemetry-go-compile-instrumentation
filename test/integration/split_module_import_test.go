//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

// The OTLP gRPC exporters the instrumentation runtime imports need packages
// from google.golang.org/genproto/googleapis/rpc and googleapis/api, which
// google.golang.org/genproto also provides in versions from before those
// became modules of their own. The apps require such a version: viper
// v1.12.0 through its dependencies, grpc v1.46.0 directly.
func TestBuildWithPackagesInSplitModules(t *testing.T) {
	otelc, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelc, err = filepath.Abs(otelc)
	require.NoError(t, err)

	for _, test := range []struct {
		name, require, imports, use string
		// provider is the module that must provide googleapis/rpc in the
		// binary.
		provider string
	}{
		{
			name:     "old genproto in the module graph",
			require:  "github.com/spf13/viper v1.12.0",
			imports:  `_ "github.com/spf13/viper"`,
			provider: "google.golang.org/genproto/googleapis/rpc",
		},
		{
			name:    "old genproto required by the app",
			require: "google.golang.org/grpc v1.46.0",
			imports: "\"google.golang.org/grpc/codes\"\n\t\"google.golang.org/grpc/status\"",
			use:     "\t_ = status.New(codes.OK, \"\")\n",
			// This app builds on main too. The packages must keep resolving
			// to the old genproto it requires.
			provider: "google.golang.org/genproto",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			module := t.TempDir()
			writeTestFile(t, module, "go.mod", "module example.com/splitmodule\n\ngo 1.25.0\n\nrequire "+
				test.require+"\n")
			writeTestFile(t, module, "main.go", "package main\n\nimport (\n\t\"net/http\"\n\n\t"+test.imports+
				"\n)\n\nfunc main() {\n"+test.use+"\t_, _ = http.Get(\"http://127.0.0.1:1/\")\n}\n")
			env := append(preparedBuildBaseEnvironment(), "GOWORK=off", "OTEL_SDK_DISABLED=true")
			goOutput(t, module, "mod", "tidy")
			goMod, readErr := os.ReadFile(filepath.Join(module, "go.mod"))
			require.NoError(t, readErr)

			binary := filepath.Join(t.TempDir(), "app")
			if runtime.GOOS == "windows" {
				binary += ".exe"
			}
			runOtelcCommand(t, module, env, otelc, "go", "build", "-o", binary, ".")

			assert.Contains(t, goOutput(t, module, "version", "-m", binary), "\tdep\t"+test.provider+"\t")
			after, readErr := os.ReadFile(filepath.Join(module, "go.mod"))
			require.NoError(t, readErr)
			assert.Equal(t, string(goMod), string(after))
		})
	}
}
