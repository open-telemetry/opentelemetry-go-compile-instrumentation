// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	"encoding/json"
	"errors"
	"go/types"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func writeTestModule(t *testing.T, files map[string]string) string {
	t.Helper()
	tmpDir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(tmpDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	t.Chdir(tmpDir)
	return tmpDir
}

func newDebugSetupPhase(logs *strings.Builder) *setupPhase {
	return &setupPhase{
		logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
}

func TestCheckRuleImportCycles_MethodCall_TestModeIgnoresDepTestFiles(t *testing.T) {
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.21\n",
		"lib/lib.go": "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n\n" +
			"type Other struct{}\n\nfunc (*Other) Do() int { return 2 }\n",
		"dep/dep.go": "package dep\n\nimport \"example.com/app/lib\"\n\nvar X = (&lib.Other{}).Do()\n",
		"dep/dep_test.go": "package dep\n\n" +
			"import (\n\t\"testing\"\n\t\"example.com/app/lib\"\n\t\"example.com/app/nonexistent_in_build\"\n)\n\n" +
			"func TestDep(t *testing.T) { _ = (&lib.Client{}).Do(); _ = nonexistent_in_build.V }\n",
		"helper/helper.go": "package helper\n\nimport \"example.com/app/dep\"\n\nfunc Wrap(v int) int { return v + dep.X }\n",
		"target/target.go": "package target\n\nimport (\n\t\"example.com/app/dep\"\n\t\"example.com/app/helper\"\n)\n\n" +
			"var Y = dep.X + helper.Wrap(1)\n",
		"target/target_test.go": "package target\n\nimport \"testing\"\n\nfunc TestTarget(t *testing.T) { _ = Y }\n",
	})

	buildPkgs, allPkgs, err := getBuildPackages(t.Context(), subcmdTest, []string{"./target"})
	require.NoError(t, err)

	r := &rule.InstCallRule{
		InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
		MethodCall:   "example.com/app/lib.*Client.Do",
		ImportPath:   "example.com/app/lib",
		FuncName:     "Do",
		RecvType:     "*Client",
		Replace:      "helper.Wrap({{ . }})",
	}
	set := rule.NewInstRuleSet("example.com/app/dep")
	set.AddCallRule(filepath.Join(tmpDir, "dep", "dep.go"), r)

	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)
	sp.testMode = true
	sp.testPackages = testPackages(buildPkgs, allPkgs)

	err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "type-checking a package")
	assert.NotContains(t, logs.String(), "in-process type-check failed")
	assert.NotContains(t, logs.String(), "skipping")

	unindexed := newMethodCheck(sp, nil, nil, nil)
	assert.False(t, unindexed.isTestPackage("example.com/app/dep"))
	assert.True(t, unindexed.isTestPackage("example.com/app/target"))
	_, err = unindexed.loadSelectionsInProcess(
		t.Context(),
		"example.com/app/dep",
		unindexed.isTestPackage("example.com/app/dep"),
	)
	require.NoError(t, err)
}

func TestCheckRuleImportCycles_MethodCall_InProcessReceivers(t *testing.T) {
	tests := []struct {
		name     string
		recvType string
		aSource  string
	}{
		{
			name:     "direct receiver",
			recvType: "*Client",
			aSource:  "import \"example.com/app/lib\"\n\nvar X = (&lib.Client{}).Do()\n",
		},
		{
			name:     "transitive receiver via dep",
			recvType: "*Client",
			aSource:  "import \"example.com/app/mid\"\n\nvar X = mid.NewClient().Do()\n",
		},
		{
			name:     "embedded receiver",
			recvType: "*Client",
			aSource: "import \"example.com/app/lib\"\n\n" +
				"type Wrap struct{ *lib.Client }\n\nvar X = (&Wrap{Client: &lib.Client{}}).Do()\n",
		},
		{
			name:     "generic receiver",
			recvType: "*Box",
			aSource:  "import \"example.com/app/lib\"\n\nvar X = (&lib.Box[int]{}).Do()\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := writeTestModule(t, map[string]string{
				"go.mod": "module example.com/app\n\ngo 1.21\n",
				"main.go": "package main\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/helper\"\n)\n\n" +
					"func main() { println(a.X, helper.Wrap(1)) }\n",
				"lib/lib.go": "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n\n" +
					"type Box[T any] struct{ V T }\n\nfunc (*Box[T]) Do() int { return 2 }\n",
				"mid/mid.go": "package mid\n\nimport \"example.com/app/lib\"\n\n" +
					"func NewClient() *lib.Client { return &lib.Client{} }\n",
				"a/a.go":           "package a\n\n" + tt.aSource,
				"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\nfunc Wrap(v int) int { return v + a.X }\n",
			})

			_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, nil)
			require.NoError(t, err)

			r := &rule.InstCallRule{
				InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
				MethodCall:   "example.com/app/lib." + tt.recvType + ".Do",
				ImportPath:   "example.com/app/lib",
				FuncName:     "Do",
				RecvType:     tt.recvType,
				Replace:      "helper.Wrap({{ . }})",
			}
			set := rule.NewInstRuleSet("example.com/app/a")
			set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r)

			var logs strings.Builder
			sp := newDebugSetupPhase(&logs)
			err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
			require.Error(t, err)
			assert.Contains(
				t,
				err.Error(),
				`rule "wrap_do" adds import "example.com/app/helper" to "example.com/app/a"`,
			)
			assert.Contains(t, logs.String(), "type-checking a package")
			assert.NotContains(t, logs.String(), "in-process type-check failed")
			assert.NotContains(t, logs.String(), "skipping")
		})
	}
}

