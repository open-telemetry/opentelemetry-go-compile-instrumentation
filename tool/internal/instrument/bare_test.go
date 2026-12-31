// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"go/build"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/compileindex"
	"go.opentelemetry.io/otelc/tool/internal/imports"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	toolruntime "go.opentelemetry.io/otelc/tool/internal/runtime"
	"go.opentelemetry.io/otelc/tool/util"
)

func clearBareEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		util.EnvOtelcExperimentalBare,
		util.EnvOtelcWorkDir,
		util.EnvOtelcInvocationDir,
		util.EnvOtelcBuildServer,
		util.EnvOtelcBuildServerDir,
		util.EnvOtelcBuildServerAuth,
		util.EnvOtelcRules,
		util.EnvOtelcExtraRules,
		util.EnvOtelcDebug,
		"GOENV",
		"GOFLAGS",
		"GOWORK",
		"GOMODCACHE",
		"GOPATH",
		"GOOS",
		"GOARCH",
		"CGO_ENABLED",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("GOENV", "off")
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func TestIsBareModeActive(t *testing.T) {
	t.Run("disabled when experimental flag unset", func(t *testing.T) {
		clearBareEnv(t)
		dir := t.TempDir()
		t.Chdir(dir)
		assert.False(t, IsBareModeActive(""))
		assert.False(t, IsBareModeActive(dir))
	})

	t.Run("disabled when experimental flag is false", func(t *testing.T) {
		clearBareEnv(t)
		t.Setenv(util.EnvOtelcExperimentalBare, "0")
		dir := t.TempDir()
		t.Chdir(dir)
		assert.False(t, IsBareModeActive(dir))
	})

	t.Run("enabled when no prepared artifacts exist", func(t *testing.T) {
		clearBareEnv(t)
		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		dir := t.TempDir()
		t.Chdir(dir)
		assert.True(t, IsBareModeActive(""))
		assert.True(t, IsBareModeActive(dir))
	})

	t.Run("enabled even when empty .otelc-build directory exists", func(t *testing.T) {
		clearBareEnv(t)
		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, util.BuildTempDir), 0o755))
		t.Chdir(dir)
		assert.True(t, IsBareModeActive(""))
		assert.True(t, IsBareModeActive(dir))
	})

	t.Run("disabled when matched.json exists", func(t *testing.T) {
		clearBareEnv(t)
		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, util.BuildTempDir, util.MatchedRuleFile), "[]")
		t.Chdir(dir)
		assert.False(t, IsBareModeActive(""))
		assert.False(t, IsBareModeActive(dir))
	})

	t.Run("disabled when compileindex exists", func(t *testing.T) {
		clearBareEnv(t)
		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, util.BuildTempDir, compileindex.IndexFile), "{}")
		t.Chdir(dir)
		assert.False(t, IsBareModeActive(dir))

		dir2 := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir2, util.BuildTempDir, compileindex.PackagesDir), 0o755))
		assert.False(t, IsBareModeActive(dir2))
	})

	t.Run("disabled when buildserver active for matching dir or unbound", func(t *testing.T) {
		clearBareEnv(t)
		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		dir := t.TempDir()
		invDir := filepath.Join(dir, util.BuildTempDir)
		t.Setenv(util.EnvOtelcBuildServer, "unix:/tmp/otelc.sock")
		assert.False(t, IsBareModeActive(dir))

		t.Setenv(util.EnvOtelcBuildServerDir, invDir)
		assert.False(t, IsBareModeActive(dir))

		t.Setenv(util.EnvOtelcBuildServerDir, filepath.Join(t.TempDir(), util.BuildTempDir))
		assert.True(t, IsBareModeActive(dir))

		t.Setenv(util.EnvOtelcBuildServer, util.OtelcBuildServerOff)
		t.Setenv(util.EnvOtelcBuildServerDir, "")
		assert.True(t, IsBareModeActive(dir))
	})

	t.Run("honors OTELC_INVOCATION_DIR precedence", func(t *testing.T) {
		clearBareEnv(t)
		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		invDir := t.TempDir()
		writeTestFile(t, filepath.Join(invDir, util.MatchedRuleFile), "[]")
		t.Setenv(util.EnvOtelcInvocationDir, invDir)
		assert.False(t, IsBareModeActive(t.TempDir()))
	})
}

