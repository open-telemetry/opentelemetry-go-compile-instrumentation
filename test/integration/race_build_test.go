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

func TestRaceGoroutineGLSRecyclingAndPartialPropagation(t *testing.T) {
	t.Parallel()
	skipIfRaceUnsupported(t)

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", "module example.com/otelc-race-gls-recycle\n\ngo 1.25.0\n")
	writeTestFile(t, moduleDir, "gls_test.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package recycle

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

type cloner struct {
	loads *atomic.Int64
	tag   string
}

func (c *cloner) Clone() any {
	// Touch shared memory so -race exercises the borrowed racectx on g0.
	c.loads.Load()
	return &cloner{loads: c.loads, tag: c.tag}
}

func TestNilGLSRecycledGoroutinesStayClean(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	dirty := &cloner{loads: new(atomic.Int64), tag: "stale"}
	for range 64 {
		done := make(chan struct{})
		go func() {
			runtime.SetTraceContextToGLS(dirty)
			runtime.SetBaggageContainerToGLS(dirty)
			runtime.SuppressHooks()
			close(done)
		}()
		<-done
	}

	runtime.SetTraceContextToGLS(nil)
	runtime.SetBaggageContainerToGLS(nil)
	for range 128 {
		var wg sync.WaitGroup
		wg.Go(func() {
			if got := runtime.GetTraceContextFromGLS(); got != nil {
				t.Errorf("recycled goroutine leaked trace context: %v", got)
			}
			if got := runtime.GetBaggageContainerFromGLS(); got != nil {
				t.Errorf("recycled goroutine leaked baggage container: %v", got)
			}
			if runtime.HooksSuppressed() {
				t.Errorf("recycled goroutine leaked hook suppression state")
			}
		})
		wg.Wait()
	}
}

func TestPartialGLSPropagation(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	traceVal := &cloner{loads: new(atomic.Int64), tag: "trace-only"}
	baggageVal := &cloner{loads: new(atomic.Int64), tag: "baggage-only"}

	for range 32 {
		done := make(chan struct{})
		go func() {
			runtime.SetTraceContextToGLS(traceVal)
			runtime.SetBaggageContainerToGLS(baggageVal)
			close(done)
		}()
		<-done
	}

	runtime.SetTraceContextToGLS(traceVal)
	runtime.SetBaggageContainerToGLS(nil)
	for range 64 {
		var wg sync.WaitGroup
		wg.Go(func() {
			gotTrace, ok := runtime.GetTraceContextFromGLS().(*cloner)
			if !ok || gotTrace.tag != "trace-only" {
				t.Errorf("trace-only child got trace=%v", runtime.GetTraceContextFromGLS())
			}
			if gotBag := runtime.GetBaggageContainerFromGLS(); gotBag != nil {
				t.Errorf("trace-only child leaked baggage=%v", gotBag)
			}
		})
		wg.Wait()
	}

	runtime.SetTraceContextToGLS(nil)
	runtime.SetBaggageContainerToGLS(baggageVal)
	for range 64 {
		var wg sync.WaitGroup
		wg.Go(func() {
			if gotTrace := runtime.GetTraceContextFromGLS(); gotTrace != nil {
				t.Errorf("baggage-only child leaked trace=%v", gotTrace)
			}
			gotBag, ok := runtime.GetBaggageContainerFromGLS().(*cloner)
			if !ok || gotBag.tag != "baggage-only" {
				t.Errorf("baggage-only child got baggage=%v", runtime.GetBaggageContainerFromGLS())
			}
		})
		wg.Wait()
	}

	runtime.SetTraceContextToGLS(nil)
	runtime.SetBaggageContainerToGLS(nil)
}
`)

	nonRaceOut := runOtelcCommand(t, moduleDir, os.Environ(), otelcPath, "go", "test", "-count=1", "-v", ".")
	require.Contains(t, nonRaceOut, "--- PASS: TestNilGLSRecycledGoroutinesStayClean")
	require.Contains(t, nonRaceOut, "--- PASS: TestPartialGLSPropagation")

	output := runOtelcCommand(t, moduleDir, os.Environ(), otelcPath, "go", "test", "-race", "-count=1", "-v", ".")
	require.Contains(t, output, "--- PASS: TestNilGLSRecycledGoroutinesStayClean")
	require.Contains(t, output, "--- PASS: TestPartialGLSPropagation")
}
