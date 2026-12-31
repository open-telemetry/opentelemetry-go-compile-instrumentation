//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

// TestFileRuleRespectsBuildTags checks that an add_file rule whose file is
// guarded by a custom build tag is applied only when the build passes that tag.
func TestFileRuleRespectsBuildTags(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-buildtags

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))
	writeTestFile(t, moduleDir, "answer.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package buildtags

import "fmt"

func Answer() string {
	return fmt.Sprint(42)
}
`)
	writeTestFile(t, moduleDir, "answer_test.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package buildtags

import "testing"

func TestAnswer(t *testing.T) {
	if got := Answer(); got != "42" {
		t.Fatalf("Answer() = %q, want 42", got)
	}
}
`)
	// The stub keeps the package loadable; the rule file itself is build-ignored.
	writeTestFile(t, moduleDir, filepath.Join("extra", "doc.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package extra
`)
	writeTestFile(t, moduleDir, filepath.Join("extra", "enterprise.go"), `//go:build ignore && enterprise

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package extra

import "fmt"

func init() {
	fmt.Println("enterprise file added")
}
`)
	writeTestFile(t, moduleDir, filepath.Join("extra", "race.go"), `//go:build ignore && race

package extra

func init() { println("RACE_FILE") }
`)
	writeTestFile(t, moduleDir, filepath.Join("extra", "norace.go"), `//go:build ignore && !race

package extra

func init() { println("NORACE_FILE") }
`)
	writeTestFile(t, moduleDir, "rules.yml", `add_enterprise_file:
  target: example.com/otelc-buildtags
  do:
    - add_file:
        file: enterprise.go
        path: example.com/otelc-buildtags/extra
add_race_file:
  target: example.com/otelc-buildtags
  do:
    - add_file:
        file: race.go
        path: example.com/otelc-buildtags/extra
add_nonrace_file:
  target: example.com/otelc-buildtags
  do:
    - add_file:
        file: norace.go
        path: example.com/otelc-buildtags/extra
`)

	env := append(os.Environ(), "OTELC_RULES=rules.yml")

	// The untagged build runs second so it would reuse the tagged build's cached
	// package if the build tags were not part of the cache key.

	t.Run("with tag", func(t *testing.T) {
		output := runOtelcCommand(t, moduleDir, env, otelcPath,
			"go", "test", "-count=1", "-v", "-tags=enterprise", ".")
		require.Contains(t, output, "enterprise file added")
	})

	t.Run("without tag", func(t *testing.T) {
		output := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "test", "-count=1", "-v", ".")
		require.NotContains(t, output, "enterprise file added")
		require.Contains(t, output, "NORACE_FILE")
		require.NotContains(t, output, "\nRACE_FILE\n")
	})

	t.Run("with race", func(t *testing.T) {
		skipIfFileRuleRaceUnsupported(t)
		output := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "test", "-race", "-count=1", "-v", ".")
		require.Contains(t, output, "RACE_FILE")
		require.NotContains(t, output, "NORACE_FILE")
	})

	t.Run("drop-in with race", func(t *testing.T) {
		skipIfFileRuleRaceUnsupported(t)
		runOtelcCommand(t, moduleDir, env, otelcPath, "setup", "-race", ".")
		output := runOtelcCommand(t, moduleDir, env, "go", "test", "-race", "-count=1", "-v",
			"-toolexec="+strconv.Quote(otelcPath)+" toolexec", ".")
		require.Contains(t, output, "RACE_FILE")
		require.NotContains(t, output, "NORACE_FILE")
	})
}

func skipIfFileRuleRaceUnsupported(t *testing.T) {
	t.Helper()
	if !build.Default.CgoEnabled {
		t.Skip("race detector requires cgo")
	}
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64", "linux/arm64", "linux/loong64", "linux/ppc64le", "linux/riscv64", "linux/s390x",
		"darwin/amd64", "darwin/arm64", "freebsd/amd64", "netbsd/amd64", "windows/amd64":
	default:
		t.Skip("race detector is not supported on this platform")
	}
}
