// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package test

import (
	"archive/zip"
	"encoding/json"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/test/testutil"
)

func TestOverlayResolvesRuleAddedImportsWithoutNestedGoList(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	appDir := t.TempDir()
	writeSessionFixture(t, appDir)

	workDir := t.TempDir()
	bin := appBinary(workDir)
	env := append(preparedBuildBaseEnvironment(),
		"GOWORK=off",
		"GOCACHE="+filepath.Join(t.TempDir(), "gocache"),
		"OTELC_RULES=rules.yml",
		"OTELC_STATS=1",
	)
	cmd := exec.CommandContext(t.Context(), otelcPath, "--work-dir", workDir, "go", "build", "-o", bin, ".")
	cmd.Dir = appDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "otelc go build failed:\n%s", out)

	runOut, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, err, "%s", runOut)
	assert.Contains(t, string(runOut), "extra: note called")
	assert.Contains(t, string(runOut), "session: WORK")

	debugLog, err := os.ReadFile(filepath.Join(workDir, ".otelc-build", "debug.log"))
	require.NoError(t, err)
	hits, calls := linkResolutionStats(t, workDir)
	assert.Zero(t, calls, "overlay must avoid nested go list -export at link:\n%s", debugLog)
	assert.Zero(t, hits, "overlay must avoid link recovery memo hits:\n%s", debugLog)
	assert.Contains(t, string(debugLog), "resolve_phase=link candidates=0 memo_hits=0 go_list_calls=0",
		"overlay must supply all rule-added imports directly to cmd/go:\n%s", debugLog)
	assert.FileExists(t, filepath.Join(workDir, ".otelc-build", "overlay.json"))
}

func TestOverlayFileListBuildWithRuleAddedImports(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	appDir := t.TempDir()
	writeSessionFixture(t, appDir)
	writeTestFile(t, appDir, "rules.yml", `main_wrap_call:
  target: main
  where:
    function_call: example.com/session/dep.Work
  do:
    - wrap_call:
        replace: '(func() string { extra.Note(); return {{ . }} })()'
  imports:
    extra: example.com/session/extra
dep_wrap_call:
  target: example.com/session/dep
  where:
    function_call: strings.ToUpper
  do:
    - wrap_call:
        replace: '(func() string { extra.Note(); return {{ . }} })()'
  imports:
    extra: example.com/session/extra
`)

	workDir := t.TempDir()
	bin := appBinary(workDir)
	env := append(preparedBuildBaseEnvironment(),
		"GOWORK=off",
		"GOCACHE="+filepath.Join(t.TempDir(), "gocache"),
		"OTELC_RULES=rules.yml",
		"OTELC_STATS=1",
	)
	cmd := exec.CommandContext(t.Context(), otelcPath, "--work-dir", workDir, "go", "build", "-o", bin, "main.go")
	cmd.Dir = appDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "otelc go build main.go failed:\n%s", out)

	runOut, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, err, "%s", runOut)
	assert.Equal(t, 2, strings.Count(string(runOut), "extra: note called"), string(runOut))
}