func TestCheckRuleImportCycles_MethodCall_TargetTestFile(t *testing.T) {
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod":     "module example.com/app\n\ngo 1.21\n",
		"lib/lib.go": "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n",
		"a/a.go":     "package a\n\nvar X = 1\n",
		"a/a_test.go": "package a\n\nimport (\n\t\"testing\"\n\t\"example.com/app/lib\"\n)\n\n" +
			"func TestDo(t *testing.T) { _ = (&lib.Client{}).Do() }\n",
		"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\nfunc Wrap(v int) int { return v + a.X }\n",
	})

	buildPkgs, allPkgs, err := getBuildPackages(t.Context(), subcmdTest, []string{"./a"})
	require.NoError(t, err)

	r := &rule.InstCallRule{
		InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
		MethodCall:   "example.com/app/lib.*Client.Do",
		ImportPath:   "example.com/app/lib",
		FuncName:     "Do",
		RecvType:     "*Client",
		Replace:      "helper.Wrap({{ . }})",
	}
	set := rule.NewInstRuleSet("example.com/app/a")
	set.AddCallRule(filepath.Join(tmpDir, "a", "a_test.go"), r)

	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)
	sp.testMode = true
	sp.testPackages = testPackages(buildPkgs, allPkgs)

	err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `rule "wrap_do" adds import "example.com/app/helper" to "example.com/app/a"`)
	assert.Contains(t, logs.String(), "type-checking a package")
	assert.NotContains(t, logs.String(), "in-process type-check failed")
	assert.NotContains(t, logs.String(), "skipping")
}

func TestCheckRuleImportCycles_MethodCall_NonMatchingSameNameZeroFallbacks(t *testing.T) {
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.21\n",
		"main.go": "package main\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/helper\"\n)\n\n" +
			"func main() { a.Run(); helper.Wrap() }\n",
		"zap/zap.go":     "package zap\n\ntype Logger struct{}\n\nfunc (*Logger) Debug(string) {}\n",
		"mylog/mylog.go": "package mylog\n\nfunc Debug(string) {}\n",
		"a/a.go": "package a\n\nimport (\n\t\"example.com/app/mylog\"\n\t_ \"example.com/app/zap\"\n)\n\n" +
			"var X = 1\n\nfunc Run() { mylog.Debug(\"hi\") }\n",
		"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\nfunc Wrap() { _ = a.X }\n",
	})

	_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, nil)
	require.NoError(t, err)

	r := &rule.InstCallRule{
		InstBaseRule: baseRule("wrap_debug", map[string]string{"helper": "example.com/app/helper"}),
		MethodCall:   "example.com/app/zap.*Logger.Debug",
		ImportPath:   "example.com/app/zap",
		FuncName:     "Debug",
		RecvType:     "*Logger",
		Replace:      "helper.Wrap()",
	}
	set := rule.NewInstRuleSet("example.com/app/a")
	set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r)

	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)

	err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "type-checking a package")
	assert.NotContains(t, logs.String(), "in-process type-check failed")
	assert.NotContains(t, logs.String(), "skipping")
}

func TestCheckRuleImportCycles_MethodCall_NetHTTPWithCgoEnabled(t *testing.T) {
	t.Setenv("CGO_ENABLED", "1")
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.21\n",
		"main.go": "package main\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/helper\"\n)\n\n" +
			"func main() { _, _ = a.Fetch(); _ = helper.Wrap(nil) }\n",
		"a/a.go": "package a\n\nimport \"net/http\"\n\nvar X = 1\n\n" +
			"func Fetch() (*http.Response, error) { return http.DefaultClient.Get(\"https://example.com\") }\n",
		"helper/helper.go": "package helper\n\nimport (\n\t\"net/http\"\n\t\"example.com/app/a\"\n)\n\n" +
			"func Wrap(r *http.Response) int { _ = r; return a.X }\n",
	})

	_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, nil)
	require.NoError(t, err)

	r := &rule.InstCallRule{
		InstBaseRule: baseRule("wrap_get", map[string]string{"helper": "example.com/app/helper"}),
		MethodCall:   "net/http.*Client.Get",
		ImportPath:   "net/http",
		FuncName:     "Get",
		RecvType:     "*Client",
		Replace:      "helper.Wrap({{ . }})",
	}
	set := rule.NewInstRuleSet("example.com/app/a")
	set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r)

	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)

	err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `rule "wrap_get" adds import "example.com/app/helper" to "example.com/app/a"`)
	assert.Contains(t, logs.String(), "type-checking a package")
	assert.NotContains(t, logs.String(), "in-process type-check failed", "logs:\n%s", logs.String())
	assert.NotContains(t, logs.String(), "skipping")
}

func TestCheckRuleImportCycles_MethodCall_FallbackOnInProcessError(t *testing.T) {
	tests := []struct {
		name      string
		callExpr  string
		wantCycle bool
	}{
		{
			name:      "cycle detected via fallback",
			callExpr:  "(&lib.Client{}).Do()",
			wantCycle: true,
		},
		{
			name:      "no cycle via fallback",
			callExpr:  "(&lib.Other{}).Do()",
			wantCycle: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := writeTestModule(t, map[string]string{
				"go.mod": "module example.com/app\n\ngo 1.21\n",
				"main.go": "package main\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/helper\"\n)\n\n" +
					"func main() { println(a.X, helper.Wrap(1)) }\n",
				"lib/lib.go": "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n\n" +
					"type Other struct{}\n\nfunc (*Other) Do() int { return 2 }\n",
				"a/a.go": "package a\n\nimport \"example.com/app/lib\"\n\n" +
					"var _ int = \"force in-process type error\"\nvar X = " + tt.callExpr + "\n",
				"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\nfunc Wrap(v int) int { return v + a.X }\n",
			})

			_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, nil)
			require.NoError(t, err)

			r := &rule.InstCallRule{
				InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
				MethodCall:   "example.com/app/lib.*Client.Do",
				ImportPath:   "example.com/app/lib",
				FuncName:     "Do",
				RecvType:     "*Client",
				Replace:      "helper.Wrap({{ . }})",
			}
			set := rule.NewInstRuleSet("example.com/app/a")
			set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r)

			var logs strings.Builder
			sp := newDebugSetupPhase(&logs)

			err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
			if tt.wantCycle {
				require.Error(t, err)
				assert.Contains(
					t,
					err.Error(),
					`rule "wrap_do" adds import "example.com/app/helper" to "example.com/app/a"`,
				)
			} else {
				require.NoError(t, err)
			}
			assert.Contains(t, logs.String(), "in-process type-check failed")
			assert.NotContains(t, logs.String(), "skipping")
		})
	}
}