func TestBareResolverSingleModuleAndModCacheEscaping(t *testing.T) {
	clearBareEnv(t)
	root := t.TempDir()
	modCache := filepath.Join(root, "modcache")
	appDir := filepath.Join(root, "app")
	localReplDir := filepath.Join(root, "localdep")

	writeTestFile(t, filepath.Join(appDir, "go.mod"), `module example.com/app

go 1.26

require (
	github.com/Azure/go-amqp v1.2.3
	example.com/replaced v1.0.0
	example.com/forked v1.0.0
)

replace (
	example.com/replaced => ../localdep
	example.com/forked v1.0.0 => github.com/ForkOrg/dep v1.5.0
)
`)
	writeTestFile(t, filepath.Join(appDir, "sub", "sub.go"), "package sub\n")
	writeTestFile(t, filepath.Join(localReplDir, "pkg", "pkg.go"), "package pkg\n")
	writeTestFile(
		t,
		filepath.Join(modCache, "github.com", "!azure", "go-amqp@v1.2.3", "conn", "conn.go"),
		"package conn\n",
	)
	writeTestFile(
		t,
		filepath.Join(modCache, "github.com", "!fork!org", "dep@v1.5.0", "hook", "hook.go"),
		"package hook\n",
	)

	t.Setenv("GOMODCACHE", modCache)
	t.Setenv("GOWORK", "off")

	res, err := newBareResolver(appDir)
	require.NoError(t, err)
	assert.Equal(t, []string{"example.com/app"}, res.rootModulePaths)

	dir, modRoot, isCache, err := res.resolvePackageLocation("example.com/app/sub")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(appDir, "sub"), dir)
	assert.Equal(t, appDir, modRoot)
	assert.False(t, isCache)
	assert.Empty(t, res.moduleVersionForPackage("example.com/app/sub"))

	dir, modRoot, isCache, err = res.resolvePackageLocation("github.com/Azure/go-amqp/conn")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(modCache, "github.com", "!azure", "go-amqp@v1.2.3", "conn"), dir)
	assert.Equal(t, filepath.Join(modCache, "github.com", "!azure", "go-amqp@v1.2.3"), modRoot)
	assert.True(t, isCache)
	assert.Equal(t, "v1.2.3", res.moduleVersionForPackage("github.com/Azure/go-amqp/conn"))

	dir, modRoot, isCache, err = res.resolvePackageLocation("example.com/replaced/pkg")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(localReplDir, "pkg"), dir)
	assert.Equal(t, localReplDir, modRoot)
	assert.False(t, isCache)
	assert.Empty(t, res.moduleVersionForPackage("example.com/replaced/pkg"))

	dir, modRoot, isCache, err = res.resolvePackageLocation("example.com/forked/hook")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(modCache, "github.com", "!fork!org", "dep@v1.5.0", "hook"), dir)
	assert.Equal(t, filepath.Join(modCache, "github.com", "!fork!org", "dep@v1.5.0"), modRoot)
	assert.True(t, isCache)
	assert.Equal(t, "v1.5.0", res.moduleVersionForPackage("example.com/forked/hook"))

	_, _, _, err = res.resolvePackageLocation("example.com/missing/pkg")
	require.Error(t, err)
}

func TestBareResolverGoWorkMVSAndReplacePrecedence(t *testing.T) {
	clearBareEnv(t)
	root := t.TempDir()
	modCache := filepath.Join(root, "modcache")
	modA := filepath.Join(root, "modA")
	modB := filepath.Join(root, "modB")
	memberRepl := filepath.Join(root, "member-repl")
	workRepl := filepath.Join(root, "work-repl")

	writeTestFile(t, filepath.Join(root, "go.work"), `go 1.26

use (
	./modA
	./modB
)

replace example.com/shared => ./work-repl
`)
	writeTestFile(t, filepath.Join(modA, "go.mod"), `module example.com/modA

go 1.26

require (
	example.com/dep v1.1.0
	example.com/shared v1.0.0
)

replace example.com/shared v1.0.0 => ../member-repl
`)
	writeTestFile(t, filepath.Join(modB, "go.mod"), `module example.com/modB

go 1.26

require example.com/dep v1.2.0
`)
	writeTestFile(t, filepath.Join(modCache, "example.com", "dep@v1.2.0", "pkg.go"), "package dep\n")
	writeTestFile(t, filepath.Join(memberRepl, "pkg.go"), "package shared\n")
	writeTestFile(t, filepath.Join(workRepl, "pkg.go"), "package shared\n")

	t.Setenv("GOMODCACHE", modCache)

	res, err := newBareResolver(modA)
	require.NoError(t, err)
	assert.Equal(t, []string{"example.com/modA", "example.com/modB"}, res.rootModulePaths)
	assert.Equal(t, "v1.2.0", res.moduleVersionForPackage("example.com/dep"))

	depDir, depModRoot, isCache, err := res.resolvePackageLocation("example.com/dep")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(modCache, "example.com", "dep@v1.2.0"), depDir)
	assert.Equal(t, filepath.Join(modCache, "example.com", "dep@v1.2.0"), depModRoot)
	assert.True(t, isCache)

	sharedDir, sharedModRoot, isCache, err := res.resolvePackageLocation("example.com/shared")
	require.NoError(t, err)
	assert.Equal(t, workRepl, sharedDir)
	assert.Equal(t, workRepl, sharedModRoot)
	assert.False(t, isCache)
	assert.Empty(t, res.moduleVersionForPackage("example.com/shared"))
}

