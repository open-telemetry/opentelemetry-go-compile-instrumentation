//go:build integration

// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

func setupAndPatchGateRules(
	t *testing.T,
	otelcPath, moduleDir string,
	gateByRule map[string]string,
) []string {
	t.Helper()

	baseEnv := preparedBuildBaseEnvironment()
	rulesEnv := slices.Concat(baseEnv, []string{"GOWORK=off", "OTELC_RULES=rules.yml"})

	setupCmd := exec.CommandContext(t.Context(), otelcPath, "setup")
	setupCmd.Dir = moduleDir
	setupCmd.Env = rulesEnv
	setupOut, err := setupCmd.CombinedOutput()
	require.NoError(t, err, "otelc setup failed:\n%s", setupOut)

	t.Cleanup(func() {
		cleanCmd := exec.Command(otelcPath, "cleanup")
		cleanCmd.Dir = moduleDir
		cleanCmd.Env = rulesEnv
		_, _ = cleanCmd.CombinedOutput()
	})

	matchedPath := filepath.Join(moduleDir, util.BuildTempDir, "matched.json")
	raw, err := os.ReadFile(matchedPath)
	require.NoError(t, err)

	var sets []map[string]any
	require.NoError(t, json.Unmarshal(raw, &sets))
	patched := 0
	for _, rs := range sets {
		funcRules, ok := rs["func_rules"].(map[string]any)
		if !ok {
			continue
		}
		for _, entry := range funcRules {
			frs, okList := entry.([]any)
			if !okList {
				continue
			}
			for _, item := range frs {
				fr, okMap := item.(map[string]any)
				if !okMap {
					continue
				}
				name, _ := fr["name"].(string)
				if gateVar, want := gateByRule[name]; want {
					fr["enable_var"] = gateVar
					patched++
				}
			}
		}
	}
	require.Equal(t, len(gateByRule), patched, "expected every gated rule in matched.json")

	updated, err := json.MarshalIndent(sets, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(matchedPath, updated, 0o644))

	goFlags := strconv.Quote("-toolexec=" + otelcPath + " toolexec")
	return slices.Concat(baseEnv, []string{"GOWORK=off", "GOFLAGS=" + goFlags})
}

func runWithToolexec(t *testing.T, moduleDir string, env []string, goArgs ...string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "go", goArgs...)
	cmd.Dir = moduleDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go %v failed:\n%s", goArgs, out)
	return string(out)
}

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
func BeforeOnlyWork(id int) int {
	return id + 1
}

//go:noinline
func Ping() {}

//go:noinline
func WorkVal(id int) int {
	return id * 2
}

type GatePair struct {
	Tag string
	N   int
}

//go:noinline
func WorkPair(p GatePair) GatePair {
	return p
}

