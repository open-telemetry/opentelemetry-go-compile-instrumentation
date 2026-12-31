// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
	"go.opentelemetry.io/otelc/tool/util"
)

func bareOtelcPath(tb testing.TB) string {
	tb.Helper()
	otelcPath, err := testutil.OtelcPath()
	require.NoError(tb, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(tb, err)
	return otelcPath
}

func barePkgReplace(tb testing.TB) string {
	tb.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(tb, err)
	return filepath.ToSlash(filepath.Join(repoRoot, "pkg"))
}

func writeBareFile(tb testing.TB, dir, rel, content string) {
	tb.Helper()
	full := filepath.Join(dir, rel)
	require.NoError(tb, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(tb, os.WriteFile(full, []byte(content), 0o600))
}

func bareToolexecFlag(otelcPath string) string {
	return "-toolexec=" + otelcPath + " toolexec"
}

func bareEnv(base []string, goCache string, extra ...string) []string {
	env := make([]string, 0, len(base)+2+len(extra))
	env = append(env, base...)
	env = append(env, "GOWORK=off", "GOCACHE="+goCache)
	env = append(env, extra...)
	return env
}

type bareGoOutput struct {
	stdout string
	stderr string
}

func runBareGo(ctx context.Context, dir string, env []string, args ...string) (bareGoOutput, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return bareGoOutput{stdout: outBuf.String(), stderr: errBuf.String()}, err
}

func assertNoOtelcBuildDir(tb testing.TB, appDir string) {
	tb.Helper()
	_, err := os.Stat(filepath.Join(appDir, util.BuildTempDir))
	assert.True(tb, os.IsNotExist(err), "%s must not exist in bare mode", filepath.Join(appDir, util.BuildTempDir))
}

func percentileDuration(samples []time.Duration, p float64) time.Duration {
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	idx := max(min(int(float64(len(sorted)-1)*p+0.5), len(sorted)-1), 0)
	return sorted[idx]
}

func TestBareToolexecDefaultGateAndZeroArtifacts(t *testing.T) {
	t.Parallel()

	otelcPath := bareOtelcPath(t)
	pkgReplace := barePkgReplace(t)
	baseEnv := preparedBuildBaseEnvironment()

	t.Run("default without experimental bare flag requires otelc setup", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", "module example.com/bare-gate\n\ngo 1.25.0\n")
		writeTestFile(t, appDir, "main.go", "package main\n\nfunc main() {\n\tprintln(\"ok\")\n}\n")
		goCache := filepath.Join(t.TempDir(), "gocache")
		bin := appBinary(t.TempDir())
		res, err := runBareGo(
			t.Context(),
			appDir,
			bareEnv(baseEnv, goCache),
			"build", bareToolexecFlag(otelcPath), "-o", bin, ".",
		)
		require.Error(t, err, "build must fail without otelc setup when OTELC_EXPERIMENTAL_BARE is unset")
		assert.Contains(t, res.stdout+res.stderr, "otelc setup")
	})

	t.Run("bare mode instruments func rule and runtime GLS with zero artifacts", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", fmt.Sprintf(`module example.com/bare-zero

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, pkgReplace))
		writeTestFile(t, appDir, filepath.Join("lib", "lib.go"), `package lib

func Work() string {
	return "work"
}
`)
		writeTestFile(t, appDir, filepath.Join("hooks", "hooks.go"), `package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeWork(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("bare-func-hook")
}
`)
		writeTestFile(t, appDir, "main.go", `package main

import (
	"fmt"
	_ "unsafe"

	_ "example.com/bare-zero/hooks"
	"example.com/bare-zero/lib"
)

//go:linkname suppressHooks runtime.SuppressHooks
func suppressHooks()

//go:linkname unsuppressHooks runtime.UnsuppressHooks
func unsuppressHooks()

//go:linkname hooksSuppressed runtime.HooksSuppressed
func hooksSuppressed() bool

func main() {
	fmt.Println("work=" + lib.Work())

	suppressHooks()
	parentSuppressed := hooksSuppressed()
	childCh := make(chan bool, 1)
	go func() {
		childCh <- hooksSuppressed()
	}()
	childSuppressed := <-childCh
	unsuppressHooks()
	afterSuppressed := hooksSuppressed()

	fmt.Printf("gls: parent=%v child=%v after=%v\n", parentSuppressed, childSuppressed, afterSuppressed)
}
`)
		writeTestFile(t, appDir, "rules.yml", `bare_work_hook:
  target: example.com/bare-zero/lib
  where:
    func: Work
  do:
    - inject_hooks:
        before: BeforeWork
        path: example.com/bare-zero/hooks
`)

		goCache := filepath.Join(t.TempDir(), "gocache")
		bin := appBinary(t.TempDir())
		env := bareEnv(baseEnv, goCache,
			util.EnvOtelcExperimentalBare+"=1",
			"OTELC_DEBUG=1",
			"OTELC_RULES=rules.yml",
		)
		res, err := runBareGo(t.Context(), appDir, env, "build", bareToolexecFlag(otelcPath), "-o", bin, ".")
		require.NoError(t, err, "bare go build failed:\nstdout:\n%s\nstderr:\n%s", res.stdout, res.stderr)
		assert.Empty(t, res.stderr, "bare mode must not emit otelc INFO logs to stderr")
		assertNoOtelcBuildDir(t, appDir)

		runOut, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
		require.NoError(t, runErr, "running built binary failed:\n%s", runOut)
		outStr := string(runOut)
		assert.Contains(t, outStr, "bare-func-hook")
		assert.Contains(t, outStr, "work=work")
		assert.Contains(t, outStr, "gls: parent=true child=false after=false")

		nmOut, nmErr := exec.CommandContext(t.Context(), "go", "tool", "nm", bin).CombinedOutput()
		require.NoError(t, nmErr, "go tool nm failed:\n%s", nmOut)
		nmStr := string(nmOut)
		assert.Contains(t, nmStr, "runtime.SuppressHooks")
		assert.Contains(t, nmStr, "runtime.HooksSuppressed")
	})

	t.Run("otel.instrumentation.go discovers rules from local replace module", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", fmt.Sprintf(`module example.com/bare-discover

go 1.25.0

require (
	example.com/bare-inst v0.0.0
	go.opentelemetry.io/otelc/pkg v0.0.0
)

replace (
	example.com/bare-inst => ./instmod
	go.opentelemetry.io/otelc/pkg => %s
)
`, pkgReplace))
		writeTestFile(t, appDir, filepath.Join("instmod", "go.mod"), fmt.Sprintf(`module example.com/bare-inst

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, pkgReplace))
		writeTestFile(t, appDir, filepath.Join("instmod", "hooks.go"), `package bareinst

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func BeforeTarget(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("bare-replace-inst-hook")
}
`)
		writeTestFile(t, appDir, filepath.Join("instmod", "otelc.yml"), `replace_mod_hook:
  target: example.com/bare-discover/lib
  where:
    func: Work
  do:
    - inject_hooks:
        before: BeforeTarget
        path: example.com/bare-inst
`)
		writeTestFile(t, appDir, "otel.instrumentation.go", `//go:build tools

package main

import _ "example.com/bare-inst"
`)
		writeTestFile(t, appDir, filepath.Join("lib", "lib.go"), `package lib

func Work() string {
	return "ok"
}
`)
		writeTestFile(t, appDir, "main.go", `package main

import (
	"fmt"

	_ "example.com/bare-inst"
	"example.com/bare-discover/lib"
)

func main() {
	fmt.Println("discover=" + lib.Work())
}
`)

		goCache := filepath.Join(t.TempDir(), "gocache")
		bin := appBinary(t.TempDir())
		env := bareEnv(baseEnv, goCache, util.EnvOtelcExperimentalBare+"=1")
		res, err := runBareGo(t.Context(), appDir, env, "build", bareToolexecFlag(otelcPath), "-o", bin, ".")
		require.NoError(t, err, "bare go build with otel.instrumentation.go failed:\nstdout:\n%s\nstderr:\n%s",
			res.stdout, res.stderr)
		assert.Empty(t, res.stderr)
		assertNoOtelcBuildDir(t, appDir)

		runOut, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
		require.NoError(t, runErr, "running built binary failed:\n%s", runOut)
		assert.Contains(t, string(runOut), "bare-replace-inst-hook")
		assert.Contains(t, string(runOut), "discover=ok")
	})
}

