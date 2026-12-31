// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"encoding/json"
	"fmt"
	goversion "go/version"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

// namedRule is a rule of matched.json, with only its name.
type namedRule struct {
	Name string `json:"name"`
}

// expectedInitDoneFileRule returns the name of the one gls_initdone_* file
// rule setup should add for the Go toolchain actually running this test: only
// one actually exists in the compiled runtime/proc.go, since setup now picks
// between them by checking that source for mainInitDone (see
// toolruntime.SupportsInitDoneAtomic), not by otelc's own build Go version.
func expectedInitDoneFileRule() string {
	if goversion.Compare(runtime.Version(), "go1.27") >= 0 {
		return "gls_initdone_atomic"
	}
	return "gls_initdone_legacy"
}

// matchedRuleSet holds the fields of a matched.json rule set that these tests
// check.
type matchedRuleSet struct {
	ModulePath  string                 `json:"module_path"`
	FileRules   []namedRule            `json:"file_rules"`
	StructRules map[string][]namedRule `json:"struct_rules"`
	RawRules    map[string][]namedRule `json:"raw_rules"`
}

// readMatchedRuleSets returns the rule sets of importPath in the matched.json
// that setup wrote in moduleDir.
func readMatchedRuleSets(t *testing.T, moduleDir, importPath string) []matchedRuleSet {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(moduleDir, util.BuildTempDir, "matched.json"))
	require.NoError(t, err)
	var all []matchedRuleSet
	require.NoError(t, json.Unmarshal(raw, &all))
	var sets []matchedRuleSet
	for _, set := range all {
		if set.ModulePath == importPath {
			sets = append(sets, set)
		}
	}
	return sets
}

// ruleNames returns the names of the rules in byFile, ordered by file.
func ruleNames(byFile map[string][]namedRule) []string {
	var names []string
	for _, file := range slices.Sorted(maps.Keys(byFile)) {
		for _, r := range byFile[file] {
			names = append(names, r.Name)
		}
	}
	return names
}

// writeRulesModule writes a module named module in a new directory, with the
// pkg module replaced by the one of this repository. It returns the
// directory.
func writeRulesModule(t *testing.T, module string) string {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	moduleDir := t.TempDir()
	writeTestFile(t, moduleDir, "go.mod", fmt.Sprintf(`module %s

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, module, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))
	writeTestFile(t, moduleDir, filepath.Join("lib", "lib.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

func Answer() int { return 42 }
`)
	return moduleDir
}

// buildAndRun builds the module in moduleDir with otelc and returns the
// output of the binary.
func buildAndRun(t *testing.T, moduleDir string) string {
	t.Helper()
	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	bin := filepath.Join(t.TempDir(), "app")
	if util.IsWindows() {
		bin += ".exe"
	}
	runOtelcCommand(t, moduleDir, os.Environ(), otelcPath, "go", "build", "-o", bin, ".")
	out, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, err, "running %s:\n%s", bin, out)
	return strings.ReplaceAll(string(out), "\r\n", "\n")
}

