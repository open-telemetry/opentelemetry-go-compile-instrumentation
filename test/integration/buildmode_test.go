// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

// TestBuildmodePIE builds an instrumented application with -buildmode=pie.
// Go compiles packages with -shared under -buildmode=pie, so otelc must forward
// -buildmode to nested go list -export builds to avoid archive fingerprint
// mismatches at link time.
func TestBuildmodePIE(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", fmt.Sprintf(`module example.com/otelc-buildmode-pie

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))

	writeTestFile(t, appDir, "hooks/hooks.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeGreet(ctx hook.HookContext, name string) {
	_, _ = ctx, name
	fmt.Println("hook:before")
}
`)

	writeTestFile(t, appDir, "hooks/rules.yaml", `greet_hook:
  target: example.com/otelc-buildmode-pie/greeter
  func: Greet
  before: BeforeGreet
  path: example.com/otelc-buildmode-pie/hooks
`)

	writeTestFile(t, appDir, "greeter/greeter.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package greeter

import "fmt"

func Greet(name string) {
	fmt.Println("hello", name)
}
`)

	writeTestFile(t, appDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "example.com/otelc-buildmode-pie/greeter"

func main() {
	greeter.Greet("pie")
}
`)

	// Skip if the current OS/arch does not support -buildmode=pie in plain go build.
	plainBin := filepath.Join(appDir, "plain")
	if runtime.GOOS == "windows" {
		plainBin += ".exe"
	}
	plainCmd := exec.CommandContext(t.Context(), "go", "build", "-buildmode=pie", "-o", plainBin, ".")
	plainCmd.Dir = appDir
	if out, plainErr := plainCmd.CombinedOutput(); plainErr != nil {
		t.Skipf("plain go build -buildmode=pie unsupported on %s/%s: %v\n%s",
			runtime.GOOS, runtime.GOARCH, plainErr, out)
	}

	rulesPath := filepath.Join(appDir, "hooks", "rules.yaml")
	binPath := filepath.Join(appDir, "app")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}

	runOtelcCommand(
		t,
		appDir,
		nil,
		otelcPath,
		"--rules", rulesPath,
		"go", "build", "-buildmode=pie", "-o", binPath, ".",
	)

	runCmd := exec.CommandContext(t.Context(), binPath)
	runCmd.Dir = appDir
	out, runErr := runCmd.CombinedOutput()
	require.NoError(t, runErr, "running PIE binary failed:\n%s", out)
	require.Contains(t, string(out), "hook:before")
	require.Contains(t, string(out), "hello pie")

	buildInfo := goOutput(t, appDir, "version", "-m", binPath)
	require.Contains(t, buildInfo, "-buildmode=pie")
}
