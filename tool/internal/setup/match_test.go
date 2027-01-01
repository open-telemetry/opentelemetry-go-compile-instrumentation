// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	goparser "go/parser"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/configuration"
	"go.opentelemetry.io/otelc/tool/internal/instrument"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
	"go.yaml.in/yaml/v3"
	"golang.org/x/tools/go/packages"
)

func TestNormalizeRule(t *testing.T) {
	tests := []struct {
		name      string
		input     map[string]any
		expect    []map[string]any
		expectErr string
	}{
		{
			name: "flat format passthrough",
			input: map[string]any{
				"target": "net/http",
				"func":   "ServeHTTP",
				"before": "BeforeHook",
				"path":   "github.com/example/pkg",
			},
			expect: []map[string]any{{
				"target": "net/http",
				"func":   "ServeHTTP",
				"before": "BeforeHook",
				"path":   "github.com/example/pkg",
			}},
		},
		{
			name: "top-level target version with where selectors and where.file",
			input: map[string]any{
				"target":  "database/sql",
				"version": "v1.0.0,v2.0.0",
				"where": map[string]any{
					"func": "Open",
					"file": map[string]any{
						"has_func": "init",
					},
				},
				"do": []any{
					map[string]any{"inject_hooks": map[string]any{
						"before": "BeforeServeHTTP",
						"after":  "AfterServeHTTP",
						"path":   "github.com/example/pkg",
					}},
				},
			},
			expect: []map[string]any{{
				"target":  "database/sql",
				"version": "v1.0.0,v2.0.0",
				"func":    "Open",
				"before":  "BeforeServeHTTP",
				"after":   "AfterServeHTTP",
				"path":    "github.com/example/pkg",
				"where": map[string]any{
					"file": map[string]any{
						"has_func": "init",
					},
				},
			}},
		},
		{
			name: "multiple do items preserve declaration order",
			input: map[string]any{
				"target": "main",
				"where": map[string]any{
					"func": "Example",
				},
				"do": []any{
					map[string]any{"inject_hooks": map[string]any{
						"before": "BeforeHook",
						"path":   "example.com/hooks",
					}},
					map[string]any{"inject_code": map[string]any{
						"raw": "defer func(){}()",
					}},
				},
			},
			expect: []map[string]any{
				{
					"target": "main",
					"func":   "Example",
					"before": "BeforeHook",
					"path":   "example.com/hooks",
				},
				{
					"target": "main",
					"func":   "Example",
					"raw":    "defer func(){}()",
				},
			},
		},
		{
			name: "where not is preserved for later phases",
			input: map[string]any{
				"target": "main",
				"where": map[string]any{
					"func": "Open",
					"not":  map[string]any{"directive": "otelc:ignore"},
				},
				"do": []any{
					map[string]any{"inject_hooks": map[string]any{
						"before": "BeforeOpen",
						"path":   "example.com/hooks",
					}},
				},
			},
			expect: []map[string]any{{
				"target": "main",
				"func":   "Open",
				"before": "BeforeOpen",
				"path":   "example.com/hooks",
				"where": map[string]any{
					"not": map[string]any{"directive": "otelc:ignore"},
				},
			}},
		},
		{
			name: "repeated modifier kinds are allowed",
			input: map[string]any{
				"target": "main",
				"where": map[string]any{
					"func": "Example",
				},
				"do": []any{
					map[string]any{"inject_hooks": map[string]any{
						"before": "BeforeOne",
						"path":   "example.com/hooks",
					}},
					map[string]any{"inject_hooks": map[string]any{
						"before": "BeforeTwo",
						"path":   "example.com/hooks",
					}},
				},
			},
			expect: []map[string]any{
				{
					"target": "main",
					"func":   "Example",
					"before": "BeforeOne",
					"path":   "example.com/hooks",
				},
				{
					"target": "main",
					"func":   "Example",
					"before": "BeforeTwo",
					"path":   "example.com/hooks",
				},
			},
		},
		{
			name: "do map form is sugar for one-element list",
			input: map[string]any{
				"target": "main",
				"where": map[string]any{
					"func": "Example",
				},
				"do": map[string]any{
					"inject_hooks": map[string]any{
						"before": "BeforeHook",
						"path":   "example.com/hooks",
					},
				},
			},
			expect: []map[string]any{{
				"target": "main",
				"func":   "Example",
				"before": "BeforeHook",
				"path":   "example.com/hooks",
			}},
		},
		{
			name: "do map form with multiple keys rejected",
			input: map[string]any{
				"target": "main",
				"where":  map[string]any{"func": "Example"},
				"do": map[string]any{
					"inject_hooks": map[string]any{"before": "BeforeHook"},
					"inject_code":  map[string]any{"raw": "_ = 0"},
				},
			},
			expectErr: "exactly one modifier key when written as a map",
		},
		{
			name: "target in where rejected",
			input: map[string]any{
				"target": "main",
				"where": map[string]any{
					"target": "net/http",
					"func":   "ServeHTTP",
				},
				"do": []any{
					map[string]any{"inject_hooks": map[string]any{
						"before": "BeforeHook",
						"path":   "example.com/hooks",
					}},
				},
			},
			expectErr: "target must be top-level",
		},
		{
			name: "missing do rejected",
			input: map[string]any{
				"target": "main",
				"where":  map[string]any{"func": "Fn"},
			},
			expectErr: "missing do",
		},
		{
			name: "empty do rejected",
			input: map[string]any{
				"target": "main",
				"where":  map[string]any{"func": "Fn"},
				"do":     []any{},
			},
			expectErr: "do must not be empty",
		},
		{
			name: "invalid do item with multiple keys rejected",
			input: map[string]any{
				"target": "main",
				"where":  map[string]any{"func": "Fn"},
				"do": []any{
					map[string]any{
						"inject_hooks": map[string]any{"before": "BeforeHook"},
						"inject_code":  map[string]any{"raw": "_ = 0"},
					},
				},
			},
			expectErr: "exactly one modifier key",
		},
		{
			name: "malformed where.file rejected",
			input: map[string]any{
				"target": "main",
				"where": map[string]any{
					"func": "Fn",
					"file": "not-a-map",
				},
				"do": []any{
					map[string]any{"inject_hooks": map[string]any{
						"before": "BeforeHook",
						"path":   "example.com/hooks",
					}},
				},
			},
			expectErr: "where.file must be a map",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := rule.Normalize(tt.input)
			if tt.expectErr != "" {
				require.ErrorContains(t, err, tt.expectErr)
				return
			}
			require.NoError(t, err)
			wantYAML, _ := yaml.Marshal(tt.expect)
			gotYAML, _ := yaml.Marshal(got)
			require.YAMLEq(t, string(wantYAML), string(gotYAML))
		})
	}
}

func TestCreateRuleFromFields(t *testing.T) {
	tests := []struct {
		name         string
		yamlContent  string
		ruleName     string
		expectError  bool
		expectedType string
	}{
		{
			name: "struct rule creation",
			yamlContent: `
struct: TestStruct
target: github.com/example/lib
`,
			ruleName:     "test-struct-rule",
			expectError:  false,
			expectedType: "*rule.InstStructRule",
		},
		{
			name: "func rule creation",
			yamlContent: `
func: TestFunc
target: github.com/example/lib
before: MyHook1Before
path: github.com/example/lib
`,
			ruleName:     "test-func-rule",
			expectError:  false,
			expectedType: "*rule.InstFuncRule",
		},
		{
			name: "file rule creation",
			yamlContent: `
file: test.go
target: github.com/example/lib
path: github.com/example/lib
`,
			ruleName:     "test-file-rule",
			expectError:  false,
			expectedType: "*rule.InstFileRule",
		},
		{
			name: "raw rule creation",
			yamlContent: `
func: Foo
raw: test
target: github.com/example/lib
`,
			ruleName:     "test-raw-rule",
			expectError:  false,
			expectedType: "*rule.InstRawRule",
		},
		{
			name: "rule with version",
			yamlContent: `
struct: TestStruct
target: github.com/example/lib
version: v1.0.0,v2.0.0
`,
			ruleName:     "test-versioned-rule",
			expectError:  false,
			expectedType: "*rule.InstStructRule",
		},
		{
			name: "directive rule creation",
			yamlContent: `
directive: "otelc:span"
target: github.com/example/lib
template: "_ = 0"
`,
			ruleName:     "test-directive-rule",
			expectError:  false,
			expectedType: "*rule.InstDirectiveRule",
		},
		{
			name: "directive rule missing field",
			yamlContent: `
directive: ""
target: github.com/example/lib
`,
			ruleName:    "test-invalid-directive-rule",
			expectError: true,
		},
		{
			name: "decl rule creation",
			yamlContent: `
target: github.com/example/lib
identifier: GlobalVar
replace: "replaced"
`,
			ruleName:     "test-decl-rule",
			expectError:  false,
			expectedType: "*rule.InstDeclRule",
		},
		{
			name: "invalid yaml syntax",
			yamlContent: `
struct: [
target: github.com/example/lib
`,
			ruleName:    "test-invalid-rule",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testCreateRuleFromFieldsCase(t, tt)
		})
	}
}

func testCreateRuleFromFieldsCase(t *testing.T, tt struct {
	name         string
	yamlContent  string
	ruleName     string
	expectError  bool
	expectedType string
},
) {
	var fields map[string]any
	err := yaml.Unmarshal([]byte(tt.yamlContent), &fields)
	if err != nil {
		if !tt.expectError {
			t.Fatalf("failed to parse test YAML: %v", err)
		}
		return // Expected YAML parsing to fail
	}

	doc, err := rule.ParseFile([]byte(tt.ruleName + ":\n" + strings.ReplaceAll(tt.yamlContent, "\n", "\n  ")))
	if err == nil {
		var rules []rule.InstRule
		rules, err = doc.Rules()
		if len(rules) > 0 {
			validateCreatedRule(t, rules[0], tt.ruleName, fields)
		}
	}

	if tt.expectError {
		if err == nil {
			t.Error("expected error but got none")
		}
		return
	}

	if err != nil {
		t.Errorf("unexpected error: %v", err)
		return
	}
}

func validateCreatedRule(t *testing.T, createdRule rule.InstRule, ruleName string, fields map[string]any) {
	if createdRule.GetName() != ruleName {
		t.Errorf("rule name = %v, want %v", createdRule.GetName(), ruleName)
	}

	if target, ok := fields["target"].(string); ok {
		if createdRule.GetTarget().String() != target {
			t.Errorf("rule target = %v, want %v", createdRule.GetTarget(), target)
		}
	}

	if version, ok := fields["version"].(string); ok {
		if createdRule.GetVersion() != version {
			t.Errorf("rule version = %v, want %v", createdRule.GetVersion(), version)
		}
	}
}

func writeCustomRules(t *testing.T, name, content string) string {
	path := filepath.Join(t.TempDir(), name)
	err := os.WriteFile(path, []byte(content), 0o644)
	require.NoError(t, err)
	return path
}

func TestRuleFilesFromDir(t *testing.T) {
	content1 := `h1:
  target: main
  func: Example
  raw: "_ = 1"`
	content2 := `h2:
  target: main
  func: Example
  raw: "_ = 1"`

	// Manually make a temporary and sub temporary Directories
	dir := t.TempDir()
	subDir := filepath.Join(dir, "sub_dir")

	err := os.Mkdir(subDir, 0o755)
	require.NoError(t, err)

	err = os.WriteFile(filepath.Join(dir, "r1.otelc.yaml"), []byte(content1), 0o644)
	require.NoError(t, err)

	err = os.WriteFile(filepath.Join(subDir, "r2.otelc.yaml"), []byte(content2), 0o644)
	require.NoError(t, err)

	t.Setenv(util.EnvOtelcRules, "")

	sp := newTestSetupPhase()
	sp.ruleConfig = dir

	rules, err := sp.loadRules(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, rules, 2)
}

func TestMultipleRuleFiles(t *testing.T) {
	content1 := `h1:
  target: main
  func: Example
  raw: "_ = 1"`
	content2 := `h2:
  target: main
  func: Example
  raw: "_ = 1"`

	p1 := writeCustomRules(t, "r1.yaml", content1)
	p2 := writeCustomRules(t, "r2.yaml", content2)

	t.Setenv(util.EnvOtelcRules, "")

	sp := newTestSetupPhase()
	sp.ruleConfig = p1 + "," + p2

	rules, err := sp.loadRules(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, rules, 2)
	names := []string{
		rules[0].GetName(),
		rules[1].GetName(),
	}
	require.Contains(t, names, "h1")
	require.Contains(t, names, "h2")

	// Check for duplicate rule by name
	sp = newTestSetupPhase()
	sp.ruleConfig = p1 + "," + p1

	rules, err = sp.loadRules(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	require.Equal(t, "h1", rules[0].GetName())
}

func TestLoadCustomRulesRecordsModuleOwnership(t *testing.T) {
	for _, source := range []string{"rules flag", "OTELC_RULES"} {
		t.Run(source, func(t *testing.T) {
			moduleRoot := t.TempDir()
			require.NoError(t, os.WriteFile(
				filepath.Join(moduleRoot, "go.mod"),
				[]byte("module example.com/custom\n\ngo 1.26\n"),
				0o644,
			))
			ruleFile := filepath.Join(moduleRoot, "rules.otelc.yaml")
			require.NoError(t, os.WriteFile(ruleFile, []byte(`custom:
  target: main
  file: hook.go
  path: example.com/custom
`), 0o644))

			t.Setenv(util.EnvOtelcRules, "")
			sp := newTestSetupPhase()
			if source == "OTELC_RULES" {
				t.Setenv(util.EnvOtelcRules, ruleFile)
			} else {
				sp.ruleConfig = ruleFile
			}

			rules, err := sp.loadRules(t.Context(), nil)
			require.NoError(t, err)
			require.Len(t, rules, 1)
			resolvedModuleRoot := filepath.Dir(ruleFileKey(ruleFile))
			assert.Equal(t, resolvedModuleRoot, sp.ruleModuleRoots[rules[0]])
			matched := rule.NewInstRuleSet("example.com/app")
			matched.AddFileRule(rules[0].(*rule.InstFileRule))
			assert.Equal(
				t,
				[]string{resolvedModuleRoot},
				sp.selectedConfigurationModuleRoots([]*rule.InstRuleSet{matched}),
			)
		})
	}
}

func TestRecordCustomRuleModuleRootsSkipsEmptyRoot(t *testing.T) {
	instRule := &rule.InstRawRule{}
	ruleModuleRoots := make(map[rule.InstRule]string)
	recordCustomRuleModuleRoots(ruleModuleRoots, map[string][]rule.InstRule{
		"custom": {instRule},
	}, "")
	assert.Empty(t, ruleModuleRoots)
}

func TestLoadCustomRulesWithApplicationConfigurationAllowsStandaloneRules(t *testing.T) {
	for _, source := range []string{"rules flag", "OTELC_RULES"} {
		t.Run(source, func(t *testing.T) {
			ruleFile := writeCustomRules(t, "rules.otelc.yaml", `custom:
  target: main
  file: hook.go
  path: example.com/custom
`)

			t.Setenv(util.EnvOtelcRules, "")
			sp := newTestSetupPhase()
			sp.instrumentationConfigPath = filepath.Join(t.TempDir(), "instrumentation.yaml")
			if source == "OTELC_RULES" {
				t.Setenv(util.EnvOtelcRules, ruleFile)
			} else {
				sp.ruleConfig = ruleFile
			}

			rules, err := sp.loadRules(t.Context(), nil)
			require.NoError(t, err)
			require.Len(t, rules, 1)
			moduleRoot := filepath.Dir(ruleFileKey(ruleFile))
			assert.Equal(t, moduleRoot, sp.ruleModuleRoots[rules[0]])

			require.NoError(t, os.WriteFile(
				filepath.Join(moduleRoot, instrumentationMetadataFilename),
				[]byte("configurations:\n  - ref: general.http.client.request_captured_headers\n"),
				0o644,
			))
			matched := rule.NewInstRuleSet("example.com/app")
			matched.AddFileRule(rules[0].(*rule.InstFileRule))
			metadata, err := sp.validateSelectedConfigurationMetadata(
				[]*rule.InstRuleSet{matched}, configuration.CatalogDefinitions,
			)
			require.NoError(t, err)
			require.Len(t, metadata.Definitions, 1)
			assert.Empty(t, metadata.ModulesWithoutMetadata)

			require.NoError(t, os.Remove(filepath.Join(moduleRoot, instrumentationMetadataFilename)))
			unmatchedMetadata, err := sp.validateSelectedConfigurationMetadata(
				nil, configuration.CatalogDefinitions,
			)
			require.NoError(t, err)
			assert.Empty(t, unmatchedMetadata.ModulesWithoutMetadata)

			metadata, err = sp.validateSelectedConfigurationMetadata(
				[]*rule.InstRuleSet{matched}, configuration.CatalogDefinitions,
			)
			require.NoError(t, err)
			assert.Equal(t, []string{moduleRoot}, metadata.ModulesWithoutMetadata)

			noOptions, err := configuration.ParseApplicationConfiguration(
				[]byte("file_format: '1.2'\n"), "app.yaml",
			)
			require.NoError(t, err)
			_, err = configuration.ValidateApplicationOptions(noOptions, nil, metadata.ModulesWithoutMetadata)
			require.NoError(t, err)

			withOption, err := configuration.ParseApplicationConfiguration([]byte(`file_format: "1.2"
instrumentation/development:
  go:
    custom:
      enabled: true
`), "app.yaml")
			require.NoError(t, err)
			_, err = configuration.ValidateApplicationOptions(withOption, nil, metadata.ModulesWithoutMetadata)
			require.ErrorContains(t, err, "selected instrumentation modules lack metadata.yaml")
		})
	}
}

func TestLoadCustomRulesFromOrdinaryVendorDirectory(t *testing.T) {
	for _, withApplicationConfiguration := range []bool{false, true} {
		name := "without application configuration"
		if withApplicationConfiguration {
			name = "with application configuration"
		}
		t.Run(name, func(t *testing.T) {
			ruleDir := filepath.Join(t.TempDir(), vendorDirName)
			require.NoError(t, os.MkdirAll(ruleDir, 0o755))
			ruleFile := filepath.Join(ruleDir, "rules.otelc.yaml")
			require.NoError(t, os.WriteFile(ruleFile, []byte(`custom:
  target: main
  func: Example
  raw: "_ = 1"
`), 0o644))

			t.Setenv(util.EnvOtelcRules, "")
			sp := newTestSetupPhase()
			sp.ruleConfig = ruleFile
			if withApplicationConfiguration {
				sp.instrumentationConfigPath = filepath.Join(t.TempDir(), "instrumentation.yaml")
			}

			rules, err := sp.loadRules(t.Context(), nil)

			require.NoError(t, err)
			require.Len(t, rules, 1)
			assert.Equal(t, filepath.Dir(ruleFileKey(ruleFile)), sp.ruleModuleRoots[rules[0]])
		})
	}
}

func TestLoadCustomRulesFromUnlistedRealVendorDirectories(t *testing.T) {
	configurations := []struct {
		name string
		path string
	}{
		{name: "without application configuration"},
		{name: "with application configuration", path: filepath.Join(t.TempDir(), "application.yaml")},
	}
	for _, source := range []string{"rules flag", util.EnvOtelcRules} {
		for _, input := range []string{"vendor rule file", "unlisted data directory", "vendor directory"} {
			for _, config := range configurations {
				t.Run(source+"/"+input+"/"+config.name, func(t *testing.T) {
					fixture := writeUnlistedVendorRuleFixture(t)
					wantRoots := map[string]string{}
					var ruleConfig string
					switch input {
					case "vendor rule file":
						ruleConfig = fixture.vendorRuleFile
						wantRoots["vendor_rule"] = filepath.Dir(ruleFileKey(fixture.vendorRuleFile))
					case "unlisted data directory":
						ruleConfig = fixture.dataDir
						wantRoots["data_rule"] = filepath.Dir(ruleFileKey(fixture.dataRuleFile))
					case "vendor directory":
						ruleConfig = fixture.vendorDir
						wantRoots["vendor_rule"] = filepath.Dir(ruleFileKey(fixture.vendorRuleFile))
						wantRoots["data_rule"] = filepath.Dir(ruleFileKey(fixture.dataRuleFile))
					}

					t.Setenv(util.EnvOtelcRules, "")
					sp := newTestSetupPhase()
					sp.instrumentationConfigPath = config.path
					if source == util.EnvOtelcRules {
						t.Setenv(util.EnvOtelcRules, ruleConfig)
					} else {
						sp.ruleConfig = ruleConfig
					}

					rules, err := sp.loadRules(t.Context(), nil)

					require.NoError(t, err)
					require.Len(t, rules, len(wantRoots))
					for _, instRule := range rules {
						assert.Equal(t, wantRoots[instRule.GetName()], sp.ruleModuleRoots[instRule])
					}
				})
			}
		}
	}
}

func TestUnlistedVendorRuleMetadataIsDeferredUntilNeeded(t *testing.T) {
	fixture := writeUnlistedVendorRuleFixture(t)
	t.Setenv(util.EnvOtelcRules, "")
	sp := newTestSetupPhase()
	sp.instrumentationConfigPath = filepath.Join(t.TempDir(), "application.yaml")
	sp.ruleConfig = fixture.vendorRuleFile

	rules, err := sp.loadRules(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	moduleRoot := filepath.Dir(ruleFileKey(fixture.vendorRuleFile))
	assert.Equal(t, moduleRoot, sp.ruleModuleRoots[rules[0]])

	matched := rule.NewInstRuleSet("example.com/app")
	matched.AddFileRule(rules[0].(*rule.InstFileRule))
	metadata, err := sp.validateSelectedConfigurationMetadata(
		[]*rule.InstRuleSet{matched}, configuration.CatalogDefinitions,
	)
	require.NoError(t, err)
	assert.Equal(t, []string{moduleRoot}, metadata.ModulesWithoutMetadata)

	noOptions, err := configuration.ParseApplicationConfiguration([]byte("file_format: '1.2'\n"), "app.yaml")
	require.NoError(t, err)
	_, err = configuration.ValidateApplicationOptions(noOptions, nil, metadata.ModulesWithoutMetadata)
	require.NoError(t, err)
	withOption, err := configuration.ParseApplicationConfiguration([]byte(`file_format: "1.2"
instrumentation/development:
  go:
    custom:
      enabled: true
`), "app.yaml")
	require.NoError(t, err)
	_, err = configuration.ValidateApplicationOptions(withOption, nil, metadata.ModulesWithoutMetadata)
	require.ErrorContains(t, err, "selected instrumentation modules lack metadata.yaml")

	require.NoError(t, os.WriteFile(
		filepath.Join(moduleRoot, instrumentationMetadataFilename),
		[]byte("configurations:\n  - ref: general.http.client.request_captured_headers\n"),
		0o644,
	))
	metadata, err = sp.validateSelectedConfigurationMetadata(
		[]*rule.InstRuleSet{matched}, configuration.CatalogDefinitions,
	)
	require.NoError(t, err)
	require.Len(t, metadata.Definitions, 1)
	assert.Empty(t, metadata.ModulesWithoutMetadata)
}

type unlistedVendorRuleFixture struct {
	vendorDir      string
	dataDir        string
	vendorRuleFile string
	dataRuleFile   string
}

func writeUnlistedVendorRuleFixture(t *testing.T) unlistedVendorRuleFixture {
	t.Helper()
	moduleRoot := t.TempDir()
	vendorDir := filepath.Join(moduleRoot, vendorDirName)
	listedPackageDir := filepath.Join(vendorDir, "example.com", "listed")
	dataDir := filepath.Join(listedPackageDir, "data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(moduleRoot, "go.mod"),
		[]byte("module example.com/app\n\ngo 1.26.0\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(vendorDir, "modules.txt"),
		[]byte("# example.com/listed v1.0.0\n## explicit; go 1.26\nexample.com/listed\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(listedPackageDir, "listed.go"), []byte("package listed\n"), 0o644,
	))

	vendorRuleFile := filepath.Join(vendorDir, "rules.otelc.yaml")
	dataRuleFile := filepath.Join(dataDir, "rules.otelc.yaml")
	for file, name := range map[string]string{
		vendorRuleFile: "vendor_rule",
		dataRuleFile:   "data_rule",
	} {
		content := name + `:
  target: main
  file: hook.go
  path: example.com/custom
`
		require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
	}
	return unlistedVendorRuleFixture{
		vendorDir:      vendorDir,
		dataDir:        dataDir,
		vendorRuleFile: vendorRuleFile,
		dataRuleFile:   dataRuleFile,
	}
}

func TestCustomRuleMetadataSelection(t *testing.T) {
	for _, tc := range []struct {
		name             string
		metadata         string
		wantDefinitions  int
		wantMissingRoots bool
	}{
		{
			name:            "resolves module metadata",
			metadata:        "configurations:\n  - ref: general.http.client.request_captured_headers\n",
			wantDefinitions: 1,
		},
		{
			name:             "reports missing module metadata",
			wantMissingRoots: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			moduleRoot := t.TempDir()
			require.NoError(t, os.WriteFile(
				filepath.Join(moduleRoot, "go.mod"),
				[]byte("module example.com/custom\n\ngo 1.26\n"),
				0o644,
			))
			if tc.metadata != "" {
				require.NoError(t, os.WriteFile(
					filepath.Join(moduleRoot, instrumentationMetadataFilename),
					[]byte(tc.metadata),
					0o644,
				))
			}
			ruleFile := filepath.Join(moduleRoot, "rules.otelc.yaml")
			require.NoError(t, os.WriteFile(ruleFile, []byte(`custom:
  target: main
  file: hook.go
  path: example.com/custom
`), 0o644))
			moduleRoot = filepath.Dir(ruleFileKey(ruleFile))

			sp := newTestSetupPhase()
			sp.ruleConfig = ruleFile
			rules, err := sp.loadRules(t.Context(), nil)
			require.NoError(t, err)
			require.Len(t, rules, 1)
			matched := rule.NewInstRuleSet("example.com/app")
			matched.AddFileRule(rules[0].(*rule.InstFileRule))

			result, err := sp.validateSelectedConfigurationMetadata(
				[]*rule.InstRuleSet{matched}, configuration.CatalogDefinitions,
			)
			require.NoError(t, err)
			assert.Len(t, result.Definitions, tc.wantDefinitions)
			if tc.wantMissingRoots {
				assert.Equal(t, []string{moduleRoot}, result.ModulesWithoutMetadata)
			} else {
				assert.Empty(t, result.ModulesWithoutMetadata)
			}
		})
	}
}

func TestLoadRules_InvalidVersionRange(t *testing.T) {
	content := `broken:
  target: main
  version: "v1.0.0,"
  func: Example
  raw: "_ = 1"`

	p := writeCustomRules(t, "broken.yaml", content)
	t.Setenv(util.EnvOtelcRules, "")

	sp := newTestSetupPhase()
	sp.ruleConfig = p

	_, err := sp.loadRules(t.Context(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `rule "broken"`)
	assert.Contains(t, err.Error(), `version "v1.0.0,"`)
}

func TestDoSequenceLoadsAllExpandedRules(t *testing.T) {
	// A single YAML entry whose do: sequence carries multiple modifiers expands
	// into one rule per modifier, all sharing the entry name. loadCustomRules
	// must retain every expanded rule rather than collapsing them by name.
	content := `combo:
  target: main
  where:
    func: Example
  do:
    - inject_hooks:
        before: BeforeExample
        path: example.com/hooks
    - inject_code:
        raw: "_ = 1"`

	p := writeCustomRules(t, "combo.yaml", content)
	t.Setenv(util.EnvOtelcRules, "")

	sp := newTestSetupPhase()
	sp.ruleConfig = p

	rules, err := sp.loadRules(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, rules, 2)
	for _, r := range rules {
		require.Equal(t, "combo", r.GetName())
	}

	// Both modifiers must be represented: inject_hooks -> InstFuncRule and
	// inject_code -> InstRawRule.
	var hasFunc, hasRaw bool
	for _, r := range rules {
		switch r.(type) {
		case *rule.InstFuncRule:
			hasFunc = true
		case *rule.InstRawRule:
			hasRaw = true
		}
	}
	require.True(t, hasFunc, "expected an InstFuncRule from inject_hooks")
	require.True(t, hasRaw, "expected an InstRawRule from inject_code")

	// The same file given two times is loaded one time, so the count stays
	// at 2 (not 4).
	sp = newTestSetupPhase()
	sp.ruleConfig = p + "," + p

	rules, err = sp.loadRules(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, rules, 2)
}

func TestLoadRulesFromToolFiles(t *testing.T) {
	t.Run("loads rules from tool files", func(t *testing.T) {
		tmp := t.TempDir()

		rootTool := writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
			"example.com/foo": filepath.Join(tmp, "foo"),
		})
		fooDir := filepath.Join(tmp, "foo")
		writeInstrumentationModule(t, fooDir, "example.com/foo", true, nil)

		rules, moduleRoots, err := loadRulesFromToolFiles(t.Context(), []string{rootTool}, util.Version)
		require.NoError(t, err)
		require.Len(t, rules, 1)
		require.Equal(t, "dummyrule", rules[0].GetName())
		assert.Equal(t, fooDir, moduleRoots[rules[0]])
	})

	t.Run("loads nested tool files recursively", func(t *testing.T) {
		tmp := t.TempDir()

		rootTool := writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
			"example.com/foo": filepath.Join(tmp, "foo"),
		})
		writeInstrumentationModule(t, filepath.Join(tmp, "foo"), "example.com/foo", false, map[string]string{
			"example.com/bar": filepath.Join(tmp, "bar"),
		})
		writeInstrumentationModule(t, filepath.Join(tmp, "bar"), "example.com/bar", true, nil)

		rules, moduleRoots, err := loadRulesFromToolFiles(t.Context(), []string{rootTool}, util.Version)
		require.NoError(t, err)
		require.Len(t, rules, 1)
		require.Equal(t, "dummyrule", rules[0].GetName())
		assert.Equal(t, filepath.Join(tmp, "bar"), moduleRoots[rules[0]])
	})

	t.Run("duplicate rule names from different packages are preserved", func(t *testing.T) {
		tmp := t.TempDir()

		rootTool := writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
			"example.com/foo": filepath.Join(tmp, "foo"),
			"example.com/bar": filepath.Join(tmp, "bar"),
		})

		// foo and bar both define a rule with the same name.
		writeInstrumentationModule(t, filepath.Join(tmp, "foo"), "example.com/foo", true, nil)
		writeInstrumentationModule(t, filepath.Join(tmp, "bar"), "example.com/bar", true, nil)

		rules, moduleRoots, err := loadRulesFromToolFiles(t.Context(), []string{rootTool}, util.Version)
		require.NoError(t, err)
		require.Len(t, rules, 2)
		require.Equal(t, "dummyrule", rules[0].GetName())
		require.Equal(t, "dummyrule", rules[1].GetName())
		assert.ElementsMatch(t, []string{filepath.Join(tmp, "foo"), filepath.Join(tmp, "bar")}, []string{
			moduleRoots[rules[0]], moduleRoots[rules[1]],
		})
	})

	// When the root tool file imports a package and one of its sub-packages,
	// the walk of the parent package directory also finds the rule files of
	// the sub-package. Each rule file must be loaded only one time.
	for _, tc := range []struct {
		name      string
		subGoFile string
	}{
		{name: "regular sub-package", subGoFile: "package sub\n"},
		{name: "tools-only sub-package", subGoFile: "//go:build tools\n\npackage sub\n"},
	} {
		t.Run("rule files shared by overlapping imports are loaded once: "+tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			fooDir := filepath.Join(tmp, "foo")

			writeInstrumentationModule(t, fooDir, "example.com/foo", true, nil)
			subDir := filepath.Join(fooDir, "sub")
			writeOverlapSubPackage(t, subDir, tc.subGoFile)

			rootTool := writeOverlapRootModule(t, tmp, fooDir, "example.com/foo", "example.com/foo/sub")

			rules, _, err := loadRulesFromToolFiles(t.Context(), []string{rootTool}, util.Version)
			require.NoError(t, err)
			require.ElementsMatch(t, []string{"dummyrule", "subrule"}, ruleNames(rules))
		})
	}

	t.Run("rule files shared by overlapping imports are loaded once in any import order", func(t *testing.T) {
		tmp := t.TempDir()
		fooDir := filepath.Join(tmp, "foo")

		writeInstrumentationModule(t, fooDir, "example.com/foo", true, nil)
		writeOverlapSubPackage(t, filepath.Join(fooDir, "sub"), "package sub\n")

		// The sub-package comes first in the tool file this time.
		rootTool := writeOverlapRootModule(t, tmp, fooDir, "example.com/foo/sub", "example.com/foo")

		rules, _, err := loadRulesFromToolFiles(t.Context(), []string{rootTool}, util.Version)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"dummyrule", "subrule"}, ruleNames(rules))
	})

	t.Run("returns instrumentation walk errors", func(t *testing.T) {
		tmp := t.TempDir()

		rootTool := writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
			"example.com/notinstrumentation": filepath.Join(tmp, "notinstrumentation"),
		})

		// Valid module, but not an instrumentation package.
		writeInstrumentationModule(t, filepath.Join(tmp, "notinstrumentation"), "example.com/notinstrumentation",
			false, nil)

		_, _, err := loadRulesFromToolFiles(t.Context(), []string{rootTool}, util.Version)
		require.ErrorIs(t, err, errNotInstrumentation)
	})
}