func TestBareResolverModfileAndVendorAndGoEnv(t *testing.T) {
	t.Run("modfile via GOFLAGS", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		modCache := filepath.Join(root, "modcache")
		writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/app\n\ngo 1.26\n")
		writeTestFile(t, filepath.Join(root, "alt.mod"), `module example.com/app

go 1.26

require example.com/altdep/v2 v2.0.0
`)
		writeTestFile(t, filepath.Join(modCache, "example.com", "altdep", "v2@v2.0.0", "a.go"), "package altdep\n")
		t.Setenv("GOMODCACHE", modCache)
		t.Setenv("GOFLAGS", "-modfile=alt.mod -tags=alpha,beta")

		res, err := newBareResolver(root)
		require.NoError(t, err)
		assert.Equal(t, []string{"alpha", "beta"}, res.tags)
		assert.Equal(t, "v2.0.0", res.moduleVersionForPackage("example.com/altdep/v2"))
		dir, _, isCache, err := res.resolvePackageLocation("example.com/altdep/v2")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(modCache, "example.com", "altdep", "v2@v2.0.0"), dir)
		assert.True(t, isCache)
	})

	t.Run("modfile relative replace resolves from modRoot", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		appDir := filepath.Join(root, "app")
		localRepl := filepath.Join(root, "sharedrepl")
		writeTestFile(t, filepath.Join(appDir, "go.mod"), "module example.com/app\n\ngo 1.26\n")
		writeTestFile(t, filepath.Join(appDir, "sub", "alt.mod"), `module example.com/app

go 1.26

require example.com/shared v1.0.0

replace example.com/shared => ../sharedrepl
`)
		writeTestFile(t, filepath.Join(localRepl, "pkg", "pkg.go"), "package pkg\n")
		t.Setenv("GOFLAGS", "-modfile=sub/alt.mod")
		t.Setenv("GOWORK", "off")

		res, err := newBareResolver(appDir)
		require.NoError(t, err)
		dir, modRoot, isCache, err := res.resolvePackageLocation("example.com/shared/pkg")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(localRepl, "pkg"), dir)
		assert.Equal(t, localRepl, modRoot)
		assert.False(t, isCache)
	})

	t.Run("vendor modules.txt resolution and versions", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "go.mod"), `module example.com/app

go 1.26

require (
	example.com/vpkg v1.3.0
	example.com/vlocal v1.0.0
	example.com/vfork v1.0.0
)

replace example.com/vfork => example.com/real v1.4.0
`)
		writeTestFile(t, filepath.Join(root, "vendor", "modules.txt"), `# example.com/vpkg v1.3.0
## explicit; go 1.26
example.com/vpkg/sub
# example.com/vlocal v1.0.0 => ../local
example.com/vlocal/sub
# example.com/vfork v1.0.0 => example.com/real v1.4.0
example.com/vfork/sub
`)
		writeTestFile(t, filepath.Join(root, "vendor", "example.com", "vpkg", "sub", "s.go"), "package sub\n")
		writeTestFile(t, filepath.Join(root, "vendor", "example.com", "vlocal", "sub", "s.go"), "package sub\n")
		writeTestFile(t, filepath.Join(root, "vendor", "example.com", "vfork", "sub", "s.go"), "package sub\n")
		t.Setenv("GOMODCACHE", filepath.Join(root, "empty-modcache"))

		res, err := newBareResolver(root)
		require.NoError(t, err)
		assert.True(t, res.vendorActive)

		dir, modRoot, isCache, err := res.resolvePackageLocation("example.com/vpkg/sub")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(root, "vendor", "example.com", "vpkg", "sub"), dir)
		assert.Equal(t, filepath.Join(root, "vendor", "example.com", "vpkg"), modRoot)
		assert.False(t, isCache)
		assert.Equal(t, "v1.3.0", res.moduleVersionForPackage("example.com/vpkg/sub"))
		assert.Empty(t, res.moduleVersionForPackage("example.com/vlocal/sub"))

		forkDir, forkModRoot, forkIsCache, err := res.resolvePackageLocation("example.com/vfork/sub")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(root, "vendor", "example.com", "vfork", "sub"), forkDir)
		assert.Equal(t, filepath.Join(root, "vendor", "example.com", "vfork"), forkModRoot)
		assert.False(t, forkIsCache)
		assert.Equal(t, "v1.4.0", res.moduleVersionForPackage("example.com/vfork/sub"))
	})

	t.Run("workspace vendor modules.txt resolution", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		modA := filepath.Join(root, "modA")
		writeTestFile(t, filepath.Join(root, "go.work"), "go 1.26\n\nuse ./modA\n")
		writeTestFile(t, filepath.Join(modA, "go.mod"), `module example.com/modA

go 1.26

require example.com/wdep v1.2.0
`)
		writeTestFile(t, filepath.Join(root, "vendor", "modules.txt"), `# example.com/wdep v1.2.0
## explicit; go 1.26
example.com/wdep/sub
`)
		writeTestFile(t, filepath.Join(root, "vendor", "example.com", "wdep", "sub", "s.go"), "package sub\n")
		t.Setenv("GOMODCACHE", filepath.Join(root, "empty-modcache"))

		res, err := newBareResolver(modA)
		require.NoError(t, err)
		assert.True(t, res.vendorActive)

		dir, modRoot, isCache, err := res.resolvePackageLocation("example.com/wdep/sub")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(root, "vendor", "example.com", "wdep", "sub"), dir)
		assert.Equal(t, filepath.Join(root, "vendor", "example.com", "wdep"), modRoot)
		assert.False(t, isCache)
		assert.Equal(t, "v1.2.0", res.moduleVersionForPackage("example.com/wdep/sub"))
	})

	t.Run("GOENV fallback and env precedence", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		goenvPath := filepath.Join(root, "goenv")
		envModCache := filepath.Join(root, "env-modcache")
		writeTestFile(t, goenvPath, strings.Join([]string{
			"GOMODCACHE=" + envModCache,
			"GOOS=linux",
			"GOARCH=amd64",
			"CGO_ENABLED=0",
			"GOFLAGS=-tags=fromgoenv",
		}, "\n")+"\n")
		t.Setenv("GOENV", goenvPath)

		res, err := newBareResolver(root)
		require.NoError(t, err)
		assert.Equal(t, envModCache, res.goModCache)
		assert.Equal(t, "linux", res.goos)
		assert.Equal(t, "amd64", res.goarch)
		assert.False(t, res.cgoEnabled)
		assert.Equal(t, []string{"fromgoenv"}, res.tags)

		t.Setenv("GOOS", "darwin")
		t.Setenv("CGO_ENABLED", "1")
		t.Setenv("GOFLAGS", " ")
		res2, err := newBareResolver(root)
		require.NoError(t, err)
		assert.Equal(t, "darwin", res2.goos)
		assert.True(t, res2.cgoEnabled)
		assert.Empty(t, res2.tags)
	})

	t.Run("module-less build with OTELC_RULES succeeds", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		ruleFile := filepath.Join(root, "rules.otelc.yml")
		writeTestFile(t, ruleFile, `version: "v0.1.0"
raw_rule:
  target: main
  func: main
  raw: "_ = 1"
`)
		t.Setenv(util.EnvOtelcRules, ruleFile)
		t.Chdir(root)

		res, err := newBareResolver(root)
		require.NoError(t, err)
		assert.Empty(t, res.rootModulePaths)

		loaded, err := loadBareRules(t.Context(), res)
		require.NoError(t, err)
		require.Len(t, loaded.rules, 1)

		d, err := bareRulesDigest(t.Context())
		require.NoError(t, err)
		assert.Len(t, d, 16)
	})
}