func TestBareToolexecConcurrentBuildsAndCancellation(t *testing.T) {
	t.Parallel()

	otelcPath := bareOtelcPath(t)
	pkgReplace := barePkgReplace(t)
	baseEnv := preparedBuildBaseEnvironment()

	appDir := t.TempDir()
	goCache := filepath.Join(t.TempDir(), "gocache")

	writeTestFile(t, appDir, "go.mod", fmt.Sprintf(`module example.com/bare-conc

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, pkgReplace))
	writeTestFile(t, appDir, filepath.Join("target", "target.go"), `package target

func Work() string {
	return "work"
}
`)
	writeTestFile(t, appDir, filepath.Join("hooka", "hooka.go"), `package hooka

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("MARKER_A")
}
`)
	writeTestFile(t, appDir, filepath.Join("hookb", "hookb.go"), `package hookb

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("MARKER_B")
}
`)
	writeTestFile(t, appDir, "ruleA.yml", `conc_rule_a:
  target: example.com/bare-conc/target
  where:
    func: Work
  do:
    - inject_hooks:
        before: Before
        path: example.com/bare-conc/hooka
`)
	writeTestFile(t, appDir, "ruleB.yml", `conc_rule_b:
  target: example.com/bare-conc/target
  where:
    func: Work
  do:
    - inject_hooks:
        before: Before
        path: example.com/bare-conc/hookb
`)

	const numPkgs = 24
	var importsBuf, callsBuf strings.Builder
	for i := range numPkgs {
		pkgName := fmt.Sprintf("pkg%02d", i)
		writeTestFile(t, appDir, filepath.Join(pkgName, pkgName+".go"), fmt.Sprintf(`package %s

func Value() int {
	return %d
}
`, pkgName, i))
		fmt.Fprintf(&importsBuf, "\t\"example.com/bare-conc/%s\"\n", pkgName)
		fmt.Fprintf(&callsBuf, "\tsum += %s.Value()\n", pkgName)
	}
	writeTestFile(t, appDir, "main.go", fmt.Sprintf(`package main

import (
	"fmt"

	_ "example.com/bare-conc/hooka"
	_ "example.com/bare-conc/hookb"
	"example.com/bare-conc/target"
%s)

func main() {
	sum := 0
%s	fmt.Printf("sum=%%d work=%%s\n", sum, target.Work())
}
`, importsBuf.String(), callsBuf.String()))

	outDir := t.TempDir()
	binA := appBinary(filepath.Join(outDir, "a"))
	binB := appBinary(filepath.Join(outDir, "b"))
	binC := appBinary(filepath.Join(outDir, "c"))
	require.NoError(t, os.MkdirAll(filepath.Dir(binA), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(binB), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(binC), 0o755))

	type buildResult struct {
		out bareGoOutput
		err error
	}
	var resA, resB buildResult
	var wg sync.WaitGroup
	wg.Add(3)

	go func() {
		defer wg.Done()
		env := bareEnv(baseEnv, goCache, util.EnvOtelcExperimentalBare+"=1", "OTELC_RULES=ruleA.yml")
		resA.out, resA.err = runBareGo(
			t.Context(), appDir, env, "build", "-p=32", bareToolexecFlag(otelcPath), "-o", binA, ".",
		)
	}()
	go func() {
		defer wg.Done()
		env := bareEnv(baseEnv, goCache, util.EnvOtelcExperimentalBare+"=1", "OTELC_RULES=ruleB.yml")
		resB.out, resB.err = runBareGo(
			t.Context(), appDir, env, "build", "-p=32", bareToolexecFlag(otelcPath), "-o", binB, ".",
		)
	}()
	go func() {
		defer wg.Done()
		cancelCtx, cancel := context.WithCancel(t.Context())
		timer := time.AfterFunc(80*time.Millisecond, cancel)
		defer timer.Stop()
		defer cancel()
		env := bareEnv(baseEnv, goCache, util.EnvOtelcExperimentalBare+"=1", "OTELC_RULES=ruleA.yml")
		_, _ = runBareGo(
			cancelCtx, appDir, env, "build", "-p=32", bareToolexecFlag(otelcPath), "-o", binC, ".",
		)
	}()

	wg.Wait()

	require.NoError(t, resA.err, "Build A failed:\nstdout:\n%s\nstderr:\n%s", resA.out.stdout, resA.out.stderr)
	assert.Empty(t, resA.out.stderr, "Build A stderr must be empty")
	require.NoError(t, resB.err, "Build B failed:\nstdout:\n%s\nstderr:\n%s", resB.out.stdout, resB.out.stderr)
	assert.Empty(t, resB.out.stderr, "Build B stderr must be empty")
	assertNoOtelcBuildDir(t, appDir)

	outA, err := exec.CommandContext(t.Context(), binA).CombinedOutput()
	require.NoError(t, err, "running binA failed:\n%s", outA)
	assert.Contains(t, string(outA), "MARKER_A")
	assert.NotContains(t, string(outA), "MARKER_B")

	outB, err := exec.CommandContext(t.Context(), binB).CombinedOutput()
	require.NoError(t, err, "running binB failed:\n%s", outB)
	assert.Contains(t, string(outB), "MARKER_B")
	assert.NotContains(t, string(outB), "MARKER_A")
}

func TestBareToolexecCacheInvalidation(t *testing.T) {
	t.Parallel()

	otelcPath := bareOtelcPath(t)
	pkgReplace := barePkgReplace(t)
	baseEnv := preparedBuildBaseEnvironment()

	appDir := t.TempDir()
	goCache := filepath.Join(t.TempDir(), "gocache")
	replHookDir := filepath.Join(filepath.Dir(appDir), "replhook-"+filepath.Base(appDir))

	writeTestFile(t, appDir, "go.mod", fmt.Sprintf(`module example.com/bare-inval

go 1.25.0

require (
	example.com/replhook v0.0.0
	go.opentelemetry.io/otelc/pkg v0.0.0
)

replace (
	example.com/replhook => %s
	go.opentelemetry.io/otelc/pkg => %s
)
`, filepath.ToSlash(replHookDir), pkgReplace))
	writeTestFile(t, replHookDir, "go.mod", fmt.Sprintf(`module example.com/replhook

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, pkgReplace))
	writeTestFile(t, replHookDir, "hook.go", `package replhook

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("replhook-v1")
}
`)
	writeTestFile(t, appDir, filepath.Join("localhook", "hook.go"), `package localhook

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("localhook-v1")
}
`)
	writeTestFile(t, appDir, filepath.Join("addfiles", "doc.go"), "package addfiles\n")
	writeTestFile(t, appDir, filepath.Join("addfiles", "extra.go"), `//go:build ignore

package ignored

import "fmt"

func AddedMarker() {
	fmt.Println("addfile-v1")
}
`)
	writeTestFile(t, appDir, filepath.Join("target", "target.go"), `package target

import _ "fmt"

func Work() string {
	AddedMarker()
	return "w1"
}

func Work2() string {
	return "w2"
}
`)
	writeTestFile(t, appDir, "main.go", `package main

import (
	"fmt"

	_ "example.com/bare-inval/localhook"
	"example.com/bare-inval/target"
	_ "example.com/replhook"
)

func main() {
	fmt.Println(target.Work(), target.Work2())
}
`)
	writeRules := func(marker string) {
		writeTestFile(t, appDir, "rules.yml", fmt.Sprintf(`inval_local_hook:
  target: example.com/bare-inval/target
  where:
    func: Work
  do:
    - inject_hooks:
        before: Before
        path: example.com/bare-inval/localhook
inval_repl_hook:
  target: example.com/bare-inval/target
  where:
    func: Work2
  do:
    - inject_hooks:
        before: Before
        path: example.com/replhook
inval_raw_rule:
  target: example.com/bare-inval/target
  where:
    func: Work
  do:
    - inject_code:
        imports:
          fmt: fmt
        raw: fmt.Println("%s")
inval_add_file:
  target: example.com/bare-inval/target
  do:
    - add_file:
        file: extra.go
        path: example.com/bare-inval/addfiles
`, marker))
	}
	writeRules("rule-v1")

	buildAndRun := func(step string) string {
		t.Helper()
		bin := appBinary(filepath.Join(t.TempDir(), step))
		require.NoError(t, os.MkdirAll(filepath.Dir(bin), 0o755))
		env := bareEnv(baseEnv, goCache, util.EnvOtelcExperimentalBare+"=1", "OTELC_RULES=rules.yml")
		res, err := runBareGo(t.Context(), appDir, env, "build", bareToolexecFlag(otelcPath), "-o", bin, ".")
		require.NoError(t, err, "%s: bare go build failed:\nstdout:\n%s\nstderr:\n%s", step, res.stdout, res.stderr)
		assert.Empty(t, res.stderr, "%s: stderr must be empty", step)
		assertNoOtelcBuildDir(t, appDir)
		out, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
		require.NoError(t, runErr, "%s: running binary failed:\n%s", step, out)
		return string(out)
	}

	out1 := buildAndRun("v1")
	assert.Contains(t, out1, "rule-v1")
	assert.Contains(t, out1, "localhook-v1")
	assert.Contains(t, out1, "addfile-v1")
	assert.Contains(t, out1, "replhook-v1")

	writeRules("rule-v2")
	out2 := buildAndRun("rule-v2")
	assert.Contains(t, out2, "rule-v2")
	assert.NotContains(t, out2, "rule-v1")

	writeTestFile(t, appDir, filepath.Join("localhook", "hook.go"), `package localhook

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("localhook-v2")
}
`)
	out3 := buildAndRun("localhook-v2")
	assert.Contains(t, out3, "localhook-v2")
	assert.NotContains(t, out3, "localhook-v1")

	writeTestFile(t, appDir, filepath.Join("addfiles", "extra.go"), `//go:build ignore

package ignored

import "fmt"

func AddedMarker() {
	fmt.Println("addfile-v2")
}
`)
	out4 := buildAndRun("addfile-v2")
	assert.Contains(t, out4, "addfile-v2")
	assert.NotContains(t, out4, "addfile-v1")

	writeTestFile(t, replHookDir, "hook.go", `package replhook

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("replhook-v2")
}
`)
	out5 := buildAndRun("replhook-v2")
	assert.Contains(t, out5, "replhook-v2")
	assert.NotContains(t, out5, "replhook-v1")
}