func TestCheckRuleImportCycles_MethodCall_ExternalTestPackage(t *testing.T) {
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod":     "module example.com/app\n\ngo 1.21\n",
		"lib/lib.go": "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n",
		"a/a.go":     "package a\n\nvar X = 1\n",
		"a/a_ext_test.go": "package a_test\n\nimport (\n\t\"testing\"\n\t\"example.com/app/a\"\n\t\"example.com/app/lib\"\n)\n\n" +
			"func TestExt(t *testing.T) { _ = a.X; _ = (&lib.Client{}).Do() }\n",
	})

	buildPkgs, allPkgs, err := getBuildPackages(t.Context(), subcmdTest, []string{"./a"})
	require.NoError(t, err)

	r := &rule.InstCallRule{
		InstBaseRule: baseRule("wrap_do", map[string]string{"self": "example.com/app/a_test"}),
		MethodCall:   "example.com/app/lib.*Client.Do",
		ImportPath:   "example.com/app/lib",
		FuncName:     "Do",
		RecvType:     "*Client",
		Replace:      "self.Wrap({{ . }})",
	}
	set := rule.NewInstRuleSet("example.com/app/a_test")
	set.AddCallRule(filepath.Join(tmpDir, "a", "a_ext_test.go"), r)

	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)
	sp.testMode = true
	sp.testPackages = testPackages(buildPkgs, allPkgs)

	err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `rule "wrap_do" adds import "example.com/app/a_test" to the package itself`)
	assert.Contains(t, logs.String(), "type-checking a package")
	assert.NotContains(t, logs.String(), "in-process type-check failed", "logs:\n%s", logs.String())
	assert.NotContains(t, logs.String(), "skipping")
}

func TestCheckRuleImportCycles_MethodCall_TestVariantDependency(t *testing.T) {
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod":               "module example.com/app\n\ngo 1.21\n",
		"lib/lib.go":           "package lib\n\ntype Other struct{}\n\nfunc (*Other) Do() int { return 1 }\n",
		"a/a.go":               "package a\n\nimport \"example.com/app/lib\"\n\ntype S struct{ *lib.Other }\n",
		"a/a_internal_test.go": "package a\n\nfunc (*S) Do() int { return 2 }\n",
		"b/b.go": "package b\n\nimport \"example.com/app/a\"\n\n" +
			"func Call() int { return (&a.S{}).Do() }\n",
		"a/a_ext_test.go": "package a_test\n\nimport (\n\t\"testing\"\n\t\"example.com/app/b\"\n)\n\n" +
			"func TestExt(t *testing.T) { _ = b.Call() }\n",
		"helper/helper.go": "package helper\n\nimport \"example.com/app/b\"\n\nfunc Wrap(v int) int { return v + b.Call() }\n",
	})

	buildPkgs, allPkgs, err := getBuildPackages(t.Context(), subcmdTest, []string{"./a", "./b"})
	require.NoError(t, err)

	tests := []struct {
		name       string
		importPath string
		recvType   string
	}{
		{
			name:       "method shadowed in test variant",
			importPath: "example.com/app/a",
			recvType:   "*S",
		},
		{
			name:       "embedded method preserved from production variant",
			importPath: "example.com/app/lib",
			recvType:   "*Other",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs strings.Builder
			sp := newDebugSetupPhase(&logs)
			sp.testMode = true
			sp.testPackages = testPackages(buildPkgs, allPkgs)

			mc := newMethodCheck(sp, nil, nil, allPkgs)
			hasProdVariant, hasTestVariant := false, false
			for _, v := range mc.pkgMeta["example.com/app/b"] {
				if v.ForTest == "" {
					hasProdVariant = true
				}
				if v.ForTest == "example.com/app/a" {
					hasTestVariant = true
				}
			}
			require.True(t, hasProdVariant, "expected production b variant in indexed package metadata")
			require.True(t, hasTestVariant, "expected b [a.test] variant in indexed package metadata")

			r := &rule.InstCallRule{
				InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
				MethodCall:   tt.importPath + "." + tt.recvType + ".Do",
				ImportPath:   tt.importPath,
				FuncName:     "Do",
				RecvType:     tt.recvType,
				Replace:      "helper.Wrap({{ . }})",
			}
			set := rule.NewInstRuleSet("example.com/app/b")
			set.AddCallRule(filepath.Join(tmpDir, "b", "b.go"), r)

			cycleErr := sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
			require.Error(t, cycleErr)
			assert.Contains(
				t,
				cycleErr.Error(),
				`rule "wrap_do" adds import "example.com/app/helper" to "example.com/app/b"`,
			)
			assert.Contains(t, logs.String(), "type-checking a package")
			assert.NotContains(t, logs.String(), "in-process type-check failed", "logs:\n%s", logs.String())
			assert.NotContains(t, logs.String(), "skipping")
		})
	}
}

func TestHasOverlayFlag(t *testing.T) {
	tests := []struct {
		name       string
		buildFlags []string
		goflags    string
		want       bool
	}{
		{name: "none", buildFlags: []string{"-tags=foo"}, goflags: "-mod=readonly", want: false},
		{name: "value of another flag", buildFlags: []string{"-ldflags", "-overlay"}, want: false},
		{name: "single dash separate", buildFlags: []string{"-overlay", "o.json"}, want: true},
		{name: "double dash separate", buildFlags: []string{"--overlay", "o.json"}, want: true},
		{name: "single dash joined", buildFlags: []string{"-overlay=o.json"}, want: true},
		{name: "double dash joined", buildFlags: []string{"--overlay=o.json"}, want: true},
		{name: "goflags single dash joined", goflags: "-overlay=o.json", want: true},
		{name: "goflags double dash joined", goflags: "--overlay=o.json", want: true},
		{name: "goflags separate", goflags: "-overlay o.json", want: true},
		{name: "goflags double dash separate", goflags: "--overlay o.json", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GOFLAGS", tt.goflags)
			assert.Equal(t, tt.want, hasOverlayFlag(tt.buildFlags))
		})
	}
}

