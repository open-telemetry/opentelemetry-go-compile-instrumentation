//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

// TestInjectCodeWithoutFunc builds an application with an inject_code rule
// that has no func, and checks that it wraps the returned error of every
// function, method, and function literal of the root module, main included.
func TestInjectCodeWithoutFunc(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", fmt.Sprintf(`module example.com/app

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))

	writeTestFile(t, appDir, "store/store.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package store

import "errors"

type DB struct{}

type QueryError struct{}

func (*QueryError) Error() string { return "query failed" }

func Query() (*QueryError, error) {
	return nil, errors.New("no connection")
}

func Open(name string) error {
	if name == "" {
		return errors.New("empty name")
	}
	return nil
}

func (DB) Get() (string, error) {
	return "", errors.New("not found")
}

func First[T any](xs []T) (T, error) {
	var zero T
	if len(xs) == 0 {
		return zero, errors.New("no elements")
	}
	return xs[0], nil
}

var Check = func() error {
	return errors.New("check failed")
}

func Run() error {
	inner := func() error {
		return errors.New("inner failed")
	}
	return inner()
}
`)

	writeTestFile(t, appDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"

	"example.com/app/store"
)

func local() (err error) {
	return errors.New("local failed")
}

func main() {
	fmt.Println("open:", store.Open(""))
	_, err := store.DB{}.Get()
	fmt.Println("get:", err)
	_, err = store.First[int](nil)
	fmt.Println("first:", err)
	_, err = store.Query()
	fmt.Println("query:", err)
	fmt.Println("check:", store.Check())
	fmt.Println("run:", store.Run())
	fmt.Println("local:", local())
	ok := func() error {
		return nil
	}
	fmt.Println("ok:", ok())
	failed := func() (int, error) {
		return 0, errors.New("closure failed")
	}
	_, err = failed()
	fmt.Println("closure:", err)
}
`)

	rulesPath := filepath.Join(appDir, "rules.yml")
	writeTestFile(t, appDir, "rules.yml", `wrap_errors:
  target: [$root, main]
  where:
    last_result: error
  do:
    - inject_code:
        raw: |-
          {{- with .FuncReturnOfType "error" }}
          defer func() {
            if {{ . }} != nil {
              {{ . }} = otelcfmt.Errorf("wrapped: %w", {{ . }})
            }
          }()
          {{- end }}
  imports:
    otelcfmt: fmt
`)

	outputPath := filepath.Join(appDir, "app_bin")
	if util.IsWindows() {
		outputPath += ".exe"
	}
	env := append(os.Environ(), "OTELC_RULES="+rulesPath)
	runOtelcCommand(t, appDir, env, otelcPath, "go", "build", "-o", outputPath, ".")

	runCmd := exec.CommandContext(t.Context(), outputPath)
	runCmd.Dir = appDir
	runOut, err := runCmd.CombinedOutput()
	require.NoError(t, err, "running built binary failed: %s", string(runOut))
	require.Equal(t, []string{
		"open: wrapped: empty name",
		"get: wrapped: not found",
		"first: wrapped: no elements",
		"query: wrapped: no connection",
		"check: wrapped: check failed",
		// inner and Run both return the error.
		"run: wrapped: wrapped: inner failed",
		"local: wrapped: local failed",
		"ok: <nil>",
		"closure: wrapped: closure failed",
	}, strings.Split(strings.TrimSpace(strings.ReplaceAll(string(runOut), "\r\n", "\n")), "\n"))
}