func TestBareToolexecErrorPathsCoverAndIgnore(t *testing.T) {
	t.Parallel()

	otelcPath := bareOtelcPath(t)
	pkgReplace := barePkgReplace(t)
	baseEnv := preparedBuildBaseEnvironment()

	t.Run("missing OTELC_RULES fails non-zero", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", "module example.com/bare-missing-rules\n\ngo 1.25.0\n")
		writeTestFile(t, appDir, "main.go", "package main\n\nfunc main() {}\n")
		goCache := filepath.Join(t.TempDir(), "gocache")
		bin := appBinary(t.TempDir())
		env := bareEnv(baseEnv, goCache,
			util.EnvOtelcExperimentalBare+"=1",
			"OTELC_RULES=/does/not/exist.yml",
		)
		res, err := runBareGo(t.Context(), appDir, env, "build", bareToolexecFlag(otelcPath), "-o", bin, ".")
		require.Error(t, err, "build must fail when OTELC_RULES points to a missing file")
		assert.Contains(t, res.stdout+res.stderr, "does/not/exist.yml")
		assertNoOtelcBuildDir(t, appDir)
	})

	t.Run("rule adding import absent from importcfg fails fast", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", "module example.com/bare-missing-import\n\ngo 1.25.0\n")
		writeTestFile(t, appDir, filepath.Join("extra", "extra.go"), "package extra\n\nfunc Note() {}\n")
		writeTestFile(t, appDir, filepath.Join("dep", "dep.go"), `package dep

import "strings"

func Work() string {
	return strings.ToUpper("work")
}
`)
		writeTestFile(t, appDir, "main.go", `package main

import (
	"fmt"

	"example.com/bare-missing-import/dep"
)

func main() {
	fmt.Println(dep.Work())
}
`)
		writeTestFile(t, appDir, "rules.yml", `missing_import_rule:
  target: example.com/bare-missing-import/dep
  where:
    function_call: strings.ToUpper
  do:
    - wrap_call:
        replace: '(func() string { extra.Note(); return {{ . }} })()'
  imports:
    extra: example.com/bare-missing-import/extra
`)
		goCache := filepath.Join(t.TempDir(), "gocache")
		bin := appBinary(t.TempDir())
		env := bareEnv(baseEnv, goCache, util.EnvOtelcExperimentalBare+"=1", "OTELC_RULES=rules.yml")
		res, err := runBareGo(t.Context(), appDir, env, "build", bareToolexecFlag(otelcPath), "-o", bin, ".")
		require.Error(t, err, "build must fail when a rule adds an import absent from importcfg")
		combined := res.stdout + res.stderr
		assert.True(t, strings.Contains(combined, "otelc go") || strings.Contains(combined, "-overlay="),
			"error must mention otelc go or -overlay=:\n%s", combined)
		assertNoOtelcBuildDir(t, appDir)
	})

	t.Run("go test -cover succeeds with bare toolexec", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", fmt.Sprintf(`module example.com/bare-cover

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, pkgReplace))
		writeTestFile(t, appDir, filepath.Join("hooks", "hooks.go"), `package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext, a, b int) {
	_, _, _ = ctx, a, b
	fmt.Println("bare-cover-hook")
}
`)
		writeTestFile(t, appDir, filepath.Join("svc", "svc.go"), `package svc

func Add(a, b int) int {
	return a + b
}
`)
		writeTestFile(t, appDir, filepath.Join("svc", "svc_test.go"), `package svc_test

import (
	"testing"

	_ "example.com/bare-cover/hooks"
	"example.com/bare-cover/svc"
)

func TestAdd(t *testing.T) {
	if got := svc.Add(2, 3); got != 5 {
		t.Fatalf("got %d, want 5", got)
	}
}
`)
		writeTestFile(t, appDir, "rules.yml", `cover_hook:
  target: example.com/bare-cover/svc
  where:
    func: Add
  do:
    - inject_hooks:
        before: Before
        path: example.com/bare-cover/hooks
`)
		goCache := filepath.Join(t.TempDir(), "gocache")
		env := bareEnv(baseEnv, goCache, util.EnvOtelcExperimentalBare+"=1", "OTELC_RULES=rules.yml")
		res, err := runBareGo(
			t.Context(), appDir, env, "test", "-cover", "-v", "-count=1", bareToolexecFlag(otelcPath), "./svc",
		)
		require.NoError(t, err, "go test -cover failed:\nstdout:\n%s\nstderr:\n%s", res.stdout, res.stderr)
		assert.Contains(t, res.stdout, "bare-cover-hook")
		assert.Contains(t, res.stdout, "coverage:")
		assertNoOtelcBuildDir(t, appDir)
	})

	t.Run("cross-package otelc:ignore works on cold and warm GOCACHE", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", fmt.Sprintf(`module example.com/bare-ignore

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, pkgReplace))
		writeTestFile(t, appDir, filepath.Join("hooks", "hooks.go"), `package hooks

import (
	"fmt"

	"go.opentelemetry.io/otelc/pkg/hook"
)

func Before(ctx hook.HookContext) {
	_ = ctx
	fmt.Println("dep-hook-ran")
}
`)
		writeTestFile(t, appDir, filepath.Join("dep", "dep.go"), `package dep

func Work() string {
	return "ok"
}
`)
		writeTestFile(t, appDir, filepath.Join("caller", "caller.go"), `package caller

import "example.com/bare-ignore/dep"

func Normal() string {
	return dep.Work()
}

//otelc:ignore
func Ignored() string {
	return dep.Work()
}
`)
		writeTestFile(t, appDir, "main.go", `package main

import (
	"fmt"

	"example.com/bare-ignore/caller"
	_ "example.com/bare-ignore/hooks"
)

func main() {
	fmt.Println("normal=" + caller.Normal())
	fmt.Println("ignored=" + caller.Ignored())
}
`)
		writeTestFile(t, appDir, "rules.yml", `dep_hook:
  target: example.com/bare-ignore/dep
  where:
    func: Work
  do:
    - inject_hooks:
        before: Before
        path: example.com/bare-ignore/hooks
`)
		goCache := filepath.Join(t.TempDir(), "gocache")
		env := bareEnv(baseEnv, goCache, util.EnvOtelcExperimentalBare+"=1", "OTELC_RULES=rules.yml")

		for _, phase := range []string{"cold", "warm"} {
			bin := appBinary(filepath.Join(t.TempDir(), phase))
			require.NoError(t, os.MkdirAll(filepath.Dir(bin), 0o755))
			res, err := runBareGo(t.Context(), appDir, env, "build", bareToolexecFlag(otelcPath), "-o", bin, ".")
			require.NoError(t, err, "%s build failed:\nstdout:\n%s\nstderr:\n%s", phase, res.stdout, res.stderr)
			assert.Empty(t, res.stderr, "%s stderr must be empty", phase)
			assertNoOtelcBuildDir(t, appDir)

			runOut, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
			require.NoError(t, runErr, "%s run failed:\n%s", phase, runOut)
			assert.Equal(t, "dep-hook-ran\nnormal=ok\nignored=ok\n", strings.ReplaceAll(string(runOut), "\r\n", "\n"),
				"%s build must fire hook once (for Normal) and suppress it for Ignored", phase)
		}
	})

	t.Run("unmatched rule with absent hook module does not fail build", func(t *testing.T) {
		t.Parallel()

		appDir := t.TempDir()
		writeTestFile(t, appDir, "go.mod", `module example.com/bare-unmatched-hook

go 1.25.0

require example.com/absent-hook-mod v1.2.3
`)
		writeTestFile(t, appDir, "main.go", `package main

import "fmt"

func main() {
	fmt.Println("unrelated-ok")
}
`)
		writeTestFile(t, appDir, "rules.yml", `unmatched_absent_hook:
  target: example.com/other/pkg
  where:
    func: Work
  do:
    - inject_hooks:
        before: Before
        path: example.com/absent-hook-mod/hook
`)
		goCache := filepath.Join(t.TempDir(), "gocache")
		emptyModCache := filepath.Join(t.TempDir(), "empty-modcache")
		bin := appBinary(t.TempDir())
		env := bareEnv(baseEnv, goCache,
			util.EnvOtelcExperimentalBare+"=1",
			"OTELC_RULES=rules.yml",
			"GOMODCACHE="+emptyModCache,
		)
		res, err := runBareGo(t.Context(), appDir, env, "build", bareToolexecFlag(otelcPath), "-o", bin, ".")
		require.NoError(
			t,
			err,
			"build must succeed when unmatched rule references absent hook module:\nstdout:\n%s\nstderr:\n%s",
			res.stdout,
			res.stderr,
		)
		assert.Empty(t, res.stderr)
		assertNoOtelcBuildDir(t, appDir)

		runOut, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
		require.NoError(t, runErr, "running built binary failed:\n%s", runOut)
		assert.Contains(t, string(runOut), "unrelated-ok")
	})
}