func TestCheckRuleImportCycles_MethodCall_OverlayUsesFallback(t *testing.T) {
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.21\n",
		"main.go": "package main\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/helper\"\n)\n\n" +
			"func main() { println(a.X, helper.Wrap(1)) }\n",
		"lib/lib.go": "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n\n" +
			"type Other struct{}\n\nfunc (*Other) Do() int { return 2 }\n",
		"mid/mid.go": "package mid\n\nimport \"example.com/app/lib\"\n\n" +
			"func New() *lib.Other { return &lib.Other{} }\n",
		"a/a.go":           "package a\n\nimport \"example.com/app/mid\"\n\nvar X = mid.New().Do()\n",
		"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\nfunc Wrap(v int) int { return v + a.X }\n",
	})

	overlayDir := t.TempDir()
	overlaySrc := filepath.Join(overlayDir, "mid.go")
	require.NoError(t, os.WriteFile(
		overlaySrc,
		[]byte("package mid\n\nimport \"example.com/app/lib\"\n\nfunc New() *lib.Client { return &lib.Client{} }\n"),
		0o644,
	))
	overlayBytes, err := json.Marshal(map[string]map[string]string{
		"Replace": {
			filepath.Join(tmpDir, "mid", "mid.go"): overlaySrc,
		},
	})
	require.NoError(t, err)
	overlayJSON := filepath.Join(overlayDir, "overlay.json")
	require.NoError(t, os.WriteFile(overlayJSON, overlayBytes, 0o644))

	overlayFlag := "-overlay=" + overlayJSON
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, []string{overlayFlag})
	require.NoError(t, err)

	r := &rule.InstCallRule{
		InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
		MethodCall:   "example.com/app/lib.*Client.Do",
		ImportPath:   "example.com/app/lib",
		FuncName:     "Do",
		RecvType:     "*Client",
		Replace:      "helper.Wrap({{ . }})",
	}
	set := rule.NewInstRuleSet("example.com/app/a")
	set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r)

	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)
	sp.buildFlags = []string{overlayFlag}

	err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
	require.Error(t, err, "logs:\n%s", logs.String())
	assert.Contains(t, err.Error(), `rule "wrap_do" adds import "example.com/app/helper" to "example.com/app/a"`)
	assert.NotContains(t, logs.String(), "in-process type-check failed")
	assert.NotContains(t, logs.String(), "skipping")
}

func requireCgoToolchain(t *testing.T) {
	t.Helper()
	if os.Getenv("CGO_ENABLED") == "0" {
		t.Skip("cgo toolchain unavailable")
	}
	out, err := exec.CommandContext(t.Context(), "go", "env", "CC").Output()
	if err != nil {
		t.Skip("cgo toolchain unavailable")
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		t.Skip("cgo toolchain unavailable")
	}
	if _, lookErr := exec.LookPath(fields[0]); lookErr != nil {
		t.Skip("cgo toolchain unavailable")
	}
}

func TestCheckRuleImportCycles_MethodCall_CgoGenericFallback(t *testing.T) {
	requireCgoToolchain(t)
	t.Setenv("CGO_ENABLED", "1")
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.21\n",
		"main.go": "package main\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/helper\"\n)\n\n" +
			"func main() { println(a.X, helper.Wrap(1)) }\n",
		"lib/lib.go": "package lib\n\ntype Box[T any] struct{ V T }\n\n" +
			"func New[T any](v T) *Box[T] { return &Box[T]{V: v} }\n\n" +
			"func (*Box[T]) Do() int { return 1 }\n\n" +
			"func Id[T any](v T) T { return v }\n\n" +
			"func Pair[A, B any](a A, b B) A { _ = b; return a }\n",
		"a/a.go": "package a\n\nimport \"C\"\nimport \"example.com/app/lib\"\n\n" +
			"var _ = lib.Id[int](1)\n" +
			"var _ = lib.Pair[int, string](1, \"x\")\n" +
			"var X = lib.New(C.int(0)).Do()\n",
		"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\nfunc Wrap(v int) int { return v + a.X }\n",
	})

	_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, nil)
	require.NoError(t, err)

	r := &rule.InstCallRule{
		InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
		MethodCall:   "example.com/app/lib.*Box.Do",
		ImportPath:   "example.com/app/lib",
		FuncName:     "Do",
		RecvType:     "*Box",
		Replace:      "helper.Wrap({{ . }})",
	}
	set := rule.NewInstRuleSet("example.com/app/a")
	set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r)

	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)

	err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `rule "wrap_do" adds import "example.com/app/helper" to "example.com/app/a"`)
	assert.Contains(t, logs.String(), "incomplete selector type info")
	assert.Contains(t, logs.String(), "in-process type-check failed")
	assert.NotContains(t, logs.String(), "skipping")
}

func TestCheckRuleImportCycles_MethodCall_DirectCgoCallInProcess(t *testing.T) {
	t.Setenv("CGO_ENABLED", "1")
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.21\n",
		"main.go": "package main\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/helper\"\n)\n\n" +
			"func main() { println(a.X, helper.Wrap(1)) }\n",
		"lib/lib.go": "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n",
		"a/a.go": "package a\n\nimport \"C\"\nimport \"example.com/app/lib\"\n\n" +
			"var _ = C.int(0)\nvar X = (&lib.Client{}).Do()\n",
		"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\nfunc Wrap(v int) int { return v + a.X }\n",
	})

	_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, nil)
	require.NoError(t, err)

	r := &rule.InstCallRule{
		InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
		MethodCall:   "example.com/app/lib.*Client.Do",
		ImportPath:   "example.com/app/lib",
		FuncName:     "Do",
		RecvType:     "*Client",
		Replace:      "helper.Wrap({{ . }})",
	}
	set := rule.NewInstRuleSet("example.com/app/a")
	set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r)

	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)

	err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `rule "wrap_do" adds import "example.com/app/helper" to "example.com/app/a"`)
	assert.NotContains(t, logs.String(), "in-process type-check failed", "logs:\n%s", logs.String())
	assert.NotContains(t, logs.String(), "skipping")
}