func TestBareRulesDigestSensitivityAndErrors(t *testing.T) {
	clearBareEnv(t)
	root := t.TempDir()
	appDir := filepath.Join(root, "app")
	replRoot := filepath.Join(root, "repl")
	replHookDir := filepath.Join(replRoot, "hook")
	replUnrelatedDir := filepath.Join(replRoot, "unrelated")

	writeTestFile(t, filepath.Join(appDir, "go.mod"), `module example.com/app

go 1.26

require example.com/ext v1.0.0

replace example.com/ext => ../repl
`)
	writeTestFile(t, filepath.Join(appDir, "localhook", "hook.go"), `package localhook

import "go.opentelemetry.io/otelc/pkg/hook"

func Before(ictx hook.HookContext) { _ = ictx }
`)
	writeTestFile(t, filepath.Join(appDir, "added", "extra.go"), "package target\n\nfunc Added() int { return 1 }\n")
	writeTestFile(t, filepath.Join(replHookDir, "ext.go"), `package hook

import "go.opentelemetry.io/otelc/pkg/hook"

func After(ictx hook.HookContext) { _ = ictx }
`)
	writeTestFile(t, filepath.Join(replUnrelatedDir, "other.go"), "package unrelated\n\nconst X = 1\n")

	ruleFile := filepath.Join(appDir, "rules.otelc.yml")
	baseYAML := `version: "v0.1.0"
local_func:
  target: example.com/app
  func: Run
  before: Before
  path: example.com/app/localhook
repl_func:
  target: example.com/app
  func: Run
  after: After
  path: example.com/ext/hook
file_rule:
  target: example.com/app
  file: extra.go
  path: example.com/app/added
`
	writeTestFile(t, ruleFile, baseYAML)

	t.Setenv(util.EnvOtelcRules, ruleFile)
	t.Setenv("GOWORK", "off")
	t.Chdir(appDir)

	d1, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.Len(t, d1, 16)
	assert.True(t, isLowerHex(d1))

	d1Again, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.Equal(t, d1, d1Again)

	writeTestFile(t, filepath.Join(replUnrelatedDir, "other.go"), "package unrelated\n\nconst X = 999\n")
	dAfterUnrelated, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.Equal(t, d1, dAfterUnrelated)

	writeTestFile(t, filepath.Join(appDir, "localhook", "hook.go"), `package localhook

import "go.opentelemetry.io/otelc/pkg/hook"

func Before(ictx hook.HookContext) { _ = ictx; _ = 2 }
`)
	dAfterLocalHook, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, d1, dAfterLocalHook)

	writeTestFile(t, filepath.Join(replHookDir, "ext.go"), `package hook

import "go.opentelemetry.io/otelc/pkg/hook"

func After(ictx hook.HookContext) { _ = ictx; _ = 3 }
`)
	dAfterReplHook, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, dAfterLocalHook, dAfterReplHook)

	writeTestFile(t, filepath.Join(appDir, "added", "extra.go"), "package target\n\nfunc Added() int { return 2 }\n")
	dAfterAddFile, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, dAfterReplHook, dAfterAddFile)

	writeTestFile(t, ruleFile, baseYAML+"\nextra_raw:\n  target: main\n  func: main\n  raw: \"_ = 1\"\n")
	dAfterYAML, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, dAfterAddFile, dAfterYAML)

	t.Setenv("GOFLAGS", "-tags=customtag")
	dAfterTags, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, dAfterYAML, dAfterTags)

	t.Setenv("CGO_ENABLED", "0")
	dCgo0, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	t.Setenv("CGO_ENABLED", "1")
	dCgo1, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, dCgo0, dCgo1)

	t.Setenv("GOOS", "linux")
	t.Setenv("GOARCH", "amd64")
	dLinuxAmd64, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	t.Setenv("GOOS", "darwin")
	t.Setenv("GOARCH", "arm64")
	dDarwinArm64, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, dLinuxAmd64, dDarwinArm64)

	writeTestFile(t, filepath.Join(appDir, "go.mod"), `module example.com/app

go 1.26

require example.com/ext v1.0.1

replace example.com/ext => ../repl
`)
	dAfterGoMod, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, dDarwinArm64, dAfterGoMod)

	writeTestFile(t, filepath.Join(appDir, "go.sum"), "example.com/ext v1.0.1 h1:abc=\n")
	dAfterGoSum, err := bareRulesDigest(t.Context())
	require.NoError(t, err)
	assert.Equal(t, dAfterGoMod, dAfterGoSum)

	t.Run("fails on missing add_file source", func(t *testing.T) {
		require.NoError(t, os.Remove(filepath.Join(appDir, "added", "extra.go")))
		_, digestErr := bareRulesDigest(t.Context())
		require.Error(t, digestErr)
	})

	t.Run("fails on missing OTELC_RULES file", func(t *testing.T) {
		t.Setenv(util.EnvOtelcRules, filepath.Join(appDir, "does-not-exist.yml"))
		_, digestErr := bareRulesDigest(t.Context())
		require.Error(t, digestErr)
	})

	t.Run("fails on invalid YAML", func(t *testing.T) {
		badFile := filepath.Join(appDir, "bad.otelc.yml")
		writeTestFile(t, badFile, "version: [invalid\n")
		t.Setenv(util.EnvOtelcRules, badFile)
		_, digestErr := bareRulesDigest(t.Context())
		require.Error(t, digestErr)
	})

	t.Run("fails on unresolvable otel.instrumentation.go import", func(t *testing.T) {
		t.Setenv(util.EnvOtelcRules, "")
		writeTestFile(t, filepath.Join(appDir, "otel.instrumentation.go"), `//go:build ignore

package main

import _ "example.com/does/not/exist"
`)
		_, digestErr := bareRulesDigest(t.Context())
		require.Error(t, digestErr)
	})
}