// TestRuntimeRulesKeepOtelcRuntimeGLS builds an application whose rules add a
// goroutine-local storage field and accessors to runtime, as tracers do. otelc
// also adds its own runtime_gls.go to runtime, which defines the functions a
// statement-level //otelc:ignore calls. Both must apply to the one compile of
// runtime, so the application builds, the accessors work, and the hook does
// not run for the ignored call.
func TestRuntimeRulesKeepOtelcRuntimeGLS(t *testing.T) {
	t.Parallel()

	const module = "example.com/otelc-runtime-rules"
	moduleDir := writeRulesModule(t, module)
	writeTestFile(t, moduleDir, "otel.instrumentation.go", fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build tools

package main

import _ "%s/rules"
`, module))
	writeTestFile(t, moduleDir, "main.go", fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	_ "unsafe" // for go:linkname

	"%s/lib"
)

//go:linkname glsGet __otelc_test_gls_get
var glsGet func() any

//go:linkname glsSet __otelc_test_gls_set
var glsSet func(any)

func main() {
	glsSet("stored")
	fmt.Println("gls:", glsGet())
	fmt.Println("first:", lib.Answer())
	//otelc:ignore
	second := lib.Answer()
	fmt.Println("second:", second)
}
`, module))
	writeTestFile(t, moduleDir, filepath.Join("rules", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rules

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeAnswer(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("hook ran")
}
`)
	writeTestFile(t, moduleDir, filepath.Join("rules", "gls_accessors.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build ignore

package rules

import _ "unsafe" // for go:linkname

//go:linkname testGLSGet __otelc_test_gls_get
var testGLSGet = func() any { return getg().m.curg.__test_gls }

//go:linkname testGLSSet __otelc_test_gls_set
var testGLSSet = func(v any) { getg().m.curg.__test_gls = v }
`)
	writeTestFile(t, moduleDir, filepath.Join("rules", "otelc.yaml"), fmt.Sprintf(`runtime_field:
  target: runtime
  where:
    struct: g
  do:
    - add_struct_fields:
        new_field:
          - name: __test_gls
            type: any
runtime_accessors:
  target: runtime
  do:
    - add_file:
        file: gls_accessors.go
        path: %[1]s/rules
runtime_goexit1_reset:
  target: runtime
  where:
    func: goexit1
  do:
    - inject_code:
        raw: "getg().__test_gls = nil"
hook_answer:
  target: %[1]s/lib
  where:
    func: Answer
  do:
    - inject_hooks:
        before: BeforeAnswer
        path: %[1]s/rules
`, module))

	output := buildAndRun(t, moduleDir)
	assert.Equal(t, "gls: stored\nhook ran\nfirst: 42\nsecond: 42\n", output)

	sets := readMatchedRuleSets(t, moduleDir, "runtime")
	require.Len(t, sets, 1, "runtime must have one rule set")
	assert.Equal(t, []namedRule{
		{Name: "runtime_accessors"}, {Name: "gls_linker"}, {Name: expectedInitDoneFileRule()},
	}, sets[0].FileRules)
	assert.Equal(t, []string{"runtime_field", "add_gls_field"}, ruleNames(sets[0].StructRules))
	assert.Equal(
		t,
		[]string{"runtime_goexit1_reset", "goroutine_propagate", "goroutine_cleanup"},
		ruleNames(sets[0].RawRules),
	)
}

