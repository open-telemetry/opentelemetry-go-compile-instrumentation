//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

func TestHookEnableGate(t *testing.T) {
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-enable-gate

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))

	// dep initializes before hooks (since main imports dep before otelc's init
	// imports hooks). Calls from dep.init() must see HookEnabled == false and
	// skip the hook rather than firing before hooks.init() completes (#1599).
	writeTestFile(t, moduleDir, filepath.Join("dep", "dep.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package dep

var PreInitWorkResult string

func init() {
	PreInitWorkResult = Work("pre-init")
}

//go:noinline
func Work(arg string) string {
	return "work:" + arg
}

//go:noinline
func DualWork(arg string) string {
	return "dual:" + arg
}

//go:noinline
func AfterOnlyWork(arg string) string {
	return "after:" + arg
}

//go:noinline
func Ping() {}

//go:noinline
func WorkVal(id int) int {
	return id * 2
}
`)

	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import "go.opentelemetry.io/otelc/pkg/hook"

var (
	HookEnabled  bool
	BeforeCount  int
	AfterCount   int
	AlwaysCount  int
	AfterOnlyCnt int
)

func init() {
	HookEnabled = true
}

func BeforeWork(ctx hook.HookContext, arg string) {
	_ = ctx
	_ = arg
	BeforeCount++
}

func AfterWork(ctx hook.HookContext, res string) {
	_ = ctx
	_ = res
	AfterCount++
}

func AlwaysBefore(ctx hook.HookContext, arg string) {
	_ = ctx
	_ = arg
	AlwaysCount++
}

func AfterOnly(ctx hook.HookContext, res string) {
	_ = ctx
	_ = res
	AfterOnlyCnt++
}

func BeforePing(ctx hook.HookContext) {
	_ = ctx
	BeforeCount++
}

func AfterPing(ctx hook.HookContext) {
	_ = ctx
	AfterCount++
}

func BeforeWorkVal(ctx hook.HookContext, id int) {
	ctx.SetParam(0, id+10)
}

func AfterWorkVal(ctx hook.HookContext, ret int) {
	ctx.SetReturnVal(0, ret+100)
}
`)

	writeTestFile(t, moduleDir, "rules.yml", `gate_work:
  target: example.com/otelc-enable-gate/dep
  where:
    func: Work
  do:
    - inject_hooks:
        before: BeforeWork
        after: AfterWork
        path: example.com/otelc-enable-gate/hooks
        enable_var: HookEnabled

gate_dual_gated:
  target: example.com/otelc-enable-gate/dep
  where:
    func: DualWork
  do:
    - inject_hooks:
        before: BeforeWork
        path: example.com/otelc-enable-gate/hooks
        enable_var: HookEnabled

gate_dual_ungated:
  target: example.com/otelc-enable-gate/dep
  where:
    func: DualWork
  do:
    - inject_hooks:
        before: AlwaysBefore
        path: example.com/otelc-enable-gate/hooks

gate_after_only:
  target: example.com/otelc-enable-gate/dep
  where:
    func: AfterOnlyWork
  do:
    - inject_hooks:
        after: AfterOnly
        path: example.com/otelc-enable-gate/hooks
        enable_var: HookEnabled

gate_ping:
  target: example.com/otelc-enable-gate/dep
  where:
    func: Ping
  do:
    - inject_hooks:
        before: BeforePing
        after: AfterPing
        path: example.com/otelc-enable-gate/hooks
        enable_var: HookEnabled

gate_work_val:
  target: example.com/otelc-enable-gate/dep
  where:
    func: WorkVal
  do:
    - inject_hooks:
        before: BeforeWorkVal
        after: AfterWorkVal
        path: example.com/otelc-enable-gate/hooks
        enable_var: HookEnabled
`)

	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"testing"

	"example.com/otelc-enable-gate/dep"
	"example.com/otelc-enable-gate/hooks"
)

func assertEq(label string, got, want any) {
	if got != want {
		fmt.Fprintf(os.Stderr, "%s: got %v, want %v\n", label, got, want)
		os.Exit(1)
	}
}

