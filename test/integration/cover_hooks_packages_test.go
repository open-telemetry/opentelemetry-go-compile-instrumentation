// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const coverPackagesModule = "example.com/otelc-cover-packages"

const coverPackagesA = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package a

func Add(x, y int) int { return x + y }
`

const coverPackagesATest = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package a_test

import (
	"testing"

	"example.com/otelc-cover-packages/a"
)

func sum() int { return a.Add(1, 2) }

func TestA(t *testing.T) {
	if sum() != 3 {
		t.Fatal("sum() != 3")
	}
}
`

const coverPackagesB = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package b

import "example.com/otelc-cover-packages/a"

func Three() int { return a.Add(1, 2) }
`

const coverPackagesBTest = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package b

import "testing"

func TestB(t *testing.T) {
	if Three() != 3 {
		t.Fatal("Three() != 3")
	}
}
`

const coverPackagesHooks = `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeAdd(ctx hook.HookContext, x, y int) {
	_, _, _ = ctx, x, y
	fmt.Println("add hook ran")
}

func BeforeSum(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("sum hook ran")
}
`

const coverPackagesRules = `hook_add:
  target: example.com/otelc-cover-packages/a
  where:
    func: Add
  do:
    - inject_hooks:
        before: BeforeAdd
        path: example.com/otelc-cover-packages/hooks
hook_sum:
  target: example.com/otelc-cover-packages/a_test
  where:
    func: sum
  do:
    - inject_hooks:
        before: BeforeSum
        path: example.com/otelc-cover-packages/hooks
`

func outputByPackage(t *testing.T, jsonOutput string) map[string]string {
	t.Helper()
	byPackage := make(map[string]string)
	scanner := bufio.NewScanner(strings.NewReader(jsonOutput))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var event struct {
			Package string
			Output  string
		}
		require.NoError(t, json.Unmarshal([]byte(line), &event), line)
		byPackage[event.Package] += event.Output
	}
	require.NoError(t, scanner.Err())
	return byPackage
}

func TestCoverTestAppliesHooksAcrossPackages(t *testing.T) {
	t.Parallel()
	otelcPath := coverOtelcPath(t)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module %s

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, coverPackagesModule, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))
	writeTestFile(t, moduleDir, filepath.Join("a", "a.go"), coverPackagesA)
	writeTestFile(t, moduleDir, filepath.Join("a", "a_test.go"), coverPackagesATest)
	writeTestFile(t, moduleDir, filepath.Join("b", "b.go"), coverPackagesB)
	writeTestFile(t, moduleDir, filepath.Join("b", "b_test.go"), coverPackagesBTest)
	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), coverPackagesHooks)
	writeTestFile(t, moduleDir, "rules.yml", coverPackagesRules)
	goOutput(t, moduleDir, "mod", "tidy")

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	output := outputByPackage(t, runOtelcCommand(t, moduleDir, env, otelcPath,
		"go", "test", "-count=1", "-v", "-json", "-cover", "./a", "./b"))

	aOutput := output[coverPackagesModule+"/a"]
	require.Contains(t, aOutput, "--- PASS: TestA")
	require.Contains(t, aOutput, "sum hook ran")
	require.Contains(t, aOutput, "add hook ran")
	require.Equal(t, "100.0", requireMatch(t, coverPercent, aOutput))

	bOutput := output[coverPackagesModule+"/b"]
	require.Contains(t, bOutput, "--- PASS: TestB")
	require.Contains(t, bOutput, "add hook ran")
	require.Equal(t, "100.0", requireMatch(t, coverPercent, bOutput))
}