func TestOverlayNonMainTestWithRuleAddedImports(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	appDir := t.TempDir()
	writeSessionFixture(t, appDir)
	writeTestFile(t, appDir, filepath.Join("dep", "dep_test.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package dep

import "testing"

func TestWork(t *testing.T) {
	if got := Work(); got != "WORK" {
		t.Fatalf("got %q, want WORK", got)
	}
}
`)
	writeTestFile(t, appDir, filepath.Join("dep", "dep_ext_test.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package dep_test

import (
	"strings"
	"testing"

	"example.com/session/dep"
)

func TestExternal(t *testing.T) {
	if got := strings.ToUpper(dep.Work()); got != "WORK" {
		t.Fatalf("got %q, want WORK", got)
	}
}
`)
	writeTestFile(t, appDir, "rules.yml", `dep_wrap_call:
  target: example.com/session/dep
  where:
    function_call: strings.ToUpper
  do:
    - wrap_call:
        replace: '(func() string { extra.Note(); return {{ . }} })()'
  imports:
    extra: example.com/session/extra
dep_ext_wrap_call:
  target: example.com/session/dep_test
  where:
    function_call: strings.ToUpper
  do:
    - wrap_call:
        replace: '(func() string { extra.Note(); return {{ . }} })()'
  imports:
    extra: example.com/session/extra
`)

	workDir := t.TempDir()
	env := append(preparedBuildBaseEnvironment(),
		"GOWORK=off",
		"GOCACHE="+filepath.Join(t.TempDir(), "gocache"),
		"OTELC_RULES=rules.yml",
		"OTELC_STATS=1",
	)
	cmd := exec.CommandContext(t.Context(), otelcPath, "--work-dir", workDir, "go", "test", "-count=1", "-v", "./dep")
	cmd.Dir = appDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "otelc go test ./dep failed:\n%s", out)
	assert.Contains(t, string(out), "--- PASS: TestWork")
	assert.Contains(t, string(out), "--- PASS: TestExternal")
	assert.Contains(t, string(out), "extra: note called")
}

