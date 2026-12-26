// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

const coverLibModule = `module example.com/otelc-cover

go 1.25.0
`

const coverLibSource = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

func Add(a, b int) int { return a + b }
`

const coverLibTest = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

import "testing"

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Fatal("Add(1, 2) != 3")
	}
}
`

const coverHTTPApp = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
)

func main() {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer s.Close()
	r, err := http.Get(s.URL)
	if err != nil {
		panic(err)
	}
	r.Body.Close()
	fmt.Println("status", r.StatusCode)
}
`

var coverPercent = regexp.MustCompile(`coverage: ([0-9.]+)% of statements`)

var coverFuncTotal = regexp.MustCompile(`total:\s+\(statements\)\s+([0-9.]+)%`)

func coverOtelcPath(t *testing.T) string {
	t.Helper()
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)
	return otelcPath
}

func requireMatch(t *testing.T, re *regexp.Regexp, output string) string {
	t.Helper()
	match := re.FindStringSubmatch(output)
	require.NotNil(t, match, "no %q in:\n%s", re, output)
	return match[1]
}

func requireReadableProfile(t *testing.T, dir, profile string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, profile))
	require.NoError(t, err)
	require.NotContains(t, string(data), util.OtelcRuntimeFile)

	funcOutput := goOutput(t, dir, "tool", "cover", "-func="+profile)
	goOutput(t, dir, "tool", "cover", "-html="+profile, "-o", profile+".html")
	return requireMatch(t, coverFuncTotal, funcOutput)
}

func TestCoverProfileSkipsRuntimeFile(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", coverLibModule)
	writeTestFile(t, moduleDir, filepath.Join("lib", "lib.go"), coverLibSource)
	writeTestFile(t, moduleDir, filepath.Join("lib", "lib_test.go"), coverLibTest)

	plainOutput := goOutput(t, moduleDir, "test", "-count=1", "-coverprofile=plain.out", "./lib")
	otelcOutput := runOtelcCommand(t, moduleDir, os.Environ(), otelcPath,
		"go", "test", "-count=1", "-coverprofile=otelc.out", "./lib")

	require.Equal(t, requireMatch(t, coverPercent, plainOutput), requireMatch(t, coverPercent, otelcOutput))
	require.Equal(t,
		requireReadableProfile(t, moduleDir, "plain.out"),
		requireReadableProfile(t, moduleDir, "otelc.out"))
	require.NoFileExists(t, filepath.Join(moduleDir, "lib", util.OtelcRuntimeFile))
}

func TestCoverBuildSkipsRuntimeFile(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", coverLibModule)
	writeTestFile(t, moduleDir, "main.go", coverHTTPApp)

	totals := make(map[string]string)
	for _, name := range []string{"plain", "otelc"} {
		app := filepath.Join(moduleDir, name+"-app")
		if runtime.GOOS == "windows" {
			app += ".exe"
		}
		if name == "plain" {
			goOutput(t, moduleDir, "build", "-cover", "-o", app, ".")
		} else {
			runOtelcCommand(t, moduleDir, os.Environ(), otelcPath, "go", "build", "-cover", "-o", app, ".")
		}
		coverDir := filepath.Join(moduleDir, name+"-cov")
		require.NoError(t, os.Mkdir(coverDir, 0o755))
		cmd := exec.CommandContext(t.Context(), app)
		cmd.Env = append(os.Environ(), "GOCOVERDIR="+coverDir)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		require.Contains(t, string(out), "status 200")

		profile := name + ".out"
		goOutput(t, moduleDir, "tool", "covdata", "textfmt", "-i="+coverDir, "-o="+profile)
		totals[name] = requireReadableProfile(t, moduleDir, profile)
	}
	require.Equal(t, totals["plain"], totals["otelc"])
	require.NoFileExists(t, filepath.Join(moduleDir, util.OtelcRuntimeFile))
}