//go:noinline
func MutateParamWork(x int) int {
	x += 10
	return x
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

func BeforeIntWork(ctx hook.HookContext, id int) {
	_ = ctx
	_ = id
	BeforeCount++
}

func BeforePair(ctx hook.HookContext, p any) {
	_ = ctx
	_ = p
	BeforeCount++
}

func AfterPair(ctx hook.HookContext, p any) {
	_ = ctx
	_ = p
	AfterCount++
}

var ObservedAfterParam int

func BeforeMutateParam(ctx hook.HookContext, x int) {
	_ = ctx
	_ = x
}

func AfterMutateParam(ctx hook.HookContext, ret int) {
	_ = ret
	if v, ok := ctx.GetParam(0).(int); ok {
		ObservedAfterParam = v
	}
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

gate_dual_gated:
  target: example.com/otelc-enable-gate/dep
  where:
    func: DualWork
  do:
    - inject_hooks:
        before: BeforeWork
        path: example.com/otelc-enable-gate/hooks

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

gate_before_only:
  target: example.com/otelc-enable-gate/dep
  where:
    func: BeforeOnlyWork
  do:
    - inject_hooks:
        before: BeforeIntWork
        path: example.com/otelc-enable-gate/hooks

gate_work_pair:
  target: example.com/otelc-enable-gate/dep
  where:
    func: WorkPair
  do:
    - inject_hooks:
        before: BeforePair
        after: AfterPair
        path: example.com/otelc-enable-gate/hooks

gate_ping:
  target: example.com/otelc-enable-gate/dep
  where:
    func: Ping
  do:
    - inject_hooks:
        before: BeforePing
        after: AfterPing
        path: example.com/otelc-enable-gate/hooks

gate_work_val:
  target: example.com/otelc-enable-gate/dep
  where:
    func: WorkVal
  do:
    - inject_hooks:
        before: BeforeWorkVal
        after: AfterWorkVal
        path: example.com/otelc-enable-gate/hooks

gate_mutate_param:
  target: example.com/otelc-enable-gate/dep
  where:
    func: MutateParamWork
  do:
    - inject_hooks:
        before: BeforeMutateParam
        after: AfterMutateParam
        path: example.com/otelc-enable-gate/hooks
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

	// 5. Gated hooks with parameters and return values preserve SetParam/SetReturnVal
	// and live GetParam in After hooks when enabled, and keep zero allocations when disabled.
	hooks.HookEnabled = true
	assertEq("enabled before-only", dep.BeforeOnlyWork(10), 11)
	assertEq("before-only count", hooks.BeforeCount, 2)
	assertEq("mutate param", dep.MutateParamWork(5), 15)
	assertEq("live after GetParam", hooks.ObservedAfterParam, 15)
	_ = dep.WorkPair(dep.GatePair{Tag: "on", N: 7})
	assertEq("pair count", hooks.BeforeCount, 3)

	hooks.HookEnabled = false
	assertEq("disabled before-only", dep.BeforeOnlyWork(10), 11)
	assertEq("disabled before-only count", hooks.BeforeCount, 3)
	assertEq("workval disabled", dep.WorkVal(5), 10)
	valAllocs := testing.AllocsPerRun(50, func() {
		_ = dep.WorkVal(5)
	})
	assertEq("disabled workval allocs", valAllocs, float64(0))
	beforeOnlyAllocs := testing.AllocsPerRun(50, func() {
		_ = dep.BeforeOnlyWork(10)
	})
	assertEq("disabled before-only allocs", beforeOnlyAllocs, float64(0))
	pairAllocs := testing.AllocsPerRun(50, func() {
		_ = dep.WorkPair(dep.GatePair{Tag: "off", N: 7})
	})
	assertEq("disabled pair allocs", pairAllocs, float64(0))
	hooks.HookEnabled = true
	assertEq("workval enabled", dep.WorkVal(5), 130)

	fmt.Println("PASS")
}
`)

	env := setupAndPatchGateRules(t, otelcPath, moduleDir, map[string]string{
		"gate_work":         "HookEnabled",
		"gate_dual_gated":   "HookEnabled",
		"gate_after_only":   "HookEnabled",
		"gate_before_only":  "HookEnabled",
		"gate_work_pair":    "HookEnabled",
		"gate_ping":         "HookEnabled",
		"gate_work_val":     "HookEnabled",
		"gate_mutate_param": "HookEnabled",
	})
	output := runWithToolexec(t, moduleDir, env, "run", ".")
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

func BenchmarkGateWorkPair(b *testing.B) {
	pair := dep.GatePair{Tag: "bench", N: 42}
	b.Run("disabled", func(b *testing.B) {
		hooks.HookEnabled = false
		for b.Loop() {
			_ = dep.WorkPair(pair)
		}
	})
	b.Run("enabled", func(b *testing.B) {
		hooks.HookEnabled = true
		for b.Loop() {
			_ = dep.WorkPair(pair)
		}
	})
}
`)
	plainBench := goOutput(
		t,
		moduleDir,
		"test",
		"-run",
		"^$",
		"-bench=BenchmarkGate.*/disabled",
		"-benchmem",
		"-benchtime=50ms",
		".",
	)
	instrBench := runWithToolexec(
		t,
		moduleDir,
		env,
		"test",
		"-run",
		"^$",
		"-bench=BenchmarkGate",
		"-benchmem",
		"-benchtime=50ms",
		".",
	)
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

	env := setupAndPatchGateRules(t, otelcPath, moduleDir, map[string]string{
		"gate_implicit": "HookEnabled",
	})
	output := runWithToolexec(t, moduleDir, env, "run", ".")
	require.NotContains(t, output, "hook:pre-init", output)
	require.Contains(t, output, "hook:post-init", output)
	require.Contains(t, output, "DONE", output)
}