func TestOverlayComposesWithUserOverlay(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	appDir := t.TempDir()
	writeSessionFixture(t, appDir)
	writeTestFile(t, appDir, filepath.Join("overrides", "dep.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package dep

import "strings"

func Work() string {
	return strings.ToUpper("overlaid")
}
`)
	overlayBytes, err := json.Marshal(struct {
		Replace map[string]string `json:"Replace"`
	}{
		Replace: map[string]string{
			filepath.Join("dep", "dep.go"): filepath.Join("overrides", "dep.go"),
		},
	})
	require.NoError(t, err)
	writeTestFile(t, appDir, "user.overlay.json", string(overlayBytes))

	workDir := t.TempDir()
	bin := appBinary(workDir)
	env := append(preparedBuildBaseEnvironment(),
		"GOWORK=off",
		"GOCACHE="+filepath.Join(t.TempDir(), "gocache"),
		"OTELC_RULES=rules.yml",
	)
	cmd := exec.CommandContext(t.Context(), otelcPath, "--work-dir", workDir,
		"go", "build", "-overlay=user.overlay.json", "-o", bin, ".")
	cmd.Dir = appDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "otelc go build -overlay failed:\n%s", out)

	runOut, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, err, "%s", runOut)
	assert.Contains(t, string(runOut), "extra: note called")
	assert.Contains(t, string(runOut), "session: OVERLAID")
}

func TestOverlayUnlockedBuildWithRuleAddedImports(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	appDir := t.TempDir()
	writeSessionFixture(t, appDir)

	workDir := t.TempDir()
	bin := appBinary(workDir)
	env := append(preparedBuildBaseEnvironment(),
		"GOWORK=off",
		"GOCACHE="+filepath.Join(t.TempDir(), "gocache"),
		"OTELC_RULES=rules.yml",
		"OTELC_UNLOCKED_COMPILE=1",
	)
	cmd := exec.CommandContext(t.Context(), otelcPath, "--work-dir", workDir, "go", "build", "-o", bin, ".")
	cmd.Dir = appDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "unlocked otelc go build failed:\n%s", out)

	runOut, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, err, "%s", runOut)
	assert.Contains(t, string(runOut), "extra: note called")
	assert.Contains(t, string(runOut), "session: WORK")
}

func TestOverlayRejectsModCacheAddedImportAndAllowsExistingAlias(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	proxyDir := t.TempDir()
	verDir := filepath.Join(proxyDir, "example.com", "cacheddep", "@v")
	writeTestFile(t, verDir, "v1.0.0.info", `{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}`)
	modFileContent := "module example.com/cacheddep\n\ngo 1.25.0\n"
	writeTestFile(t, verDir, "v1.0.0.mod", modFileContent)
	writeModuleZip(t, filepath.Join(verDir, "v1.0.0.zip"), "example.com/cacheddep@v1.0.0", map[string]string{
		"go.mod": modFileContent,
		"dep.go": `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package cacheddep

import "strings"

func Work() string {
	return strings.ToUpper("cached")
}
`,
	})

	modCache := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(modCache, func(path string, _ fs.DirEntry, walkErr error) error {
			if walkErr == nil {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
	appDir := t.TempDir()
	writeTestFile(t, appDir, "go.mod", `module example.com/modcacheapp

go 1.25.0

require example.com/cacheddep v1.0.0
`)
	writeTestFile(t, appDir, "main.go", `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"example.com/cacheddep"
)

func main() {
	fmt.Println(cacheddep.Work())
}
`)

	proxyPath := filepath.ToSlash(proxyDir)
	if !strings.HasPrefix(proxyPath, "/") {
		proxyPath = "/" + proxyPath
	}
	proxyURL := (&url.URL{Scheme: "file", Path: proxyPath}).String()
	tidyCmd := exec.CommandContext(t.Context(), "go", "mod", "tidy")
	tidyCmd.Dir = appDir
	tidyCmd.Env = append(preparedBuildBaseEnvironment(),
		"GOWORK=off",
		"GOPROXY="+proxyURL,
		"GOSUMDB=off",
		"GOMODCACHE="+modCache,
	)
	tidyOut, err := tidyCmd.CombinedOutput()
	require.NoError(t, err, "go mod tidy against local proxy failed:\n%s", tidyOut)

	baseEnv := append(preparedBuildBaseEnvironment(),
		"GOWORK=off",
		"GOPROXY=off",
		"GOSUMDB=off",
		"GOMODCACHE="+modCache,
		"GOCACHE="+filepath.Join(t.TempDir(), "gocache"),
	)

	t.Run("rejects new import on GOMODCACHE package", func(t *testing.T) {
		t.Parallel()
		writeTestFile(t, appDir, "reject.yml", `add_fmt_to_cached:
  target: example.com/cacheddep
  where:
    func: Work
  do:
    - inject_code:
        raw: '_ = f.Sprint("x")'
  imports:
    f: fmt
`)
		workDir := t.TempDir()
		bin := appBinary(workDir)
		cmd := exec.CommandContext(
			t.Context(),
			otelcPath,
			"--work-dir",
			workDir,
			"go",
			"build",
			"-mod=readonly",
			"-o",
			bin,
			".",
		)
		cmd.Dir = appDir
		cmd.Env = append(append([]string{}, baseEnv...), "OTELC_RULES=reject.yml")
		out, buildErr := cmd.CombinedOutput()
		require.Error(t, buildErr, "expected GOMODCACHE added import to fail:\n%s", out)
		assert.Contains(t, string(out), "add_fmt_to_cached")
		assert.Contains(t, string(out), "fmt")
		assert.Contains(t, string(out), "example.com/cacheddep")
		assert.Contains(t, string(out), "//go:linkname")
	})

	t.Run("allows extra alias for existing import on GOMODCACHE package", func(t *testing.T) {
		t.Parallel()
		writeTestFile(t, appDir, "alias.yml", `alias_strings_in_cached:
  target: example.com/cacheddep
  where:
    func: Work
  do:
    - inject_code:
        raw: '_ = s2.ToLower("X")'
  imports:
    s2: strings
`)
		workDir := t.TempDir()
		bin := appBinary(workDir)
		cmd := exec.CommandContext(
			t.Context(),
			otelcPath,
			"--work-dir",
			workDir,
			"go",
			"build",
			"-mod=readonly",
			"-o",
			bin,
			".",
		)
		cmd.Dir = appDir
		cmd.Env = append(append([]string{}, baseEnv...), "OTELC_RULES=alias.yml")
		out, buildErr := cmd.CombinedOutput()
		require.NoError(t, buildErr, "existing import alias on GOMODCACHE package must succeed:\n%s", out)

		runOut, runErr := exec.CommandContext(t.Context(), bin).CombinedOutput()
		require.NoError(t, runErr, "%s", runOut)
		assert.Contains(t, string(runOut), "CACHED")
	})
}

func TestOverlayWithChangeDirAndGOFLAGSOverlay(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	parentDir := t.TempDir()
	appDir := filepath.Join(parentDir, "app")
	writeSessionFixture(t, appDir)

	writeTestFile(t, appDir, filepath.Join("overrides", "dep.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package dep

import "strings"

func Work() string {
	return strings.ToUpper("from-goflags-overlay")
}
`)
	overlayBytes, err := json.Marshal(struct {
		Replace map[string]string `json:"Replace"`
	}{
		Replace: map[string]string{
			filepath.Join("dep", "dep.go"): filepath.Join("overrides", "dep.go"),
		},
	})
	require.NoError(t, err)
	writeTestFile(t, appDir, "user.overlay.json", string(overlayBytes))

	workDir := t.TempDir()
	bin := appBinary(workDir)
	env := append(preparedBuildBaseEnvironment(),
		"GOWORK=off",
		"GOCACHE="+filepath.Join(parentDir, "gocache"),
		"GOFLAGS=-overlay=user.overlay.json",
		"OTELC_RULES="+filepath.Join(appDir, "rules.yml"),
		"OTELC_STATS=1",
	)

	cmd := exec.CommandContext(
		t.Context(),
		otelcPath,
		"--work-dir", workDir,
		"go", "build", "-C", appDir, "-o", bin, ".",
	)
	cmd.Dir = parentDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "otelc go build -C with GOFLAGS=-overlay failed:\n%s", out)

	runOut, err := exec.CommandContext(t.Context(), bin).CombinedOutput()
	require.NoError(t, err, "binary failed:\n%s", runOut)
	assert.Contains(t, string(runOut), "extra: note called")
	assert.Contains(t, string(runOut), "session: FROM-GOFLAGS-OVERLAY")

	hits, calls := linkResolutionStats(t, workDir)
	assert.Zero(t, calls)
	assert.Zero(t, hits)
}