func setupBareMultiRuleApp(tb testing.TB, pkgReplace string) string {
	tb.Helper()
	appDir := tb.TempDir()
	writeBareFile(tb, appDir, "go.mod", fmt.Sprintf(`module example.com/bare-bench

go 1.25.0

require (
	example.com/bare-bench-inst v0.0.0
	go.opentelemetry.io/otelc/pkg v0.0.0
)

replace (
	example.com/bare-bench-inst => ./inst
	go.opentelemetry.io/otelc/pkg => %s
)
`, pkgReplace))
	writeBareFile(tb, appDir, filepath.Join("inst", "go.mod"), fmt.Sprintf(`module example.com/bare-bench-inst

go 1.25.0

require go.opentelemetry.io/otelc/pkg v0.0.0

replace go.opentelemetry.io/otelc/pkg => %s
`, pkgReplace))
	writeBareFile(tb, appDir, filepath.Join("inst", "hooks.go"), `package benchinst

import "go.opentelemetry.io/otelc/pkg/hook"

func Before(ctx hook.HookContext) {
	_ = ctx
}
`)
	for i := range 10 {
		ruleFile := filepath.Join("inst", fmt.Sprintf("rule%02d.otelc.yml", i))
		writeBareFile(tb, appDir, ruleFile, fmt.Sprintf(`bench_rule_%02d:
  target: example.com/bare-bench/pkg%02d
  where:
    func: Work
  do:
    - inject_hooks:
        before: Before
        path: example.com/bare-bench-inst
`, i, i))
		writeBareFile(tb, appDir, filepath.Join(fmt.Sprintf("pkg%02d", i), "pkg.go"), fmt.Sprintf(`package pkg%02d

func Work() int {
	return %d
}
`, i, i))
	}
	writeBareFile(tb, appDir, "otel.instrumentation.go", `//go:build tools

package main

import _ "example.com/bare-bench-inst"
`)
	var mainImports, mainCalls strings.Builder
	for i := range 10 {
		fmt.Fprintf(&mainImports, "\t\"example.com/bare-bench/pkg%02d\"\n", i)
		fmt.Fprintf(&mainCalls, "\tsum += pkg%02d.Work()\n", i)
	}
	writeBareFile(tb, appDir, "main.go", fmt.Sprintf(`package main

import (
	"fmt"

	_ "example.com/bare-bench-inst"
%s)

func main() {
	sum := 0
%s	fmt.Println(sum)
}
`, mainImports.String(), mainCalls.String()))
	return appDir
}