// writeOverlapSubPackage writes a sub-package with one rule file (rule name
// "subrule") in dir. goFile is the content of the only Go file.
func writeOverlapSubPackage(t *testing.T, dir, goFile string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub.go"), []byte(goFile), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub.otelc.yml"), []byte(`subrule:
  target: main
  where:
    func: Example
  do:
    - inject_code:
        raw: "_ = 2"
`), 0o644))
}

// writeOverlapRootModule writes a root module in dir that requires the
// example.com/foo module (replaced by fooDir), and a tool file that imports
// the given import paths in the given order. It returns the tool file path.
func writeOverlapRootModule(t *testing.T, dir, fooDir string, imports ...string) string {
	t.Helper()

	goMod := "module example.com/root\n\ngo 1.25\n\n" +
		"require example.com/foo v0.0.0-00010101000000-000000000000\n\n" +
		"replace example.com/foo => " + fooDir + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dummy.go"), []byte("package dummy\n"), 0o644))

	toolFile := filepath.Join(dir, toolFileCanonical)
	writeToolFile(t, toolFile, imports...)
	return toolFile
}

func TestRuleFileKey(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.otelc.yml")
	require.NoError(t, os.WriteFile(file, []byte(""), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))

	want := ruleFileKey(file)
	assert.True(t, filepath.IsAbs(want))
	assert.Equal(t, want, ruleFileKey(filepath.Join(dir, "sub", "..", "a.otelc.yml")))

	// A path that does not exist gives its absolute, cleaned form.
	assert.Equal(t, filepath.Join(dir, "missing.otelc.yml"),
		ruleFileKey(filepath.Join(dir, "x", "..", "missing.otelc.yml")))

	t.Run("relative path", func(t *testing.T) {
		t.Chdir(dir)
		assert.Equal(t, want, ruleFileKey("a.otelc.yml"))
	})

	t.Run("symbolic link", func(t *testing.T) {
		link := filepath.Join(dir, "link")
		if err := os.Symlink(dir, link); err != nil {
			t.Skipf("cannot create symbolic link: %v", err)
		}
		assert.Equal(t, want, ruleFileKey(filepath.Join(link, "a.otelc.yml")))
	})

	t.Run("dot-dot through a symbolic link does not collide with the link's sibling", func(t *testing.T) {
		// base/link -> other/sub. base/link/../r.yml resolves, through the
		// link, to other/r.yml on disk. filepath.Abs alone would instead
		// clean ".." lexically against "link" and land on base/r.yml, a
		// different file. The path must be built by plain concatenation,
		// not filepath.Join: Join calls Clean internally and would collapse
		// the ".." itself before ruleFileKey ever saw it, same as the raw
		// string a shell command line would pass in.
		base := t.TempDir()
		other := t.TempDir()
		sub := filepath.Join(other, "sub")
		require.NoError(t, os.Mkdir(sub, 0o755))
		link := filepath.Join(base, "link")
		if err := os.Symlink(sub, link); err != nil {
			t.Skipf("cannot create symbolic link: %v", err)
		}
		otherFile := filepath.Join(other, "r.yml")
		baseFile := filepath.Join(base, "r.yml")
		require.NoError(t, os.WriteFile(otherFile, []byte(""), 0o644))
		require.NoError(t, os.WriteFile(baseFile, []byte(""), 0o644))

		viaLink := ruleFileKey(link + string(filepath.Separator) + ".." + string(filepath.Separator) + "r.yml")
		assert.Equal(t, ruleFileKey(otherFile), viaLink)
		assert.NotEqual(t, ruleFileKey(baseFile), viaLink)
	})
}

func ruleNames(rules []rule.InstRule) []string {
	names := make([]string, 0, len(rules))
	for _, r := range rules {
		names = append(names, r.GetName())
	}
	return names
}

func TestLoadDefaultRules(t *testing.T) {
	tmp := t.TempDir()

	// Write custom rules to temporary files
	content1 := `h1:
  target: main
  func: Example
  raw: "_ = 1"`
	content2 := `h2:
  target: main
  func: Example
  raw: "_ = 1"`
	p1 := writeCustomRules(t, "r1.yaml", content1)
	p2 := writeCustomRules(t, "r2.yaml", content2)
	writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
		"example.com/foo": filepath.Join(tmp, "foo"),
	})
	writeInstrumentationModule(t, filepath.Join(tmp, "foo"), "example.com/foo", true, nil)
	moduleDirs := []string{tmp}

	// Prepare setup phase and set custom rules via environment variable and flag
	sp := newTestSetupPhase()
	t.Setenv(util.EnvOtelcRules, p1)
	sp.ruleConfig = p2

	// Verify that the custom rule specified by environment variable has
	// higher priority than the custom rule specified by flag
	rules, err := sp.loadRules(t.Context(), moduleDirs)
	require.NoError(t, err)
	require.NotEmpty(t, rules)
	require.Len(t, rules, 1)
	require.Equal(t, "h1", rules[0].GetName())

	// Verify that the custom rule specified by flag has higher priority than
	// default rules
	t.Setenv(util.EnvOtelcRules, "")
	rules, err = sp.loadRules(t.Context(), moduleDirs)
	require.NoError(t, err)
	require.NotEmpty(t, rules)
	require.Len(t, rules, 1)
	require.Equal(t, "h2", rules[0].GetName())

	// Verify that when both custom rule specified by environment variable and flag are empty,
	// rules are loaded from otel.instrumentation.go/otelc.tool.go file.
	t.Setenv(util.EnvOtelcRules, "")
	sp.ruleConfig = ""
	rules, err = sp.loadRules(t.Context(), moduleDirs)
	require.NoError(t, err)
	require.NotEmpty(t, rules)
	require.Len(t, rules, 1)
	require.Equal(t, "dummyrule", rules[0].GetName()) // writeInstrumentationModule adds a rule named "dummyrule"

	// Verify that when no rules are found, no error is returned and nil is returned.
	os.Remove(filepath.Join(tmp, toolFileCanonical))
	rules, err = sp.loadRules(t.Context(), moduleDirs)
	require.NoError(t, err)
	require.Nil(t, rules)
}

func TestLoadRules_ExtraRulesCombinedWithToolFiles(t *testing.T) {
	tmp := t.TempDir()
	extra1 := writeCustomRules(t, "extra1.yaml", `extra1:
  target: main
  file: extra1.go
  path: example.com/extra1`)
	extra2 := writeCustomRules(t, "extra2.yaml", `extra2:
  target: main
  file: extra2.go
  path: example.com/extra2`)
	base := writeCustomRules(t, "base.yaml", `base:
  target: main
  file: base.go
  path: example.com/base`)

	writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
		"example.com/foo": filepath.Join(tmp, "foo"),
	})
	writeInstrumentationModule(t, filepath.Join(tmp, "foo"), "example.com/foo", true, nil)
	moduleDirs := []string{tmp}

	// Tool files + OTELC_EXTRA_RULES combine in deterministic order (base first, then extra).
	t.Setenv(util.EnvOtelcRules, "")
	t.Setenv(util.EnvOtelcExtraRules, extra1)
	sp := newTestSetupPhase()
	rules, err := sp.loadRules(t.Context(), moduleDirs)
	require.NoError(t, err)
	require.Len(t, rules, 2)
	assert.Equal(t, "dummyrule", rules[0].GetName())
	assert.Equal(t, "extra1", rules[1].GetName())

	// extraRuleConfig (--extra-rules) takes precedence over OTELC_EXTRA_RULES.
	sp.extraRuleConfig = extra2
	rules, err = sp.loadRules(t.Context(), moduleDirs)
	require.NoError(t, err)
	require.Len(t, rules, 2)
	assert.Equal(t, "dummyrule", rules[0].GetName())
	assert.Equal(t, "extra2", rules[1].GetName())

	// --rules + --extra-rules also combine.
	sp.ruleConfig = base
	rules, err = sp.loadRules(t.Context(), moduleDirs)
	require.NoError(t, err)
	require.Len(t, rules, 2)
	assert.Equal(t, "base", rules[0].GetName())
	assert.Equal(t, "extra2", rules[1].GetName())

	// Extra rules still load when no base rules are present.
	sp.ruleConfig = ""
	require.NoError(t, os.Remove(filepath.Join(tmp, toolFileCanonical)))
	rules, err = sp.loadRules(t.Context(), moduleDirs)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, "extra2", rules[0].GetName())

	// Nonexistent extra rules path returns an error.
	sp.extraRuleConfig = filepath.Join(tmp, "nonexistent-extra.yaml")
	_, err = sp.loadRules(t.Context(), moduleDirs)
	require.Error(t, err)
}

func TestLoadRules_DeduplicatesOverlappingBaseAndExtraFiles(t *testing.T) {
	tmp := t.TempDir()
	shared := writeCustomRules(t, "shared.yaml", `shared:
  target: main
  func: Handler
  path: example.com/hooks
  before: BeforeHook
  after: AfterHook`)
	extra := writeCustomRules(t, "extra.yaml", `extra:
  target: main
  file: extra.go
  path: example.com/extra`)

	writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
		"example.com/foo": filepath.Join(tmp, "foo"),
	})
	writeInstrumentationModule(t, filepath.Join(tmp, "foo"), "example.com/foo", true, nil)
	toolRuleFile := filepath.Join(tmp, "foo", "dummy.otelc.yml")

	// Overlapping --rules and --extra-rules on the same file loads its rules once.
	t.Setenv(util.EnvOtelcRules, "")
	t.Setenv(util.EnvOtelcExtraRules, "")
	sp := newTestSetupPhase()
	sp.ruleConfig = shared
	sp.extraRuleConfig = shared + "," + extra
	rules, err := sp.loadRules(t.Context(), []string{tmp})
	require.NoError(t, err)
	require.Len(t, rules, 2, "shared rule should appear once plus extra")
	assert.Equal(t, "shared", rules[0].GetName())
	assert.Equal(t, "extra", rules[1].GetName())

	// Overlapping tool-file rule and --extra-rules loads the tool rule file once.
	sp.ruleConfig = ""
	sp.extraRuleConfig = toolRuleFile + "," + extra
	rules, err = sp.loadRules(t.Context(), []string{tmp})
	require.NoError(t, err)
	require.Len(t, rules, 2)
	assert.Equal(t, "dummyrule", rules[0].GetName())
	assert.Equal(t, "extra", rules[1].GetName())
}

func TestPreciseMatching_WhereFileFilter(t *testing.T) {
	matchFile := writeGoSource(t, "match.go", "package main\n\ntype Server struct{}\n\nfunc Handler() {}\n")
	noMatchFile := writeGoSource(t, "nomatch.go", "package main\n\nfunc Handler() {}\n")

	dep := &Dependency{
		ImportPath: "example.com/svc",
		Sources:    []string{matchFile, noMatchFile},
	}

	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "test-where-file",
			Target: rule.NewTarget("example.com/svc"),
			Where: &rule.WhereDef{
				File: &rule.FilterDef{HasStruct: "Server"},
			},
		},
		Func:   "Handler",
		Before: "BeforeHandler",
		Path:   "example.com/hooks",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)

	result, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{funcRule}, set)
	require.NoError(t, err)
	require.Len(t, result.FuncRules, 1)
	require.Contains(t, result.FuncRules, matchFile)
}

func TestPreciseMatching_WhereFileAllOf(t *testing.T) {
	// all-of requires the file to declare BOTH a Handler func and a Server
	// struct. Only match.go satisfies both; nomatch.go is gated out.
	matchFile := writeGoSource(t, "match.go", "package main\n\ntype Server struct{}\n\nfunc Handler() {}\n")
	noMatchFile := writeGoSource(t, "nomatch.go", "package main\n\nfunc Handler() {}\n")

	dep := &Dependency{
		ImportPath: "example.com/svc",
		Sources:    []string{matchFile, noMatchFile},
	}

	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "test-where-file-all-of",
			Target: rule.NewTarget("example.com/svc"),
			Where: &rule.WhereDef{
				File: &rule.FilterDef{
					AllOf: []rule.FilterDef{
						{HasFunc: "Handler"},
						{HasStruct: "Server"},
					},
				},
			},
		},
		Func:   "Handler",
		Before: "BeforeHandler",
		Path:   "example.com/hooks",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)

	result, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{funcRule}, set)
	require.NoError(t, err)
	require.Len(t, result.FuncRules, 1)
	require.Contains(t, result.FuncRules, matchFile)
	require.NotContains(t, result.FuncRules, noMatchFile)
}

func TestPreciseMatching_CallRuleAddedToFilesThatImportItsPackage(t *testing.T) {
	callFile := writeGoSource(
		t,
		"calls.go",
		"package main\n\nimport \"unsafe\"\n\nfunc CallSizeof() {\n\t_ = unsafe.Sizeof(42)\n}\n",
	)
	importOnlyFile := writeGoSource(
		t,
		"import_only.go",
		"package main\n\nimport \"unsafe\"\n\nvar _ unsafe.Pointer\n",
	)
	noImportFile := writeGoSource(t, "other.go", "package main\n\nfunc Helper() { println(\"hi\") }\n")

	dep := &Dependency{
		ImportPath: "example.com/app",
		Sources:    []string{callFile, importOnlyFile, noImportFile},
	}

	callRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "wrap-sizeof",
			Target: rule.NewTarget("example.com/app"),
		},
		FunctionCall: "unsafe.Sizeof",
		ImportPath:   "unsafe",
		FuncName:     "Sizeof",
		Replace:      "Wrapper({{ . }})",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)

	result, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{callRule}, set)
	require.NoError(t, err)
	require.Len(t, result.CallRules, 1)
	require.Contains(t, result.CallRules, callFile)
	require.NotContains(t, result.CallRules, importOnlyFile)
	require.NotContains(t, result.CallRules, noImportFile)
}

// A method call can be on a value whose type comes from a package that the
// file does not import, so a method_call rule stays on every file.
func TestPreciseMatching_MethodCallRuleAddedToAllFiles(t *testing.T) {
	noImportFile := writeGoSource(
		t,
		"do.go",
		"package main\n\nimport \"example.com/clients\"\n\nfunc Do() { clients.Default().Do(nil) }\n",
	)

	dep := &Dependency{
		ImportPath: "example.com/app",
		Sources:    []string{noImportFile},
	}

	callRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "wrap-client-do",
			Target: rule.NewTarget("example.com/app"),
		},
		MethodCall: "(*net/http.Client).Do",
		ImportPath: "net/http",
		RecvType:   "*Client",
		FuncName:   "Do",
		Replace:    "Wrapper({{ . }})",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)

	result, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{callRule}, set)
	require.NoError(t, err)
	require.Contains(t, result.CallRules, noImportFile)
}