func TestBareToolFileRecursiveBFSAndExtraRules(t *testing.T) {
	clearBareEnv(t)
	root := t.TempDir()
	appDir := filepath.Join(root, "app")
	bundleDir := filepath.Join(root, "bundle")
	leafDir := filepath.Join(root, "leaf")

	writeTestFile(t, filepath.Join(appDir, "go.mod"), `module example.com/app

go 1.26

require (
	example.com/bundle v1.0.0
	example.com/leaf v1.0.0
)

replace (
	example.com/bundle => ../bundle
	example.com/leaf => ../leaf
)
`)
	writeTestFile(t, filepath.Join(appDir, "otel.instrumentation.go"), `//go:build ignore

package main

import _ "example.com/bundle"
`)
	writeTestFile(t, filepath.Join(bundleDir, "otel.instrumentation.go"), `//go:build ignore

package bundle

import _ "example.com/leaf"
`)
	leafRulePath := filepath.Join(leafDir, "otelc.yml")
	writeTestFile(t, leafRulePath, `version: "v0.1.0"
leaf_rule:
  target: main
  func: main
  raw: "_ = 1"
`)
	extraRulePath := filepath.Join(root, "extra.otelc.yml")
	writeTestFile(t, extraRulePath, `version: "v0.1.0"
extra_rule:
  target: main
  func: main
  raw: "_ = 2"
`)

	t.Setenv(util.EnvOtelcExtraRules, leafRulePath+","+extraRulePath)
	t.Chdir(appDir)

	res, err := newBareResolver(appDir)
	require.NoError(t, err)
	loaded, err := loadBareRules(t.Context(), res)
	require.NoError(t, err)
	require.Len(t, loaded.rules, 2)
}