func TestBareToolexecZeroGoSubprocessesAndWarmCache(t *testing.T) {
	t.Parallel()

	otelcPath := bareOtelcPath(t)
	pkgReplace := barePkgReplace(t)
	baseEnv := preparedBuildBaseEnvironment()
	appDir := setupBareMultiRuleApp(t, pkgReplace)

	t.Run("V=full spawns zero go subprocesses", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("shell shim check runs on Unix platforms")
		}

		toolDirBytes, err := exec.CommandContext(t.Context(), "go", "env", "GOTOOLDIR").Output()
		require.NoError(t, err)
		compileTool := filepath.Join(strings.TrimSpace(string(toolDirBytes)), "compile")

		fakeGoDir := t.TempDir()
		fakeGoPath := filepath.Join(fakeGoDir, "go")
		require.NoError(t, os.WriteFile(
			fakeGoPath,
			[]byte("#!/bin/sh\necho \"UNEXPECTED GO SUBPROCESS\" >&2\nexit 99\n"),
			0o755,
		))

		cmd := exec.CommandContext(t.Context(), otelcPath, "toolexec", compileTool, "-V=full")
		cmd.Dir = appDir
		cmd.Env = bareEnv(
			baseEnv,
			filepath.Join(t.TempDir(), "gocache"),
			util.EnvOtelcExperimentalBare+"=1",
			"PATH="+fakeGoDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err = cmd.Run()
		require.NoError(t, err, "-V=full failed:\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
		assert.Contains(t, stdout.String(), "otelc@")
		assert.NotContains(t, stderr.String(), "UNEXPECTED GO SUBPROCESS")
	})

	t.Run("full cold bare build spawns zero go subprocesses including unsafe rule import", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("shell shim check runs on Unix platforms")
		}

		realGo, err := exec.LookPath("go")
		require.NoError(t, err)
		realGo, err = filepath.Abs(realGo)
		require.NoError(t, err)

		coldAppDir := t.TempDir()
		writeTestFile(t, coldAppDir, "go.mod", "module example.com/bare-cold-zero-go\n\ngo 1.25.0\n")
		writeTestFile(t, coldAppDir, "main.go", `package main

import "fmt"

func work() {
	fmt.Println("work-ran")
}

func main() {
	work()
}
`)
		writeTestFile(t, coldAppDir, "rules.yml", `unsafe_import_rule:
  target: main
  where:
    func: work
  do:
    - inject_code:
        imports:
          _: unsafe
          fmt: fmt
        raw: fmt.Println("unsafe-rule-ran")
`)

		fakeGoDir := t.TempDir()
		fakeGoPath := filepath.Join(fakeGoDir, "go")
		require.NoError(t, os.WriteFile(
			fakeGoPath,
			[]byte("#!/bin/sh\necho \"UNEXPECTED GO SUBPROCESS\" >&2\nexit 99\n"),
			0o755,
		))

		goCache := filepath.Join(t.TempDir(), "gocache")
		bin := appBinary(t.TempDir())
		cmd := exec.CommandContext(
			t.Context(), realGo, "build", bareToolexecFlag(otelcPath), "-o", bin, ".",
		)
		cmd.Dir = coldAppDir
		cmd.Env = bareEnv(
			baseEnv,
			goCache,
			util.EnvOtelcExperimentalBare+"=1",
			"OTELC_RULES=rules.yml",
			"PATH="+fakeGoDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err = cmd.Run()
		require.NoError(t, err, "full cold bare build failed:\nstdout:\n%s\nstderr:\n%s",
			stdout.String(), stderr.String())
		assert.Empty(t, stderr.String(), "bare cold build must spawn zero go subprocesses and emit no stderr")
		assertNoOtelcBuildDir(t, coldAppDir)

		runOut, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
		require.NoError(t, runErr, "running built binary failed:\n%s", runOut)
		assert.Contains(t, string(runOut), "unsafe-rule-ran")
		assert.Contains(t, string(runOut), "work-ran")
	})

	t.Run("warm bare build hits GOCACHE with zero compile or link invocations", func(t *testing.T) {
		t.Parallel()
		bareBin := appBinary(filepath.Join(t.TempDir(), "bare"))
		require.NoError(t, os.MkdirAll(filepath.Dir(bareBin), 0o755))

		bareCache := filepath.Join(t.TempDir(), "bare-cache")
		bareModeEnv := bareEnv(baseEnv, bareCache, util.EnvOtelcExperimentalBare+"=1")

		res, err := runBareGo(
			t.Context(), appDir, bareModeEnv,
			"build", bareToolexecFlag(otelcPath), "-o", bareBin, ".",
		)
		require.NoError(t, err, "cold bare build failed:\n%s", res.stderr)
		assert.Empty(t, res.stderr)
		assertNoOtelcBuildDir(t, appDir)

		warmRes, err := runBareGo(
			t.Context(), appDir, bareModeEnv,
			"build", "-x", bareToolexecFlag(otelcPath), "-o", bareBin, ".",
		)
		require.NoError(t, err, "warm bare build failed:\n%s", warmRes.stderr)
		assertNoOtelcBuildDir(t, appDir)
		for line := range strings.SplitSeq(warmRes.stderr, "\n") {
			if strings.Contains(line, " -V=full") {
				continue
			}
			assert.NotContains(t, line, " toolexec ", "warm build must not run compile or link actions: %s", line)
		}
	})
}