// A package can only call a method of a type when it depends on the package
// of the type, so runMatch drops a method_call rule for any other package.
// Other rules for the same package are kept.
func TestRunMatch_MethodCallRuleNeedsReceiverPackage(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")
	userFile := writeGoSource(t, "user.go", "package user\n\nfunc Run() { client().Do(nil) }\n")
	otherFile := writeGoSource(t, "other.go", "package other\n\nfunc Run() { client().Do(nil) }\n")
	clientsPkg := &packages.Package{PkgPath: "example.com/clients"}
	sp := newTestSetupPhase()
	sp.imports = &importGraph{}
	sp.imports.add([]*packages.Package{
		{
			PkgPath: "example.com/user",
			GoFiles: []string{userFile},
			Imports: map[string]*packages.Package{"example.com/clients": clientsPkg},
		},
		{PkgPath: "example.com/other", GoFiles: []string{otherFile}},
	})

	glob := rule.NewTarget("**")
	methodRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "wrap-client-do", Target: glob},
		MethodCall:   "example.com/clients.*Client.Do",
		ImportPath:   "example.com/clients",
		RecvType:     "*Client",
		FuncName:     "Do",
		Replace:      "{{ . }}",
	}
	funcRule := &rule.InstFuncRule{InstBaseRule: rule.InstBaseRule{Name: "hook-run", Target: glob}, Func: "Run"}
	globRules := []targetRule{
		{target: &methodRule.Target, rule: methodRule},
		{target: &funcRule.Target, rule: funcRule},
	}

	userDep := &Dependency{ImportPath: "example.com/user", Sources: []string{userFile}}
	userSet, err := sp.runMatch(t.Context(), userDep, nil, globRules)
	require.NoError(t, err)
	assert.Len(t, userSet.CallRules[userFile], 1)
	assert.Len(t, userSet.FuncRules[userFile], 1)

	otherDep := &Dependency{ImportPath: "example.com/other", Sources: []string{otherFile}}
	otherSet, err := sp.runMatch(t.Context(), otherDep, nil, globRules)
	require.NoError(t, err)
	assert.Empty(t, otherSet.CallRules)
	assert.Len(t, otherSet.FuncRules[otherFile], 1, "only the method_call rule is dropped")

	data, err := os.ReadFile(filepath.Join(setupDebugDir(otherDep.ImportPath), "setup.matches.jsonl"))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"rule":"wrap-client-do"`)
	assert.Contains(t, string(data), `"reason":"receiver_not_in_deps"`)
}

func TestPreciseMatching_LitRuleAddedToFilesThatImportItsPackage(t *testing.T) {
	litFile := writeGoSource(
		t,
		"transport.go",
		"package main\n\nimport \"net/http\"\n\nvar T = &http.Transport{}\n",
	)
	noImportFile := writeGoSource(t, "other.go", "package main\n\nfunc Helper() { println(\"hi\") }\n")

	dep := &Dependency{
		ImportPath: "example.com/app",
		Sources:    []string{litFile, noImportFile},
	}

	litRule := &rule.InstLitRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "transport-literal",
			Target: rule.NewTarget("example.com/app"),
		},
		StructLiteral: "net/http.Transport",
		ImportPath:    "net/http",
		TypeName:      "Transport",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)

	result, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{litRule}, set)
	require.NoError(t, err)
	require.Len(t, result.LitRules, 1)
	require.Contains(t, result.LitRules, litFile)
	require.NotContains(t, result.LitRules, noImportFile)
}

func TestPreciseMatching_WhereFileOneOf(t *testing.T) {
	// one-of matches the file when it declares EITHER backend driver. The match
	// file declares PostgresDriver (one of the two), so Open is selected; the
	// no-match file declares neither, so it is gated out.
	matchFile := writeGoSource(t, "match.go", "package main\n\ntype PostgresDriver struct{}\n\nfunc Open() {}\n")
	noMatchFile := writeGoSource(t, "nomatch.go", "package main\n\nfunc Open() {}\n")

	dep := &Dependency{
		ImportPath: "example.com/svc",
		Sources:    []string{matchFile, noMatchFile},
	}

	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "test-where-file-one-of",
			Target: rule.NewTarget("example.com/svc"),
			Where: &rule.WhereDef{
				File: &rule.FilterDef{
					OneOf: []rule.FilterDef{
						{HasStruct: "MySQLDriver"},
						{HasStruct: "PostgresDriver"},
					},
				},
			},
		},
		Func:   "Open",
		Before: "BeforeOpen",
		Path:   "example.com/hooks",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)

	result, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{funcRule}, set)
	require.NoError(t, err)
	require.Len(t, result.FuncRules, 1)
	require.Contains(t, result.FuncRules, matchFile)
	require.NotContains(t, result.FuncRules, noMatchFile)
}

func TestPreciseMatching_WhereFileNot(t *testing.T) {
	// not negates the inner predicate: the rule applies to files that do NOT
	// declare MockConn. The match file defines Connect but no MockConn, so the
	// negation holds and Connect is selected; the no-match file declares a
	// MockConn test double, so the negation fails and the rule is gated out.
	matchFile := writeGoSource(t, "match.go", "package main\n\nfunc Connect() {}\n")
	noMatchFile := writeGoSource(t, "nomatch.go", "package main\n\ntype MockConn struct{}\n\nfunc Connect() {}\n")

	dep := &Dependency{
		ImportPath: "example.com/svc",
		Sources:    []string{matchFile, noMatchFile},
	}

	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "test-where-file-not",
			Target: rule.NewTarget("example.com/svc"),
			Where: &rule.WhereDef{
				File: &rule.FilterDef{
					Not: &rule.FilterDef{HasStruct: "MockConn"},
				},
			},
		},
		Func:   "Connect",
		Before: "BeforeConnect",
		Path:   "example.com/hooks",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)

	result, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{funcRule}, set)
	require.NoError(t, err)
	require.Len(t, result.FuncRules, 1)
	require.Contains(t, result.FuncRules, matchFile)
	require.NotContains(t, result.FuncRules, noMatchFile)
}

func TestPreciseMatching_IsTestFilter(t *testing.T) {
	// A test build is identified by _test.go files in the compile's source set —
	// what `go test` feeds the compiler — not by the import path. is_test:true
	// matches every file in such a build, including the production handler.go;
	// is_test:false matches only non-test builds. Handle lives in handler.go, so
	// adding handler_test.go to the source set is what flips the build to a test
	// build without moving the matched function.
	prodSrc := writeGoSource(t, "handler.go", "package main\n\nfunc Handle() {}\n")
	testSrc := writeGoSource(t, "handler_test.go",
		"package main\n\nimport \"testing\"\n\nfunc TestHandle(t *testing.T) { Handle() }\n")

	tests := []struct {
		name        string
		shouldMatch bool // where.file.is_test
		sources     []string
		wantMatched bool
	}{
		{
			name:        "is_test=true matches a test build",
			shouldMatch: true,
			sources:     []string{prodSrc, testSrc},
			wantMatched: true,
		},
		{
			name:        "is_test=true does not match a non-test build",
			shouldMatch: true,
			sources:     []string{prodSrc},
			wantMatched: false,
		},
		{
			name:        "is_test=false matches a non-test build",
			shouldMatch: false,
			sources:     []string{prodSrc},
			wantMatched: true,
		},
		{
			name:        "is_test=false does not match a test build",
			shouldMatch: false,
			sources:     []string{prodSrc, testSrc},
			wantMatched: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shouldMatch := tt.shouldMatch
			funcRule := &rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "test-is-test-filter",
					Target: rule.NewTarget("example.com/svc"),
					Where: &rule.WhereDef{
						File: &rule.FilterDef{IsTest: &shouldMatch},
					},
				},
				Func:   "Handle",
				Before: "BeforeHandle",
				Path:   "example.com/hooks",
			}

			dep := &Dependency{
				ImportPath: "example.com/svc",
				Sources:    tt.sources,
			}

			sp := newTestSetupPhase()
			set := rule.NewInstRuleSet(dep.ImportPath)

			result, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{funcRule}, set)
			require.NoError(t, err)

			if tt.wantMatched {
				require.Len(t, result.FuncRules, 1,
					"is_test=%v with sources %v: expected rule to match", tt.shouldMatch, tt.sources)
			} else {
				require.Empty(t, result.FuncRules,
					"is_test=%v with sources %v: expected rule not to match", tt.shouldMatch, tt.sources)
			}
		})
	}
}

func TestPreciseMatching_WhereFileFilterBuildError(t *testing.T) {
	srcFile := writeGoSource(t, "src.go", "package main\n\nfunc Foo() {}\n")

	dep := &Dependency{
		ImportPath: "example.com/svc",
		Sources:    []string{srcFile},
	}

	badRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "bad-where-file",
			Target: rule.NewTarget("example.com/svc"),
			Where: &rule.WhereDef{
				File: &rule.FilterDef{HasFunc: "Foo", HasStruct: "Bar"},
			},
		},
		Func: "Foo",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)

	_, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{badRule}, set)
	require.Error(t, err)
	require.ErrorContains(t, err,
		"where.file has multiple active predicates (has_func, has_struct); combine them with all-of")
}

// Helper functions for constructing test data

func newTestSetupPhase() *setupPhase {
	return &setupPhase{
		logger: slog.New(slog.DiscardHandler),
	}
}

func newTestFuncRule(path, target string) *rule.InstFuncRule {
	return &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Target: rule.NewTarget(target),
		},
		Path: path,
	}
}

func newTestFileRule(path, target string) *rule.InstFileRule {
	return &rule.InstFileRule{
		InstBaseRule: rule.InstBaseRule{
			Target: rule.NewTarget(target),
		},
		Path: path,
	}
}

func newTestRuleSet(
	modulePath string,
	funcRules []*rule.InstFuncRule,
	fileRules []*rule.InstFileRule,
) *rule.InstRuleSet {
	rs := rule.NewInstRuleSet(modulePath)
	// One file key per rule. Filing them all under a single key leaves the
	// per-file map with no order to get wrong, which is how the flattening
	// bug in #1526 stayed invisible to every test using this helper. The
	// zero-padded names keep lexical order equal to insertion order.
	for i, fr := range funcRules {
		rs.AddFuncRule(filepath.Join(os.TempDir(), fmt.Sprintf("file%02d.go", i)), fr)
	}
	for _, fr := range fileRules {
		rs.AddFileRule(fr)
	}
	return rs
}

func writeGoSource(t *testing.T, name, content string) string {
	path := filepath.Join(t.TempDir(), name)
	err := os.WriteFile(path, []byte(content), 0o644)
	require.NoError(t, err)
	return path
}

func TestRunMatch_FileRuleOnlySetsPackageName(t *testing.T) {
	dir := t.TempDir()
	srcFile := filepath.Join(dir, "mypkg.go")
	err := os.WriteFile(srcFile, []byte("package mypkg\n"), 0o644)
	require.NoError(t, err)

	const importPath = "example.com/mypkg"

	yamlContent := []byte(`
file: hook.go
target: example.com/mypkg
path: example.com/mypkg
`)
	fileRule, err := rule.NewInstFileRule(yamlContent, "test-file-rule")
	require.NoError(t, err)

	dep := &Dependency{
		ImportPath: importPath,
		Sources:    []string{srcFile},
		CgoFiles:   make(map[string]string),
	}

	rulesByTarget := map[string][]rule.InstRule{
		importPath: {fileRule},
	}

	sp := newTestSetupPhase()
	set, err := sp.runMatch(t.Context(), dep, rulesByTarget, nil)
	require.NoError(t, err)
	require.NotNil(t, set)

	assert.Equal(t, "mypkg", set.PackageName)
	assert.False(t, set.IsEmpty(), "rule set must contain the file rule")
}

func TestRunMatch_FuncRuleSignatureFilters(t *testing.T) {
	dir := t.TempDir()
	srcFile := filepath.Join(dir, "mypkg.go")
	err := os.WriteFile(srcFile, []byte(`package mypkg

func Target(value string) error { return nil }
`), 0o644)
	require.NoError(t, err)

	const importPath = "example.com/mypkg"
	matchingSig := rule.FuncSignature{Args: []string{"string"}, Returns: []string{"error"}}
	nonMatchingSig := rule.FuncSignature{Args: []string{"int"}, Returns: []string{"error"}}
	matchingRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "matching", Target: rule.NewTarget(importPath)},
		Func:         "Target",
		Before:       "BeforeTarget",
		Signature:    &matchingSig,
	}
	nonMatchingRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "non-matching", Target: rule.NewTarget(importPath)},
		Func:         "Target",
		Before:       "BeforeTarget",
		Signature:    &nonMatchingSig,
	}

	dep := &Dependency{
		ImportPath: importPath,
		Sources:    []string{srcFile},
		CgoFiles:   make(map[string]string),
	}
	rulesByTarget := map[string][]rule.InstRule{
		importPath: {matchingRule, nonMatchingRule},
	}

	sp := newTestSetupPhase()
	set, err := sp.runMatch(t.Context(), dep, rulesByTarget, nil)
	require.NoError(t, err)
	require.NotNil(t, set)

	matchedFuncRules := set.AllFuncRules()
	require.Len(t, matchedFuncRules, 1)
	assert.Equal(t, "matching", matchedFuncRules[0].Name)
}

func TestRunMatch_RecordsCandidateRules(t *testing.T) {
	srcFile := writeGoSource(t, "mypkg.go", "package mypkg\n\nfunc Target() {}\n")

	const importPath = "example.com/mypkg"
	newRule := func(name, funcName, version string) *rule.InstFuncRule {
		return &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    name,
				Target:  rule.NewTarget(importPath),
				Version: version,
			},
			Func:   funcName,
			Before: "BeforeTarget",
		}
	}
	matchingRule := newRule("matching", "Target", "")
	inRangeRule := newRule("in-range", "Target", "v1.0.0,v2.0.0")
	missingFuncRule := newRule("missing-func", "Missing", "")
	outOfRangeRule := newRule("out-of-range", "Target", "v2.0.0")
	otherPkgRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "other-pkg", Target: rule.NewTarget("example.com/other")},
		Func:         "Target",
		Before:       "BeforeTarget",
	}

	dep := &Dependency{
		ImportPath: importPath,
		Version:    "v1.2.0",
		Sources:    []string{srcFile},
		CgoFiles:   make(map[string]string),
	}
	rulesByTarget := map[string][]rule.InstRule{
		importPath:          {matchingRule, inRangeRule, missingFuncRule, outOfRangeRule},
		"example.com/other": {otherPkgRule},
	}

	sp := newTestSetupPhase()
	sp.candidateRules = newCandidateRules()
	set, err := sp.runMatch(t.Context(), dep, rulesByTarget, nil)
	require.NoError(t, err)

	assert.True(t, sp.candidateRules.contains(matchingRule))
	assert.True(t, sp.candidateRules.contains(inRangeRule))
	assert.True(t, sp.candidateRules.contains(missingFuncRule),
		"a rule whose package is in the build is a candidate even if it matches nothing")
	assert.False(t, sp.candidateRules.contains(outOfRangeRule),
		"a rule whose version range excludes the dependency is not a candidate")
	assert.False(t, sp.candidateRules.contains(otherPkgRule),
		"a rule that targets another package is not a candidate")

	matchedNames := make([]string, 0, 2)
	for _, r := range set.AllFuncRules() {
		matchedNames = append(matchedNames, r.Name)
	}
	assert.ElementsMatch(t, []string{"matching", "in-range"}, matchedNames)
}

func TestFilterCandidateRules_TestRunnerIsNotACandidate(t *testing.T) {
	srcFile := writeGoSource(t, "main.go", "package main\n\nfunc main() {}\n")
	tests := []struct {
		name string
		dep  *Dependency
		want bool
	}{
		{
			name: "generated test runner",
			dep:  &Dependency{ImportPath: "main", IsTest: true},
			want: false,
		},
		{
			name: "main package",
			dep:  &Dependency{ImportPath: "main", Sources: []string{srcFile}},
			want: true,
		},
		{
			name: "test compile with sources",
			dep:  &Dependency{ImportPath: "main", IsTest: true, Sources: []string{srcFile}},
			want: true,
		},
		{
			name: "normal compile whose sources were not resolved",
			dep:  &Dependency{ImportPath: "main"},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &rule.InstRawRule{
				InstBaseRule: rule.InstBaseRule{Name: "r", Target: rule.NewTarget("main"), Required: true},
				Func:         "main",
				Raw:          "_ = 0",
			}
			sp := newTestSetupPhase()
			sp.candidateRules = newCandidateRules()

			filtered := sp.filterCandidateRules(tt.dep, []rule.InstRule{r})

			assert.Equal(t, tt.want, sp.candidateRules.contains(r))
			assert.Len(t, filtered, 1, "the rule must still be matched against the package")
		})
	}
}

func TestParseRuleFromYamlDeterministicOrder(t *testing.T) {
	yamlContent := []byte(`
zebra:
  target: main
  func: Example
  raw: "_ = 1"
alpha:
  target: main
  func: Example
  raw: "_ = 1"
mangle:
  target: main
  func: Example
  raw: "_ = 1"
`)

	doc, err := rule.ParseFile(yamlContent)
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 3)

	names := make([]string, len(rules))
	for i, r := range rules {
		names[i] = r.GetName()
	}
	require.Equal(t, []string{"alpha", "mangle", "zebra"}, names)
}

func TestParseRuleFromYamlMinimumVersion(t *testing.T) {
	doc, err := rule.ParseFile([]byte(`version: "v1.0.0"
hook:
  target: main
  func: Example
  raw: "_ = 1"
`))
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, "hook", rules[0].GetName())
}

func TestCheckRuleFileVersion(t *testing.T) {
	t.Run("accepts supported requirement", func(t *testing.T) {
		doc, parseErr := rule.ParseFile([]byte(`version: "v1.0.0"`))
		require.NoError(t, parseErr)
		err := checkRuleFileVersion(t.Context(), "otelc.yaml", doc, "v1.1.0")
		require.NoError(t, err)
	})

	t.Run("rejects newer requirement", func(t *testing.T) {
		doc, parseErr := rule.ParseFile([]byte(`version: "v1.1.0"`))
		require.NoError(t, parseErr)
		err := checkRuleFileVersion(t.Context(), "client.otelc.yaml", doc, "v1.0.0")
		require.ErrorContains(t, err, "client.otelc.yaml")
		require.ErrorContains(t, err, "requires otelc >= v1.1.0")
	})

	t.Run("rejects malformed metadata", func(t *testing.T) {
		_, err := rule.ParseFile([]byte(`version: 1`))
		require.ErrorContains(t, err, "minimum otelc version must be a string")
	})

	t.Run("warns for legacy file", func(t *testing.T) {
		var output bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&output, nil))
		ctx := util.ContextWithLogger(t.Context(), logger)
		doc, parseErr := rule.ParseFile([]byte("rule: {}"))
		require.NoError(t, parseErr)
		err := checkRuleFileVersion(ctx, "otelc.yaml", doc, util.Version)
		require.NoError(t, err)
		assert.Contains(t, output.String(), "no minimum otelc version")
		assert.Contains(t, output.String(), "otelc.yaml")
		assert.Contains(t, output.String(), "v1.0.0")
	})
}

func TestParseRuleFile(t *testing.T) {
	t.Run("parse error", func(t *testing.T) {
		_, err := parseRuleFile(t.Context(), "bad.yaml", []byte("not: valid: yaml:"), util.Version)
		require.ErrorContains(t, err, "bad.yaml")
	})

	t.Run("valid file returns its rules", func(t *testing.T) {
		content := []byte(`my_rule:
  target: main
  func: Example
  raw: "_ = 1"`)
		rules, err := parseRuleFile(t.Context(), "rules.yaml", content, util.Version)
		require.NoError(t, err)
		require.Len(t, rules, 1)
		assert.Equal(t, "my_rule", rules[0].GetName())
	})
}

func TestLoadCustomRulesDecodeErrorLocation(t *testing.T) {
	path := writeCustomRules(t, "bad.otelc.yaml", `version: v1.0.0

first_rule:
  target: main
  where:
    func: Hello
  do:
    - inject_code:
        raw: _ = 0

second_rule:
  target: main
  where:
    func: Hello
  do:
    - inject_hooks:
        path: example.com/app/hooks
        xbefore: BeforeHello
`)

	_, _, err := loadCustomRules(t.Context(), path, util.Version)
	require.ErrorContains(t, err, path+`:18:9: rule "second_rule": field xbefore not found`)
}

func TestLoadCustomRulesDeterministicOrder(t *testing.T) {
	content := `zebra:
  target: main
  func: Example
  raw: "_ = 1"
alpha:
  target: main
  func: Example
  raw: "_ = 1"
mangle:
  target: main
  func: Example
  raw: "_ = 1"`

	p := writeCustomRules(t, "order.yaml", content)

	rules, _, err := loadCustomRules(t.Context(), p, util.Version)
	require.NoError(t, err)
	require.Len(t, rules, 3)

	names := make([]string, len(rules))
	for i, r := range rules {
		names[i] = r.GetName()
	}
	require.Equal(t, []string{"alpha", "mangle", "zebra"}, names)
}

func TestLoadCustomRulesLastRuleNameWins(t *testing.T) {
	// first defines "dup" with two modifiers, second defines "dup" with one.
	// The entry of the last file in the list wins as a unit. A file that is in
	// the list again is loaded one time only, but its position still counts.
	first := writeCustomRules(t, "first.otelc.yml", `dup:
  target: main
  where:
    func: Example
  do:
    - inject_code:
        raw: "_ = 1"
    - inject_code:
        raw: "_ = 11"
onlyfirst:
  target: main
  func: Example
  raw: "_ = 3"`)
	second := writeCustomRules(t, "second.otelc.yml", `dup:
  target: main
  func: Example
  raw: "_ = 2"
onlysecond:
  target: main
  func: Example
  raw: "_ = 4"`)

	rawOf := func(t *testing.T, rules []rule.InstRule, name string) []string {
		t.Helper()
		var raws []string
		for _, r := range rules {
			if r.GetName() != name {
				continue
			}
			raw, ok := r.(*rule.InstRawRule)
			require.True(t, ok, "rule %q must be an InstRawRule", name)
			raws = append(raws, raw.Raw)
		}
		return raws
	}

	t.Run("last file in the list wins", func(t *testing.T) {
		rules, _, err := loadCustomRules(t.Context(), first+","+second, util.Version)
		require.NoError(t, err)
		assert.Equal(t, []string{"_ = 2"}, rawOf(t, rules, "dup"))
		assert.ElementsMatch(t, []string{"dup", "onlyfirst", "onlysecond"}, ruleNames(rules))
	})

	t.Run("order of the list decides", func(t *testing.T) {
		rules, _, err := loadCustomRules(t.Context(), second+","+first, util.Version)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"_ = 1", "_ = 11"}, rawOf(t, rules, "dup"))
		assert.ElementsMatch(t, []string{"dup", "dup", "onlyfirst", "onlysecond"}, ruleNames(rules))
	})

	t.Run("a file given again later wins", func(t *testing.T) {
		rules, _, err := loadCustomRules(t.Context(), first+","+second+","+first, util.Version)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"_ = 1", "_ = 11"}, rawOf(t, rules, "dup"))
		assert.ElementsMatch(t, []string{"dup", "dup", "onlyfirst", "onlysecond"}, ruleNames(rules))
	})

	t.Run("a file found again through a directory wins", func(t *testing.T) {
		rules, _, err := loadCustomRules(t.Context(), first+","+second+","+filepath.Dir(first), util.Version)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"_ = 1", "_ = 11"}, rawOf(t, rules, "dup"))
	})
}

func TestLoadCustomRulesLoadsEachFileOnce(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.otelc.yml")
	// No "version" key: each load of the file logs a legacy-version warning.
	require.NoError(t, os.WriteFile(file, []byte(`hook:
  target: main
  func: Example
  raw: "_ = 1"`), 0o644))

	// Not cleaned on purpose: this is a different string for the same file.
	otherPath := dir + string(os.PathSeparator) + "." + string(os.PathSeparator) + "a.otelc.yml"
	require.NotEqual(t, file, otherPath)

	for name, ruleConfig := range map[string]string{
		"file then directory":   file + "," + dir,
		"directory then file":   dir + "," + file,
		"same file two times":   file + "," + file,
		"same file, other path": file + "," + otherPath,
	} {
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&output, nil))
			ctx := util.ContextWithLogger(t.Context(), logger)

			rules, _, err := loadCustomRules(ctx, ruleConfig, util.Version)
			require.NoError(t, err)
			assert.Equal(t, []string{"hook"}, ruleNames(rules))
			assert.Equal(t, 1, strings.Count(output.String(), "no minimum otelc version"),
				"the rule file must be loaded one time, log:\n%s", output.String())
		})
	}
}

func TestCustomRuleFilesEmptyPath(t *testing.T) {
	files, err := customRuleFiles("")
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestLoadCustomRulesTrailingComma(t *testing.T) {
	p := writeCustomRules(t, "comma.otelc.yml", `hook:
  target: main
  func: Example
  raw: "_ = 1"`)

	want, _, err := loadCustomRules(t.Context(), p, util.Version)
	require.NoError(t, err)

	got, _, err := loadCustomRules(t.Context(), p+",", util.Version)
	require.NoError(t, err)
	assert.Equal(t, ruleNames(want), ruleNames(got))
	assert.Equal(t, []string{"hook"}, ruleNames(got))
}

func TestRunMatch_EmptyRules(t *testing.T) {
	dep := &Dependency{
		ImportPath: "example.com/noop",
		Sources:    []string{},
		CgoFiles:   make(map[string]string),
	}

	sp := newTestSetupPhase()
	set, err := sp.runMatch(t.Context(), dep, map[string][]rule.InstRule{}, nil)
	require.NoError(t, err)
	require.NotNil(t, set)
	assert.True(t, set.IsEmpty())
}

func TestRunMatch_RecordsTestBuild(t *testing.T) {
	sp := newTestSetupPhase()
	for _, isTest := range []bool{false, true} {
		dep := &Dependency{ImportPath: "example.com/lib", CgoFiles: map[string]string{}, IsTest: isTest}
		set, err := sp.runMatch(t.Context(), dep, map[string][]rule.InstRule{}, nil)
		require.NoError(t, err)
		assert.Equal(t, isTest, set.IsTest)
	}
}

func TestRunMatch_FileRuleInvalidSource(t *testing.T) {
	dir := t.TempDir()
	srcFile := filepath.Join(dir, "bad.go")
	err := os.WriteFile(srcFile, []byte("not valid go source {{{"), 0o644)
	require.NoError(t, err)

	const importPath = "example.com/mypkg"

	yamlContent := []byte(`
file: hook.go
target: example.com/mypkg
path: example.com/mypkg
`)
	fileRule, err := rule.NewInstFileRule(yamlContent, "test-file-rule")
	require.NoError(t, err)

	dep := &Dependency{
		ImportPath: importPath,
		Sources:    []string{srcFile},
		CgoFiles:   make(map[string]string),
	}

	rulesByTarget := map[string][]rule.InstRule{
		importPath: {fileRule},
	}

	sp := newTestSetupPhase()
	_, err = sp.runMatch(t.Context(), dep, rulesByTarget, nil)
	assert.Error(t, err, "should fail when source file cannot be parsed")
}

func TestRunMatch_FileRuleNoSources(t *testing.T) {
	const importPath = "example.com/mypkg"

	yamlContent := []byte(`