func TestCheckRuleImportCycles_MethodCall_NilAllPkgsLoadsFresh(t *testing.T) {
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.21\n",
		"main.go": "package main\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/helper\"\n)\n\n" +
			"func main() { println(a.X, helper.Wrap(1)) }\n",
		"lib/lib.go":       "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n",
		"a/a.go":           "package a\n\nimport \"example.com/app/lib\"\n\nvar X = (&lib.Client{}).Do()\n",
		"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\nfunc Wrap(v int) int { return v + a.X }\n",
	})

	r := &rule.InstCallRule{
		InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
		MethodCall:   "example.com/app/lib.*Client.Do",
		ImportPath:   "example.com/app/lib",
		FuncName:     "Do",
		RecvType:     "*Client",
		Replace:      "helper.Wrap({{ . }})",
	}
	set := rule.NewInstRuleSet("example.com/app/a")
	set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r)

	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)

	err := sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `rule "wrap_do" adds import "example.com/app/helper" to "example.com/app/a"`)
	assert.NotContains(t, logs.String(), "in-process type-check failed", "logs:\n%s", logs.String())
	assert.NotContains(t, logs.String(), "skipping")
}

func TestBuildDeps_TracksAutoPinInvalidation(t *testing.T) {
	tmpDir := writeTestModule(t, map[string]string{
		"go.mod":  "module example.com/app\n\ngo 1.25\n",
		"main.go": "package main\n\nfunc main() {}\n",
		"a/a.go":  "package a\n\nvar X = 1\n",
		"a/a_ext_test.go": "package a_test\n\nimport (\n\t\"testing\"\n\t\"example.com/app/a\"\n)\n\n" +
			"func TestExt(t *testing.T) { _ = a.X }\n",
	})
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, nil)
	require.NoError(t, err)

	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)
	sp.ruleConfig = "unused"
	deps, updated, err := sp.buildDeps(t.Context(), []string{tmpDir}, subcmdBuild, nil, allPkgs)
	require.NoError(t, err)
	assert.False(t, updated)
	assert.NotEmpty(t, deps)

	emptyRegistry := filepath.Join(t.TempDir(), "empty-registry.json")
	require.NoError(t, os.WriteFile(emptyRegistry, []byte(`{"schema_version":1,"instrumentations":[]}`), 0o600))
	t.Setenv(util.EnvOtelcRegistryJSON, emptyRegistry)

	spNoMatch := newDebugSetupPhase(&logs)
	ctx := ensureStateManager(t.Context())
	depsNoMatch, updatedNoMatch, err := spNoMatch.buildDeps(ctx, []string{tmpDir}, subcmdBuild, nil, allPkgs)
	require.NoError(t, err)
	assert.False(t, updatedNoMatch)
	assert.NotEmpty(t, depsNoMatch)

	writeToolFile(t, filepath.Join(tmpDir, toolFileCanonical))
	spUpdated := newDebugSetupPhase(&logs)
	depsUpdated, updatedAfterPin, err := spUpdated.buildDeps(ctx, []string{tmpDir}, subcmdBuild, nil, allPkgs)
	require.NoError(t, err)
	assert.True(t, updatedAfterPin)
	assert.NotEmpty(t, depsUpdated)

	spSteady := newDebugSetupPhase(&logs)
	depsSteady, updatedSteady, err := spSteady.buildDeps(ctx, []string{tmpDir}, subcmdBuild, nil, allPkgs)
	require.NoError(t, err)
	assert.False(t, updatedSteady)
	assert.NotEmpty(t, depsSteady)

	_, reloadedTestPkgs, err := getBuildPackages(t.Context(), subcmdTest, []string{"./a"})
	require.NoError(t, err)
	hasExternalTest := false
	hasTestVariant := false
	for _, pkg := range reloadedTestPkgs {
		if pkg.PkgPath == "example.com/app/a_test" {
			hasExternalTest = true
		}
		if pkg.ForTest == "example.com/app/a" {
			hasTestVariant = true
		}
	}
	assert.True(t, hasExternalTest)
	assert.True(t, hasTestVariant)
}

func TestMethodMatch_CallPositions_ErrorsAndNonMatch(t *testing.T) {
	tmpDir := t.TempDir()
	r := &rule.InstCallRule{
		InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
		MethodCall:   "example.com/app/lib.*Client.Do",
		ImportPath:   "example.com/app/lib",
		FuncName:     "Do",
		RecvType:     "*Client",
		Replace:      "helper.Wrap({{ . }})",
	}
	m := newMethodMatch(r, false)

	noMatchFile := filepath.Join(tmpDir, "nomatch.go")
	require.NoError(t, os.WriteFile(noMatchFile, []byte("package a\n\nvar X = 1\n"), 0o644))
	positions, err := m.callPositions(noMatchFile)
	require.NoError(t, err)
	assert.Empty(t, positions)

	missingFile := filepath.Join(tmpDir, "missing.go")
	_, err = m.callPositions(missingFile)
	require.Error(t, err)

	badSyntaxFile := filepath.Join(tmpDir, "bad.go")
	require.NoError(t, os.WriteFile(badSyntaxFile, []byte("package a\n\nfunc f( { x.Do() }\n"), 0o644))
	_, err = m.callPositions(badSyntaxFile)
	require.Error(t, err)

	var logs strings.Builder
	mc := newMethodCheck(newDebugSetupPhase(&logs), nil, nil, nil)
	_, err = mc.adds(t.Context(), r.ImportPath, &addedImport{
		path:   r.ImportPath,
		method: m,
		files:  []string{missingFile},
	})
	require.Error(t, err)
}

func TestMethodCheck_Helpers(t *testing.T) {
	var logs strings.Builder
	sp := newDebugSetupPhase(&logs)
	sp.testMode = true
	sp.testPackages = []*packages.Package{
		{PkgPath: "example.com/app/a"},
		{PkgPath: "example.com/app/a_test", ForTest: "example.com/app/a"},
	}

	prodOnly := &packages.Package{ID: "example.com/app/p", PkgPath: "example.com/app/p"}
	mc := newMethodCheck(sp, nil, nil, []*packages.Package{prodOnly})

	assert.Equal(t, "example.com/app/a", mc.testLoadPattern("example.com/app/a_test"))
	assert.Equal(t, "example.com/app/a", mc.testLoadPattern("example.com/app/a"))
	assert.Equal(t, "example.com/app/unknown", mc.testLoadPattern("example.com/app/unknown"))

	assert.Equal(t, []*packages.Package{prodOnly}, mc.selectVariants("example.com/app/p"))
	assert.Nil(t, mc.selectVariants("example.com/app/missing"))

	assert.Empty(t, packageGoVersion(&packages.Package{}))
	assert.Empty(t, packageGoVersion(&packages.Package{Module: &packages.Module{}}))
	assert.Equal(t, "go1.22", packageGoVersion(&packages.Package{Module: &packages.Module{GoVersion: "1.22"}}))
	assert.Equal(t, "go1.22", packageGoVersion(&packages.Package{Module: &packages.Module{GoVersion: "go1.22"}}))
}

