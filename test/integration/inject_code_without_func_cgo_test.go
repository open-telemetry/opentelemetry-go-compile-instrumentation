//go:build integration && cgo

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

// TestInjectCodeWithoutFuncSkipsCgoWrappers checks that an inject_code rule
// without func leaves alone the function literal cgo writes around a C call,
// so the call still returns the plain syscall.Errno.
func TestInjectCodeWithoutFuncSkipsCgoWrappers(t *testing.T) {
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

	// The pointer argument makes cgo wrap the call in a function literal.
	writeTestFile(t, appDir, "native/native.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package native

/*
#include <errno.h>
static int fail(void *p) { errno = 5; return -1; }
*/
import "C"

import (
	"fmt"
	"syscall"
	"unsafe"
)

func Fail() error {
	var x int
	_, err := C.fail(unsafe.Pointer(&x))
	fmt.Println("errno:", err == syscall.Errno(5))
	return err
}
`)

	writeTestFile(t, appDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"example.com/app/native"
)

func main() {
	fmt.Println("fail:", native.Fail())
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
	env := append(os.Environ(), "OTELC_RULES="+rulesPath, "CGO_ENABLED=1")
	runOtelcCommand(t, appDir, env, otelcPath, "go", "build", "-o", outputPath, ".")

	runCmd := exec.CommandContext(t.Context(), outputPath)
	runCmd.Dir = appDir
	runOut, err := runCmd.CombinedOutput()
	require.NoError(t, err, "running built binary failed: %s", string(runOut))
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(runOut), "\r\n", "\n")), "\n")
	require.Len(t, lines, 2, "output: %s", runOut)
	require.Equal(t, "errno: true", lines[0])
	require.Equal(t, 1, strings.Count(lines[1], "wrapped: "), "the error must be wrapped once, by Fail: %s", lines[1])
}