func writeExternalRuntimeRulesModule(
	t *testing.T,
	modulePath string,
	hookFunc string,
	accessorSource string,
	rulesYAML string,
) string {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", fmt.Sprintf(`module %s

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, modulePath, filepath.ToSlash(filepath.Join(repoRoot, "pkg"))))
	writeTestFile(t, modDir, filepath.Join("rules", "hooks.go"), fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rules

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func %s(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("%s")
}
`, hookFunc, hookFunc))
	writeTestFile(t, modDir, filepath.Join("rules", "gls_accessors.go"), accessorSource)
	writeTestFile(t, modDir, filepath.Join("rules", "otelc.yaml"), rulesYAML)
	return modDir
}

// TestRuntimeMultipleExternalRuleSetsWithOtelcGLS combines two separate
// external instrumentation rule modules that both target runtime.g, add_file,
// and runtime functions alongside otelc's built-in runtime GLS rules.
func TestRuntimeMultipleExternalRuleSetsWithOtelcGLS(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	const tracerMod = "example.com/ext-tracer"
	tracerDir := writeExternalRuntimeRulesModule(
		t,
		tracerMod,
		"BeforeTrace",
		`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build ignore

package rules

import _ "unsafe"

//go:linkname extTracerGet __otelc_ext_tracer_get
var extTracerGet = func() string { return getg().m.curg.__ext_trace_tag }

//go:linkname extTracerSet __otelc_ext_tracer_set
var extTracerSet = func(v string) { getg().m.curg.__ext_trace_tag = v }
`,
		fmt.Sprintf(`tracer_g_field:
  target: runtime
  where:
    struct: g
  do:
    - add_struct_fields:
        new_field:
          - name: __ext_trace_tag
            type: string
tracer_accessors:
  target: runtime
  do:
    - add_file:
        file: gls_accessors.go
        path: %[1]s/rules
tracer_newproc1:
  target: runtime
  where:
    func: newproc1
  do:
    - inject_code:
        raw: |
          defer func() {
            {{ .FuncReturn 0 }}.__ext_trace_tag = callergp.__ext_trace_tag
          }()
tracer_goexit1:
  target: runtime
  where:
    func: goexit1
  do:
    - inject_code:
        raw: 'getg().__ext_trace_tag = ""'
tracer_hook:
  target: example.com/multi-app/lib
  where:
    func: TraceOp
  do:
    - inject_hooks:
        before: BeforeTrace
        path: %[1]s/rules
`, tracerMod),
	)

	const profilerMod = "example.com/ext-profiler"
	profilerDir := writeExternalRuntimeRulesModule(
		t,
		profilerMod,
		"BeforeProfile",
		`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build ignore

package rules

import _ "unsafe"

//go:linkname extProfilerGet __otelc_ext_profiler_get
var extProfilerGet = func() uint64 { return getg().m.curg.__ext_profile_id }

//go:linkname extProfilerSet __otelc_ext_profiler_set
var extProfilerSet = func(v uint64) { getg().m.curg.__ext_profile_id = v }
`,
		fmt.Sprintf(`profiler_g_field:
  target: runtime
  where:
    struct: g
  do:
    - add_struct_fields:
        new_field:
          - name: __ext_profile_id
            type: uint64
profiler_accessors:
  target: runtime
  do:
    - add_file:
        file: gls_accessors.go
        path: %[1]s/rules
profiler_newproc1:
  target: runtime
  where:
    func: newproc1
  do:
    - inject_code:
        raw: |
          defer func() {
            {{ .FuncReturn 0 }}.__ext_profile_id = callergp.__ext_profile_id
          }()
profiler_goexit1:
  target: runtime
  where:
    func: goexit1
  do:
    - inject_code:
        raw: "getg().__ext_profile_id = 0"
profiler_hook:
  target: example.com/multi-app/lib
  where:
    func: ProfileOp
  do:
    - inject_hooks:
        before: BeforeProfile
        path: %[1]s/rules
`, profilerMod),
	)

	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", fmt.Sprintf(`module example.com/multi-app

go 1.25.0

require (
	%s v0.0.0
	%s v0.0.0
	go.opentelemetry.io/otelc/pkg v0.0.0
)

replace (
	%s => %s
	%s => %s
	go.opentelemetry.io/otelc/pkg => %s
)
`,
		tracerMod,
		profilerMod,
		tracerMod, filepath.ToSlash(tracerDir),
		profilerMod, filepath.ToSlash(profilerDir),
		filepath.ToSlash(filepath.Join(repoRoot, "pkg")),
	))
	writeTestFile(t, appDir, filepath.Join("lib", "lib.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

func TraceOp() int   { return 1 }
func ProfileOp() int { return 2 }
`)
	writeTestFile(t, appDir, "otel.instrumentation.go", fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build tools

package main

import (
	_ "%s/rules"
	_ "%s/rules"
)
`, tracerMod, profilerMod))
	writeTestFile(t, appDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	_ "unsafe"

	"example.com/multi-app/lib"
)

//go:linkname extTracerGet __otelc_ext_tracer_get
var extTracerGet func() string

//go:linkname extTracerSet __otelc_ext_tracer_set
var extTracerSet func(string)

//go:linkname extProfilerGet __otelc_ext_profiler_get
var extProfilerGet func() uint64

//go:linkname extProfilerSet __otelc_ext_profiler_set
var extProfilerSet func(uint64)

func main() {
	extTracerSet("span-123")
	extProfilerSet(42)

	done := make(chan string, 1)
	go func() {
		done <- fmt.Sprintf("child:%s:%d", extTracerGet(), extProfilerGet())
	}()
	fmt.Println(<-done)

	fmt.Println("trace:", lib.TraceOp())
	fmt.Println("profile:", lib.ProfileOp())
	//otelc:ignore
	ignored := lib.TraceOp()
	fmt.Println("ignored:", ignored)
}
`)

	output := buildAndRun(t, appDir)
	assert.Equal(t,
		"child:span-123:42\nBeforeTrace\ntrace: 1\nBeforeProfile\nprofile: 2\nignored: 1\n",
		output,
	)

	sets := readMatchedRuleSets(t, appDir, "runtime")
	require.Len(t, sets, 1, "all external and built-in runtime rules must merge into one rule set")
	assert.ElementsMatch(
		t,
		[]namedRule{
			{Name: "tracer_accessors"},
			{Name: "profiler_accessors"},
			{Name: "gls_linker"},
			{Name: expectedInitDoneFileRule()},
		},
		sets[0].FileRules,
	)
	assert.ElementsMatch(
		t,
		[]string{"tracer_g_field", "profiler_g_field", "add_gls_field"},
		ruleNames(sets[0].StructRules),
	)
	assert.ElementsMatch(
		t,
		[]string{
			"tracer_newproc1",
			"tracer_goexit1",
			"profiler_newproc1",
			"profiler_goexit1",
			"goroutine_propagate",
			"goroutine_cleanup",
		},
		ruleNames(sets[0].RawRules),
	)
}