file: hook.go
target: example.com/mypkg
path: example.com/mypkg
`)
	fileRule, err := rule.NewInstFileRule(yamlContent, "test-file-rule")
	require.NoError(t, err)

	dep := &Dependency{
		ImportPath: importPath,
		Sources:    []string{},
		CgoFiles:   make(map[string]string),
	}

	rulesByTarget := map[string][]rule.InstRule{
		importPath: {fileRule},
	}

	sp := newTestSetupPhase()
	set, err := sp.runMatch(t.Context(), dep, rulesByTarget, nil)
	require.NoError(t, err)
	require.NotNil(t, set)

	assert.Empty(t, set.PackageName)
	assert.False(t, set.IsEmpty())
}

// globFuncRule builds an InstFuncRule targeting Handler with the given target
// pattern, for exercising the exact/glob split in runMatch.
func globFuncRule(name, target string) *rule.InstFuncRule {
	return &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   name,
			Target: rule.NewTarget(target),
		},
		Func:   "Handler",
		Before: "BeforeHandler",
		Path:   "example.com/hooks",
	}
}

func TestRunMatch_GlobTargetMatches(t *testing.T) {
	srcFile := writeGoSource(t, "svc.go", "package users\n\nfunc Handler() {}\n")
	dep := &Dependency{
		ImportPath: "example.com/svc/users",
		Sources:    []string{srcFile},
		CgoFiles:   make(map[string]string),
	}

	// "**" must match the multi-segment descendant example.com/svc/users.
	globRule := globFuncRule("glob-rule", "example.com/svc/**")

	sp := newTestSetupPhase()
	set, err := sp.runMatch(
		t.Context(),
		dep,
		map[string][]rule.InstRule{},
		[]targetRule{{target: &globRule.Target, rule: globRule}},
	)
	require.NoError(t, err)
	require.Len(t, set.FuncRules, 1, "glob target should match the descendant package")
	require.Contains(t, set.FuncRules, srcFile)
}

func TestRunMatch_GlobTargetNoMatch(t *testing.T) {
	srcFile := writeGoSource(t, "other.go", "package other\n\nfunc Handler() {}\n")
	dep := &Dependency{
		ImportPath: "example.com/other",
		Sources:    []string{srcFile},
		CgoFiles:   make(map[string]string),
	}

	// The dependency is outside the example.com/svc family, so no rule applies.
	globRule := globFuncRule("glob-rule", "example.com/svc/**")

	sp := newTestSetupPhase()
	set, err := sp.runMatch(
		t.Context(),
		dep,
		map[string][]rule.InstRule{},
		[]targetRule{{target: &globRule.Target, rule: globRule}},
	)
	require.NoError(t, err)
	require.True(t, set.IsEmpty(), "glob target must not match an unrelated package")
}

func TestRunMatch_SingleSegmentGlobDoesNotCrossBoundary(t *testing.T) {
	srcFile := writeGoSource(t, "deep.go", "package v2\n\nfunc Handler() {}\n")
	dep := &Dependency{
		ImportPath: "example.com/svc/users/v2",
		Sources:    []string{srcFile},
		CgoFiles:   make(map[string]string),
	}

	// "*" matches a single segment only; it must not match the two-segment tail.
	globRule := globFuncRule("glob-rule", "example.com/svc/*")

	sp := newTestSetupPhase()
	set, err := sp.runMatch(
		t.Context(),
		dep,
		map[string][]rule.InstRule{},
		[]targetRule{{target: &globRule.Target, rule: globRule}},
	)
	require.NoError(t, err)
	require.True(t, set.IsEmpty(), "single-segment glob must not cross a path boundary")
}

func TestRunMatch_ExactAndGlobCoexist(t *testing.T) {
	srcFile := writeGoSource(t, "svc.go", "package users\n\nfunc Handler() {}\n")
	dep := &Dependency{
		ImportPath: "example.com/svc/users",
		Sources:    []string{srcFile},
		CgoFiles:   make(map[string]string),
	}

	// Both an exact-target rule and a glob-target rule resolve to this dep; the
	// fast-path map lookup and the glob evaluation must both contribute.
	exactRule := globFuncRule("exact-rule", "example.com/svc/users")
	globRule := globFuncRule("glob-rule", "example.com/svc/**")

	sp := newTestSetupPhase()
	exactRules := map[string][]rule.InstRule{
		"example.com/svc/users": {exactRule},
	}
	set, err := sp.runMatch(
		t.Context(),
		dep,
		exactRules,
		[]targetRule{{target: &globRule.Target, rule: globRule}},
	)
	require.NoError(t, err)
	require.Len(t, set.FuncRules[srcFile], 2, "both exact and glob rules should match")
}

func TestMatchDeps_DeterministicOrder(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")
	sp := newTestSetupPhase()
	sp.ruleConfig = writeCustomRules(t, "order.yaml", `first:
  target: example.com/svc/**
  file: z.go
  path: example.com/hooks
second:
  target: example.com/svc/**
  file: a.go
  path: example.com/hooks
`)
	deps := []*Dependency{
		{ImportPath: "example.com/svc/zeta"},
		{ImportPath: "example.com/svc/alpha"},
		{ImportPath: "example.com/svc/gamma"},
		{ImportPath: "example.com/svc/beta"},
	}
	wantPaths := []string{
		"example.com/svc/alpha",
		"example.com/svc/beta",
		"example.com/svc/gamma",
		"example.com/svc/zeta",
	}
	var baseline []byte
	idx, idxErr := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, idxErr)
	for range deps {
		matched, mErr := sp.matchDeps(t.Context(), deps, idx)
		require.NoError(t, mErr)
		require.Len(t, matched, len(wantPaths))
		for i, set := range matched {
			assert.Equal(t, wantPaths[i], set.ModulePath)
			require.Len(t, set.FileRules, 2)
			assert.Equal(t, "z.go", set.FileRules[0].File)
			assert.Equal(t, "a.go", set.FileRules[1].File)
		}

		encoded, err := json.Marshal(matched)
		require.NoError(t, err)
		if baseline == nil {
			baseline = encoded
		} else {
			assert.Equal(t, string(baseline), string(encoded))
		}
		deps = append(deps[1:], deps[0])
	}
}

func TestMatchDeps_DeterministicOrderSameModulePath(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")
	sp := newTestSetupPhase()
	sp.ruleConfig = writeCustomRules(t, "same-module.yaml", `first:
  target: example.com/svc
  version: v1.0.0,v2.0.0
  file: z.go
  path: example.com/hooks
second:
  target: example.com/svc
  version: v2.0.0,v3.0.0
  file: a.go
  path: example.com/hooks
`)

	deps := []*Dependency{
		{ImportPath: "example.com/svc", Version: "v1.5.0"},
		{ImportPath: "example.com/svc", Version: "v2.5.0"},
	}

	var baseline []byte
	idx, idxErr := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, idxErr)
	for range 20 {
		matched, mErr := sp.matchDeps(t.Context(), deps, idx)
		require.NoError(t, mErr)
		require.Len(t, matched, 2)
		files := make(map[string]bool, len(matched))
		for _, set := range matched {
			require.Len(t, set.FileRules, 1)
			files[set.FileRules[0].File] = true
		}
		assert.True(t, files["a.go"])
		assert.True(t, files["z.go"])

		encoded, err := json.Marshal(matched)
		require.NoError(t, err)
		if baseline == nil {
			baseline = encoded
		} else {
			assert.Equal(t, string(baseline), string(encoded))
		}
		deps = append(deps[1:], deps[0])
	}
}

func TestMatchDeps_GlobTargetSplit(t *testing.T) {
	// A single rule file with a glob target must match every dependency in the
	// targeted family, proving matchDeps routes glob rules through the evaluated
	// path rather than the exact-key map.
	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "glob.yaml")
	err := os.WriteFile(ruleFile, []byte(`glob_hook:
  target: example.com/svc/**
  func: Handler
  before: BeforeHandler
  path: "example.com/hooks"
`), 0o644)
	require.NoError(t, err)

	usersSrc := writeGoSource(t, "users.go", "package users\n\nfunc Handler() {}\n")
	ordersSrc := writeGoSource(t, "orders.go", "package orders\n\nfunc Handler() {}\n")
	unrelatedSrc := writeGoSource(t, "unrelated.go", "package other\n\nfunc Handler() {}\n")

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	deps := []*Dependency{
		{ImportPath: "example.com/svc/users", Sources: []string{usersSrc}, CgoFiles: map[string]string{}},
		{ImportPath: "example.com/svc/orders", Sources: []string{ordersSrc}, CgoFiles: map[string]string{}},
		{ImportPath: "example.com/other", Sources: []string{unrelatedSrc}, CgoFiles: map[string]string{}},
	}

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, err)
	matched, err := sp.matchDeps(t.Context(), deps, idx)
	require.NoError(t, err)

	matchedPaths := make(map[string]bool)
	for _, m := range matched {
		matchedPaths[m.ModulePath] = true
	}
	require.True(t, matchedPaths["example.com/svc/users"], "users package should match the glob target")
	require.True(t, matchedPaths["example.com/svc/orders"], "orders package should match the glob target")
	require.False(t, matchedPaths["example.com/other"], "unrelated package must not match")
}

func TestMatchDeps_RootTargetExpandsToRootModuleGlob(t *testing.T) {
	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "root.yaml")
	err := os.WriteFile(ruleFile, []byte(`root_hook:
  target: $root
  func: Handler
  before: BeforeHandler
  path: "example.com/hooks"
`), 0o644)
	require.NoError(t, err)

	rootSrc := writeGoSource(t, "root.go", "package app\n\nfunc Handler() {}\n")
	childSrc := writeGoSource(t, "child.go", "package child\n\nfunc Handler() {}\n")
	pluginSrc := writeGoSource(t, "plugin.go", "package plugin\n\nfunc Handler() {}\n")
	externalSrc := writeGoSource(t, "external.go", "package external\n\nfunc Handler() {}\n")
	prefixSrc := writeGoSource(t, "prefix.go", "package prefix\n\nfunc Handler() {}\n")

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile
	sp.buildPackages = []*packages.Package{
		{Module: &packages.Module{Path: "example.com/app"}},
		{Module: &packages.Module{Path: "example.com/app/plugin"}},
	}

	deps := []*Dependency{
		{ImportPath: "example.com/app", Sources: []string{rootSrc}, CgoFiles: map[string]string{}},
		{ImportPath: "example.com/app/internal/child", Sources: []string{childSrc}, CgoFiles: map[string]string{}},
		{ImportPath: "example.com/app/plugin", Sources: []string{pluginSrc}, CgoFiles: map[string]string{}},
		{ImportPath: "example.com/other", Sources: []string{externalSrc}, CgoFiles: map[string]string{}},
		{ImportPath: "example.com/appliance", Sources: []string{prefixSrc}, CgoFiles: map[string]string{}},
	}

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, err)
	matched, err := sp.matchDeps(t.Context(), deps, idx)
	require.NoError(t, err)

	matchedPaths := make(map[string]bool)
	for _, m := range matched {
		matchedPaths[m.ModulePath] = true
	}
	require.True(t, matchedPaths["example.com/app"], "root package should match")
	require.True(t, matchedPaths["example.com/app/internal/child"], "root sub-package should match")
	require.True(t, matchedPaths["example.com/app/plugin"], "nested root package should match")
	require.False(t, matchedPaths["example.com/other"], "external package must not match")
	require.False(t, matchedPaths["example.com/appliance"], "prefix without slash boundary must not match")
	for _, m := range matched {
		if m.ModulePath == "example.com/app/plugin" {
			require.Len(t, m.FuncRules[pluginSrc], 1, "overlapping roots must not apply the same rule twice")
		}
	}
}

func TestMatchDeps_TargetList(t *testing.T) {
	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "list.yaml")
	err := os.WriteFile(ruleFile, []byte(`list_hook:
  target:
    - $root
    - main
    - not: example.com/app/internal/**
  where:
    func: Handler
  do:
    - inject_hooks:
        before: BeforeHandler
        path: "example.com/hooks"
`), 0o644)
	require.NoError(t, err)

	mainSrc := writeGoSource(t, "main.go", "package main\n\nfunc Handler() {}\n\nfunc main() {}\n")
	libSrc := writeGoSource(t, "lib.go", "package lib\n\nfunc Handler() {}\n")
	internalSrc := writeGoSource(t, "internal.go", "package gen\n\nfunc Handler() {}\n")
	externalSrc := writeGoSource(t, "external.go", "package other\n\nfunc Handler() {}\n")

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile
	sp.buildPackages = []*packages.Package{{Module: &packages.Module{Path: "example.com/app"}}}

	deps := []*Dependency{
		{ImportPath: "main", Sources: []string{mainSrc}, CgoFiles: map[string]string{}},
		{ImportPath: "example.com/app/lib", Sources: []string{libSrc}, CgoFiles: map[string]string{}},
		{ImportPath: "example.com/app/internal/gen", Sources: []string{internalSrc}, CgoFiles: map[string]string{}},
		{ImportPath: "example.com/other", Sources: []string{externalSrc}, CgoFiles: map[string]string{}},
	}

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, err)
	matched, err := sp.matchDeps(t.Context(), deps, idx)
	require.NoError(t, err)

	rulesByPath := make(map[string]int)
	for _, m := range matched {
		for _, rules := range m.FuncRules {
			rulesByPath[m.ModulePath] += len(rules)
		}
	}
	assert.Equal(t, map[string]int{"main": 1, "example.com/app/lib": 1}, rulesByPath)
}

func TestLoadRuleIndex_RootTargetRequiresRootModule(t *testing.T) {
	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "root.yaml")
	err := os.WriteFile(ruleFile, []byte(`root_hook:
  target: $root
  func: Handler
  before: BeforeHandler
  path: "example.com/hooks"
`), 0o644)
	require.NoError(t, err)

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.Error(t, err)
	assert.Nil(t, idx)
	require.ErrorContains(t, err, `target "$root"`)
}

func TestLoadRuleIndex_InvalidGlobTargetRejected(t *testing.T) {
	// A malformed glob target (unclosed bracket) must fail loudly at load time
	// rather than silently matching nothing during the setup phase.
	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "bad.yaml")
	err := os.WriteFile(ruleFile, []byte(`bad_hook:
  target: example.com/[svc
  func: Handler
  before: BeforeHandler
  path: "example.com/hooks"
`), 0o644)
	require.NoError(t, err)

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.Error(t, err)
	assert.Nil(t, idx)
	require.ErrorContains(t, err, "not a valid glob pattern")
}

func TestLoadRuleIndex_EmptyTargetRejected(t *testing.T) {
	// target is required: an empty (or whitespace-only) target would land under
	// exactRules[""] and silently never match, so the loader must reject it at
	// load time rather than accepting a rule that can never fire.
	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "empty.yaml")
	err := os.WriteFile(ruleFile, []byte(`empty_hook:
  target: "  "
  func: Handler
  before: BeforeHandler
  path: "example.com/hooks"
`), 0o644)
	require.NoError(t, err)

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.Error(t, err)
	assert.Nil(t, idx)
	require.ErrorContains(t, err, "empty target")
}

func TestMatchDeps_NoMatchesWarning(t *testing.T) {
	// Create a rule file that won't match any dependencies
	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "nomatch.yaml")
	err := os.WriteFile(ruleFile, []byte(`fake_hook:
  target: github.com/fake/nonexistent
  func: DoesNotExist
  recv: ""
  before: BeforeFake
  after: AfterFake
  path: "github.com/fake/nonexistent/hook"
`), 0o644)
	require.NoError(t, err)

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	deps := []*Dependency{
		{
			ImportPath: "net/http",
			Sources:    []string{},
			CgoFiles:   make(map[string]string),
		},
	}

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, err)
	matched, err := sp.matchDeps(t.Context(), deps, idx)
	require.NoError(t, err)
	assert.Empty(t, matched)
}

func TestRunMatch_WarnsOnUnresolvedVersion(t *testing.T) {
	const importPath = "example.com/mypkg"

	var buf bytes.Buffer
	sp := &setupPhase{
		logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}

	dep := &Dependency{
		ImportPath: importPath,
		Version:    "",
		Sources:    []string{},
		CgoFiles:   make(map[string]string),
	}
	rulesByTarget := map[string][]rule.InstRule{
		importPath: {
			&rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:    "versioned_hook",
					Target:  rule.NewTarget(importPath),
					Version: "v1.0.0",
				},
				Func:   "Target",
				Before: "BeforeTarget",
			},
			&rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:    "another_versioned_hook",
					Target:  rule.NewTarget(importPath),
					Version: "v2.0.0",
				},
				Func:   "Other",
				Before: "BeforeOther",
			},
		},
	}

	set, err := sp.runMatch(t.Context(), dep, rulesByTarget, nil)
	require.NoError(t, err)
	require.NotNil(t, set)
	assert.True(t, set.IsEmpty())

	out := buf.String()
	require.Contains(t, out, "unresolved")
	require.Contains(t, out, "versioned_hook")
	require.Contains(t, out, "another_versioned_hook")
	require.Contains(t, out, importPath)
}

const matchOneRuleSource = `package sample

import "net/http"

var _ = http.Get

const MaxRetries = 3

type Widget struct{ x int }

//sample:trace
func Traced() {}

func Plain() {}
`

func parseMatchSource(t *testing.T) *dst.File {
	t.Helper()
	tree, err := ast.NewAstParser().ParseSource(matchOneRuleSource)
	require.NoError(t, err)
	return tree
}

func TestMatchOneRule(t *testing.T) {
	source := filepath.Join(t.TempDir(), "sample.go")
	dep := &Dependency{ImportPath: "example.com/sample"}

	tests := []struct {
		name   string
		rule   rule.InstRule
		verify func(*testing.T, *rule.InstRuleSet)
	}{
		{
			name: "func rule matches declared function",
			rule: &rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("example.com/sample")},
				Func:         "Plain",
				Before:       "H",
				Path:         "example.com/hooks",
			},
			verify: func(t *testing.T, set *rule.InstRuleSet) {
				assert.Len(t, set.FuncRules[source], 1)
			},
		},
		{
			name: "func rule does not match missing function",
			rule: &rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("example.com/sample")},
				Func:         "DoesNotExist",
				Before:       "H",
				Path:         "example.com/hooks",
			},
			verify: func(t *testing.T, set *rule.InstRuleSet) {
				assert.Empty(t, set.FuncRules[source])
			},
		},
		{
			name: "struct rule matches declared struct",
			rule: &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("example.com/sample")},
				Struct:       rule.NewStructSelector("Widget"),
			},
			verify: func(t *testing.T, set *rule.InstRuleSet) {
				assert.Len(t, set.StructRules[source], 1)
			},
		},
		{
			name: "raw rule matches declared function",
			rule: &rule.InstRawRule{
				InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("example.com/sample")},
				Func:         "Plain",
				Raw:          "println()",
			},
			verify: func(t *testing.T, set *rule.InstRuleSet) {
				assert.Len(t, set.RawRules[source], 1)
			},
		},
		{
			name: "call rule matches a file that imports its package",
			rule: &rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("example.com/sample")},
				FunctionCall: "net/http.Get",
				ImportPath:   "net/http",
				FuncName:     "Get",
			},
			verify: func(t *testing.T, set *rule.InstRuleSet) {
				assert.Len(t, set.CallRules[source], 1)
			},
		},
		{
			name: "call rule does not match a file without its import",
			rule: &rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("example.com/sample")},
				FunctionCall: "example.com/missing.Get",
				ImportPath:   "example.com/missing",
				FuncName:     "Get",
			},
			verify: func(t *testing.T, set *rule.InstRuleSet) {
				assert.Empty(t, set.CallRules[source])
			},
		},
		{
			name: "literal rule does not match a file without its import",
			rule: &rule.InstLitRule{
				InstBaseRule:  rule.InstBaseRule{Target: rule.NewTarget("example.com/sample")},
				StructLiteral: "example.com/missing.Config",
				ImportPath:    "example.com/missing",
				TypeName:      "Config",
			},
			verify: func(t *testing.T, set *rule.InstRuleSet) {
				assert.Empty(t, set.LitRules[source])
			},
		},
		{
			name: "directive rule matches annotated function",
			rule: &rule.InstDirectiveRule{
				InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("example.com/sample")},
				Directive:    "sample:trace",
			},
			verify: func(t *testing.T, set *rule.InstRuleSet) {
				assert.Len(t, set.DirectiveRules[source], 1)
			},
		},
		{
			name: "decl rule matches named const",
			rule: &rule.InstDeclRule{
				InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("example.com/sample")},
				Identifier:   "MaxRetries",
				Kind:         "const",
			},
			verify: func(t *testing.T, set *rule.InstRuleSet) {
				assert.Len(t, set.DeclRules[source], 1)
			},
		},
		{
			name: "file rule is skipped",
			rule: &rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("example.com/sample")},
			},
			verify: func(t *testing.T, set *rule.InstRuleSet) {
				assert.Empty(t, set.FileRules)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sp := newTestSetupPhase()
			set := rule.NewInstRuleSet("example.com/sample")
			tree := parseMatchSource(t)

			require.NoError(t, sp.matchOneRule(tree, source, tt.rule, set, dep))
			tt.verify(t, set)
		})
	}
}

// TestMatchOneRule_InjectCodeHonorsSignatureFilters is the setup-phase
// regression for issue #1607. An inject_code rule whose where.signature does
// not match the declared function must not be added to the rule set.
func TestMatchOneRule_InjectCodeHonorsSignatureFilters(t *testing.T) {
	source := filepath.Join(t.TempDir(), "sample.go")
	dep := &Dependency{ImportPath: "example.com/sample"}
	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet("example.com/sample")

	const yaml = `
raw_with_signature:
  target: example.com/sample
  where:
    func: Plain
    signature:
      args: [context.Context]
  do:
    - inject_code:
        raw: 'println("injected")'
`
	doc, err := rule.ParseFile([]byte(yaml))
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.Len(t, rules, 1)

	require.NoError(t, sp.matchOneRule(parseMatchSource(t), source, rules[0], set, dep))
	assert.Empty(t, set.RawRules[source],
		"inject_code with a non-matching signature must not match func Plain()")
}

// TestMatchOneRule_InjectCodeWithoutFunc checks that an inject_code rule
// without func matches a file only when a function body there has the
// signature, a function literal included.
func TestMatchOneRule_InjectCodeWithoutFunc(t *testing.T) {
	const literalOnly = `package sample

func Plain() {}

var handler = func() error { return nil }
`
	tests := []struct {
		name   string
		where  string
		source string
		want   bool
	}{
		{"literal matches", "last_result: error", literalOnly, true},
		{"literal matches kind func_literal", "{kind: func_literal, last_result: error}", literalOnly, true},
		{"kind func skips the literal", "{kind: func, last_result: error}", literalOnly, false},
		{"no body has the signature", "last_result: error", matchOneRuleSource, false},
		{"declaration matches", "signature: {args: [], returns: []}", matchOneRuleSource, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "sample.go")
			dep := &Dependency{ImportPath: "example.com/sample"}
			sp := newTestSetupPhase()
			set := rule.NewInstRuleSet("example.com/sample")

			where := tt.where
			if !strings.HasPrefix(where, "{") {
				where = "{" + where + "}"
			}
			doc, err := rule.ParseFile([]byte("raw_without_func:\n  target: example.com/sample\n  where: " + where +
				"\n  do:\n    - inject_code:\n        raw: 'println()'\n"))
			require.NoError(t, err)
			rules, err := doc.Rules()
			require.NoError(t, err)
			require.Len(t, rules, 1)

			tree, err := ast.NewAstParser().ParseSource(tt.source)
			require.NoError(t, err)
			require.NoError(t, sp.matchOneRule(tree, source, rules[0], set, dep))
			if tt.want {
				assert.Len(t, set.RawRules[source], 1)
			} else {
				assert.Empty(t, set.RawRules[source])
			}
		})
	}
}

func TestCreateRuleFromFields_CallRule(t *testing.T) {
	doc, err := rule.ParseFile(
		[]byte("call-rule:\n  target: example.com/x\n  function_call: net/http.Get\n  replace: tracedGet({{ . }})\n"),
	)
	require.NoError(t, err)
	rules, err := doc.Rules()
	require.NoError(t, err)
	require.IsType(t, &rule.InstCallRule{}, rules[0])
}

func TestCreateRuleFromFields_UnrecognizedSelector(t *testing.T) {
	doc, err := rule.ParseFile([]byte("bad-rule:\n  target: example.com/x\n"))
	require.NoError(t, err)
	_, err = doc.Rules()
	require.Error(t, err)
	require.ErrorContains(t, err, "no recognised selector")
}

func TestParseRuleFromYaml_NormalizeError(t *testing.T) {
	content := []byte(`bad:
  target: main
  where:
    target: net/http
    func: Open
  do:
    - inject_hooks:
        before: BeforeOpen
        path: example.com/hooks
`)
	doc, err := rule.ParseFile(content)
	require.NoError(t, err)
	_, err = doc.Rules()
	require.Error(t, err)
	require.ErrorContains(t, err, "target must be top-level")
}

func TestRunMatch_CgoFiles(t *testing.T) {
	dep := &Dependency{
		ImportPath: "example.com/cgo",
		CgoFiles:   map[string]string{"a.go": "header"},
	}

	sp := newTestSetupPhase()
	set, err := sp.runMatch(t.Context(), dep, nil, nil)
	require.NoError(t, err)
	require.True(t, set.IsEmpty())
}

func TestRunMatch_VersionFilteredOut(t *testing.T) {
	srcFile := writeGoSource(t, "v.go", "package v\n\nfunc Handler() {}\n")
	dep := &Dependency{
		ImportPath: "example.com/v",
		Version:    "v1.0.0",
		Sources:    []string{srcFile},
		CgoFiles:   map[string]string{},
	}
	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "vrule",
			Target:  rule.NewTarget("example.com/v"),
			Version: "v2.0.0",
		},
		Func:   "Handler",
		Before: "BeforeHandler",
		Path:   "example.com/hooks",
	}

	sp := newTestSetupPhase()
	set, err := sp.runMatch(t.Context(), dep, map[string][]rule.InstRule{"example.com/v": {funcRule}}, nil)
	require.NoError(t, err)
	require.True(t, set.IsEmpty())
}

func TestRunMatch_VersionFilteredOutSkipsParsing(t *testing.T) {
	srcFile := writeGoSource(t, "invalid.go", "not valid go {{{")
	dep := &Dependency{
		ImportPath: "example.com/v",
		Version:    "v1.0.0",
		Sources:    []string{srcFile},
	}
	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "vrule",
			Target:  rule.NewTarget("example.com/v"),
			Version: "v2.0.0",
		},
		Func:   "Handler",
		Before: "BeforeHandler",
		Path:   "example.com/hooks",
	}

	set, err := newTestSetupPhase().runMatch(
		t.Context(),
		dep,
		map[string][]rule.InstRule{"example.com/v": {funcRule}},
		nil,
	)
	require.NoError(t, err)
	require.True(t, set.IsEmpty())
}

func TestPreciseMatching_NoSources(t *testing.T) {
	dep := &Dependency{ImportPath: "example.com/empty"}
	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "r", Target: rule.NewTarget("example.com/empty")},
		Func:         "Foo",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)
	res, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{funcRule}, set)
	require.NoError(t, err)
	require.True(t, res.IsEmpty())
}

func TestPreciseMatching_CtxCancelled(t *testing.T) {
	srcFile := writeGoSource(t, "c.go", "package c\n\nfunc Foo() {}\n")
	dep := &Dependency{
		ImportPath: "example.com/c",
		Sources:    []string{srcFile},
	}
	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "r", Target: rule.NewTarget("example.com/c")},
		Func:         "Foo",
		Before:       "BeforeFoo",
		Path:         "example.com/hooks",
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)
	_, err := sp.preciseMatching(ctx, dep, []rule.InstRule{funcRule}, set)
	require.ErrorIs(t, err, context.Canceled)
}

func TestPreciseMatching_MatchOneRuleError(t *testing.T) {
	srcFile := writeGoSource(t, "s.go", "package s\n\nfunc Foo(a string) error { return nil }\n")
	dep := &Dependency{
		ImportPath: "example.com/s",
		Sources:    []string{srcFile},
	}
	badRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "bad", Target: rule.NewTarget("example.com/s")},
		Func:         "Foo",
		Signature:    &rule.FuncSignature{Args: []string{"[]"}},
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)
	_, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{badRule}, set)
	require.Error(t, err)
}

func TestKnownDirectiveNames(t *testing.T) {
	ruleFilters := []ruleFilter{
		{rule: &rule.InstFuncRule{InstBaseRule: rule.InstBaseRule{Name: "f"}, Func: "Foo"}},
		{rule: &rule.InstDirectiveRule{InstBaseRule: rule.InstBaseRule{Name: "d"}, Directive: "otelc:span"}},
	}

	known := knownDirectiveNames(ruleFilters)

	assert.True(t, known[util.DirectiveIgnore])
	assert.True(t, known[util.DirectiveInstrument])
	assert.True(t, known["otelc:span"])
	assert.False(t, known["otelc:trace"])
}

func TestPreciseMatching_WarnsOnUnknownDirective(t *testing.T) {
	srcFile := writeGoSource(t, "typo.go", "package typo\n\n//otelc:ignoer\nfunc Foo() {}\n")
	dep := &Dependency{
		ImportPath: "example.com/typo",
		Sources:    []string{srcFile},
	}
	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "r", Target: rule.NewTarget("example.com/typo")},
		Func:         "Foo",
		Before:       "BeforeFoo",
		Path:         "example.com/hooks",
	}

	var buf bytes.Buffer
	sp := &setupPhase{logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	set := rule.NewInstRuleSet(dep.ImportPath)
	_, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{funcRule}, set)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "otelc:ignoer")
	assert.Contains(t, out, srcFile)
}

func TestPreciseMatching_NoWarnForKnownDirective(t *testing.T) {
	srcFile := writeGoSource(t, "known.go", "package known\n\n//otelc:ignore\nfunc Foo() {}\n")
	dep := &Dependency{
		ImportPath: "example.com/known",
		Sources:    []string{srcFile},
	}
	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "r", Target: rule.NewTarget("example.com/known")},
		Func:         "Foo",
		Before:       "BeforeFoo",
		Path:         "example.com/hooks",
	}

	var buf bytes.Buffer
	sp := &setupPhase{logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	set := rule.NewInstRuleSet(dep.ImportPath)
	_, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{funcRule}, set)
	require.NoError(t, err)

	assert.Empty(t, buf.String())
}

func TestMarkIgnoredCallFiles_DirectiveAboveCall(t *testing.T) {
	srcFile := writeGoSource(
		t,
		"caller.go",
		"package caller\n\nfunc Foo() {\n\t//otelc:ignore\n\tBar()\n}\n\nfunc Bar() {}\n",
	)
	dep := &Dependency{Sources: []string{srcFile}}

	set := rule.NewInstRuleSet("example.com/caller")
	require.NoError(t, markIgnoredCallFiles(dep, set))

	assert.Equal(t, []string{srcFile}, set.IgnoredCallFiles)
}

func TestMarkIgnoredCallFiles_DirectiveAboveFunctionWithoutCallDoesNotCount(t *testing.T) {
	srcFile := writeGoSource(t, "owner.go", "package owner\n\n//otelc:ignore\nfunc Foo() {}\n")
	dep := &Dependency{Sources: []string{srcFile}}

	set := rule.NewInstRuleSet("example.com/owner")
	require.NoError(t, markIgnoredCallFiles(dep, set))

	assert.Empty(t, set.IgnoredCallFiles)
}

func TestMarkIgnoredCallFiles_DirectiveAboveFunctionWithCall(t *testing.T) {
	srcFile := writeGoSource(
		t,
		"owner.go",
		"package owner\n\n//otelc:ignore\nfunc Foo() {\n\tBar()\n}\n\nfunc Bar() {}\n",
	)
	dep := &Dependency{Sources: []string{srcFile}}

	set := rule.NewInstRuleSet("example.com/owner")
	require.NoError(t, markIgnoredCallFiles(dep, set))

	assert.Equal(t, []string{srcFile}, set.IgnoredCallFiles)
}

func TestMarkIgnoredCallFiles_NoDirective(t *testing.T) {
	srcFile := writeGoSource(t, "plain.go", "package plain\n\nfunc Foo() {}\n")
	dep := &Dependency{Sources: []string{srcFile}}

	set := rule.NewInstRuleSet("example.com/plain")
	require.NoError(t, markIgnoredCallFiles(dep, set))

	assert.Empty(t, set.IgnoredCallFiles)
}

func TestMarkIgnoredCallFiles_MissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.go")
	dep := &Dependency{Sources: []string{missing}}

	set := rule.NewInstRuleSet("example.com/missing")
	err := markIgnoredCallFiles(dep, set)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "scanning")
}

func TestMarkIgnoredCallFiles_InvalidSyntax(t *testing.T) {
	srcFile := writeGoSource(t, "broken.go", "package broken\n\n//otelc:ignore\nfunc Foo(garbage syntax here\n")
	dep := &Dependency{Sources: []string{srcFile}}

	set := rule.NewInstRuleSet("example.com/broken")
	err := markIgnoredCallFiles(dep, set)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing")
}

func TestRunMatch_IgnoredCallFileWithNoMatchingRule(t *testing.T) {
	srcFile := writeGoSource(
		t,
		"caller.go",
		"package caller\n\nfunc Foo() {\n\t//otelc:ignore\n\tBar()\n}\n\nfunc Bar() {}\n",
	)
	dep := &Dependency{
		ImportPath: "example.com/caller",
		Sources:    []string{srcFile},
	}

	sp := newTestSetupPhase()
	set, err := sp.runMatch(t.Context(), dep, map[string][]rule.InstRule{}, nil)
	require.NoError(t, err)
	require.NotNil(t, set)
	assert.False(t, set.IsEmpty())
	assert.Equal(t, []string{srcFile}, set.IgnoredCallFiles)
}

func TestRunMatch_PropagatesMarkIgnoredCallFilesError(t *testing.T) {
	srcFile := writeGoSource(t, "broken.go", "package broken\n\n//otelc:ignore\nfunc Foo(garbage syntax here\n")
	dep := &Dependency{
		ImportPath: "example.com/broken",
		Sources:    []string{srcFile},
	}

	sp := newTestSetupPhase()
	set, err := sp.runMatch(t.Context(), dep, map[string][]rule.InstRule{}, nil)

	require.Error(t, err)
	assert.Nil(t, set)
}

func TestRulesFromDirWalkError(t *testing.T) {
	_, err := rulesFromDir(filepath.Join(t.TempDir(), "missing"), false)
	require.Error(t, err)
}

// brokenRuleFileCase writes a rule file that one of the load steps rejects.
type brokenRuleFileCase struct {
	name string
	// write creates the broken rule file at path.
	write func(t *testing.T, path string)
	// wantErr is a part of the expected error message. readErr marks the
	// case where the read fails: the two loaders wrap that error differently.
	wantErr string
	readErr bool
	// otelcVersion, if set, is the otelc version for the test. The version
	// check does nothing for development builds (util.Version in tests).
	otelcVersion string
}

func writeRuleFileContent(content string) func(t *testing.T, path string) {
	return func(t *testing.T, path string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
}

func brokenRuleFileCases() []brokenRuleFileCase {
	return []brokenRuleFileCase{
		{
			name: "file cannot be read",
			write: func(t *testing.T, path string) {
				t.Helper()
				// A symbolic link to a file that does not exist: the walk of
				// the directory finds it, but the read fails.
				if err := os.Symlink(filepath.Join(filepath.Dir(path), "missing"), path); err != nil {
					t.Skipf("cannot create symbolic link: %v", err)
				}
			},
			readErr: true,
		},
		{
			name:    "file is not valid YAML",
			write:   writeRuleFileContent("broken: [\n"),
			wantErr: "parsing rule file",
		},
		{
			name: "file requires a newer otelc",
			write: writeRuleFileContent(`version: "v99.0.0"
hook:
  target: main
  func: Example
  raw: "_ = 1"`),
			wantErr:      "requires otelc >= v99.0.0, current version is v1.0.0",
			otelcVersion: "v1.0.0",
		},
		{
			name: "rule is not valid",
			write: writeRuleFileContent(`hook:
  target: main
  version: "v1.0.0,"
  func: Example
  raw: "_ = 1"`),
			wantErr: `version "v1.0.0,"`,
		},
	}
}

func TestLoadCustomRulesBrokenFile(t *testing.T) {
	for _, tc := range brokenRuleFileCases() {
		t.Run(tc.name, func(t *testing.T) {
			otelcVersion := util.Version
			if tc.otelcVersion != "" {
				otelcVersion = tc.otelcVersion
			}
			path := filepath.Join(t.TempDir(), "broken.otelc.yml")
			tc.write(t, path)

			// Give the directory, so that the walk finds a broken symbolic link.
			_, _, err := loadCustomRules(t.Context(), filepath.Dir(path), otelcVersion)
			require.Error(t, err)
			if tc.readErr {
				require.ErrorContains(t, err, "failed to read rule file "+path)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestLoadRulesFromToolFilesBrokenFile(t *testing.T) {
	for _, tc := range brokenRuleFileCases() {
		t.Run(tc.name, func(t *testing.T) {
			otelcVersion := util.Version
			if tc.otelcVersion != "" {
				otelcVersion = tc.otelcVersion
			}
			tmp := t.TempDir()
			fooDir := filepath.Join(tmp, "foo")
			rootTool := writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
				"example.com/foo": fooDir,
			})
			writeInstrumentationModule(t, fooDir, "example.com/foo", false, nil)
			tc.write(t, filepath.Join(fooDir, "broken.otelc.yml"))

			_, _, err := loadRulesFromToolFiles(t.Context(), []string{rootTool}, otelcVersion)
			require.Error(t, err)
			if tc.readErr {
				require.ErrorContains(t, err, "reading ")
				require.ErrorContains(t, err, "broken.otelc.yml")
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestLoadCustomRulesStatError(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")
	_, _, err := loadCustomRules(t.Context(), filepath.Join(t.TempDir(), "nope.yaml"), util.Version)
	require.Error(t, err)
}

func TestMatchDeps_NoRules(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")

	sp := newTestSetupPhase()
	matched, err := sp.matchDeps(t.Context(), []*Dependency{{ImportPath: "example.com/x"}}, nil)
	require.NoError(t, err)
	require.Nil(t, matched)
}

func TestMatchDeps_RunMatchError(t *testing.T) {
	ruleFile := filepath.Join(t.TempDir(), "r.yaml")
	err := os.WriteFile(ruleFile, []byte(`h:
  target: example.com/bad
  func: Handler
  before: BeforeHandler
  path: "example.com/hooks"
`), 0o644)
	require.NoError(t, err)

	badSrc := writeGoSource(t, "bad.go", "not valid go {{{")
	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, err)
	_, err = sp.matchDeps(t.Context(), []*Dependency{
		{ImportPath: "example.com/bad", Sources: []string{badSrc}, CgoFiles: map[string]string{}},
	}, idx)
	require.Error(t, err)
}

func TestLoadRules_FindToolFilesError(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")
	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, toolFileCanonical), []byte("package main"), 0o644)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, toolFileAlias), []byte("package main"), 0o644)
	require.NoError(t, err)

	sp := newTestSetupPhase()
	_, err = sp.loadRules(t.Context(), []string{dir})
	require.Error(t, err)
}

func TestRunMatch_FileRuleWhere(t *testing.T) {
	t.Setenv(util.EnvOtelcDebug, "")
	prod := writeGoSource(t, "main.go", "package main\n\nfunc Setup() {}\n")
	test := writeGoSource(t, "main_test.go", "package main\n\nimport \"testing\"\n\nfunc TestSetup(t *testing.T) {}\n")
	yes, no := true, false
	isTest := func(v *bool) *rule.WhereDef { return &rule.WhereDef{File: &rule.FilterDef{IsTest: v}} }
	hasFunc := func(name string) *rule.WhereDef { return &rule.WhereDef{File: &rule.FilterDef{HasFunc: name}} }

	tests := []struct {
		name  string
		where *rule.WhereDef
		dep   *Dependency
		want  bool
	}{
		{"no where clause applies", nil, &Dependency{Sources: []string{prod}}, true},
		{"empty where clause applies", &rule.WhereDef{}, &Dependency{Sources: []string{prod}}, true},
		{"is_test true skips a normal build", isTest(&yes), &Dependency{Sources: []string{prod}}, false},
		{"is_test true applies to a test build", isTest(&yes), &Dependency{Sources: []string{prod, test}}, true},
		{"is_test false applies to a normal build", isTest(&no), &Dependency{Sources: []string{prod}}, true},
		{"is_test false skips the generated test main", isTest(&no), &Dependency{IsTest: true}, false},
		{"is_test true applies to the generated test main", isTest(&yes), &Dependency{IsTest: true}, true},
		{"has_func applies when a source declares it", hasFunc("Setup"), &Dependency{Sources: []string{prod}}, true},
		{"has_func skips when no source declares it", hasFunc("Missing"), &Dependency{Sources: []string{prod}}, false},
		{"has_func does not match a unit with no sources", hasFunc("Setup"), &Dependency{IsTest: true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.dep.ImportPath = "main"
			fileRule := &rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "add_to_main", Target: rule.NewTarget("main"), Where: tt.where},
				File:         "added.go",
				Path:         "example.com/rules",
			}
			rules := map[string][]rule.InstRule{"main": {fileRule}}

			var matched []rule.InstRule
			sp := newTestSetupPhase()
			sp.decision = func(_ string, r rule.InstRule, reason string, _ []string) {
				if reason == "" {
					matched = append(matched, r)
				}
			}
			set, err := sp.runMatch(t.Context(), tt.dep, rules, nil)
			require.NoError(t, err)
			if tt.want {
				assert.Len(t, set.FileRules, 1)
				assert.Equal(t, []rule.InstRule{fileRule}, matched)
			} else {
				assert.Empty(t, set.FileRules)
				assert.Empty(t, matched)
			}
		})
	}
}

func TestRunMatch_FileRuleWhereBuildError(t *testing.T) {
	src := writeGoSource(t, "main.go", "package main\n")
	fileRule := &rule.InstFileRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "add_to_main",
			Target: rule.NewTarget("main"),
			Where:  &rule.WhereDef{AllOf: []rule.WhereDef{{}}},
		},
		File: "added.go",
		Path: "example.com/rules",
	}
	dep := &Dependency{ImportPath: "main", Sources: []string{src}}
	rules := map[string][]rule.InstRule{"main": {fileRule}}

	_, err := newTestSetupPhase().runMatch(t.Context(), dep, rules, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not yet supported")
}

func TestRunMatch_FileRuleWhereSourceErrors(t *testing.T) {
	source := writeGoSource(t, "invalid.go", "package main\nfunc invalid(\n")
	dep := &Dependency{ImportPath: "main", Sources: []string{source}}
	fileRule := &rule.InstFileRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "add_to_main",
			Target: rule.NewTarget("main"),
			Where:  &rule.WhereDef{File: &rule.FilterDef{HasFunc: "invalid"}},
		},
		File: "added.go",
		Path: "example.com/rules",
	}
	rules := map[string][]rule.InstRule{"main": {fileRule}}

	t.Run("invalid source", func(t *testing.T) {
		_, err := newTestSetupPhase().runMatch(t.Context(), dep, rules, nil)
		require.ErrorContains(t, err, "invalid.go")
	})
	t.Run("canceled before parsing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := newTestSetupPhase().runMatch(ctx, dep, rules, nil)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestPreciseMatching_IsTestFromDependency(t *testing.T) {
	src := writeGoSource(t, "main.go", "package main\n\nfunc Setup() {}\n")
	yes := true
	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "hook_setup",
			Target: rule.NewTarget("main"),
			Where:  &rule.WhereDef{File: &rule.FilterDef{IsTest: &yes}},
		},
		Func:   "Setup",
		Before: "BeforeSetup",
		Path:   "example.com/hooks",
	}
	dep := &Dependency{ImportPath: "main", Sources: []string{src}, IsTest: true}

	set, err := newTestSetupPhase().preciseMatching(t.Context(), dep, []rule.InstRule{funcRule}, rule.NewInstRuleSet("main"))
	require.NoError(t, err)
	assert.Len(t, set.FuncRules, 1)
}

func TestRunMatch_FileRuleWherePackageLevel(t *testing.T) {
	a := writeGoSource(t, "a.go", "package main\n\nfunc A() {}\n")
	b := writeGoSource(t, "b.go", "//go:generate echo B\npackage main\n\nfunc B() {}\n")
	mock := writeGoSource(t, "mock.go", "package main\n\ntype Mock struct{}\n")
	notMock := &rule.WhereDef{File: &rule.FilterDef{Not: &rule.FilterDef{HasStruct: "Mock"}}}
	bothFuncs := &rule.WhereDef{File: &rule.FilterDef{AllOf: []rule.FilterDef{{HasFunc: "A"}, {HasFunc: "B"}}}}
	hasDirective := &rule.WhereDef{File: &rule.FilterDef{HasDirective: "go:generate"}}
	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "hook_a", Target: rule.NewTarget("main")},
		Func:         "A",
		Before:       "BeforeA",
		Path:         "example.com/rules",
	}

	tests := []struct {
		name    string
		where   *rule.WhereDef
		sources []string
		want    bool
	}{
		{"not is false when any file declares it", notMock, []string{a, mock}, false},
		{"not holds when no file declares it", notMock, []string{a, b}, true},
		{"all-of can be satisfied by different files", bothFuncs, []string{a, b}, true},
		{"all-of fails when a declaration is missing", bothFuncs, []string{a}, false},
		{"has_directive can match a different file", hasDirective, []string{a, b}, true},
		{"has_directive fails when the directive is missing", hasDirective, []string{a}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fileRule := &rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{Name: "add_to_main", Target: rule.NewTarget("main"), Where: tt.where},
				File:         "added.go",
				Path:         "example.com/rules",
			}
			dep := &Dependency{ImportPath: "main", Sources: tt.sources}
			rules := map[string][]rule.InstRule{"main": {fileRule, funcRule}}

			set, err := newTestSetupPhase().runMatch(t.Context(), dep, rules, nil)
			require.NoError(t, err)
			assert.Len(t, set.FuncRules, 1)
			assert.Equal(t, []*rule.InstFuncRule{funcRule}, set.FuncRules[a])
			if tt.want {
				assert.Len(t, set.FileRules, 1)
			} else {
				assert.Empty(t, set.FileRules)
			}
		})
	}
}

func TestLoadRules_NoRulesAvailable(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")
	sp := newTestSetupPhase()
	rules, err := sp.loadRules(t.Context(), []string{})
	require.NoError(t, err)
	assert.Nil(t, rules)
}

func TestMatchDeps_ReusesRuleIndexAcrossCalls(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")

	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "rules.yaml")
	err := os.WriteFile(ruleFile, []byte(`version: v1.0.0

rule1:
  target: example.com/pkg1
  func: Func1
  raw: "_ = 1"

rule2:
  target: example.com/pkg2
  func: Func2
  raw: "_ = 2"
`), 0o644)
	require.NoError(t, err)

	src1 := writeGoSource(t, "pkg1.go", "package pkg1\n\nfunc Func1() {}\n")
	src2 := writeGoSource(t, "pkg2.go", "package pkg2\n\nfunc Func2() {}\n")

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sp := &setupPhase{
		logger:     logger,
		ruleConfig: ruleFile,
	}

	dep1 := &Dependency{ImportPath: "example.com/pkg1", Sources: []string{src1}, CgoFiles: map[string]string{}}
	dep2 := &Dependency{ImportPath: "example.com/pkg2", Sources: []string{src2}, CgoFiles: map[string]string{}}

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, os.Remove(ruleFile))

	matched1, err := sp.matchDeps(t.Context(), []*Dependency{dep1}, idx)
	require.NoError(t, err)
	require.Len(t, matched1, 1)
	require.Equal(t, "example.com/pkg1", matched1[0].ModulePath)

	matched2, err := sp.matchDeps(t.Context(), []*Dependency{dep2}, idx)
	require.NoError(t, err)
	require.Len(t, matched2, 1)
	require.Equal(t, "example.com/pkg2", matched2[0].ModulePath)

	logOutput := logBuf.String()
	assert.Equal(t, 1, strings.Count(logOutput, "rules source: ruleConfig"), "rules should only be loaded once")
	assert.Equal(t, 1, strings.Count(logOutput, "Found available rules"), "index should only be built once")
}

func TestLoadRuleIndex_NoRules(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")
	sp := newTestSetupPhase()

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, err)
	require.NotNil(t, idx)
	assert.True(t, idx.isEmpty())

	matched, err := sp.matchDeps(t.Context(), []*Dependency{{ImportPath: "example.com/x"}}, idx)
	require.NoError(t, err)
	assert.Nil(t, matched)
}

func TestLoadRuleIndex_LoadErrorCanRetry(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")
	ruleFile := filepath.Join(t.TempDir(), "rules.yaml")
	require.NoError(t, os.WriteFile(ruleFile, []byte("invalid: yaml: ["), 0o644))

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile
	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.ErrorContains(t, err, "parsing rule file")
	assert.Nil(t, idx)

	require.NoError(t, os.WriteFile(ruleFile, []byte(`version: v1.0.0

r1:
  target: example.com/pkg
  func: Run
  raw: "_ = 1"
`), 0o644))
	idx, err = sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, err)
	src := writeGoSource(t, "pkg.go", "package pkg\n\nfunc Run() {}\n")
	matched, err := sp.matchDeps(
		t.Context(),
		[]*Dependency{{ImportPath: "example.com/pkg", Sources: []string{src}}},
		idx,
	)
	require.NoError(t, err)
	require.Len(t, matched, 1)
	require.Len(t, matched[0].RawRules[src], 1)
	assert.Equal(t, "r1", matched[0].RawRules[src][0].GetName())
}

func TestMatchDeps_ConcurrentMatching(t *testing.T) {
	t.Setenv(util.EnvOtelcRules, "")
	dir := t.TempDir()
	ruleFile := filepath.Join(dir, "rules.yaml")
	err := os.WriteFile(ruleFile, []byte(`version: v1.0.0

r1:
  target: example.com/pkg1
  func: Fn1
  raw: "_ = 1"

r2:
  target: example.com/pkg2
  func: Fn2
  raw: "_ = 2"
`), 0o644)
	require.NoError(t, err)

	src1 := writeGoSource(t, "pkg1.go", "package pkg1\n\nfunc Fn1() {}\n")
	src2 := writeGoSource(t, "pkg2.go", "package pkg2\n\nfunc Fn2() {}\n")

	sp := newTestSetupPhase()
	sp.ruleConfig = ruleFile

	deps := []*Dependency{
		{ImportPath: "example.com/pkg1", Sources: []string{src1}, CgoFiles: map[string]string{}},
		{ImportPath: "example.com/pkg2", Sources: []string{src2}, CgoFiles: map[string]string{}},
	}

	idx, err := sp.loadRuleIndex(t.Context(), nil)
	require.NoError(t, err)

	var wg sync.WaitGroup
	var errs [5]error
	for i := range errs {
		wg.Go(func() {
			var matched []*rule.InstRuleSet
			matched, errs[i] = sp.matchDeps(t.Context(), deps, idx)
			assert.Len(t, matched, 2)
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
}

func BenchmarkMatchDeps_ReusedRuleIndex(b *testing.B) {
	b.Setenv(util.EnvOtelcRules, "")
	dir := b.TempDir()
	ruleFile := filepath.Join(dir, "rules.yaml")
	err := os.WriteFile(ruleFile, []byte(`version: v1.0.0

r1:
  target: example.com/pkg
  func: Run
  raw: "_ = 1"
`), 0o644)
	if err != nil {
		b.Fatal(err)
	}

	src := filepath.Join(dir, "main.go")
	if err = os.WriteFile(src, []byte("package pkg\n\nfunc Run() {}\n"), 0o644); err != nil {
		b.Fatal(err)
	}

	dep := &Dependency{
		ImportPath: "example.com/pkg",
		Sources:    []string{src},
		CgoFiles:   map[string]string{},
	}

	sp := &setupPhase{
		logger:     slog.New(slog.DiscardHandler),
		ruleConfig: ruleFile,
	}

	idx, err := sp.loadRuleIndex(b.Context(), nil)
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()

	for b.Loop() {
		matched, mErr := sp.matchDeps(b.Context(), []*Dependency{dep}, idx)
		if mErr != nil {
			b.Fatal(mErr)
		}
		if len(matched) != 1 {
			b.Fatalf("expected 1 match, got %d", len(matched))
		}
	}
}

// benchMatchedRuleSets builds a synthetic matched slice of total rule sets:
// five of every twenty-five consecutive sets share one ModulePath, mimicking
// separate source variants of one package, and the rest have unique ones.
// Each set carries several rules so the JSON encoding it would need as a sort
// key is representative of a real build.
func benchMatchedRuleSets(total int) []*rule.InstRuleSet {
	src := filepath.Join(os.TempDir(), "bench_source.go")
	sets := make([]*rule.InstRuleSet, 0, total)
	for i := 0; len(sets) < total; i++ {
		module := fmt.Sprintf("example.com/bench/pkg%05d", i)
		if i%25 < 5 {
			module = fmt.Sprintf("example.com/bench/shared%05d", i/25)
		}
		set := rule.NewInstRuleSet(module)
		for j := range 3 {
			set.AddFileRule(&rule.InstFileRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   fmt.Sprintf("file-rule-%d-%d", i, j),
					Target: rule.NewTarget(module),
				},
				File: fmt.Sprintf("added_%d_%d.go", i, j),
				Path: "example.com/bench/hooks",
			})
		}
		for j := range 2 {
			set.AddFuncRule(src, &rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   fmt.Sprintf("func-rule-%d-%d", i, j),
					Target: rule.NewTarget(module),
				},
				Func:   fmt.Sprintf("Fn%d_%d", i, j),
				Before: "BeforeFn",
				Path:   "example.com/bench/hooks",
			})
		}
		sets = append(sets, set)
	}
	return sets
}

// BenchmarkSortMatchedRuleSets measures the cost of the stable-order sort on
// a large matched slice, the shape a big build produces.
func BenchmarkSortMatchedRuleSets(b *testing.B) {
	sets := benchMatchedRuleSets(5000)

	// Sanity-check the helper: sorted output is grouped by ModulePath, and
	// the shared-module groups land in a stable, fully-ordered position.
	sorted := make([]*rule.InstRuleSet, len(sets))
	copy(sorted, sets)
	if err := sortMatchedRuleSets(sorted); err != nil {
		b.Fatal(err)
	}
	for i := 1; i < len(sorted); i++ {
		if sorted[i-1].ModulePath > sorted[i].ModulePath {
			b.Fatalf("sets %d and %d out of order: %s > %s",
				i-1, i, sorted[i-1].ModulePath, sorted[i].ModulePath)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		in := make([]*rule.InstRuleSet, len(sets))
		copy(in, sets)
		if err := sortMatchedRuleSets(in); err != nil {
			b.Fatal(err)
		}
	}
}

func TestLoadRules_LogsSource(t *testing.T) {
	rules := writeCustomRules(t, "r.yaml", `h1:
  target: main
  func: Example
  raw: "_ = 1"`)

	tests := []struct {
		name       string
		env        string
		ruleConfig string
		want       []string
	}{
		{
			name: "environment variable",
			env:  rules,
			want: []string{"rules source: environment variable", util.EnvOtelcRules, rules},
		},
		{
			name:       "rule config",
			ruleConfig: rules,
			want:       []string{"rules source: ruleConfig", rules},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcRules, tt.env)

			var logs bytes.Buffer
			sp := &setupPhase{
				logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
			}
			sp.ruleConfig = tt.ruleConfig

			_, err := sp.loadRules(t.Context(), nil)
			require.NoError(t, err)
			for _, w := range tt.want {
				assert.Contains(t, logs.String(), w)
			}
			assert.NotContains(t, logs.String(), "!BADKEY")
		})
	}
}

func TestPreciseMatching_CallAndLitExactMatching(t *testing.T) {
	statusOnly := writeGoSource(t, "status.go",
		"package app\n\nimport \"net/http\"\n\nconst Code = http.StatusOK\n")
	aliasedCall := writeGoSource(t, "aliased.go",
		"package app\n\nimport h \"net/http\"\n\nfunc F() { _, _ = h.Get(\"x\") }\n")
	shadowedCall := writeGoSource(t, "shadowed.go",
		"package app\n\nimport \"net/http\"\n\ntype c struct{}\n"+
			"func (c) Get(string) {}\nfunc F() { http := c{}; http.Get(\"x\"); _ = http }\n")
	genericCall := writeGoSource(t, "generic.go",
		"package app\n\nimport \"example.com/gen\"\n\nfunc F() { gen.Fn[int](); gen.Fn2[int, string]() }\n")
	litPtr := writeGoSource(t, "lit_ptr.go",
		"package app\n\nimport \"net/http\"\n\nvar T = &http.Transport{}\n")
	litGeneric := writeGoSource(t, "lit_gen.go",
		"package app\n\nimport \"example.com/gen\"\n\nvar B = gen.Box[int]{}\n")
	resolvedNameCall := writeGoSource(t, "redis.go",
		"package app\n\nimport \"github.com/redis/go-redis/v9\"\n\nfunc F() { _ = redis.NewClient(nil) }\n")

	dep := &Dependency{
		ImportPath: "example.com/app",
		Sources:    []string{statusOnly, aliasedCall, shadowedCall, genericCall, litPtr, litGeneric, resolvedNameCall},
	}

	httpGet := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**")},
		FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
	}
	genFn := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "gen-fn", Target: rule.NewTarget("**")},
		FunctionCall: "example.com/gen.Fn", ImportPath: "example.com/gen", FuncName: "Fn",
	}
	genFn2 := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "gen-fn2", Target: rule.NewTarget("**")},
		FunctionCall: "example.com/gen.Fn2", ImportPath: "example.com/gen", FuncName: "Fn2",
	}
	redisNew := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "redis-new", Target: rule.NewTarget("**")},
		FunctionCall: "github.com/redis/go-redis/v9.NewClient",
		ImportPath:   "github.com/redis/go-redis/v9", FuncName: "NewClient",
	}
	httpTransport := &rule.InstLitRule{
		InstBaseRule:  rule.InstBaseRule{Name: "http-transport", Target: rule.NewTarget("**")},
		StructLiteral: "net/http.Transport", ImportPath: "net/http", TypeName: "Transport",
	}
	genBox := &rule.InstLitRule{
		InstBaseRule:  rule.InstBaseRule{Name: "gen-box", Target: rule.NewTarget("**")},
		StructLiteral: "example.com/gen.Box", ImportPath: "example.com/gen", TypeName: "Box",
	}

	sp := newTestSetupPhase()
	sp.resolvedNames = map[string]string{"github.com/redis/go-redis/v9": "redis"}
	set := rule.NewInstRuleSet(dep.ImportPath)

	got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{
		httpGet, genFn, genFn2, redisNew, httpTransport, genBox,
	}, set)
	require.NoError(t, err)

	assert.NotContains(t, got.CallRules, statusOnly)
	assert.NotContains(t, got.CallRules, shadowedCall)
	assert.Equal(t, []*rule.InstCallRule{httpGet}, got.CallRules[aliasedCall])
	assert.Equal(t, []*rule.InstCallRule{genFn, genFn2}, got.CallRules[genericCall])
	assert.Equal(t, []*rule.InstCallRule{redisNew}, got.CallRules[resolvedNameCall])

	assert.NotContains(t, got.LitRules, statusOnly)
	assert.Equal(t, []*rule.InstLitRule{httpTransport}, got.LitRules[litPtr])
	assert.Equal(t, []*rule.InstLitRule{genBox}, got.LitRules[litGeneric])
}

func TestRunMatch_PkgImportsPreFilter(t *testing.T) {
	httpGet := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**")},
		FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
	}
	httpTransport := &rule.InstLitRule{
		InstBaseRule:  rule.InstBaseRule{Name: "http-transport", Target: rule.NewTarget("**")},
		StructLiteral: "net/http.Transport", ImportPath: "net/http", TypeName: "Transport",
	}
	glob := []targetRule{
		{target: &httpGet.Target, rule: httpGet},
		{target: &httpTransport.Target, rule: httpTransport},
	}

	t.Run("skips non-importing package without parsing files", func(t *testing.T) {
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
		t.Setenv(util.EnvOtelcDebug, "1")
		// Invalid Go syntax without //otelc:ignore: would fail if parsed.
		unparsable := writeGoSource(t, "bad.go", "not valid go {{{")
		dep := &Dependency{
			ImportPath: "example.com/nohttp",
			Sources:    []string{unparsable},
		}
		sp := newTestSetupPhase()
		sp.pkgImports = collectPackageImports([]*packages.Package{
			{
				PkgPath: "example.com/nohttp",
				GoFiles: []string{unparsable},
				Imports: map[string]*packages.Package{},
			},
		})

		got, err := sp.runMatch(t.Context(), dep, nil, glob)
		require.NoError(t, err)
		assert.True(t, got.IsEmpty())

		data, err := os.ReadFile(filepath.Join(setupDebugDir(dep.ImportPath), "setup.matches.jsonl"))
		require.NoError(t, err)
		assert.Contains(t, string(data), `"reason":"import_not_found"`)
	})

	t.Run("IsTest preserves test-only imports", func(t *testing.T) {
		pkgDir := t.TempDir()
		prodSrc := filepath.Join(pkgDir, "p.go")
		require.NoError(t, os.WriteFile(prodSrc, []byte("package p\n\nfunc F() {}\n"), 0o644))
		testSrc := filepath.Join(pkgDir, "p_test.go")
		require.NoError(t, os.WriteFile(testSrc,
			[]byte("package p\n\nimport \"net/http\"\n\nfunc TestF() { _, _ = http.Get(\"x\") }\n"), 0o644))

		netHTTP := &packages.Package{PkgPath: "net/http", Name: "http"}
		allPkgs := []*packages.Package{
			{
				PkgPath: "example.com/p",
				Name:    "p",
				GoFiles: []string{prodSrc},
				Imports: map[string]*packages.Package{},
			},
			{
				PkgPath: "example.com/p",
				Name:    "p",
				ForTest: "example.com/p",
				GoFiles: []string{prodSrc, testSrc},
				Imports: map[string]*packages.Package{"net/http": netHTTP},
			},
		}
		sp := newTestSetupPhase()
		sp.pkgImports = collectPackageImports(allPkgs)

		prodSet, err := sp.runMatch(t.Context(), &Dependency{
			ImportPath: "example.com/p", Sources: []string{prodSrc}, IsTest: false,
		}, nil, glob)
		require.NoError(t, err)
		assert.True(t, prodSet.IsEmpty())

		testSet, err := sp.runMatch(t.Context(), &Dependency{
			ImportPath: "example.com/p", Sources: []string{prodSrc, testSrc}, IsTest: true,
		}, nil, glob)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstCallRule{httpGet}, testSet.CallRules[testSrc])
		assert.NotContains(t, testSet.CallRules, prodSrc)
	})

	t.Run("unknown package falls through to file-level matching", func(t *testing.T) {
		src := writeGoSource(t, "main.go",
			"package main\n\nimport \"net/http\"\n\nfunc main() { _, _ = http.Get(\"x\") }\n")
		sp := newTestSetupPhase()
		sp.pkgImports = collectPackageImports([]*packages.Package{
			{
				PkgPath: "example.com/other",
				GoFiles: []string{filepath.Join(t.TempDir(), "other.go")},
				Imports: map[string]*packages.Package{},
			},
		})

		got, err := sp.runMatch(t.Context(), &Dependency{
			ImportPath: "main", Sources: []string{src},
		}, nil, glob)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstCallRule{httpGet}, got.CallRules[src])
	})

	t.Run("module main and cmd/server sharing main in different dirs do not collide", func(t *testing.T) {
		rootMain := writeGoSource(t, "main.go", "not valid go {{{")
		serverMain := writeGoSource(t, "main.go",
			"package main\n\nimport \"net/http\"\n\nfunc main() { _, _ = http.Get(\"x\") }\n")

		netHTTP := &packages.Package{PkgPath: "net/http", Name: "http"}
		sp := newTestSetupPhase()
		sp.pkgImports = collectPackageImports([]*packages.Package{
			{
				PkgPath: "main",
				Name:    "main",
				GoFiles: []string{rootMain},
				Imports: map[string]*packages.Package{},
			},
			{
				PkgPath: "main",
				Name:    "main",
				GoFiles: []string{serverMain},
				Imports: map[string]*packages.Package{"net/http": netHTTP},
			},
		})

		rootSet, err := sp.runMatch(t.Context(), &Dependency{
			ImportPath: "main", Sources: []string{rootMain},
		}, nil, glob)
		require.NoError(t, err)
		assert.True(t, rootSet.IsEmpty())

		serverSet, err := sp.runMatch(t.Context(), &Dependency{
			ImportPath: "main", Sources: []string{serverMain},
		}, nil, glob)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstCallRule{httpGet}, serverSet.CallRules[serverMain])
	})

	t.Run("bumped dependency directory mismatch falls through to file-level matching", func(t *testing.T) {
		oldDir := filepath.Join(t.TempDir(), "lib@v1.0.0")
		newDir := filepath.Join(t.TempDir(), "lib@v1.1.0")
		require.NoError(t, os.MkdirAll(oldDir, 0o755))
		require.NoError(t, os.MkdirAll(newDir, 0o755))
		oldSrc := filepath.Join(oldDir, "lib.go")
		newSrc := filepath.Join(newDir, "lib.go")
		require.NoError(t, os.WriteFile(oldSrc, []byte("package lib\n"), 0o644))
		require.NoError(t, os.WriteFile(newSrc,
			[]byte("package lib\n\nimport \"net/http\"\n\nfunc F() { _, _ = http.Get(\"x\") }\n"), 0o644))

		sp := newTestSetupPhase()
		sp.pkgImports = collectPackageImports([]*packages.Package{
			{
				PkgPath: "example.com/lib",
				Name:    "lib",
				GoFiles: []string{oldSrc},
				Imports: map[string]*packages.Package{},
			},
		})

		got, err := sp.runMatch(t.Context(), &Dependency{
			ImportPath: "example.com/lib",
			Version:    "v1.1.0",
			Sources:    []string{newSrc},
		}, nil, glob)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstCallRule{httpGet}, got.CallRules[newSrc])
	})

	t.Run("external foo_test package uses its own key", func(t *testing.T) {
		pkgDir := t.TempDir()
		prodSrc := filepath.Join(pkgDir, "foo.go")
		extTestSrc := filepath.Join(pkgDir, "foo_test.go")
		require.NoError(t, os.WriteFile(prodSrc, []byte("not valid go {{{"), 0o644))
		require.NoError(t, os.WriteFile(extTestSrc,
			[]byte("package foo_test\n\nimport \"net/http\"\n\nfunc TestFoo() { _, _ = http.Get(\"x\") }\n"), 0o644))

		netHTTP := &packages.Package{PkgPath: "net/http", Name: "http"}
		sp := newTestSetupPhase()
		sp.pkgImports = collectPackageImports([]*packages.Package{
			{
				PkgPath: "example.com/foo",
				Name:    "foo",
				GoFiles: []string{prodSrc},
				Imports: map[string]*packages.Package{},
			},
			{
				PkgPath: "example.com/foo_test",
				Name:    "foo_test",
				ForTest: "example.com/foo",
				GoFiles: []string{extTestSrc},
				Imports: map[string]*packages.Package{"net/http": netHTTP},
			},
		})

		prodSet, err := sp.runMatch(t.Context(), &Dependency{
			ImportPath: "example.com/foo", Sources: []string{prodSrc}, IsTest: false,
		}, nil, glob)
		require.NoError(t, err)
		assert.True(t, prodSet.IsEmpty())

		extSet, err := sp.runMatch(t.Context(), &Dependency{
			ImportPath: "example.com/foo_test", Sources: []string{extTestSrc}, IsTest: true,
		}, nil, glob)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstCallRule{httpGet}, extSet.CallRules[extTestSrc])
	})
}

func TestCollectPackageImports(t *testing.T) {
	pkgDir := t.TempDir()
	extTestSrc := filepath.Join(pkgDir, "foo_test.go")
	netHTTP := &packages.Package{PkgPath: "net/http", Name: "http"}

	got := collectPackageImports([]*packages.Package{
		{
			PkgPath: "example.com/empty",
			Imports: map[string]*packages.Package{"net/http": netHTTP},
		},
		{
			PkgPath: "example.com/foo_test",
			Name:    "foo_test",
			ForTest: "example.com/foo",
			GoFiles: []string{extTestSrc},
			Imports: map[string]*packages.Package{"net/http": netHTTP},
		},
	})

	assert.Len(t, got, 1)
	key := pkgImportKey{
		importPath: "example.com/foo_test",
		isTest:     true,
		dir:        filepath.Clean(pkgDir),
	}
	assert.Contains(t, got, key)
	assert.Contains(t, got[key], "net/http")

	sp := newTestSetupPhase()
	sp.pkgImports = got

	imps, ok := sp.packageImports(&Dependency{
		ImportPath: "example.com/foo_test",
		IsTest:     true,
		Sources:    []string{extTestSrc},
	})
	require.True(t, ok)
	assert.Contains(t, imps, "net/http")

	_, ok = sp.packageImports(&Dependency{
		ImportPath: "example.com/foo_test",
		IsTest:     false,
		Sources:    []string{extTestSrc},
	})
	assert.False(t, ok)

	_, ok = sp.packageImports(&Dependency{
		ImportPath: "example.com/foo_test",
		IsTest:     true,
		Sources:    nil,
	})
	assert.False(t, ok)
}

func TestPreciseMatching_GeneralPathCallAndLitWithWhere(t *testing.T) {
	aliasedCall := writeGoSource(t, "aliased.go",
		"package app\n\nimport h \"net/http\"\n\nfunc Init() {}\nfunc F() { _, _ = h.Get(\"x\") }\n")
	genericCall := writeGoSource(t, "generic.go",
		"package app\n\nimport g \"example.com/gen\"\n\nfunc Init() {}\n"+
			"func F() { g.Fn[int](); g.Fn2[int, string](); _ = g.Box[int]{} }\n")
	statusOnly := writeGoSource(t, "status.go",
		"package app\n\nimport \"net/http\"\n\nfunc Init() {}\nconst Code = http.StatusOK\n")
	noInit := writeGoSource(t, "no_init.go",
		"package app\n\nimport \"net/http\"\n\nfunc F() { _, _ = http.Get(\"x\") }\n")

	whereInit := &rule.WhereDef{File: &rule.FilterDef{HasFunc: "Init"}}
	httpGet := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**"), Where: whereInit},
		FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
	}
	genFn := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "gen-fn", Target: rule.NewTarget("**"), Where: whereInit},
		FunctionCall: "example.com/gen.Fn", ImportPath: "example.com/gen", FuncName: "Fn",
	}
	genFn2 := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "gen-fn2", Target: rule.NewTarget("**"), Where: whereInit},
		FunctionCall: "example.com/gen.Fn2", ImportPath: "example.com/gen", FuncName: "Fn2",
	}
	genBox := &rule.InstLitRule{
		InstBaseRule:  rule.InstBaseRule{Name: "gen-box", Target: rule.NewTarget("**"), Where: whereInit},
		StructLiteral: "example.com/gen.Box", ImportPath: "example.com/gen", TypeName: "Box",
	}

	dep := &Dependency{
		ImportPath: "example.com/app",
		Sources:    []string{aliasedCall, genericCall, statusOnly, noInit},
	}
	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)
	got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{httpGet, genFn, genFn2, genBox}, set)
	require.NoError(t, err)

	assert.Equal(t, []*rule.InstCallRule{httpGet}, got.CallRules[aliasedCall])
	assert.Equal(t, []*rule.InstCallRule{genFn, genFn2}, got.CallRules[genericCall])
	assert.Equal(t, []*rule.InstLitRule{genBox}, got.LitRules[genericCall])
	assert.NotContains(t, got.CallRules, statusOnly)
	assert.NotContains(t, got.CallRules, noInit)
}

func TestPreciseMatching_MixingMethodAndFunctionCalls(t *testing.T) {
	// All three names must appear in the source: a method_call rule is only
	// kept when its method name appears in the file's bytes, same as
	// function_call rules already require their function name to appear.
	src := writeGoSource(t, "mix.go",
		"package app\n\nimport \"net/http\"\n\nfunc F(c *http.Client) {\n\thttp.Get(\"x\")\n\tc.Do(nil)\n\t"+
			"http.Post(\"x\", \"\", nil)\n}\n")
	dep := &Dependency{ImportPath: "example.com/app", Sources: []string{src}}

	funcCall1 := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**")},
		FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
	}
	methodCall := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "client-do", Target: rule.NewTarget("**")},
		MethodCall:   "net/http.Client.Do", ImportPath: "net/http", FuncName: "Do",
	}
	funcCall2 := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "http-post", Target: rule.NewTarget("**")},
		FunctionCall: "net/http.Post", ImportPath: "net/http", FuncName: "Post",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)
	got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{funcCall1, methodCall, funcCall2}, set)
	require.NoError(t, err)

	// method_call rules are decided directly from the method-name text filter,
	// independently of the function_call/struct_literal AST-confirmed path, so
	// relative order across the two kinds is not guaranteed; only presence is.
	assert.ElementsMatch(t, []*rule.InstCallRule{funcCall1, methodCall, funcCall2}, got.CallRules[src])
}

func TestPreciseMatching_CallLitFastPathDirectives(t *testing.T) {
	src := writeGoSource(t, "dir.go",
		"package p\n\nimport \"net/http\"\n\n//otelc:typo\nfunc F() {\n\t//otelc:ignore\n\t_, _ = http.Get(\"x\")\n}\n")
	dep := &Dependency{ImportPath: "example.com/p", Sources: []string{src}}
	callRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**")},
		FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
	}

	var logs bytes.Buffer
	sp := &setupPhase{logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	got, err := sp.runMatch(t.Context(), dep, nil, []targetRule{{target: &callRule.Target, rule: callRule}})
	require.NoError(t, err)
	assert.Equal(t, []string{src}, got.IgnoredCallFiles)
	assert.Equal(t, []*rule.InstCallRule{callRule}, got.CallRules[src])
	assert.Contains(t, logs.String(), "otelc:typo")
}

func TestPreciseMatching_MixedRulesConservativeFallback(t *testing.T) {
	matchedFile := writeGoSource(t, "matched.go",
		"package p\n\nimport \"net/http\"\n\nfunc Target() { _ = http.StatusOK }\n")
	unmatchedFile := writeGoSource(t, "unmatched.go",
		"package p\n\nimport \"net/http\"\n\nfunc Other() { _ = http.StatusOK }\n")

	dep := &Dependency{
		ImportPath: "example.com/p",
		Sources:    []string{matchedFile, unmatchedFile},
	}
	funcRule := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "fn", Target: rule.NewTarget("example.com/p")},
		Func:         "Target", Before: "BeforeTarget", Path: "example.com/hooks",
	}
	callRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**")},
		FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)
	got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{callRule, funcRule}, set)
	require.NoError(t, err)

	// matchedFile has a matching func rule, so imported callRule is kept conservatively.
	assert.Contains(t, got.FuncRules, matchedFile)
	assert.Equal(t, []*rule.InstCallRule{callRule}, got.CallRules[matchedFile])
	// unmatchedFile has no matching code-injecting rule, so callsite check drops callRule.
	assert.NotContains(t, got.FuncRules, unmatchedFile)
	assert.NotContains(t, got.CallRules, unmatchedFile)
}

func TestRunMatch_InvalidWhereValidatedBeforePkgImportPrefilter(t *testing.T) {
	src := writeGoSource(t, "no_http.go", "package app\n\nfunc F() {}\n")
	dep := &Dependency{ImportPath: "example.com/app", Sources: []string{src}}

	badRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "bad-where-call",
			Target: rule.NewTarget("**"),
			Where: &rule.WhereDef{
				File: &rule.FilterDef{HasFunc: "F", HasStruct: "S"},
			},
		},
		FunctionCall: "net/http.Get",
		ImportPath:   "net/http",
		FuncName:     "Get",
	}

	sp := newTestSetupPhase()
	sp.pkgImports = collectPackageImports([]*packages.Package{
		{
			PkgPath: "example.com/app",
			Name:    "app",
			GoFiles: []string{src},
			Imports: map[string]*packages.Package{},
		},
	})

	_, err := sp.runMatch(t.Context(), dep, nil, []targetRule{{target: &badRule.Target, rule: badRule}})
	require.ErrorContains(t, err, `build where filter for rule "bad-where-call"`)
	require.ErrorContains(t, err, "has_func, has_struct")
}

func TestPreciseMatching_StructRuleTriggersConservativeCallFallback(t *testing.T) {
	withStruct := writeGoSource(t, "with_struct.go",
		"package p\n\nimport \"unsafe\"\n\ntype MyStruct struct{}\nvar _ unsafe.Pointer\n")
	withoutStruct := writeGoSource(t, "without_struct.go",
		"package p\n\nimport \"unsafe\"\n\nvar _ unsafe.Pointer\n")

	dep := &Dependency{
		ImportPath: "example.com/p",
		Sources:    []string{withStruct, withoutStruct},
	}
	structRule := &rule.InstStructRule{
		InstBaseRule: rule.InstBaseRule{Name: "add-field", Target: rule.NewTarget("example.com/p")},
		Struct:       rule.NewStructSelector("MyStruct"),
		NewField:     []*rule.InstStructField{{Name: "pad", Type: "[unsafe.Sizeof(0)]byte"}},
	}
	callRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "unsafe-sizeof", Target: rule.NewTarget("**")},
		FunctionCall: "unsafe.Sizeof",
		ImportPath:   "unsafe",
		FuncName:     "Sizeof",
	}

	sp := newTestSetupPhase()
	set := rule.NewInstRuleSet(dep.ImportPath)
	got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{callRule, structRule}, set)
	require.NoError(t, err)

	assert.Contains(t, got.StructRules, withStruct)
	assert.Equal(t, []*rule.InstCallRule{callRule}, got.CallRules[withStruct])
	assert.NotContains(t, got.StructRules, withoutStruct)
	assert.NotContains(t, got.CallRules, withoutStruct)
}

func TestPreciseMatching_ChainedCallAndLitRulesPreserved(t *testing.T) {
	t.Run("fast path preserves subsequent eligible rules after injecting call rule", func(t *testing.T) {
		src := writeGoSource(t, "chain_fast.go",
			"package app\n\nimport \"strings\"\n\nfunc F(s string) string { return strings.TrimSpace(s) }\n")
		dep := &Dependency{ImportPath: "example.com/app", Sources: []string{src}}

		earlierMiss := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "earlier-lower", Target: rule.NewTarget("**")},
			FunctionCall: "strings.ToLower",
			ImportPath:   "strings",
			FuncName:     "ToLower",
			Replace:      "wrap({{ . }})",
		}
		trimRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "trim-to-upper", Target: rule.NewTarget("**")},
			FunctionCall: "strings.TrimSpace",
			ImportPath:   "strings",
			FuncName:     "TrimSpace",
			Replace:      "strings.ToUpper({{ . }})",
		}
		chainedUpper := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "wrap-upper", Target: rule.NewTarget("**")},
			FunctionCall: "strings.ToUpper",
			ImportPath:   "strings",
			FuncName:     "ToUpper",
			Replace:      "wrap({{ . }})",
		}
		unimported := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**")},
			FunctionCall: "net/http.Get",
			ImportPath:   "net/http",
			FuncName:     "Get",
			Replace:      "wrap({{ . }})",
		}

		sp := newTestSetupPhase()
		set := rule.NewInstRuleSet(dep.ImportPath)
		got, err := sp.preciseMatching(
			t.Context(),
			dep,
			[]rule.InstRule{earlierMiss, trimRule, chainedUpper, unimported},
			set,
		)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstCallRule{trimRule, chainedUpper}, got.CallRules[src])
	})

	t.Run("general path preserves subsequent eligible rules after injecting call rule", func(t *testing.T) {
		src := writeGoSource(
			t,
			"chain_general.go",
			"package app\n\nimport \"strings\"\n\n"+
				"func Init() {}\nfunc F(s string) string { return strings.TrimSpace(s) }\n",
		)
		dep := &Dependency{ImportPath: "example.com/app", Sources: []string{src}}
		whereInit := &rule.WhereDef{File: &rule.FilterDef{HasFunc: "Init"}}

		trimRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "trim-to-upper", Target: rule.NewTarget("**"), Where: whereInit},
			FunctionCall: "strings.TrimSpace",
			ImportPath:   "strings",
			FuncName:     "TrimSpace",
			Replace:      "strings.ToUpper({{ . }})",
		}
		chainedUpper := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "wrap-upper", Target: rule.NewTarget("**"), Where: whereInit},
			FunctionCall: "strings.ToUpper",
			ImportPath:   "strings",
			FuncName:     "ToUpper",
			Replace:      "wrap({{ . }})",
		}

		sp := newTestSetupPhase()
		set := rule.NewInstRuleSet(dep.ImportPath)
		got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{trimRule, chainedUpper}, set)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstCallRule{trimRule, chainedUpper}, got.CallRules[src])
	})

	t.Run("literal rule with set fields preserves subsequent eligible call rule", func(t *testing.T) {
		src := writeGoSource(t, "chain_lit.go",
			"package app\n\nimport \"net/http\"\n\nfunc F() any { return &http.Transport{} }\n")
		dep := &Dependency{ImportPath: "example.com/app", Sources: []string{src}}

		litRule := &rule.InstLitRule{
			InstBaseRule:  rule.InstBaseRule{Name: "set-transport", Target: rule.NewTarget("**"), Order: -1},
			StructLiteral: "net/http.Transport",
			ImportPath:    "net/http",
			TypeName:      "Transport",
			Field:         []*rule.InstLitField{{Name: "Proxy", Value: "http.ProxyFromEnvironment"}},
		}
		chainedCall := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**")},
			FunctionCall: "net/http.Get",
			ImportPath:   "net/http",
			FuncName:     "Get",
			Replace:      "wrap({{ . }})",
		}

		sp := newTestSetupPhase()
		set := rule.NewInstRuleSet(dep.ImportPath)
		got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{litRule, chainedCall}, set)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstLitRule{litRule}, got.LitRules[src])
		assert.Equal(t, []*rule.InstCallRule{chainedCall}, got.CallRules[src])
	})
}

func BenchmarkMatchDeps_GlobCallRules(b *testing.B) {
	dir := b.TempDir()
	const numPkgs = 200
	deps := make([]*Dependency, 0, numPkgs)
	pkgs := make([]*packages.Package, 0, numPkgs)
	netHTTP := &packages.Package{PkgPath: "net/http", Name: "http"}

	for i := range numPkgs {
		pkgPath := fmt.Sprintf("example.com/pkg%03d", i)
		var content string
		imps := map[string]*packages.Package{}
		switch {
		case i < 10:
			content = "package p\n\nimport \"net/http\"\n\nfunc F() { _, _ = http.Get(\"x\") }\n"
			imps["net/http"] = netHTTP
		case i < 40:
			content = "package p\n\nimport \"net/http\"\n\nconst C = http.StatusOK\n"
			imps["net/http"] = netHTTP
		default:
			content = "package p\n\nimport \"fmt\"\n\nfunc F() { fmt.Println(\"hi\") }\n"
		}
		src := filepath.Join(dir, fmt.Sprintf("pkg%03d.go", i))
		if err := os.WriteFile(src, []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
		deps = append(deps, &Dependency{ImportPath: pkgPath, Sources: []string{src}, CgoFiles: map[string]string{}})
		pkgs = append(pkgs, &packages.Package{PkgPath: pkgPath, Name: "p", GoFiles: []string{src}, Imports: imps})
	}

	target := rule.NewTarget("**")
	globRules := []targetRule{
		{target: &target, rule: &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: target},
			FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
		}},
		{target: &target, rule: &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "http-post", Target: target},
			FunctionCall: "net/http.Post", ImportPath: "net/http", FuncName: "Post",
		}},
		{target: &target, rule: &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "http-head", Target: target},
			FunctionCall: "net/http.Head", ImportPath: "net/http", FuncName: "Head",
		}},
		{target: &target, rule: &rule.InstLitRule{
			InstBaseRule:  rule.InstBaseRule{Name: "http-transport", Target: target},
			StructLiteral: "net/http.Transport", ImportPath: "net/http", TypeName: "Transport",
		}},
	}
	idx := &ruleIndex{exactRules: map[string][]rule.InstRule{}, globRules: globRules}

	sp := &setupPhase{
		logger:     slog.New(slog.DiscardHandler),
		pkgImports: collectPackageImports(pkgs),
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		matched, err := sp.matchDeps(b.Context(), deps, idx)
		if err != nil {
			b.Fatal(err)
		}
		if len(matched) != 10 {
			b.Fatalf("expected 10 matched packages, got %d", len(matched))
		}
	}
}

func TestMatchCallLitFastEdgeCases(t *testing.T) {
	src := `package p

import "net/http"

type local struct{}

func f() {
	plain()
	get().Do()
	_ = local{}
	_ = []http.Client{}
	_, _ = http.Get("x")
	_ = http.Transport{}
}
`
	fset := token.NewFileSet()
	goFile, err := goparser.ParseFile(fset, "p.go", src, 0)
	require.NoError(t, err)
	aliases := map[string]string{"http": "net/http"}
	goFound := collectGoASTCallsAndLiterals(goFile, aliases, nil)
	assert.Contains(t, goFound.calls, qualifiedName{importPath: "net/http", name: "Get"})
	assert.Contains(t, goFound.literals, qualifiedName{importPath: "net/http", name: "Transport"})

	dstFile, err := ast.ParseBytesFast("p.go", []byte(src))
	require.NoError(t, err)
	dstFound := collectDSTCallsAndLiterals(dstFile, aliases, nil)
	assert.Equal(t, goFound.calls, dstFound.calls)
	assert.Equal(t, goFound.literals, dstFound.literals)

	assert.False(t, callLitRuleCanInjectCode(&rule.InstFuncRule{Func: "F"}))

	httpGet := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**")},
		FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
	}
	sp := newTestSetupPhase()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dep := &Dependency{ImportPath: "example.com/app", Sources: []string{filepath.Join(t.TempDir(), "missing.go")}}
	_, err = sp.preciseMatching(ctx, dep, []rule.InstRule{httpGet}, rule.NewInstRuleSet(dep.ImportPath))
	require.ErrorIs(t, err, context.Canceled)

	_, err = sp.preciseMatching(t.Context(), dep, []rule.InstRule{httpGet}, rule.NewInstRuleSet(dep.ImportPath))
	require.ErrorContains(t, err, "failed to read file")

	badPkg := writeGoSource(t, "bad_pkg.go", "not valid go\n")
	dep.Sources = []string{badPkg}
	_, err = sp.preciseMatching(t.Context(), dep, []rule.InstRule{httpGet}, rule.NewInstRuleSet(dep.ImportPath))
	require.ErrorContains(t, err, "failed to parse file")

	badDirective := writeGoSource(t, "bad_dir.go", "package p\n\n//otelc:ignore\nfunc (\n")
	dep.Sources = []string{badDirective}
	_, err = sp.preciseMatching(t.Context(), dep, []rule.InstRule{httpGet}, rule.NewInstRuleSet(dep.ImportPath))
	require.Error(t, err)

	badBody := writeGoSource(t, "bad_body.go", "package p\n\nimport \"net/http\"\n\nfunc F() { http.Get( }\n")
	dep.Sources = []string{badBody}
	_, err = sp.preciseMatching(t.Context(), dep, []rule.InstRule{httpGet}, rule.NewInstRuleSet(dep.ImportPath))
	require.ErrorContains(t, err, "failed to parse file")

	isTestTrue := true
	whereTest := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{
			Name:   "test-only",
			Target: rule.NewTarget("**"),
			Where:  &rule.WhereDef{File: &rule.FilterDef{IsTest: &isTestTrue}},
		},
		FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
	}
	good := writeGoSource(t, "good.go", "package p\n\nimport \"net/http\"\n\nfunc F() { _, _ = http.Get(\"x\") }\n")
	dep.Sources = []string{good}
	set, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{whereTest}, rule.NewInstRuleSet(dep.ImportPath))
	require.NoError(t, err)
	assert.Empty(t, set.CallRules)
}

func TestApplyCallLitMatches_InstrumentationOrder(t *testing.T) {
	for _, tt := range []struct {
		name        string
		callOrder   int
		litOrder    int
		wantLiteral bool
	}{
		{name: "calls before literals at equal order", wantLiteral: true},
		{name: "explicit call first", callOrder: -1, wantLiteral: true},
		{name: "explicit literal first", litOrder: -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			call := &rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{Order: tt.callOrder},
				ImportPath:   "net/http", FuncName: "Get", Replace: "http.Transport{}",
			}
			lit := &rule.InstLitRule{
				InstBaseRule: rule.InstBaseRule{Order: tt.litOrder},
				ImportPath:   "net/http", TypeName: "Transport",
			}
			source := filepath.Join(t.TempDir(), "p.go")
			rules := []rule.InstRule{lit, call}
			env := &preciseMatchEnv{dep: &Dependency{}, set: rule.NewInstRuleSet("example.com/p")}
			newTestSetupPhase().applyCallLitMatches(env, source, rules, fileCallLiterals{
				calls: map[qualifiedName]struct{}{{importPath: "net/http", name: "Get"}: {}},
			})
			assert.Equal(t, []*rule.InstCallRule{call}, env.set.CallRules[source])
			assert.Equal(t, tt.wantLiteral, len(env.set.LitRules[source]) == 1)
			assert.Equal(t, []rule.InstRule{lit, call}, rules)
		})
	}
}

func TestCollectCallsAndLiterals_InstrumentParity(t *testing.T) {
	for _, tt := range []struct {
		name        string
		imports     string
		body        string
		wantCall    bool
		wantLiteral bool
		shadowed    bool
	}{
		{name: "qualified", imports: `"net/http"`, body: `func f() { http.Get("x"); _ = http.Transport{} }`, wantCall: true, wantLiteral: true},
		{name: "pointer literal", imports: `"net/http"`, body: `var _ = &http.Transport{}`, wantLiteral: true},
		{name: "slice composite", imports: `"net/http"`, body: `var _ = []http.Transport{http.Transport{}}`, wantLiteral: true},
		{name: "elided literal", imports: `"net/http"`, body: `var _ = []http.Transport{{}}`},
		{name: "alias", imports: `h "net/http"`, body: `func f() { h.Get("x"); _ = &h.Transport{} }`, wantCall: true, wantLiteral: true},
		{name: "local shadow", imports: `"net/http"`, body: `func f() { http := client{}; http.Get("x") }`, shadowed: true},
		{name: "parameter shadow", imports: `"net/http"`, body: `func f(http client) { http.Get("x") }`, shadowed: true},
		{name: "dot import", imports: `. "net/http"`, body: `func f() { Get("x"); _ = Transport{} }`, wantCall: true},
		{name: "different names", imports: `"net/http"`, body: `func f() { http.Post("x"); _ = http.Client{} }`},
		{name: "different package", imports: `http "example.com/http"`, body: `func f() { http.Get("x"); _ = http.Transport{} }`},
		{name: "generic", imports: `"net/http"`, body: `func f() { http.Get[int](); _ = http.Transport[int, string]{} }`, wantCall: true, wantLiteral: true},
		{name: "generic reverse", imports: `"net/http"`, body: `func f() { http.Get[int, string](); _ = http.Transport[int]{} }`, wantCall: true, wantLiteral: true},
		{name: "receiver shadow", imports: `"net/http"`, body: `func (http client) f() { http.Get("x") }`, shadowed: true},
		{name: "chained selector", imports: `"net/http"`, body: `func f() { http.Client.Get("x"); _ = http.Client.Transport{} }`},
		{name: "parenthesized call", imports: `"net/http"`, body: `func f() { (http.Get)("x") }`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := []byte("package p\nimport " + tt.imports + "\ntype client struct{}\n" + tt.body)
			goFile, err := goparser.ParseFile(token.NewFileSet(), "p.go", src, 0)
			require.NoError(t, err)
			aliases, _, dotImported := ast.GoASTImportAliasMap(goFile, nil)
			goFound := collectGoASTCallsAndLiterals(goFile, aliases, dotImported)
			fastTree, err := ast.ParseBytesFast("p.go", src)
			require.NoError(t, err)
			dstFound := collectDSTCallsAndLiterals(
				fastTree,
				ast.ImportAliasMap(fastTree, nil),
				ast.DotImportedPaths(fastTree),
			)

			source := writeGoSource(t, "p.go", string(src))
			tree, err := ast.ParseFile(source)
			require.NoError(t, err)
			importAliases := ast.ImportAliasMap(tree, nil)
			dotImportedPaths := ast.DotImportedPaths(tree)
			resolvedFound := collectDSTCallsAndLiterals(tree, importAliases, dotImportedPaths)
			call := &rule.InstCallRule{ImportPath: "net/http", FuncName: "Get"}
			lit := &rule.InstLitRule{ImportPath: "net/http", TypeName: "Transport"}
			var instrumentCall, instrumentLiteral bool
			dst.Inspect(tree, func(n dst.Node) bool {
				switch node := n.(type) {
				case *dst.CallExpr:
					instrumentCall = instrument.MatchesCallRule(node, call, importAliases, dotImportedPaths) ||
						instrumentCall
				case *dst.CompositeLit:
					instrumentLiteral = instrument.MatchesLitRule(node, lit, importAliases) || instrumentLiteral
				}
				return true
			})
			assert.Equal(t, tt.wantCall, instrumentCall)
			assert.Equal(t, tt.wantLiteral, instrumentLiteral)
			_, goCall := goFound.calls[qualifiedName{importPath: call.ImportPath, name: call.FuncName}]
			_, goLiteral := goFound.literals[qualifiedName{importPath: lit.ImportPath, name: lit.TypeName}]
			_, dstCall := dstFound.calls[qualifiedName{importPath: call.ImportPath, name: call.FuncName}]
			_, dstLiteral := dstFound.literals[qualifiedName{importPath: lit.ImportPath, name: lit.TypeName}]
			assert.Equal(t, instrumentCall, goCall)
			assert.Equal(t, instrumentLiteral, goLiteral)
			_, resolvedCall := resolvedFound.calls[qualifiedName{importPath: call.ImportPath, name: call.FuncName}]
			_, resolvedLiteral := resolvedFound.literals[qualifiedName{importPath: lit.ImportPath, name: lit.TypeName}]
			assert.Equal(t, instrumentCall, resolvedCall)
			assert.Equal(t, instrumentLiteral, resolvedLiteral)
			// ParseBytesFast skips object resolution, so shadowed calls stay eligible conservatively.
			assert.Equal(t, instrumentCall || tt.shadowed, dstCall)
			assert.Equal(t, instrumentLiteral, dstLiteral)
			if instrumentCall {
				assert.True(t, goCall && dstCall, "setup must retain instrumentable calls")
			}
			if instrumentLiteral {
				assert.True(t, goLiteral && dstLiteral, "setup must retain instrumentable literals")
			}
		})
	}
}

func TestMatchGeneralFile_Ignore(t *testing.T) {
	source := writeGoSource(
		t,
		"p.go",
		"package p\nimport \"net/http\"\nfunc f() {\n//otelc:ignore\nhttp.Get(\"x\")\n}\n",
	)
	call := &rule.InstCallRule{ImportPath: "net/http", FuncName: "Get"}
	env := &preciseMatchEnv{
		dep: &Dependency{}, set: rule.NewInstRuleSet("example.com/p"),
		ruleFilters: []ruleFilter{{rule: call}}, known: knownDirectiveNames(nil),
	}
	require.NoError(t, newTestSetupPhase().matchGeneralFile(env, source, nil))
	assert.Equal(t, []string{source}, env.set.IgnoredCallFiles)
	assert.Equal(t, []*rule.InstCallRule{call}, env.set.CallRules[source])
}

func TestMatchGeneralFile_IgnoredFunction(t *testing.T) {
	source := writeGoSource(
		t,
		"p.go",
		"package p\nimport \"net/http\"\n//otelc:ignore\nfunc f() {\nhttp.Get(\"x\")\n}\n",
	)
	call := &rule.InstCallRule{ImportPath: "net/http", FuncName: "Get"}
	env := &preciseMatchEnv{
		dep: &Dependency{}, set: rule.NewInstRuleSet("example.com/p"),
		ruleFilters: []ruleFilter{{rule: call}}, known: knownDirectiveNames(nil),
	}
	require.NoError(t, newTestSetupPhase().matchGeneralFile(env, source, nil))
	assert.Equal(t, []string{source}, env.set.IgnoredCallFiles)
}

func TestPreciseMatching_CallLitFastPathIgnoredFunction(t *testing.T) {
	src := writeGoSource(t, "dir.go",
		"package p\n\nimport \"net/http\"\n\n//otelc:ignore\nfunc F() {\n\t_, _ = http.Get(\"x\")\n}\n")
	dep := &Dependency{ImportPath: "example.com/p", Sources: []string{src}}
	callRule := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**")},
		FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
	}

	sp := newTestSetupPhase()
	got, err := sp.runMatch(t.Context(), dep, nil, []targetRule{{target: &callRule.Target, rule: callRule}})
	require.NoError(t, err)
	assert.Equal(t, []string{src}, got.IgnoredCallFiles)
}

func TestMatchDeferredCallLitRules_AddFileFallback(t *testing.T) {
	source := writeGoSource(t, "p.go", "package p\nimport \"net/http\"\nconst code = http.StatusOK\n")
	tree, err := ast.ParseFileFast(source)
	require.NoError(t, err)
	call := &rule.InstCallRule{ImportPath: "net/http", FuncName: "Get"}
	lit := &rule.InstLitRule{ImportPath: "net/http", TypeName: "Transport"}
	for _, addFile := range []bool{false, true} {
		t.Run(fmt.Sprintf("add_file=%t", addFile), func(t *testing.T) {
			env := &preciseMatchEnv{dep: &Dependency{}, set: rule.NewInstRuleSet("example.com/p")}
			if addFile {
				env.set.AddFileRule(&rule.InstFileRule{})
			}
			assert.Equal(t, addFile, fileHasCodeInjectingRule(env.set, source))
			newTestSetupPhase().matchDeferredCallLitRules(env, tree, source, []rule.InstRule{call, lit}, false)
			assert.Equal(t, addFile, len(env.set.CallRules[source]) == 1)
			assert.Equal(t, addFile, len(env.set.LitRules[source]) == 1)
		})
	}
}

func benchGoFileBody(pkgName, importsBlock, extraDecl string, helperCount int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "package %s\n\n%s\n", pkgName, importsBlock)
	if extraDecl != "" {
		sb.WriteString(extraDecl)
		sb.WriteByte('\n')
	}
	for i := range helperCount {
		fmt.Fprintf(&sb,
			"// helper%d performs routine work in %s.\nfunc helper%d(v int) int {\n\treturn v + %d\n}\n\n",
			i, pkgName, i, i)
	}
	return sb.String()
}

func BenchmarkMatchDeps_GeneralMixedRules(b *testing.B) {
	dir := b.TempDir()
	const numPkgs = 50
	const filesPerPkg = 8
	const matchedPkgCount = 10
	const httpGetPkgIndex = 2
	const helpersPerFile = 40
	deps := make([]*Dependency, 0, numPkgs)
	pkgs := make([]*packages.Package, 0, numPkgs)
	netHTTP := &packages.Package{PkgPath: "net/http", Name: "http"}

	for i := range numPkgs {
		pkgPath := fmt.Sprintf("example.com/genpkg%03d", i)
		sources := make([]string, 0, filesPerPkg)
		imps := map[string]*packages.Package{}
		if i < matchedPkgCount {
			imps["net/http"] = netHTTP
		}
		for f := range filesPerPkg {
			impBlock := ""
			extra := ""
			if i == 0 && f == 0 {
				extra = "func ServeHTTP(w int, r int) {}\n"
			}
			if i == 1 && f == 0 {
				extra = "type Server struct { Addr string }\n"
			}
			if i < matchedPkgCount {
				impBlock = "import \"net/http\"\nconst code = http.StatusOK\n"
				if i == httpGetPkgIndex && f == 0 {
					extra = "func fetch() { _, _ = http.Get(\"https://example.com\") }\n"
				}
			}
			body := benchGoFileBody("p", impBlock, extra, helpersPerFile)
			src := filepath.Join(dir, fmt.Sprintf("pkg%03d_f%d.go", i, f))
			if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
				b.Fatal(err)
			}
			sources = append(sources, src)
		}
		deps = append(deps, &Dependency{
			ImportPath: pkgPath,
			Sources:    sources,
			CgoFiles:   map[string]string{},
		})
		pkg := &packages.Package{
			PkgPath: pkgPath,
			Name:    "p",
			GoFiles: sources,
			Imports: imps,
		}
		pkgs = append(pkgs, pkg)
	}

	targetGlob := rule.NewTarget("**")
	exactRules := map[string][]rule.InstRule{
		"example.com/genpkg000": {
			&rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "func-serve",
					Target: rule.NewTarget("example.com/genpkg000"),
				},
				Func:   "ServeHTTP",
				Before: "BeforeServe",
				Path:   "example.com/hooks",
			},
		},
		"example.com/genpkg001": {
			&rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "struct-server",
					Target: rule.NewTarget("example.com/genpkg001"),
				},
				Struct:   rule.NewStructSelector("Server"),
				NewField: []*rule.InstStructField{{Name: "otel", Type: "int"}},
			},
		},
	}
	globRules := []targetRule{
		{
			target: &targetGlob,
			rule: &rule.InstDirectiveRule{
				InstBaseRule: rule.InstBaseRule{Name: "dir-trace", Target: targetGlob},
				Directive:    "otelc:trace",
				Template:     "_ = 1",
			},
		},
		{
			target: &targetGlob,
			rule: &rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{Name: "client-do", Target: targetGlob},
				MethodCall:   "net/http.Client.Do",
				ImportPath:   "net/http",
				FuncName:     "Do",
			},
		},
		{
			target: &targetGlob,
			rule: &rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: targetGlob},
				FunctionCall: "net/http.Get",
				ImportPath:   "net/http",
				FuncName:     "Get",
			},
		},
	}

	idx := &ruleIndex{exactRules: exactRules, globRules: globRules}
	ig := &importGraph{}
	ig.add(pkgs)
	sp := &setupPhase{
		logger:     slog.New(slog.DiscardHandler),
		pkgImports: collectPackageImports(pkgs),
		imports:    ig,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		matched, err := sp.matchDeps(b.Context(), deps, idx)
		if err != nil {
			b.Fatal(err)
		}
		if len(matched) != matchedPkgCount {
			b.Fatalf("expected %d matched packages, got %d", matchedPkgCount, len(matched))
		}
	}
}

func BenchmarkMatchDeps_NonMatchingIgnoreScan(b *testing.B) {
	dir := b.TempDir()
	const numPkgs = 150
	const filesPerPkg = 5
	const helpersPerFile = 30
	deps := make([]*Dependency, 0, numPkgs)

	for i := range numPkgs {
		pkgPath := fmt.Sprintf("example.com/nomatch%03d", i)
		sources := make([]string, 0, filesPerPkg)
		for f := range filesPerPkg {
			body := benchGoFileBody("p", "import \"fmt\"\nvar _ = fmt.Sprint\n", "", helpersPerFile)
			src := filepath.Join(dir, fmt.Sprintf("nm%03d_f%d.go", i, f))
			if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
				b.Fatal(err)
			}
			sources = append(sources, src)
		}
		deps = append(deps, &Dependency{
			ImportPath: pkgPath,
			Sources:    sources,
			CgoFiles:   map[string]string{},
		})
	}

	idx := &ruleIndex{
		exactRules: map[string][]rule.InstRule{
			"example.com/other": {
				&rule.InstFuncRule{
					InstBaseRule: rule.InstBaseRule{
						Name:   "other-fn",
						Target: rule.NewTarget("example.com/other"),
					},
					Func:   "Other",
					Before: "Before",
					Path:   "example.com/hooks",
				},
			},
		},
	}
	sp := &setupPhase{logger: slog.New(slog.DiscardHandler)}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		matched, err := sp.matchDeps(b.Context(), deps, idx)
		if err != nil {
			b.Fatal(err)
		}
		if len(matched) != 0 {
			b.Fatalf("expected 0 matched packages, got %d", len(matched))
		}
	}
}

func TestMatchGeneralFile_SkipsUnneededASTParsing(t *testing.T) {
	t.Run("non-matching general rules skip full parse on files lacking target symbols", func(t *testing.T) {
		// Valid header, invalid body: any full parse or DST decoration would fail.
		unmatchedBody := writeGoSource(t, "unmatched.go", "package p\n\nimport \"fmt\"\n\nfunc broken( {\n")
		matchedBody := writeGoSource(t, "matched.go", "package p\n\nfunc TargetFunc() {}\n")

		dep := &Dependency{
			ImportPath: "example.com/p",
			Sources:    []string{unmatchedBody, matchedBody},
		}
		rules := []rule.InstRule{
			&rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{Name: "fn", Target: rule.NewTarget("example.com/p")},
				Func:         "TargetFunc", Before: "BeforeFn", Path: "example.com/hooks",
			},
			&rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{Name: "st", Target: rule.NewTarget("example.com/p")},
				Struct:       rule.NewStructSelector("TargetStruct"),
				NewField:     []*rule.InstStructField{{Name: "f", Type: "int"}},
			},
			&rule.InstRawRule{
				InstBaseRule: rule.InstBaseRule{Name: "rw", Target: rule.NewTarget("example.com/p")},
				Func:         "TargetRaw", Raw: "_ = 1",
			},
			&rule.InstDeclRule{
				InstBaseRule: rule.InstBaseRule{Name: "dc", Target: rule.NewTarget("example.com/p")},
				Identifier:   "TargetDecl", Kind: "var",
			},
			&rule.InstDirectiveRule{
				InstBaseRule: rule.InstBaseRule{Name: "dr", Target: rule.NewTarget("**")},
				Directive:    "otelc:trace", Template: "_ = 1",
			},
		}

		sp := newTestSetupPhase()
		set := rule.NewInstRuleSet(dep.ImportPath)
		got, err := sp.preciseMatching(t.Context(), dep, rules, set)
		require.NoError(t, err)
		require.Len(t, got.FuncRules[matchedBody], 1)
		assert.NotContains(t, got.FuncRules, unmatchedBody)
		assert.Empty(t, got.StructRules)
		assert.Empty(t, got.RawRules)
		assert.Empty(t, got.DeclRules)
		assert.Empty(t, got.DirectiveRules)
	})

	t.Run("is_test and negated missing struct filters skip AST parsing", func(t *testing.T) {
		// The method_call rule's method name ("Do") must appear in the raw
		// bytes for it to be kept, same as a function_call rule already
		// requires its function name to appear.
		unparsed := writeGoSource(t, "skip.go", "package p\n\nimport \"net/http\"\n\nfunc broken( {\n\t// Do\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{unparsed}}

		isTestTrue := true
		rules := []rule.InstRule{
			&rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "test-only-fn",
					Target: rule.NewTarget("example.com/p"),
					Where:  &rule.WhereDef{File: &rule.FilterDef{IsTest: &isTestTrue}},
				},
				Func: "broken", Before: "B", Path: "example.com/hooks",
			},
			&rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "method-not-missing",
					Target: rule.NewTarget("**"),
					Where: &rule.WhereDef{
						File: &rule.FilterDef{Not: &rule.FilterDef{HasStruct: "MissingStruct"}},
					},
				},
				MethodCall: "net/http.Client.Do", ImportPath: "net/http", FuncName: "Do",
			},
		}

		sp := newTestSetupPhase()
		set := rule.NewInstRuleSet(dep.ImportPath)
		got, err := sp.preciseMatching(t.Context(), dep, rules, set)
		require.NoError(t, err)
		assert.Empty(t, got.FuncRules)
		require.Len(t, got.CallRules[unparsed], 1)
		assert.Equal(t, "method-not-missing", got.CallRules[unparsed][0].GetName())
	})

	t.Run("byte false positives still rejected by AST with no false matches", func(t *testing.T) {
		commentOnly := writeGoSource(t, "comment.go",
			"package p\n\n// TargetFunc TargetStruct TargetDecl\n"+
				"func Other() { TargetFunc := 1; _ = TargetFunc }\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{commentOnly}}
		rules := []rule.InstRule{
			&rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{Name: "fn", Target: rule.NewTarget("example.com/p")},
				Func:         "TargetFunc", Before: "B", Path: "example.com/hooks",
			},
			&rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{Name: "st", Target: rule.NewTarget("example.com/p")},
				Struct:       rule.NewStructSelector("TargetStruct"),
				NewField:     []*rule.InstStructField{{Name: "f", Type: "int"}},
			},
			&rule.InstDeclRule{
				InstBaseRule: rule.InstBaseRule{Name: "dc", Target: rule.NewTarget("example.com/p")},
				Identifier:   "TargetDecl", Kind: "var",
			},
		}

		sp := newTestSetupPhase()
		set := rule.NewInstRuleSet(dep.ImportPath)
		got, err := sp.preciseMatching(t.Context(), dep, rules, set)
		require.NoError(t, err)
		assert.Empty(t, got.FuncRules)
		assert.Empty(t, got.StructRules)
		assert.Empty(t, got.DeclRules)
	})

	t.Run("custom non-otelc directive rule honored when present and skipped when absent", func(t *testing.T) {
		absent := writeGoSource(t, "absent.go", "package p\n\nfunc broken( {\n")
		present := writeGoSource(t, "present.go", "package p\n\n//custom:trace\nfunc Handler() {}\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{absent, present}}
		dirRule := &rule.InstDirectiveRule{
			InstBaseRule: rule.InstBaseRule{Name: "custom-dir", Target: rule.NewTarget("**")},
			Directive:    "custom:trace",
			Template:     "_ = 1",
		}

		sp := newTestSetupPhase()
		set := rule.NewInstRuleSet(dep.ImportPath)
		got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{dirRule}, set)
		require.NoError(t, err)
		assert.NotContains(t, got.DirectiveRules, absent)
		require.Len(t, got.DirectiveRules[present], 1)
	})

	t.Run("ignore directive and unknown directive warning preserved on mixed general path", func(t *testing.T) {
		ignored := writeGoSource(t, "ignored.go",
			"package p\n\n//otelc:typo\nfunc Call() {\n\t//otelc:ignore\n\thelper()\n}\nfunc helper() {}\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{ignored}}
		fnRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{Name: "fn", Target: rule.NewTarget("example.com/p")},
			Func:         "MissingFunc", Before: "B", Path: "example.com/hooks",
		}

		var logs bytes.Buffer
		handler := slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})
		sp := &setupPhase{logger: slog.New(handler)}
		got, err := sp.runMatch(t.Context(), dep, map[string][]rule.InstRule{dep.ImportPath: {fnRule}}, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{ignored}, got.IgnoredCallFiles)
		assert.Contains(t, logs.String(), "otelc:typo")
	})

	t.Run("diagnostics preserved on no-AST general path", func(t *testing.T) {
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
		t.Setenv(util.EnvOtelcDebug, "1")
		src := writeGoSource(t, "diag.go", "package p\n\nimport \"net/http\"\n\nconst C = http.StatusOK\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{src}}
		isTestTrue := true
		rules := []rule.InstRule{
			&rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "where-miss",
					Target: rule.NewTarget(dep.ImportPath),
					Where:  &rule.WhereDef{File: &rule.FilterDef{IsTest: &isTestTrue}},
				},
				Func: "Missing",
			},
			&rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "fn-miss",
					Target: rule.NewTarget(dep.ImportPath),
				},
				Func: "MissingFn",
			},
			&rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "st-miss",
					Target: rule.NewTarget(dep.ImportPath),
				},
				Struct: rule.NewStructSelector("MissingStruct"),
			},
			&rule.InstDeclRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "dc-miss",
					Target: rule.NewTarget(dep.ImportPath),
				},
				Identifier: "MissingDecl", Kind: "var",
			},
			&rule.InstDirectiveRule{
				InstBaseRule: rule.InstBaseRule{Name: "dr-miss", Target: rule.NewTarget("**")},
				Directive:    "otelc:missing",
			},
			&rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{Name: "imp-miss", Target: rule.NewTarget("**")},
				FunctionCall: "fmt.Println", ImportPath: "fmt", FuncName: "Println",
			},
			&rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{Name: "call-miss", Target: rule.NewTarget("**")},
				FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
			},
		}

		exact := map[string][]rule.InstRule{dep.ImportPath: rules}
		set, err := newTestSetupPhase().runMatch(t.Context(), dep, exact, nil)
		require.NoError(t, err)
		assert.True(t, set.IsEmpty())

		data, err := os.ReadFile(filepath.Join(setupDebugDir(dep.ImportPath), "setup.matches.jsonl"))
		require.NoError(t, err)
		text := string(data)
		for _, want := range []string{
			`"reason":"where_mismatch"`,
			`"reason":"function_not_found"`,
			`"reason":"struct_not_found"`,
			`"reason":"declaration_not_found"`,
			`"reason":"directive_not_found"`,
			`"reason":"import_not_found"`,
			`"reason":"call_not_found"`,
		} {
			assert.Contains(t, text, want)
		}
	})

	t.Run("unimported call rule with where has_func skips AST parsing", func(t *testing.T) {
		unparsed := writeGoSource(t, "noimport.go", "package p\n\n// CommentOnly\nfunc broken( {\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{unparsed}}
		rules := []rule.InstRule{
			&rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "call-with-where",
					Target: rule.NewTarget("**"),
					Where:  &rule.WhereDef{File: &rule.FilterDef{HasFunc: "CommentOnly"}},
				},
				FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
			},
			&rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "fn-miss",
					Target: rule.NewTarget("example.com/p"),
				},
				Func: "MissingFn", Before: "B", Path: "example.com/hooks",
			},
		}

		sp := newTestSetupPhase()
		set := rule.NewInstRuleSet(dep.ImportPath)
		got, err := sp.preciseMatching(t.Context(), dep, rules, set)
		require.NoError(t, err)
		assert.True(t, got.IsEmpty())
	})

	t.Run("nested not all-of where.file and has_package on external test with file rule", func(t *testing.T) {
		isTestTrue := true
		isTestFalse := false
		extTest := writeGoSource(
			t,
			"ext_test.go",
			"package p_test\n\nimport \"net/http\"\n\nconst C = http.StatusOK\n",
		)
		helperTest := writeGoSource(t, "helper_test.go", "package p\n\n// Guard\nfunc Target() {}\n")
		dep := &Dependency{
			ImportPath: "example.com/p",
			IsTest:     true,
			Sources:    []string{extTest, helperTest},
		}
		rules := []rule.InstRule{
			&rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "nested-not-all-of",
					Target: rule.NewTarget("example.com/p"),
					Where: &rule.WhereDef{
						File: &rule.FilterDef{
							Not: &rule.FilterDef{
								AllOf: []rule.FilterDef{
									{HasFunc: "Guard"},
									{IsTest: &isTestTrue},
								},
							},
						},
					},
				},
				Func: "Target", Before: "B", Path: "example.com/hooks",
			},
			&rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "ext-pkg-only",
					Target: rule.NewTarget("**"),
					Where:  &rule.WhereDef{File: &rule.FilterDef{HasPackage: "p_test"}},
				},
				FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
			},
			&rule.InstCallRule{
				InstBaseRule: rule.InstBaseRule{
					Name:   "non-test-only",
					Target: rule.NewTarget("**"),
					Where:  &rule.WhereDef{File: &rule.FilterDef{IsTest: &isTestFalse}},
				},
				FunctionCall: "net/http.Post", ImportPath: "net/http", FuncName: "Post",
			},
		}

		sp := newTestSetupPhase()
		set := rule.NewInstRuleSet(dep.ImportPath)
		set.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "file-rule", Target: rule.NewTarget("example.com/p")},
			File:         "extra.go",
		})
		got, err := sp.preciseMatching(t.Context(), dep, rules, set)
		require.NoError(t, err)
		require.Len(t, got.FuncRules[helperTest], 1)
		require.Len(t, got.CallRules[extTest], 1)
		assert.Equal(t, "ext-pkg-only", got.CallRules[extTest][0].GetName())
		assert.NotContains(t, got.CallRules, helperTest)
	})
}

func TestRuleNeedsAST_EdgeCases(t *testing.T) {
	sp := newTestSetupPhase()
	src := []byte("package p\n\n//my:dir\ntype Present struct{}\nfunc (r *Recv) Handle() {}\n")
	mctx := &matchContext{PackageName: "p"}

	assert.Equal(t, astNotNeeded, sp.ruleItselfNeedsAST(&rule.InstFuncRule{Func: "Handle", Recv: "*Missing"}, src))
	assert.Equal(t, astNotNeeded, sp.ruleItselfNeedsAST(&rule.InstRawRule{Func: "Handle", Recv: "*Missing"}, src))
	rawWithRecv := &rule.InstRawRule{Func: "Handle", Recv: "*Recv"}
	assert.Equal(t, astWithoutComments, sp.ruleItselfNeedsAST(rawWithRecv, src))
	assert.Equal(t, astWithoutComments, sp.ruleItselfNeedsAST(&rule.InstFileRule{}, src))

	dirWhere := &directiveFilter{Directive: "my:dir"}
	assert.Equal(t, astWithComments, sp.ruleNeedsAST(
		ruleFilter{rule: &rule.InstFuncRule{Func: "Handle"}, where: dirWhere}, mctx, src, nil,
	))
	absentRF := ruleFilter{rule: &rule.InstFuncRule{Func: "Absent"}, where: &structFilter{Struct: "Present"}}
	assert.Equal(t, astNotNeeded, sp.ruleNeedsAST(absentRF, mctx, src, nil))

	pattern := &rule.InstStructRule{Struct: rule.StructSelector{Exported: new(true)}}
	assert.Equal(t, astWithoutComments, sp.ruleItselfNeedsAST(pattern, []byte("package p\ntype T struct{}\n")))
	assert.Equal(t, astNotNeeded, sp.ruleItselfNeedsAST(pattern, []byte("package p\nfunc F() {}\n")))
}

func TestMatchGeneralFile_NoASTLiteralsAndErrors(t *testing.T) {
	sp := newTestSetupPhase()
	fnMiss := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "fn-miss", Target: rule.NewTarget("example.com/p")},
		Func:         "MissingFunc",
	}
	litHTTP := &rule.InstLitRule{
		InstBaseRule:  rule.InstBaseRule{Name: "http-tr", Target: rule.NewTarget("**")},
		StructLiteral: "net/http.Transport", ImportPath: "net/http", TypeName: "Transport",
	}
	litMissingImp := &rule.InstLitRule{
		InstBaseRule:  rule.InstBaseRule{Name: "fmt-lit", Target: rule.NewTarget("**")},
		StructLiteral: "fmt.State", ImportPath: "fmt", TypeName: "State",
	}
	callHTTP := &rule.InstCallRule{
		InstBaseRule: rule.InstBaseRule{Name: "http-get", Target: rule.NewTarget("**")},
		FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
	}

	t.Run("no-AST path matches call and literal via go/parser and drops non-matching literals", func(t *testing.T) {
		matchSrc := writeGoSource(t, "match.go",
			"package p\n\nimport \"net/http\"\n\n"+
				"func F() { _, _ = http.Get(\"x\"); _ = http.Transport{} }\n")
		noTextSrc := writeGoSource(t, "notext.go",
			"package p\n\nimport \"net/http\"\n\nconst C = http.StatusOK\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{matchSrc, noTextSrc}}
		got, err := sp.preciseMatching(
			t.Context(), dep, []rule.InstRule{fnMiss, litHTTP, litMissingImp, callHTTP},
			rule.NewInstRuleSet(dep.ImportPath),
		)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstCallRule{callHTTP}, got.CallRules[matchSrc])
		assert.Equal(t, []*rule.InstLitRule{litHTTP}, got.LitRules[matchSrc])
		assert.NotContains(t, got.LitRules, noTextSrc)
	})

	t.Run("no-AST path keeps literal conservatively when file rule is present", func(t *testing.T) {
		src := writeGoSource(t, "file_rule.go",
			"package p\n\nimport \"net/http\"\n\nconst C = http.StatusOK\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{src}}
		set := rule.NewInstRuleSet(dep.ImportPath)
		set.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "extra", Target: rule.NewTarget("example.com/p")},
			File:         "extra.go",
		})
		got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{fnMiss, litHTTP}, set)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstLitRule{litHTTP}, got.LitRules[src])
	})

	t.Run("no-AST path drops method_call rule whose method name is absent", func(t *testing.T) {
		methodRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "client-do", Target: rule.NewTarget("**")},
			MethodCall:   "net/http.Client.Do", ImportPath: "net/http", FuncName: "Do",
		}
		src := writeGoSource(t, "no_do.go",
			"package p\n\nimport \"net/http\"\n\nconst C = http.StatusOK\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{src}}
		got, err := sp.preciseMatching(
			t.Context(), dep, []rule.InstRule{methodRule}, rule.NewInstRuleSet(dep.ImportPath),
		)
		require.NoError(t, err)
		assert.NotContains(t, got.CallRules, src)
	})

	t.Run("no-AST path keeps method_call rule conservatively when file rule is present", func(t *testing.T) {
		methodRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "client-do", Target: rule.NewTarget("**")},
			MethodCall:   "net/http.Client.Do", ImportPath: "net/http", FuncName: "Do",
		}
		src := writeGoSource(t, "no_do_file_rule.go",
			"package p\n\nimport \"net/http\"\n\nconst C = http.StatusOK\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{src}}
		set := rule.NewInstRuleSet(dep.ImportPath)
		set.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "extra", Target: rule.NewTarget("example.com/p")},
			File:         "extra.go",
		})
		got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{methodRule}, set)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstCallRule{methodRule}, got.CallRules[src])
	})

	t.Run("no-AST path keeps function_call rule conservatively when a method_call rule matched", func(t *testing.T) {
		// callRule's own FuncName ("NewRequest") never appears in src, so
		// without accounting for methodRule's match, callRule would be
		// dropped as "call_not_found" even though methodRule's replace or
		// append_args could introduce a call to it.
		methodRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "client-do", Target: rule.NewTarget("**")},
			MethodCall:   "net/http.Client.Do", ImportPath: "net/http", FuncName: "Do",
		}
		callRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "new-request", Target: rule.NewTarget("**")},
			FunctionCall: "net/http.NewRequest", ImportPath: "net/http", FuncName: "NewRequest",
		}
		src := writeGoSource(t, "method_injects_call.go",
			"package p\n\nimport \"net/http\"\n\nfunc F(c http.Client) { c.Do(nil) }\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{src}}
		got, err := sp.preciseMatching(
			t.Context(), dep, []rule.InstRule{methodRule, callRule}, rule.NewInstRuleSet(dep.ImportPath),
		)
		require.NoError(t, err)
		assert.ElementsMatch(t, []*rule.InstCallRule{methodRule, callRule}, got.CallRules[src])
	})

	t.Run("no-AST path preserves declaration order between method_call and function_call rules", func(t *testing.T) {
		// callRule is declared before methodRule, so the match result must
		// keep that order even though applyMethodCallNoAST always adds its
		// matches before applyCallLitNoAST runs.
		callRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "new-request", Target: rule.NewTarget("**")},
			FunctionCall: "net/http.NewRequest", ImportPath: "net/http", FuncName: "NewRequest",
		}
		methodRule := &rule.InstCallRule{
			InstBaseRule: rule.InstBaseRule{Name: "client-do", Target: rule.NewTarget("**")},
			MethodCall:   "net/http.Client.Do", ImportPath: "net/http", FuncName: "Do",
		}
		src := writeGoSource(t, "order.go",
			"package p\n\nimport \"net/http\"\n\n"+
				"func F(c http.Client) { c.Do(nil); _, _ = http.NewRequest(\"\", \"\", nil) }\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{src}}
		set := rule.NewInstRuleSet(dep.ImportPath)
		set.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "extra", Target: rule.NewTarget("example.com/p")},
			File:         "extra.go",
		})
		got, err := sp.preciseMatching(t.Context(), dep, []rule.InstRule{callRule, methodRule}, set)
		require.NoError(t, err)
		assert.Equal(t, []*rule.InstCallRule{callRule, methodRule}, got.CallRules[src])
	})

	t.Run("general path package-only filter and read/parse errors", func(t *testing.T) {
		pkgRule := &rule.InstFuncRule{
			InstBaseRule: rule.InstBaseRule{
				Name:   "pkg-only",
				Target: rule.NewTarget("example.com/p"),
				Where:  &rule.WhereDef{File: &rule.FilterDef{HasPackage: "other"}},
			},
			Func: "MissingFunc",
		}
		validSrc := writeGoSource(t, "valid.go", "package p\n\nfunc F() {}\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{validSrc}}
		got, err := sp.preciseMatching(
			t.Context(), dep, []rule.InstRule{pkgRule}, rule.NewInstRuleSet(dep.ImportPath),
		)
		require.NoError(t, err)
		assert.True(t, got.IsEmpty())

		badHdr := writeGoSource(t, "bad_hdr.go", "not valid go\n")
		_, err = sp.preciseMatching(
			t.Context(), &Dependency{ImportPath: "example.com/p", Sources: []string{badHdr}},
			[]rule.InstRule{pkgRule}, rule.NewInstRuleSet("example.com/p"),
		)
		require.ErrorContains(t, err, "failed to parse file")

		_, err = sp.preciseMatching(
			t.Context(), &Dependency{ImportPath: "example.com/p", Sources: []string{badHdr}},
			[]rule.InstRule{fnMiss}, rule.NewInstRuleSet("example.com/p"),
		)
		require.ErrorContains(t, err, "failed to parse file")

		badBody := writeGoSource(t, "bad_body.go",
			"package p\n\nimport \"net/http\"\n\nfunc F() { http.Get( }\n")
		_, err = sp.preciseMatching(
			t.Context(), &Dependency{ImportPath: "example.com/p", Sources: []string{badBody}},
			[]rule.InstRule{fnMiss, callHTTP}, rule.NewInstRuleSet("example.com/p"),
		)
		require.ErrorContains(t, err, "failed to parse file")

		missing := filepath.Join(t.TempDir(), "missing.go")
		_, err = sp.preciseMatching(
			t.Context(), &Dependency{ImportPath: "example.com/p", Sources: []string{missing}},
			[]rule.InstRule{fnMiss}, rule.NewInstRuleSet("example.com/p"),
		)
		require.ErrorContains(t, err, "failed to read file")
	})

	t.Run("where one-of expands method_call and struct_literal rules", func(t *testing.T) {
		doc, parseErr := rule.ParseFile([]byte(`wrap_logs:
  target: example.com/p
  where:
    one-of:
      - method_call: example.com/log.*Logger.Debug
      - method_call: example.com/log.*Logger.Info
  do:
    - wrap_call:
        replace: "{{ .CallReceiver }}.With().{{ .CallMethodName }}({{ .CallArguments }})"
wrap_literals:
  target: example.com/p
  where:
    one-of:
      - struct_literal: io.LimitedReader
      - struct_literal: net/http.Transport
  do:
    - wrap_literal:
        pointer: "wrap({{ . }})"
`))
		require.NoError(t, parseErr)
		rules, rulesErr := doc.Rules()
		require.NoError(t, rulesErr)
		require.Len(t, rules, 4)

		// Only the Debug and Transport alternatives appear in source, so only
		// those expansions are kept: a method_call rule is kept only when its
		// method name appears in the file's bytes, same as struct_literal
		// already requires its type name to appear.
		src := writeGoSource(t, "app.go", "package p\n\n"+
			"import \"net/http\"\n\n"+
			"type L struct{}\n\n"+
			"func (L) Debug(args ...any) {}\n\n"+
			"func F() { _ = &http.Transport{}; L{}.Debug(\"x\") }\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{src}}
		got, matchErr := sp.preciseMatching(
			t.Context(), dep, rules, rule.NewInstRuleSet(dep.ImportPath),
		)
		require.NoError(t, matchErr)
		require.Len(t, got.CallRules[src], 1)
		assert.Equal(t, "example.com/log.*Logger.Debug", got.CallRules[src][0].MethodCall)
		require.Len(t, got.LitRules[src], 1)
		assert.Equal(t, "net/http.Transport", got.LitRules[src][0].StructLiteral)
	})

	t.Run("where one-of filters struct_literal alternatives from same import without method_call", func(t *testing.T) {
		doc, parseErr := rule.ParseFile([]byte(`wrap_http_literals:
  target: example.com/p
  where:
    one-of:
      - struct_literal: net/http.Client
      - struct_literal: net/http.Transport
  do:
    - wrap_literal:
        pointer: "wrap({{ . }})"
`))
		require.NoError(t, parseErr)
		rules, rulesErr := doc.Rules()
		require.NoError(t, rulesErr)
		require.Len(t, rules, 2)

		src := writeGoSource(t, "http_only.go",
			"package p\n\nimport \"net/http\"\n\nfunc F() { _ = &http.Transport{} }\n")
		dep := &Dependency{ImportPath: "example.com/p", Sources: []string{src}}
		got, matchErr := sp.preciseMatching(
			t.Context(), dep, rules, rule.NewInstRuleSet(dep.ImportPath),
		)
		require.NoError(t, matchErr)
		require.Len(t, got.LitRules[src], 1)
		assert.Equal(t, "net/http.Transport", got.LitRules[src][0].StructLiteral)
	})
}

// TestRuleItselfNeedsASTWithoutFunc checks that setup skips parsing a file
// that cannot hold a function body a rule without func would match.
func TestRuleItselfNeedsASTWithoutFunc(t *testing.T) {
	sp := newTestSetupPhase()
	const withError = "package p\n\nfunc F() error { return nil }\n"
	const withoutError = "package p\n\nfunc F() int { return 0 }\n"
	const noFunc = "package p\n\nvar x error\n"
	contains := func(types ...string) *rule.FuncSignature { return &rule.FuncSignature{Returns: types} }

	tests := []struct {
		name string
		rule *rule.InstRawRule
		src  string
		want astRequirement
	}{
		{"last_result present", &rule.InstRawRule{LastResult: "error"}, withError, astWithoutComments},
		{"last_result absent", &rule.InstRawRule{LastResult: "error"}, withoutError, astNotNeeded},
		{"no func keyword", &rule.InstRawRule{LastResult: "error"}, noFunc, astNotNeeded},
		{
			"qualified type uses its last name",
			&rule.InstRawRule{Param: "context.Context"},
			"package p\n\nimport c \"context\"\n\nfunc F(c.Context) {}\n",
			astWithoutComments,
		},
		{
			"signature_contains needs one type",
			&rule.InstRawRule{SignatureContains: contains("string", "error")},
			withError,
			astWithoutComments,
		},
		{
			"signature_contains with none",
			&rule.InstRawRule{SignatureContains: contains("string", "bool")},
			withoutError,
			astNotNeeded,
		},
		{
			"signature needs every type",
			&rule.InstRawRule{Signature: &rule.FuncSignature{Args: []string{"string"}, Returns: []string{"error"}}},
			withError,
			astNotNeeded,
		},
		{
			"any also matches interface{}",
			&rule.InstRawRule{Param: "any"},
			"package p\n\nfunc F(v interface{}) {}\n",
			astWithoutComments,
		},
		{
			"interface{} also matches any",
			&rule.InstRawRule{Param: "interface{}"},
			"package p\n\nfunc F(v any) {}\n",
			astWithoutComments,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, sp.ruleItselfNeedsAST(tt.rule, []byte(tt.src)))
		})
	}
}

func TestPreciseMatching_DirectiveWithCarriageReturn(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"without_cr", "package main\n\n//custom:trace\nfunc target() {}\n"},
		{"with_cr", "package main\n\n//custom:\rtrace\nfunc target() {}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := writeGoSource(t, "a.go", tc.src)
			dep := &Dependency{ImportPath: "example.com/svc", Sources: []string{f}}
			dr := &rule.InstDirectiveRule{
				InstBaseRule: rule.InstBaseRule{Name: "d", Target: rule.NewTarget("example.com/svc")},
				Directive:    "custom:trace",
			}
			sp := newTestSetupPhase()
			res, err := sp.preciseMatching(
				t.Context(), dep, []rule.InstRule{dr}, rule.NewInstRuleSet(dep.ImportPath),
			)
			require.NoError(t, err)
			require.Contains(t, res.DirectiveRules, f)
			assert.Len(t, res.DirectiveRules[f], 1)
		})
	}
}

func TestMarkIgnoredCallFiles_DirectiveWithCarriageReturn(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"without_cr", "package caller\n\nfunc Foo() {\n\t//otelc:ignore\n\tBar()\n}\n\nfunc Bar() {}\n"},
		{"with_cr", "package caller\n\nfunc Foo() {\n\t//otelc:\rignore\n\tBar()\n}\n\nfunc Bar() {}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srcFile := writeGoSource(t, "caller.go", tc.src)
			dep := &Dependency{Sources: []string{srcFile}}

			set := rule.NewInstRuleSet("example.com/caller")
			require.NoError(t, markIgnoredCallFiles(dep, set))

			assert.Equal(t, []string{srcFile}, set.IgnoredCallFiles)
		})
	}
}

// TestMatchOneRule_IgnoredTargets checks that an inject_code or
// expand_directive rule is not listed for a file where every target has
// //otelc:ignore above it, or is inside such a function. The import cycle
// check then leaves out the imports of the rule.
func TestMatchOneRule_IgnoredTargets(t *testing.T) {
	tests := []struct {
		name   string
		rule   string
		source string
		want   bool
		reason string
	}{
		{
			name:   "inject_code into an ignored function",
			rule:   "where: {func: Run}\n  do:\n    - inject_code: {raw: 'println()'}",
			source: "//otelc:ignore\nfunc Run() {}\n",
			reason: "ignored",
		},
		{
			name:   "inject_code into two inits, one ignored",
			rule:   "where: {func: init}\n  do:\n    - inject_code: {raw: 'println()'}",
			source: "//otelc:ignore\nfunc init() {}\n\nfunc init() {}\n",
			want:   true,
		},
		{
			name:   "inject_code without func, every match in an ignored function",
			rule:   "where: {last_result: error}\n  do:\n    - inject_code: {raw: 'println()'}",
			source: "//otelc:ignore\nfunc Run() error {\n\tf := func() error { return nil }\n\treturn f()\n}\n",
			reason: "ignored",
		},
		{
			name:   "inject_code without func, a literal outside the ignored function",
			rule:   "where: {last_result: error}\n  do:\n    - inject_code: {raw: 'println()'}",
			source: "//otelc:ignore\nfunc Run() error { return nil }\n\nvar f = func() error { return nil }\n",
			want:   true,
		},
		{
			name:   "directive on an ignored function",
			rule:   "where: {directive: 'sample:trace'}\n  do:\n    - expand_directive: {template: 'println()'}",
			source: "//otelc:ignore\n//sample:trace\nfunc Run() {}\n",
			reason: "ignored",
		},
		{
			name:   "directive on a literal in an ignored function",
			rule:   "where: {directive: 'sample:trace'}\n  do:\n    - expand_directive: {template: 'println()'}",
			source: "//otelc:ignore\nfunc Run() {\n\t//sample:trace\n\tf := func() {}\n\tf()\n}\n",
			reason: "ignored",
		},
		{
			name:   "directive on an ignored function and on another one",
			rule:   "where: {directive: 'sample:trace'}\n  do:\n    - expand_directive: {template: 'println()'}",
			source: "//otelc:ignore\n//sample:trace\nfunc Run() {}\n\n//sample:trace\nfunc Kept() {}\n",
			want:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "sample.go")
			dep := &Dependency{ImportPath: "example.com/sample"}
			sp := newTestSetupPhase()
			var reasons []string
			sp.decision = func(_ string, _ rule.InstRule, reason string, _ []string) { reasons = append(reasons, reason) }
			set := rule.NewInstRuleSet("example.com/sample")

			doc, err := rule.ParseFile([]byte("sample_rule:\n  target: example.com/sample\n  " + tt.rule + "\n"))
			require.NoError(t, err)
			rules, err := doc.Rules()
			require.NoError(t, err)
			require.Len(t, rules, 1)

			src := "package sample\n\n" + tt.source
			assert.Equal(t, astWithComments, sp.ruleItselfNeedsAST(rules[0], []byte(src)),
				"the rule must see //otelc:ignore")
			tree, err := ast.NewAstParser().ParseSource(src)
			require.NoError(t, err)
			require.NoError(t, sp.matchOneRule(tree, source, rules[0], set, dep))
			listed := len(set.RawRules[source]) + len(set.DirectiveRules[source])
			if tt.want {
				assert.Equal(t, 1, listed)
			} else {
				assert.Zero(t, listed)
			}
			assert.Equal(t, []string{tt.reason}, reasons)
		})
	}
}
