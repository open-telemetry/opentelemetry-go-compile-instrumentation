//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

// TestGenericReceiverSiblingFileConstraints verifies end-to-end that hooking
// a generic receiver method declared in a different file from its type
// declaration recovers the type parameter constraints (including package-qualified
// constraints from imports absent in the method file) cleanly at build time.
func TestGenericReceiverSiblingFileConstraints(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-generic-sibling

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))

	writeTestFile(t, moduleDir, filepath.Join("store", "types.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package store

import "cmp"

type OrderedCache[K comparable, V cmp.Ordered] struct {
	items map[K]V
}

func NewOrderedCache[K comparable, V cmp.Ordered]() *OrderedCache[K, V] {
	return &OrderedCache[K, V]{items: make(map[K]V)}
}
`)

	writeTestFile(t, moduleDir, filepath.Join("store", "methods.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package store

import "cmp"

var _ = cmp.Less[int]

func (c *OrderedCache[Key, Val]) RecordMax(k Key, candidate Val) Val {
	prev, ok := c.items[k]
	if !ok || candidate > prev {
		c.items[k] = candidate
		return candidate
	}
	return prev
}

func (c *OrderedCache[Key, cmp]) RecordShadow(k Key, candidate cmp) cmp {
	prev, ok := c.items[k]
	if !ok || candidate > prev {
		c.items[k] = candidate
		return candidate
	}
	return prev
}
`)

	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeRecordMax(ctx hook.HookContext, recv any, k any, candidate any) {
	_ = recv
	fmt.Printf("before key=%v candidate=%v\n", k, candidate)
}

func AfterRecordMax(ctx hook.HookContext, ret any) {
	_ = ctx
	fmt.Printf("after ret=%v\n", ret)
}
`)

	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"example.com/otelc-generic-sibling/store"
)

func main() {
	c := store.NewOrderedCache[string, int]()
	fmt.Println("max1:", c.RecordMax("latency", 12))
	fmt.Println("max2:", c.RecordMax("latency", 25))
	fmt.Println("shadow:", c.RecordShadow("latency", 30))
}
`)

	writeTestFile(t, moduleDir, "rules.yml", `hook_record_max:
  target: example.com/otelc-generic-sibling/store
  where:
    func: RecordMax
    recv: "*OrderedCache"
  do:
    - inject_hooks:
        before: BeforeRecordMax
        after: AfterRecordMax
        path: example.com/otelc-generic-sibling/hooks

hook_record_shadow:
  target: example.com/otelc-generic-sibling/store
  where:
    func: RecordShadow
    recv: "*OrderedCache"
  do:
    - inject_hooks:
        before: BeforeRecordMax
        after: AfterRecordMax
        path: example.com/otelc-generic-sibling/hooks
`)

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	bin := filepath.Join(t.TempDir(), "app")
	if util.IsWindows() {
		bin += ".exe"
	}
	runOtelcCommand(t, moduleDir, env, otelcPath, "go", "build", "-o", bin, ".")

	out, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, err, "running %s:\n%s", bin, out)
	text := string(out)
	require.Contains(t, text, "before key=latency candidate=12")
	require.Contains(t, text, "after ret=12")
	require.Contains(t, text, "max1: 12")
	require.Contains(t, text, "before key=latency candidate=25")
	require.Contains(t, text, "after ret=25")
	require.Contains(t, text, "max2: 25")
	require.Contains(t, text, "before key=latency candidate=30")
	require.Contains(t, text, "after ret=30")
	require.Contains(t, text, "shadow: 30")
}