func TestMethodCheck_CheckTargetAndCheckDepErrors(t *testing.T) {
	tmpDir := t.TempDir()
	badSyntax := filepath.Join(tmpDir, "bad_syntax.go")
	require.NoError(t, os.WriteFile(badSyntax, []byte("package bad\n\nfunc (\n"), 0o644))

	badType := filepath.Join(tmpDir, "bad_type.go")
	require.NoError(t, os.WriteFile(badType, []byte("package badtype\n\nvar X int = \"oops\"\n"), 0o644))

	cycleAFile := filepath.Join(tmpDir, "cycle_a.go")
	require.NoError(t, os.WriteFile(cycleAFile, []byte("package a\n\nimport _ \"example.com/b\"\n"), 0o644))

	cycleBFile := filepath.Join(tmpDir, "cycle_b.go")
	require.NoError(t, os.WriteFile(cycleBFile, []byte("package b\n\nimport _ \"example.com/a\"\n"), 0o644))

	var logs strings.Builder
	mc := newMethodCheck(newDebugSetupPhase(&logs), nil, nil, nil)

	t.Run("checkTarget with package errors", func(t *testing.T) {
		pkg := &packages.Package{
			ID:      "example.com/errpkg",
			PkgPath: "example.com/errpkg",
			Errors:  []packages.Error{{Msg: "broken package"}},
		}
		err := mc.checkTarget(t.Context(), pkg, map[sourcePosition][]*types.Selection{})
		require.ErrorContains(t, err, "broken package")
	})

	t.Run("checkTarget with parse error", func(t *testing.T) {
		pkg := &packages.Package{
			ID:      "example.com/badsyntax",
			PkgPath: "example.com/badsyntax",
			GoFiles: []string{badSyntax},
		}
		err := mc.checkTarget(t.Context(), pkg, map[sourcePosition][]*types.Selection{})
		require.Error(t, err)
	})

	t.Run("checkDep caches package errors", func(t *testing.T) {
		dep := &packages.Package{
			ID:      "example.com/dep_err",
			PkgPath: "example.com/dep_err",
			Errors:  []packages.Error{{Msg: "dep error"}},
		}
		_, err1 := mc.checkDep(t.Context(), dep)
		require.ErrorContains(t, err1, "dep error")
		_, err2 := mc.checkDep(t.Context(), dep)
		require.Equal(t, err1, err2)
	})

	t.Run("checkDep parse error", func(t *testing.T) {
		dep := &packages.Package{
			ID:      "example.com/dep_syntax",
			PkgPath: "example.com/dep_syntax",
			GoFiles: []string{badSyntax},
		}
		_, err := mc.checkDep(t.Context(), dep)
		require.Error(t, err)
	})

	t.Run("checkDep type-check error", func(t *testing.T) {
		dep := &packages.Package{
			ID:      "example.com/dep_type",
			PkgPath: "example.com/dep_type",
			GoFiles: []string{badType},
		}
		_, err := mc.checkDep(t.Context(), dep)
		require.Error(t, err)
	})

	t.Run("checkDep detects import cycle", func(t *testing.T) {
		pkgA := &packages.Package{ID: "example.com/a", PkgPath: "example.com/a", GoFiles: []string{cycleAFile}}
		pkgB := &packages.Package{ID: "example.com/b", PkgPath: "example.com/b", GoFiles: []string{cycleBFile}}
		pkgA.Imports = map[string]*packages.Package{"example.com/b": pkgB}
		pkgB.Imports = map[string]*packages.Package{"example.com/a": pkgA}

		_, err := mc.checkDep(t.Context(), pkgA)
		require.ErrorContains(t, err, "import cycle while type-checking")
	})

	t.Run("pkgImporter missing import", func(t *testing.T) {
		imp := &pkgImporter{ctx: t.Context(), mc: mc, pkg: &packages.Package{PkgPath: "example.com/a"}}
		_, err := imp.Import("example.com/missing")
		require.ErrorContains(t, err, `import "example.com/missing" not found in package example.com/a`)
	})

	t.Run("canceled context stops without caching checkErr", func(t *testing.T) {
		goodFile := filepath.Join(tmpDir, "good.go")
		require.NoError(t, os.WriteFile(goodFile, []byte("package good\n\nvar V = 1\n"), 0o644))
		dep := &packages.Package{ID: "example.com/good", PkgPath: "example.com/good", GoFiles: []string{goodFile}}

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		require.ErrorIs(t, mc.checkTarget(canceledCtx, dep, map[sourcePosition][]*types.Selection{}), context.Canceled)
		_, err := mc.checkDep(canceledCtx, dep)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotContains(t, mc.checkErr, dep.ID)

		imp := &pkgImporter{ctx: canceledCtx, mc: mc, pkg: dep}
		_, err = imp.Import("example.com/good")
		require.ErrorIs(t, err, context.Canceled)

		_, err = parsePackageFiles(canceledCtx, mc.fset, []string{goodFile})
		require.ErrorIs(t, err, context.Canceled)

		tp, err := mc.checkDep(t.Context(), dep)
		require.NoError(t, err)
		assert.NotNil(t, tp)
	})
}