func TestOverlayMultiMainAndExternalTestAndStaleCleanup(t *testing.T) {
	t.Parallel()

	otelcPath, err := testutil.OtelcPath()
	require.NoError(t, err)
	otelcPath, err = filepath.Abs(otelcPath)
	require.NoError(t, err)

	appDir := t.TempDir()

	writeTestFile(t, appDir, filepath.Join("extra", "go.mod"), "module example.com/multimain/extra\n\ngo 1.25.0\n")
	writeTestFile(t, appDir, filepath.Join("extra", "extra.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package extra

import "fmt"

func Note(tag string) {
	fmt.Println("extra:" + tag)
}
`)
	writeTestFile(t, appDir, filepath.Join("cmd", "a", "main.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"strings"

	"example.com/multimain/extra"
)

func main() {
	extra.Note("direct-a")
	fmt.Println(strings.ToUpper("a"))
}
`)
	writeTestFile(t, appDir, filepath.Join("cmd", "b", "main.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"strings"
)

func main() {
	fmt.Println(strings.ToUpper("b"))
}
`)
	writeTestFile(t, appDir, filepath.Join("extpkg", "extpkg.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package extpkg

func Hello() string { return "hello" }
`)
	writeTestFile(t, appDir, filepath.Join("extpkg", "extpkg_test.go"), `// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package extpkg_test

import (
	"strings"
	"testing"

	"example.com/multimain/extpkg"
)

func TestExt(t *testing.T) {
	if got := strings.ToUpper(extpkg.Hello()); got != "HELLO" {
		t.Fatalf("got %q", got)
	}
}
`)
	writeTestFile(t, appDir, "go.mod", `module example.com/multimain

go 1.25.0

require example.com/multimain/extra v0.0.0

replace example.com/multimain/extra => ./extra
`)
	writeTestFile(t, appDir, "rules.yml", `main_wrap:
  target: main
  where:
    function_call: strings.ToUpper
  do:
    - wrap_call:
        replace: '(func() string { ex.Note("wrapped"); return {{ . }} })()'
  imports:
    ex: example.com/multimain/extra
ext_test_wrap:
  target: example.com/multimain/extpkg_test
  where:
    function_call: strings.ToUpper
  do:
    - wrap_call:
        replace: '(func() string { ex.Note("exttest"); return {{ . }} })()'
  imports:
    ex: example.com/multimain/extra
`)
	writeTestFile(t, appDir, "empty.yml", "{}\n")

	workDir := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.MkdirAll(outDir, 0o750))
	goCache := filepath.Join(t.TempDir(), "gocache")

	envWithRules := append(preparedBuildBaseEnvironment(),
		"GOWORK=off",
		"GOCACHE="+goCache,
		"OTELC_RULES=rules.yml",
		"OTELC_STATS=1",
	)

	buildCmd := exec.CommandContext(
		t.Context(),
		otelcPath,
		"--work-dir", workDir,
		"go", "build", "-o", outDir+string(os.PathSeparator), "./cmd/a", "./cmd/b",
	)
	buildCmd.Dir = appDir
	buildCmd.Env = envWithRules
	out, err := buildCmd.CombinedOutput()
	require.NoError(t, err, "multi-main otelc go build failed:\n%s", out)

	overlayPath := filepath.Join(workDir, ".otelc-build", "overlay.json")
	assert.FileExists(t, overlayPath)
	for _, tc := range []struct {
		bin  string
		want []string
	}{
		{bin: filepath.Join(outDir, "a"), want: []string{"extra:direct-a", "extra:wrapped", "A"}},
		{bin: filepath.Join(outDir, "b"), want: []string{"extra:wrapped", "B"}},
	} {
		runOut, runErr := exec.CommandContext(t.Context(), tc.bin).CombinedOutput()
		require.NoError(t, runErr, "%s failed:\n%s", tc.bin, runOut)
		for _, w := range tc.want {
			assert.Contains(t, string(runOut), w)
		}
	}

	testCmd := exec.CommandContext(
		t.Context(),
		otelcPath,
		"--work-dir", workDir,
		"go", "test", "-count=1", "-v", "./extpkg",
	)
	testCmd.Dir = appDir
	testCmd.Env = envWithRules
	testOut, err := testCmd.CombinedOutput()
	require.NoError(t, err, "external _test package otelc go test failed:\n%s", testOut)
	assert.Contains(t, string(testOut), "extra:exttest")

	hits, calls := linkResolutionStats(t, workDir)
	assert.Zero(t, calls)
	assert.Zero(t, hits)

	envNoRules := append(preparedBuildBaseEnvironment(),
		"GOWORK=off",
		"GOCACHE="+goCache,
		"OTELC_RULES=empty.yml",
	)
	cleanCmd := exec.CommandContext(
		t.Context(),
		otelcPath,
		"--work-dir", workDir,
		"go", "build", "-o", filepath.Join(outDir, "b-plain"), "./cmd/b",
	)
	cleanCmd.Dir = appDir
	cleanCmd.Env = envNoRules
	cleanOut, err := cleanCmd.CombinedOutput()
	require.NoError(t, err, "stale overlay cleanup build failed:\n%s", cleanOut)
	assert.NoFileExists(t, overlayPath)
}

func writeModuleZip(t *testing.T, zipPath, prefix string, files map[string]string) {
	t.Helper()
	f, err := os.Create(zipPath)
	require.NoError(t, err)
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, createErr := zw.Create(prefix + "/" + name)
		require.NoError(t, createErr)
		_, writeErr := w.Write([]byte(content))
		require.NoError(t, writeErr)
	}
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())
}