func TestBareCompileRuleSetsRuntimeGLSIgnoreAndVersionFallback(t *testing.T) {
	t.Run("runtime GLS basename fast-path", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		rtDir := filepath.Join(root, "runtime")
		runtime2 := filepath.Join(rtDir, "runtime2.go")
		proc := filepath.Join(rtDir, "proc.go")
		other := filepath.Join(rtDir, "other.go")
		writeTestFile(t, runtime2, "package runtime\n\ntype g struct{}\n")
		writeTestFile(t, proc, "package runtime\n\nfunc newproc1() {}\nfunc gfput() {}\n")
		writeTestFile(t, other, "package runtime\n\nfunc unrelated() {}\n")

		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		t.Chdir(root)

		ip := &instrumentPhase{
			logger:  slog.New(slog.DiscardHandler),
			workDir: t.TempDir(),
			compileArgs: []string{
				"/usr/local/go/pkg/tool/compile",
				"-o", "pkg.a",
				"-p", toolruntime.TargetRuntime,
				"-buildid", "id",
				runtime2, proc, other,
			},
			bare: true,
		}
		sets, excluded, err := ip.loadBareCompileRuleSets(t.Context(), toolruntime.TargetRuntime)
		require.NoError(t, err)
		assert.False(t, excluded)
		require.Len(t, sets, 1)
		assert.NotEmpty(t, sets[0].StructRules[runtime2])
		assert.Len(t, sets[0].RawRules[proc], 2)
		assert.Empty(t, sets[0].StructRules[other])
		assert.Empty(t, sets[0].RawRules[other])
		assert.Len(t, sets[0].FileRules, 1)
	})

	t.Run("ignore directive marked with zero user rules", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		src := filepath.Join(root, "main.go")
		writeTestFile(t, src, `package main

func work() {}

func main() {
	//otelc:ignore
	work()
}
`)
		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		t.Chdir(root)

		ip := &instrumentPhase{
			logger:      slog.New(slog.DiscardHandler),
			workDir:     t.TempDir(),
			compileArgs: []string{"/usr/local/go/pkg/tool/compile", "-o", "pkg.a", "-p", "main", "-buildid", "id", src},
		}
		sets, excluded, err := ip.loadCompileRuleSets(t.Context(), "main")
		require.NoError(t, err)
		assert.False(t, excluded)
		assert.True(t, ip.bare)
		assert.True(t, ip.buildUsesIgnoreDirective)
		require.Len(t, sets, 1)
		assert.Equal(t, []string{src}, sets[0].IgnoredCallFiles)
	})

	t.Run("version fallback for cover and cgo generated files", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		appDir := filepath.Join(root, "app")
		workObjDir := filepath.Join(root, "work", "b042")
		writeTestFile(t, filepath.Join(appDir, "go.mod"), `module example.com/app

go 1.26

require example.com/lib v1.5.0
`)
		ruleFile := filepath.Join(appDir, "rules.otelc.yml")
		writeTestFile(t, ruleFile, `version: "v0.1.0"
ver_gated:
  target: example.com/lib
  version: "v1.4.0,v2.0.0"
  func: Do
  raw: "_ = 1"
`)
		coverSrc := filepath.Join(workObjDir, "lib.cover.go")
		cgoSrc := filepath.Join(workObjDir, "lib.cgo1.go")
		writeTestFile(t, coverSrc, "package lib\n\nfunc Do() {}\n")
		writeTestFile(t, cgoSrc, "package lib\n\nfunc Do() {}\n")

		t.Setenv(util.EnvOtelcExperimentalBare, "1")
		t.Setenv(util.EnvOtelcRules, ruleFile)
		t.Chdir(appDir)

		for _, src := range []string{coverSrc, cgoSrc} {
			ip := &instrumentPhase{
				logger:  slog.New(slog.DiscardHandler),
				workDir: workObjDir,
				compileArgs: []string{
					"/usr/local/go/pkg/tool/compile",
					"-o", "pkg.a",
					"-p", "example.com/lib",
					"-buildid", "id",
					src,
				},
			}
			sets, excluded, err := ip.loadCompileRuleSets(t.Context(), "example.com/lib")
			require.NoError(t, err)
			assert.False(t, excluded)
			require.Len(t, sets, 1)
			assert.Len(t, sets[0].RawRules[src], 1)
		}
	})
}