func TestMethodCheck_ResolveTargetsAndFallbackPaths(t *testing.T) {
	writeTestModule(t, map[string]string{
		"go.mod":     "module example.com/app\n\ngo 1.21\n",
		"lib/lib.go": "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n",
		"a/a.go":     "package a\n\nvar X = 1\n",
		"a/a_ext_test.go": "package a_test\n\nimport (\n\t\"testing\"\n\t\"example.com/app/a\"\n\t\"example.com/app/lib\"\n)\n\n" +
			"var _ int = \"force fallback\"\nfunc TestExt(t *testing.T) { _ = a.X; _ = (&lib.Client{}).Do() }\n",
	})

	t.Run("unindexed test target and fallback in test mode", func(t *testing.T) {
		var logs strings.Builder
		sp := newDebugSetupPhase(&logs)
		sp.testMode = true
		sp.testPackages = []*packages.Package{
			{PkgPath: "example.com/app/a_test", ForTest: "example.com/app/a"},
		}

		mc := newMethodCheck(sp, nil, nil, nil)
		selections, err := mc.packageSelections(t.Context(), "example.com/app/a_test")
		require.NoError(t, err)
		require.NotEmpty(t, selections)
		assert.Contains(t, logs.String(), "in-process type-check failed")
		assert.NotContains(t, logs.String(), "skipping")

		cached, err := mc.packageSelections(t.Context(), "example.com/app/a_test")
		require.NoError(t, err)
		assert.Equal(t, selections, cached)
	})

	t.Run("resolveTargets package not found after load", func(t *testing.T) {
		var logs strings.Builder
		sp := newDebugSetupPhase(&logs)
		sp.testMode = true
		sp.testPackages = []*packages.Package{
			{PkgPath: "example.com/app/ghost_test", ForTest: "example.com/app/a"},
		}

		mc := newMethodCheck(sp, nil, nil, nil)
		_, err := mc.resolveTargets(t.Context(), "example.com/app/ghost_test", true)
		require.ErrorContains(t, err, "package example.com/app/ghost_test not found")
	})

	t.Run("non-context error logs warning and caches nil selections", func(t *testing.T) {
		var logs strings.Builder
		sp := newDebugSetupPhase(&logs)
		sp.buildFlags = []string{"-invalid-flag-for-cycle-method-test"}
		mc := newMethodCheck(sp, nil, nil, nil)

		selections, err := mc.packageSelections(t.Context(), "example.com/app/a")
		require.NoError(t, err)
		assert.Nil(t, selections)
		assert.Contains(t, logs.String(), "skipping the import cycle check of method_call rules")

		logLen := logs.Len()
		cached, err := mc.packageSelections(t.Context(), "example.com/app/a")
		require.NoError(t, err)
		assert.Nil(t, cached)
		assert.Equal(t, logLen, logs.Len())
	})

	t.Run("canceled context propagates out of adds without fallback or caching nil", func(t *testing.T) {
		tmpDir := writeTestModule(t, map[string]string{
			"go.mod":           "module example.com/app\n\ngo 1.21\n",
			"lib/lib.go":       "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n",
			"a/a.go":           "package a\n\nimport \"example.com/app/lib\"\n\nvar X = (&lib.Client{}).Do()\n",
			"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\nfunc Wrap(v int) int { return v + a.X }\n",
		})
		_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, []string{"./a", "./helper"})
		require.NoError(t, err)

		r := &rule.InstCallRule{
			InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
			MethodCall:   "example.com/app/lib.*Client.Do",
			ImportPath:   "example.com/app/lib",
			FuncName:     "Do",
			RecvType:     "*Client",
			Replace:      "helper.Wrap({{ . }})",
		}
		ri := &addedImport{
			rule:   "wrap_do",
			path:   "example.com/app/helper",
			method: newMethodMatch(r, false),
			files:  []string{filepath.Join(tmpDir, "a", "a.go")},
		}
		graph := map[string][]string{
			"example.com/app/a":      {"example.com/app/lib"},
			"example.com/app/helper": {"example.com/app/a"},
		}
		added := map[string][]*addedImport{
			"example.com/app/a": {ri},
		}

		var logs strings.Builder
		sp := newDebugSetupPhase(&logs)
		mc := newMethodCheck(sp, graph, added, allPkgs)

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		addedResult, err := mc.adds(canceledCtx, "example.com/app/a", ri)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, addedResult)
		assert.NotContains(t, logs.String(), "in-process type-check failed")
		assert.NotContains(t, logs.String(), "skipping the import cycle check of method_call rules")
		assert.NotContains(t, mc.selections, "example.com/app/a")

		addedResult, err = mc.adds(t.Context(), "example.com/app/a", ri)
		require.NoError(t, err)
		assert.True(t, addedResult)
	})
}