// TestInjectCodeNosplitSafetyIntegration verifies end-to-end that otelc
// rejects inject_code calls to non-nosplit add_file helpers from //go:nosplit
// targets, and accepts them once marked //go:nosplit.
func TestInjectCodeNosplitSafetyIntegration(t *testing.T) {
	t.Parallel()

	const module = "example.com/nosplit-check"
	moduleDir := writeRulesModule(t, module)
	writeTestFile(t, moduleDir, "otel.instrumentation.go", fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build tools

package main

import _ "%s/rules"
`, module))
	writeTestFile(t, moduleDir, filepath.Join("work", "work.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package work

//go:nosplit
func Critical(x int) int {
	return x + 1
}
`)
	writeTestFile(t, moduleDir, "main.go", fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"%s/work"
)

func main() {
	fmt.Println("critical:", work.Critical(41))
}
`, module))
	writeTestFile(t, moduleDir, filepath.Join("rules", "doc.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rules
`)
	writeTestFile(t, moduleDir, filepath.Join("rules", "otelc.yaml"), fmt.Sprintf(`add_helper:
  target: %[1]s/work
  do:
    - add_file:
        file: helper.go
        path: %[1]s/rules
inject_into_critical:
  target: %[1]s/work
  where:
    func: Critical
  do:
    - inject_code:
        raw: "helperStep()"
`, module))

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	writeTestFile(t, moduleDir, filepath.Join("rules", "helper.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build ignore

package rules

func helperStep() {
	_ = 1
}
`)
	bin := filepath.Join(t.TempDir(), "app")
	if util.IsWindows() {
		bin += ".exe"
	}
	cmd := exec.CommandContext(t.Context(), otelcPath, "go", "build", "-o", bin, ".")
	cmd.Dir = moduleDir
	cmd.Env = os.Environ()
	out, buildErr := cmd.CombinedOutput()
	require.Error(t, buildErr, "expected non-nosplit call inside //go:nosplit func to fail")
	assert.Contains(t, string(out), "not marked //go:nosplit")
	assert.Contains(t, string(out), "helperStep")

	writeTestFile(t, moduleDir, filepath.Join("rules", "helper.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build ignore

package rules

//go:nosplit
func helperStep() {
	_ = 1
}
`)
	output := buildAndRun(t, moduleDir)
	assert.Equal(t, "critical: 42\n", output)
}

// TestIgnoreDirectiveLinknameAcrossFilesAndRuntimeAlias verifies that
// //otelc:ignore brackets and hook suppression checks link cleanly against
// runtime via //go:linkname without importing runtime:
// - multiple files in the same package using //otelc:ignore compile together;
// - multiple files with inject_hooks rules share otelc_HooksSuppressed cleanly;
// - a target file importing a different package named runtime does not collide.
func TestIgnoreDirectiveLinknameAcrossFilesAndRuntimeAlias(t *testing.T) {
	t.Parallel()

	const module = "example.com/otelc-ignore-linkname"
	moduleDir := writeRulesModule(t, module)
	writeTestFile(t, moduleDir, "otel.instrumentation.go", fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build tools

package main

import _ "%s/rules"
`, module))
	writeTestFile(t, moduleDir, filepath.Join("fakeruntime", "runtime.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

func Ping() string { return "app-runtime" }
`)
	writeTestFile(t, moduleDir, filepath.Join("lib", "second.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lib

func Second() int { return 99 }
`)
	writeTestFile(t, moduleDir, "main.go", fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	runtime "%[1]s/fakeruntime"
	"%[1]s/lib"
)

func main() {
	fmt.Println("rt:", runtime.Ping())
	fmt.Println("first:", lib.Answer())
	//otelc:ignore
	ignored1 := lib.Answer()
	fmt.Println("ignored1:", ignored1)
	ignored2, second := runSecond()
	fmt.Println("ignored2:", ignored2, "second:", second)
}
`, module))
	writeTestFile(t, moduleDir, "second.go", fmt.Sprintf(`// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "%s/lib"

func runSecond() (int, int) {
	//otelc:ignore
	a := lib.Second()
	b := lib.Second()
	return a, b
}
`, module))
	writeTestFile(t, moduleDir, filepath.Join("rules", "hooks.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rules

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeAnswer(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("hook Answer")
}

func BeforeSecond(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("hook Second")
}
`)
	writeTestFile(t, moduleDir, filepath.Join("rules", "otelc.yaml"), fmt.Sprintf(`hook_answer:
  target: %[1]s/lib
  where:
    func: Answer
  do:
    - inject_hooks:
        before: BeforeAnswer
        path: %[1]s/rules
hook_second:
  target: %[1]s/lib
  where:
    func: Second
  do:
    - inject_hooks:
        before: BeforeSecond
        path: %[1]s/rules
`, module))

	output := buildAndRun(t, moduleDir)
	assert.Equal(
		t,
		"rt: app-runtime\nhook Answer\nfirst: 42\nignored1: 42\nhook Second\nignored2: 99 second: 99\n",
		output,
	)
}
