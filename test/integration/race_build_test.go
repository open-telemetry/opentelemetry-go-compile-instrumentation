// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration && cgo

package test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

func skipIfRaceUnsupported(t *testing.T) {
	t.Helper()
	switch platform := runtime.GOOS + "/" + runtime.GOARCH; platform {
	case "linux/amd64", "linux/arm64", "linux/loong64", "linux/ppc64le", "linux/riscv64", "linux/s390x",
		"darwin/amd64", "darwin/arm64", "freebsd/amd64", "netbsd/amd64", "windows/amd64":
	default:
		t.Skipf("the race detector is not supported on %s", platform)
	}
}

func TestRaceHTTPServer(t *testing.T) {
	t.Parallel()
	skipIfRaceUnsupported(t)

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", "module example.com/otelc-race-http\n\ngo 1.25.0\n")
	writeTestFile(t, moduleDir, "http_test.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandler(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer s.Close()
	r, err := http.Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
}
`)

	output := runOtelcCommand(t, moduleDir, os.Environ(), otelcPath, "go", "test", "-race", "-count=1", "-v", ".")
	require.Contains(t, output, "--- PASS: TestHandler")
}

func TestRaceGoroutineContextClone(t *testing.T) {
	t.Parallel()
	skipIfRaceUnsupported(t)

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", "module example.com/otelc-race-clone\n\ngo 1.25.0\n")
	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

type glsValue struct {
	loads *atomic.Int64
	depth int
}

func (v *glsValue) Clone() any {
	v.loads.Load()
	return &glsValue{v.loads, v.depth + 1}
}

func checkDepth(want int) {
	for _, v := range []any{runtime.GetTraceContextFromGLS(), runtime.GetBaggageContainerFromGLS()} {
		if got := v.(*glsValue).depth; got != want {
			panic(fmt.Sprintf("depth = %d, want %d", got, want))
		}
	}
}

func main() {
	runtime.SetTraceContextToGLS(&glsValue{loads: new(atomic.Int64)})
	runtime.SetBaggageContainerToGLS(&glsValue{loads: new(atomic.Int64)})

	var wg sync.WaitGroup
	for range 100 {
		wg.Add(2)
		go func() {
			checkDepth(1)
			go func() {
				defer wg.Done()
				checkDepth(2)
			}()
		}()
		time.AfterFunc(time.Microsecond, wg.Done)
	}
	wg.Wait()
	fmt.Println("contexts cloned")
}
`)

	bin := filepath.Join(t.TempDir(), "app")
	if util.IsWindows() {
		bin += ".exe"
	}
	runOtelcCommand(t, moduleDir, os.Environ(), otelcPath, "go", "build", "-race", "-o", bin, ".")
	output, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, err, "running %s:\n%s", bin, output)
	require.Contains(t, string(output), "contexts cloned")
}
