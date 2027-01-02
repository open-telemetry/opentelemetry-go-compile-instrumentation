// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

const userToolexecLogEnv = "USER_TOOLEXEC_LOG"

func TestUserToolexec(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	baseEnv := append(preparedBuildBaseEnvironment(), "GOWORK=off")
	wrapper := buildUserToolexecWrapper(t, baseEnv)
	wrapperFlag := "-toolexec=" + wrapper
	wrapperGoflags, err := util.QuoteGoflagsToken(wrapperFlag)
	require.NoError(t, err)

	rejected := []struct {
		name    string
		goflags string
		args    func(binary string) []string
		want    []string
	}{
		{
			name: "go build command line",
			args: func(binary string) []string {
				return []string{"go", "build", wrapperFlag, "-o", binary, "."}
			},
			want: []string{"otelc go build", wrapperFlag, "command line"},
		},
		{
			name:    "go build GOFLAGS",
			goflags: wrapperGoflags,
			args: func(binary string) []string {
				return []string{"go", "build", "-o", binary, "."}
			},
			want: []string{"otelc go build", wrapperFlag, "GOFLAGS"},
		},
		{
			name:    "go build GOFLAGS without a value",
			goflags: wrapperGoflags + " -toolexec",
			args: func(binary string) []string {
				return []string{"go", "build", "-o", binary, "."}
			},
			want: []string{
				"otelc go build cannot use -toolexec without a value from GOFLAGS " +
					"(the environment variable or go env -w). Remove it from GOFLAGS",
			},
		},
		{
			name: "setup command line",
			args: func(string) []string {
				return []string{"setup", wrapperFlag, "."}
			},
			want: []string{"otelc setup", wrapperFlag, "command line"},
		},
	}
	for _, tt := range rejected {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			moduleDir := writeUserToolexecModule(t)
			binary := appBinary(t.TempDir())
			logPath := filepath.Join(t.TempDir(), "wrapper.log")

			cmd := exec.CommandContext(t.Context(), otelcPath, tt.args(binary)...)
			cmd.Dir = moduleDir
			cmd.Env = append(
				userToolexecEnv(baseEnv, moduleDir),
				userToolexecLogEnv+"="+logPath,
				"GOFLAGS="+tt.goflags,
			)
			output, runErr := cmd.CombinedOutput()

			var exitErr *exec.ExitError
			require.ErrorAs(t, runErr, &exitErr, "%s must fail:\n%s", cmd.String(), output)
			for _, want := range tt.want {
				assert.Contains(t, string(output), want)
			}
			assert.NoFileExists(t, binary)
			assert.NoFileExists(t, logPath)
		})
	}

	t.Run("own GOFLAGS entry", func(t *testing.T) {
		t.Parallel()

		moduleDir := writeUserToolexecModule(t)
		binary := appBinary(t.TempDir())
		env := append(
			userToolexecEnv(baseEnv, moduleDir),
			"GOFLAGS="+strconv.Quote("-toolexec="+otelcPath+" toolexec"),
		)
		runOtelcCommand(t, moduleDir, env, otelcPath, "go", "build", "-o", binary, ".")

		output := runOtelcCommand(t, moduleDir, env, binary)
		assert.Contains(t, output, "added file ran")
		assert.Contains(t, output, "main ran")
	})
}

func userToolexecEnv(baseEnv []string, moduleDir string) []string {
	env := make([]string, len(baseEnv), len(baseEnv)+3)
	copy(env, baseEnv)
	return append(env, "OTELC_RULES="+filepath.Join(moduleDir, "rules.yml"))
}

func buildUserToolexecWrapper(t *testing.T, env []string) string {
	t.Helper()

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/wrapper\n\ngo 1.25.0\n")
	writeTestFile(t, dir, "main.go", `package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
)

func main() {
	log, err := os.OpenFile(os.Getenv("`+userToolexecLogEnv+`"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		panic(err)
	}
	if _, err = fmt.Fprintln(log, os.Args[1]); err != nil {
		panic(err)
	}
	if err = log.Close(); err != nil {
		panic(err)
	}

	cmd := exec.Command(os.Args[1], os.Args[2:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		os.Exit(exitErr.ExitCode())
	}
	if err != nil {
		panic(err)
	}
}
`)

	wrapper := appBinary(dir)
	runOtelcCommand(t, dir, env, "go", "build", "-o", wrapper, ".")

	logPath := filepath.Join(dir, "check.log")
	output := runOtelcCommand(t, dir, append(env, userToolexecLogEnv+"="+logPath), wrapper, "go", "version")
	require.Contains(t, output, "go version")
	require.FileExists(t, logPath)
	return wrapper
}

func writeUserToolexecModule(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/txapp\n\ngo 1.25.0\n")
	writeTestFile(t, dir, "main.go", `package main

import "fmt"

func main() { fmt.Println("main ran") }
`)
	writeTestFile(t, dir, filepath.Join("extra", "extra.go"), "package extra\n")
	writeTestFile(t, dir, filepath.Join("extra", "added.go"), `//go:build ignore

package main

import "fmt"

func init() { fmt.Println("added file ran") }
`)
	writeTestFile(t, dir, "rules.yml", `add_init_print:
  target: main
  do:
    - add_file:
        file: added.go
        path: example.com/txapp/extra
`)
	return dir
}