func TestCheckRuleImportCycles_MethodCall_LazyReloadPkgs(t *testing.T) {
	t.Run("not called when no method_call cycle needs type info", func(t *testing.T) {
		tmpDir := writeTestModule(t, map[string]string{
			"go.mod":           "module example.com/app\n\ngo 1.21\n",
			"main.go":          "package main\n\nimport \"example.com/app/a\"\n\nfunc main() { println(a.X) }\n",
			"lib/lib.go":       "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n",
			"a/a.go":           "package a\n\nimport \"example.com/app/lib\"\n\nvar X = (&lib.Client{}).Do()\n",
			"helper/helper.go": "package helper\n\nfunc Wrap(v int) int { return v }\n",
		})
		_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, nil)
		require.NoError(t, err)

		r := &rule.InstCallRule{
			InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
			MethodCall:   "example.com/app/lib.*Client.Do",
			ImportPath:   "example.com/app/lib",
			FuncName:     "Do",
			RecvType:     "*Client",
			Replace:      "helper.Wrap({{ . }})",
		}
		set := rule.NewInstRuleSet("example.com/app/a")
		set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r)

		var logs strings.Builder
		sp := newDebugSetupPhase(&logs)
		calls := 0
		sp.reloadPkgs = func(context.Context) ([]*packages.Package, error) {
			calls++
			return allPkgs, nil
		}

		require.NoError(t, sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs))
		assert.Equal(t, 0, calls)
	})

	t.Run("called once and refreshed metadata overrides stale allPkgs", func(t *testing.T) {
		tmpDir := writeTestModule(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.21\n",
			"main.go": "package main\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/helper\"\n)\n\n" +
				"func main() { println(a.X, helper.Wrap(1)) }\n",
			"lib/lib.go": "package lib\n\ntype Other struct{}\n\nfunc (*Other) Do() int { return 1 }\n",
			"a/a.go":     "package a\n\nimport \"example.com/app/lib\"\n\nvar X = (&lib.Other{}).Do()\n",
			"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\n" +
				"func Wrap(v int) int { return v + a.X }\n",
		})
		_, stalePkgs, err := getBuildPackages(t.Context(), subcmdBuild, nil)
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(
			filepath.Join(tmpDir, "lib", "client.go"),
			[]byte("package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n"),
			0o644,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(tmpDir, "a", "a.go"),
			[]byte("package a\n\nimport \"example.com/app/lib\"\n\nvar X = (&lib.Client{}).Do()\n"),
			0o644,
		))

		r1 := &rule.InstCallRule{
			InstBaseRule: baseRule("wrap_other", map[string]string{"helper": "example.com/app/helper"}),
			MethodCall:   "example.com/app/lib.*Other.Do",
			ImportPath:   "example.com/app/lib",
			FuncName:     "Do",
			RecvType:     "*Other",
			Replace:      "helper.Wrap({{ . }})",
		}
		r2 := &rule.InstCallRule{
			InstBaseRule: baseRule("wrap_client", map[string]string{"helper": "example.com/app/helper"}),
			MethodCall:   "example.com/app/lib.*Client.Do",
			ImportPath:   "example.com/app/lib",
			FuncName:     "Do",
			RecvType:     "*Client",
			Replace:      "helper.Wrap({{ . }})",
		}
		set := rule.NewInstRuleSet("example.com/app/a")
		set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r1)
		set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r2)

		var logs strings.Builder
		sp := newDebugSetupPhase(&logs)
		calls := 0
		sp.reloadPkgs = func(ctx context.Context) ([]*packages.Package, error) {
			calls++
			return buildPackagesReloader(subcmdBuild, nil)(ctx)
		}

		err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, stalePkgs)
		require.Error(t, err)
		assert.Equal(t, 1, calls)
		assert.Contains(
			t,
			err.Error(),
			`rule "wrap_client" adds import "example.com/app/helper" to "example.com/app/a"`,
		)
		assert.NotContains(t, logs.String(), "in-process type-check failed")
		assert.NotContains(t, logs.String(), "skipping")
	})

	t.Run("reload error falls back on non-context error and propagates context cancellation", func(t *testing.T) {
		tmpDir := writeTestModule(t, map[string]string{
			"go.mod": "module example.com/app\n\ngo 1.21\n",
			"main.go": "package main\n\nimport (\n\t\"example.com/app/a\"\n\t\"example.com/app/helper\"\n)\n\n" +
				"func main() { println(a.X, helper.Wrap(1)) }\n",
			"lib/lib.go": "package lib\n\ntype Client struct{}\n\nfunc (*Client) Do() int { return 1 }\n",
			"a/a.go":     "package a\n\nimport \"example.com/app/lib\"\n\nvar X = (&lib.Client{}).Do()\n",
			"helper/helper.go": "package helper\n\nimport \"example.com/app/a\"\n\n" +
				"func Wrap(v int) int { return v + a.X }\n",
		})
		_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, nil)
		require.NoError(t, err)

		r := &rule.InstCallRule{
			InstBaseRule: baseRule("wrap_do", map[string]string{"helper": "example.com/app/helper"}),
			MethodCall:   "example.com/app/lib.*Client.Do",
			ImportPath:   "example.com/app/lib",
			FuncName:     "Do",
			RecvType:     "*Client",
			Replace:      "helper.Wrap({{ . }})",
		}
		set := rule.NewInstRuleSet("example.com/app/a")
		set.AddCallRule(filepath.Join(tmpDir, "a", "a.go"), r)

		var logs strings.Builder
		sp := newDebugSetupPhase(&logs)
		calls := 0
		sp.reloadPkgs = func(context.Context) ([]*packages.Package, error) {
			calls++
			return nil, errors.New("simulated reload failure")
		}

		err = sp.checkRuleImportCycles(t.Context(), []*rule.InstRuleSet{set}, allPkgs)
		require.Error(t, err)
		assert.Equal(t, 1, calls)
		assert.Contains(t, err.Error(), `rule "wrap_do" adds import "example.com/app/helper" to "example.com/app/a"`)
		assert.Contains(t, logs.String(), "in-process type-check failed")
		assert.NotContains(t, logs.String(), "skipping")

		var cancelLogs strings.Builder
		spCancel := newDebugSetupPhase(&cancelLogs)
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		cancelCalls := 0
		spCancel.reloadPkgs = func(ctx context.Context) ([]*packages.Package, error) {
			cancelCalls++
			return nil, ctx.Err()
		}

		err = spCancel.checkRuleImportCycles(canceledCtx, []*rule.InstRuleSet{set}, allPkgs)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, cancelCalls)
		assert.NotContains(t, cancelLogs.String(), "in-process type-check failed")
		assert.NotContains(t, cancelLogs.String(), "skipping")
	})
}

func TestMethodCheck_HonorsPackageTypesSizes(t *testing.T) {
	tmpDir := t.TempDir()
	file32 := filepath.Join(tmpDir, "arch32.go")
	require.NoError(t, os.WriteFile(
		file32,
		[]byte("package arch32\n\nimport \"unsafe\"\n\nvar _ [4 - unsafe.Sizeof(uintptr(0))]byte\n"),
		0o644,
	))
	file64 := filepath.Join(tmpDir, "arch64.go")
	require.NoError(t, os.WriteFile(
		file64,
		[]byte("package arch64\n\nimport \"unsafe\"\n\nvar _ [8 - unsafe.Sizeof(uintptr(0))]byte\n"),
		0o644,
	))

	var logs strings.Builder
	mc := newMethodCheck(newDebugSetupPhase(&logs), nil, nil, nil)

	pkg32 := &packages.Package{
		ID:         "example.com/arch32",
		PkgPath:    "example.com/arch32",
		GoFiles:    []string{file32},
		TypesSizes: types.SizesFor("gc", "386"),
	}
	require.NoError(t, mc.checkTarget(t.Context(), pkg32, map[sourcePosition][]*types.Selection{}))

	pkg64 := &packages.Package{
		ID:         "example.com/arch64",
		PkgPath:    "example.com/arch64",
		GoFiles:    []string{file64},
		TypesSizes: types.SizesFor("gc", "amd64"),
	}
	tp, err := mc.checkDep(t.Context(), pkg64)
	require.NoError(t, err)
	assert.NotNil(t, tp)
}