func TestBareZeroLeakGuards(t *testing.T) {
	clearBareEnv(t)
	root := t.TempDir()
	t.Setenv(util.EnvOtelcExperimentalBare, "1")
	t.Setenv(util.EnvOtelcDebug, "1")
	t.Chdir(root)

	importCfgPath := filepath.Join(t.TempDir(), "importcfg")
	writeTestFile(t, importCfgPath, "packagefile fmt=/tmp/fmt.a\n")
	cfg, err := imports.ParseImportCfg(importCfgPath)
	require.NoError(t, err)

	src := filepath.Join(root, "a.go")
	writeTestFile(t, src, "package p\n")

	ip := &instrumentPhase{
		logger:  slog.New(slog.DiscardHandler),
		workDir: t.TempDir(),
		compileArgs: []string{
			"/usr/local/go/pkg/tool/compile",
			"-o", "pkg.a",
			"-p", "example.com/p",
			"-buildid", "id",
			src,
		},
		importConfigPath:   importCfgPath,
		importConfig:       cfg,
		importConfigLoaded: true,
		bare:               true,
	}

	require.NoError(t, ip.updateImportConfig(t.Context(), map[string]string{"fmt": "fmt"}))

	err = ip.updateImportConfig(t.Context(), map[string]string{"missing": "example.com/missing/hook"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bare toolexec cannot resolve rule-added imports")
	assert.Contains(t, err.Error(), "example.com/missing/hook")

	ip.keepForDebug(src)
	ip.writeDiffForDebug(src, src, nil)
	ip.writeFileRuleDiffForDebug(src, "r")
	ip.writeGlobalsDiffForDebug(src, []string{"r"})
	ip.reportStructDecision(&rule.InstRawRule{InstBaseRule: rule.InstBaseRule{Name: "r"}}, "reason", nil)

	files, err := ip.exportDataFiles(t.Context())
	require.NoError(t, err)
	assert.Equal(t, cfg.PackageFile, files)

	pkg, cause := ip.loadHookGoTypes(t.Context(), &rule.InstFuncRule{Path: "example.com/nonexistent"}, nil)
	assert.Nil(t, pkg)
	assert.NotEmpty(t, cause)

	linkArgs, err := interceptLink(
		t.Context(),
		[]string{
			"/usr/local/go/pkg/tool/link",
			"-o", "app",
			"-buildid", "id",
			"-importcfg", importCfgPath,
			"main.a",
		},
	)
	require.NoError(t, err)
	assert.Contains(t, strings.Join(linkArgs, " "), util.ToolNameLinkerVariable)

	assert.False(t, util.PathExists(filepath.Join(root, util.BuildTempDir)))
}

func TestBareReviewRegressions(t *testing.T) {
	t.Run(
		"P1-1: unsafe import name seeded and addRuleImports rejects missing imports before FindNew",
		func(t *testing.T) {
			clearBareEnv(t)
			root := t.TempDir()
			writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/app\n\ngo 1.26\n")
			res, err := newBareResolver(root)
			require.NoError(t, err)

			names := resolveBareImportNames(res, &build.Default, imports.ImportConfig{}, nil)
			assert.Equal(t, unsafePackageName, names[unsafePackageName])

			src := filepath.Join(root, "main.go")
			writeTestFile(t, src, "package main\n\nfunc main() {}\n")
			parsed, err := ast.ParseFileFast(src)
			require.NoError(t, err)

			importCfgPath := filepath.Join(t.TempDir(), "importcfg")
			writeTestFile(t, importCfgPath, "")
			cfg, err := imports.ParseImportCfg(importCfgPath)
			require.NoError(t, err)

			ip := &instrumentPhase{
				logger:  slog.New(slog.DiscardHandler),
				workDir: t.TempDir(),
				compileArgs: []string{
					"/usr/local/go/pkg/tool/compile",
					"-o", "pkg.a",
					"-p", "main",
					"-buildid", "id",
					src,
				},
				importConfigPath:   importCfgPath,
				importConfig:       cfg,
				importConfigLoaded: true,
				importNames:        names,
				bare:               true,
			}

			require.NoError(
				t,
				ip.addRuleImports(t.Context(), parsed, map[string]string{"_": unsafePackageName}, "unsafe_rule"),
			)

			err = ip.addRuleImports(
				t.Context(),
				parsed,
				map[string]string{"missing": "example.com/absent/pkg"},
				"missing_rule",
			)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "bare toolexec cannot resolve rule-added imports")
			assert.Contains(t, err.Error(), "example.com/absent/pkg")
		},
	)

	t.Run(
		"P1-2: unmatched missing hook module succeeds in digest, matched fails with download hint",
		func(t *testing.T) {
			clearBareEnv(t)
			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			emptyModCache := filepath.Join(root, "empty-modcache")
			writeTestFile(t, filepath.Join(appDir, "go.mod"), `module example.com/app

go 1.26

require example.com/absenthook v1.0.0
`)
			ruleFile := filepath.Join(appDir, "rules.otelc.yml")
			writeTestFile(t, ruleFile, `version: "v0.1.0"
unmatched_hook:
  target: example.com/other/pkg
  func: Work
  before: Before
  path: example.com/absenthook/hook
matched_hook:
  target: example.com/app/target
  func: Work
  before: Before
  path: example.com/absenthook/hook
`)
			targetSrc := filepath.Join(appDir, "target", "target.go")
			writeTestFile(t, targetSrc, "package target\n\nfunc Work() {}\n")

			t.Setenv(util.EnvOtelcExperimentalBare, "1")
			t.Setenv(util.EnvOtelcRules, ruleFile)
			t.Setenv("GOMODCACHE", emptyModCache)
			t.Setenv("GOWORK", "off")
			t.Chdir(appDir)

			d, err := bareRulesDigest(t.Context())
			require.NoError(t, err)
			assert.Len(t, d, 16)

			unrelatedSrc := filepath.Join(appDir, "other", "other.go")
			writeTestFile(t, unrelatedSrc, "package other\n\nfunc Plain() {}\n")
			ipUnmatched := &instrumentPhase{
				logger:  slog.New(slog.DiscardHandler),
				workDir: t.TempDir(),
				compileArgs: []string{
					"/usr/local/go/pkg/tool/compile",
					"-o", "pkg.a",
					"-p", "example.com/app/other",
					"-buildid", "id",
					unrelatedSrc,
				},
				bare: true,
			}
			sets, excluded, err := ipUnmatched.loadBareCompileRuleSets(t.Context(), "example.com/app/other")
			require.NoError(t, err)
			assert.True(t, excluded)
			assert.Empty(t, sets)

			ipMatched := &instrumentPhase{
				logger:  slog.New(slog.DiscardHandler),
				workDir: t.TempDir(),
				compileArgs: []string{
					"/usr/local/go/pkg/tool/compile",
					"-o", "pkg.a",
					"-p", "example.com/app/target",
					"-buildid", "id",
					targetSrc,
				},
				bare: true,
			}
			_, _, err = ipMatched.loadBareCompileRuleSets(t.Context(), "example.com/app/target")
			require.Error(t, err)
			assert.Contains(t, err.Error(), `go mod download`)
		},
	)

	t.Run("P1-3: nested tool file at modRoot and non-instrumentation error", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		appDir := filepath.Join(root, "app")
		bundleDir := filepath.Join(root, "bundle")
		leafDir := filepath.Join(root, "leaf")
		plainDir := filepath.Join(root, "plain")

		writeTestFile(t, filepath.Join(appDir, "go.mod"), `module example.com/app

go 1.26

require (
	example.com/bundle v1.0.0
	example.com/leaf v1.0.0
	example.com/plain v1.0.0
)

replace (
	example.com/bundle => ../bundle
	example.com/leaf => ../leaf
	example.com/plain => ../plain
)
`)
		writeTestFile(t, filepath.Join(appDir, "otel.instrumentation.go"), `//go:build tools

package main

import _ "example.com/bundle/sub"
`)
		writeTestFile(t, filepath.Join(bundleDir, "sub", "sub.go"), "package sub\n")
		writeTestFile(t, filepath.Join(bundleDir, "otel.instrumentation.go"), `//go:build tools

package bundle

import _ "example.com/leaf"
`)
		writeTestFile(t, filepath.Join(leafDir, "otelc.yml"), `version: "v0.1.0"
leaf_rule:
  target: main
  func: main
  raw: "_ = 1"
`)
		writeTestFile(t, filepath.Join(plainDir, "plain.go"), "package plain\n")
		t.Setenv("GOWORK", "off")

		res, err := newBareResolver(appDir)
		require.NoError(t, err)
		loaded, err := loadBareRules(t.Context(), res)
		require.NoError(t, err)
		require.Len(t, loaded.rules, 1)

		writeTestFile(t, filepath.Join(appDir, "otel.instrumentation.go"), `//go:build tools

package main

import _ "example.com/plain"
`)
		_, err = loadBareRules(t.Context(), res)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not an instrumentation package")
	})

	t.Run("P2-1: packageNameFromDir ignores build-constrained package main files", func(t *testing.T) {
		clearBareEnv(t)
		root := t.TempDir()
		appDir := filepath.Join(root, "app")
		pkgDir := filepath.Join(appDir, "mylib")
		writeTestFile(t, filepath.Join(appDir, "go.mod"), "module example.com/app\n\ngo 1.26\n")
		writeTestFile(t, filepath.Join(pkgDir, "a_gen.go"), "//go:build ignore\n\npackage main\n\nfunc main() {}\n")
		writeTestFile(t, filepath.Join(pkgDir, "lib.go"), "package actualpkg\n\nfunc Work() {}\n")
		t.Setenv("GOWORK", "off")

		res, err := newBareResolver(appDir)
		require.NoError(t, err)
		bctx := build.Default
		assert.Equal(t, "actualpkg", packageNameFromDir(pkgDir, &bctx))

		cfg := imports.ImportConfig{
			PackageFile: map[string]string{
				"example.com/app/mylib": filepath.Join(root, "nonexistent.a"),
			},
		}
		names := resolveBareImportNames(res, &bctx, cfg, nil)
		assert.Equal(t, "actualpkg", names["example.com/app/mylib"])
	})
}