func BenchmarkBareToolexecWarmBuild(b *testing.B) {
	otelcPath := bareOtelcPath(b)
	pkgReplace := barePkgReplace(b)
	baseEnv := preparedBuildBaseEnvironment()
	appDir := setupBareMultiRuleApp(b, pkgReplace)

	plainBin := appBinary(filepath.Join(b.TempDir(), "plain"))
	prepBin := appBinary(filepath.Join(b.TempDir(), "prep"))
	bareBin := appBinary(filepath.Join(b.TempDir(), "bare"))
	for _, bin := range []string{plainBin, prepBin, bareBin} {
		require.NoError(b, os.MkdirAll(filepath.Dir(bin), 0o755))
	}

	plainEnv := bareEnv(baseEnv, filepath.Join(b.TempDir(), "plain-cache"))
	bareModeEnv := bareEnv(baseEnv, filepath.Join(b.TempDir(), "bare-cache"), util.EnvOtelcExperimentalBare+"=1")

	res, err := runBareGo(b.Context(), appDir, plainEnv, "build", "-o", plainBin, ".")
	require.NoError(b, err, "plain warmup failed:\n%s", res.stderr)
	res, err = runBareGo(b.Context(), appDir, bareModeEnv, "build", bareToolexecFlag(otelcPath), "-o", bareBin, ".")
	require.NoError(b, err, "bare warmup failed:\n%s", res.stderr)
	assertNoOtelcBuildDir(b, appDir)

	prepAppDir := b.TempDir()
	require.NoError(b, os.CopyFS(prepAppDir, os.DirFS(appDir)))
	prepEnv := bareEnv(baseEnv, filepath.Join(b.TempDir(), "prep-cache"))
	setupCmd := exec.CommandContext(b.Context(), otelcPath, "setup", ".")
	setupCmd.Dir = prepAppDir
	setupCmd.Env = prepEnv
	setupOut, setupErr := setupCmd.CombinedOutput()
	require.NoError(b, setupErr, "prepared setup failed:\n%s", setupOut)
	res, err = runBareGo(b.Context(), prepAppDir, prepEnv, "build", bareToolexecFlag(otelcPath), "-o", prepBin, ".")
	require.NoError(b, err, "prepared warmup failed:\n%s", res.stderr)

	benchCase := func(b *testing.B, dir string, env []string, args ...string) {
		var samples []time.Duration
		for b.Loop() {
			start := time.Now()
			out, runErr := runBareGo(b.Context(), dir, env, args...)
			samples = append(samples, time.Since(start))
			require.NoError(b, runErr, "warm build failed:\n%s", out.stderr)
		}
		if len(samples) > 0 {
			b.ReportMetric(float64(percentileDuration(samples, 0.50).Microseconds())/1000.0, "p50-ms")
			b.ReportMetric(float64(percentileDuration(samples, 0.95).Microseconds())/1000.0, "p95-ms")
		}
	}

	b.Run("plain", func(b *testing.B) {
		benchCase(b, appDir, plainEnv, "build", "-o", plainBin, ".")
	})
	b.Run("prepared", func(b *testing.B) {
		benchCase(b, prepAppDir, prepEnv, "build", bareToolexecFlag(otelcPath), "-o", prepBin, ".")
	})
	b.Run("bare", func(b *testing.B) {
		benchCase(b, appDir, bareModeEnv, "build", bareToolexecFlag(otelcPath), "-o", bareBin, ".")
	})
}