func main() {
	// 1. dep.init() ran before hooks.init() while HookEnabled was false.
	assertEq("pre-init result", dep.PreInitWorkResult, "work:pre-init")
	assertEq("pre-init before", hooks.BeforeCount, 0)
	assertEq("pre-init after", hooks.AfterCount, 0)

	// 2. Post-init calls execute Before, After, and AfterOnly hooks.
	_ = dep.Work("post-init")
	_ = dep.AfterOnlyWork("post-init")
	assertEq("post-init before", hooks.BeforeCount, 1)
	assertEq("post-init after", hooks.AfterCount, 1)
	assertEq("post-init after-only", hooks.AfterOnlyCnt, 1)

	// 3. Disabling the gate suppresses gated hooks and avoids HookContext/trampoline allocations.
	hooks.HookEnabled = false
	_ = dep.Work("disabled")
	_ = dep.AfterOnlyWork("disabled")
	allocs := testing.AllocsPerRun(50, func() {
		dep.Ping()
	})
	assertEq("disabled before", hooks.BeforeCount, 1)
	assertEq("disabled after", hooks.AfterCount, 1)
	assertEq("disabled after-only", hooks.AfterOnlyCnt, 1)
	assertEq("disabled ping allocs", allocs, float64(0))

	// 4. Disabling one rule on DualWork does not suppress independent ungated rules.
	_ = dep.DualWork("dual-gated-off")
	assertEq("dual gated skipped", hooks.BeforeCount, 1)
	assertEq("dual ungated ran", hooks.AlwaysCount, 1)

	// 5. Gated hooks with parameters and return values preserve SetParam/SetReturnVal when enabled
	// and keep zero allocations when disabled.
	assertEq("workval disabled", dep.WorkVal(5), 10)
	valAllocs := testing.AllocsPerRun(50, func() {
		_ = dep.WorkVal(5)
	})
	assertEq("disabled workval allocs", valAllocs, float64(0))
	hooks.HookEnabled = true
	assertEq("workval enabled", dep.WorkVal(5), 130)

	fmt.Println("PASS")
}
`)

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	output := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "run", ".")
	require.Contains(t, output, "PASS", output)

	writeTestFile(t, moduleDir, "gate_bench_test.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"example.com/otelc-enable-gate/dep"
	"example.com/otelc-enable-gate/hooks"
)

func BenchmarkGatePing(b *testing.B) {
	b.Run("disabled", func(b *testing.B) {
		hooks.HookEnabled = false
		for b.Loop() {
			dep.Ping()
		}
	})
	b.Run("enabled", func(b *testing.B) {
		hooks.HookEnabled = true
		for b.Loop() {
			dep.Ping()
		}
	})
}

func BenchmarkGateWorkVal(b *testing.B) {
	b.Run("disabled", func(b *testing.B) {
		hooks.HookEnabled = false
		for b.Loop() {
			_ = dep.WorkVal(42)
		}
	})
	b.Run("enabled", func(b *testing.B) {
		hooks.HookEnabled = true
		for b.Loop() {
			_ = dep.WorkVal(42)
		}
	})
}
`)
	plainBench := goOutput(t, moduleDir, "test", "-run", "^$", "-bench=BenchmarkGate.*/disabled", "-benchmem", "-benchtime=50ms", ".")
	instrBench := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "test", "-run", "^$", "-bench=BenchmarkGate", "-benchmem", "-benchtime=50ms", ".")
	t.Logf("uninstrumented:\n%s\ninstrumented:\n%s", plainBench, instrBench)
	require.Contains(t, instrBench, "0 B/op")
	require.Contains(t, instrBench, "0 allocs/op")
}

func TestHookEnableGateWithoutExplicitHookImport(t *testing.T) {
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module example.com/otelc-enable-gate-implicit

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))

	writeTestFile(t, moduleDir, filepath.Join("dep", "dep.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package dep

func init() {
	Work("pre-init")
}

//go:noinline
func Work(stage string) {
	_ = stage
}
`)

	writeTestFile(t, moduleDir, filepath.Join("hooks", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

var HookEnabled bool

func init() {
	HookEnabled = true
}

func BeforeWork(ctx hook.HookContext, stage string) {
	_ = ctx
	fmt.Printf("hook:%s\n", stage)
}
`)

	writeTestFile(t, moduleDir, "rules.yml", `gate_implicit:
  target: example.com/otelc-enable-gate-implicit/dep
  where:
    func: Work
  do:
    - inject_hooks:
        before: BeforeWork
        path: example.com/otelc-enable-gate-implicit/hooks
        enable_var: HookEnabled
`)

	// main never imports hooks directly; otelc links hooks and dep.init() still
	// completes before hooks.init() sets HookEnabled = true.
	writeTestFile(t, moduleDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"example.com/otelc-enable-gate-implicit/dep"
)

func main() {
	dep.Work("post-init")
	fmt.Println("DONE")
}
`)

	env := append(os.Environ(), "OTELC_RULES=rules.yml")
	output := runOtelcCommand(t, moduleDir, env, otelcPath, "go", "run", ".")
	require.NotContains(t, output, "hook:pre-init", output)
	require.Contains(t, output, "hook:post-init", output)
	require.Contains(t, output, "DONE", output)
}
