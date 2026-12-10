// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/modfile"
	"gotest.tools/v3/golden"

	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/manifest"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

// discardLogger returns a logger that drops all output, keeping test logs quiet.
func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func TestRemoveImports(t *testing.T) {
	for _, tt := range []struct {
		name    string
		imports []string
		remove  map[string]bool
		want    []string
		wantErr bool
	}{
		{
			name:    "remove single import",
			imports: []string{"fmt", "os", "strings"},
			remove:  map[string]bool{"os": true},
			want:    []string{"fmt", "strings"},
		},
		{
			name:    "remove multiple imports",
			imports: []string{"fmt", "os", "strings"},
			remove:  map[string]bool{"fmt": true, "strings": true},
			want:    []string{"os"},
		},
		{
			name:    "remove none",
			imports: []string{"fmt", "os"},
			remove:  map[string]bool{"strconv": true},
			want:    []string{"fmt", "os"},
		},
		{
			name:    "remove all imports",
			imports: []string{"fmt", "os"},
			remove:  map[string]bool{"fmt": true, "os": true},
			want:    nil,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			specs := make([]dst.Spec, 0, len(tt.imports))
			for _, imp := range tt.imports {
				specs = append(specs, &dst.ImportSpec{
					Path: &dst.BasicLit{
						Kind:  token.STRING,
						Value: strconv.Quote(imp),
					},
				})
			}

			f := &dst.File{
				Decls: []dst.Decl{
					&dst.GenDecl{
						Tok:   token.IMPORT,
						Specs: specs,
					},
				},
			}

			require.NoError(t, removeImports(f, tt.remove))

			var got []string
			for _, decl := range f.Decls {
				genDecl, ok := decl.(*dst.GenDecl)
				require.True(t, ok)
				require.Equal(t, token.IMPORT, genDecl.Tok)

				for _, spec := range genDecl.Specs {
					importSpec := spec.(*dst.ImportSpec)

					path, err := strconv.Unquote(importSpec.Path.Value)
					require.NoError(t, err)

					got = append(got, path)
				}
			}

			require.ElementsMatch(t, tt.want, got)
		})
	}
}

func TestGenerateDirective(t *testing.T) {
	trueValue := true

	for _, tt := range []struct {
		name string
		opts PinOptions
		want string
	}{
		{
			name: "default",
			opts: PinOptions{
				Prune:    true,
				Validate: false,
				Generate: &trueValue,
			},
			want: "//go:generate go tool " +
				"otelc" +
				" pin --generate",
		},
		{
			name: "prune disabled",
			opts: PinOptions{
				Prune:    false,
				Validate: false,
				Generate: &trueValue,
			},
			want: "//go:generate go tool " +
				"otelc" +
				" pin --generate --prune=false",
		},
		{
			name: "validate enabled",
			opts: PinOptions{
				Prune:    true,
				Validate: true,
				Generate: &trueValue,
			},
			want: "//go:generate go tool " +
				"otelc" +
				" pin --generate --validate",
		},
		{
			name: "prune disabled and validate enabled",
			opts: PinOptions{
				Prune:    false,
				Validate: true,
				Generate: &trueValue,
			},
			want: "//go:generate go tool " +
				"otelc" +
				" pin --generate --prune=false --validate",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, generateDirective(tt.opts))
		})
	}
}

func TestUpdateGenerateDirective(t *testing.T) {
	trueValue := true
	falseValue := false

	for _, tt := range []struct {
		name     string
		initial  []string
		opts     PinOptions
		expected []string
	}{
		{
			name:    "generate nil leaves directive unchanged",
			initial: []string{"// foo", generateDirective(PinOptions{Prune: true})},
			opts: PinOptions{
				Generate: nil,
			},
			expected: []string{"// foo", generateDirective(PinOptions{Prune: true})},
		},
		{
			name:    "generate true adds directive",
			initial: []string{"// foo"},
			opts: PinOptions{
				Prune:    true,
				Generate: &trueValue,
			},
			expected: []string{
				"// foo",
				generateDirective(PinOptions{
					Prune:    true,
					Generate: &trueValue,
				}),
			},
		},
		{
			name: "generate false removes directive",
			initial: []string{
				"// foo",
				generateDirective(PinOptions{Prune: true}),
				"// bar",
			},
			opts: PinOptions{
				Generate: &falseValue,
			},
			expected: []string{
				"// foo",
				"// bar",
			},
		},
		{
			name: "generate true replaces existing directive",
			initial: []string{
				"// foo",
				generateDirective(PinOptions{Prune: true}),
				"// bar",
			},
			opts: PinOptions{
				Prune:    false,
				Validate: true,
				Generate: &trueValue,
			},
			expected: []string{
				"// foo",
				"// bar",
				generateDirective(PinOptions{
					Prune:    false,
					Validate: true,
					Generate: &trueValue,
				}),
			},
		},
		{
			name: "preserves unrelated go generate directives",
			initial: []string{
				"//go:generate stringer -type=Foo",
			},
			opts: PinOptions{
				Prune:    true,
				Generate: &trueValue,
			},
			expected: []string{
				"//go:generate stringer -type=Foo",
				generateDirective(PinOptions{
					Prune:    true,
					Generate: &trueValue,
				}),
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &dst.File{}
			f.Decs.Start.Append(tt.initial...)

			updateGenerateDirective(f, tt.opts)

			require.ElementsMatch(t, tt.expected, f.Decs.Start.All())
		})
	}
}

func TestGenerateOtelInstrumentationGo(t *testing.T) {
	trueValue := true
	falseValue := false

	tests := []struct {
		name       string
		imports    map[string]bool
		opts       PinOptions
		goldenFile string
	}{
		{
			name: "default",
			imports: map[string]bool{
				"example.com/instrumentation/foo": true,
				"example.com/instrumentation/bar": true,
			},
			opts: PinOptions{
				Generate: &falseValue,
			},
			goldenFile: "default.otel.instrumentation.go.golden",
		},
		{
			name: "with generate directive",
			imports: map[string]bool{
				"example.com/instrumentation/foo": true,
				"example.com/instrumentation/bar": true,
			},
			opts: PinOptions{
				Prune:    false,
				Validate: true,
				Generate: &trueValue,
			},
			goldenFile: "generate_directive.otel.instrumentation.go.golden",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			outPath := filepath.Join(tmpDir, toolFileCanonical)

			writeErr := ast.WriteFile(outPath, generateOtelInstrumentationGo(tt.imports, tt.opts))
			require.NoError(t, writeErr)

			actual, readErr := os.ReadFile(outPath)
			require.NoError(t, readErr)

			actualNorm := strings.ReplaceAll(string(actual), "\r\n", "\n")
			golden.Assert(t, actualNorm, tt.goldenFile)
		})
	}
}

func TestLoadOtelYAMLImports(t *testing.T) {
	path := filepath.Join(t.TempDir(), instrumentationYAMLCanonical)
	tests := []struct {
		name    string
		content string
		want    map[string]bool
		wantErr string
	}{
		{
			name: "deduplicates imports",
			content: `instrumentations:
  - example.com/foo
  - example.com/bar
  - example.com/foo
`,
			want: map[string]bool{"example.com/foo": true, "example.com/bar": true},
		},
		{name: "empty file"},
		{name: "comments only", content: "# empty\n"},
		{name: "empty mapping", content: "{}\n"},
		{name: "null selection", content: "instrumentations: null\n"},
		{name: "empty selection", content: "instrumentations: []\n"},
		{
			name:    "trailing empty documents",
			content: "instrumentations: [example.com/foo]\n---\n# first trailing comment\n---\n# second trailing comment\n---\n",
			want:    map[string]bool{"example.com/foo": true},
		},
		{
			name:    "empty document before populated document",
			content: "instrumentations: []\n---\n# empty\n---\ninstrumentations: [example.com/foo]\n",
			wantErr: "multiple YAML documents",
		},
		{
			name:    "unknown field",
			content: "unknown: true\n",
			wantErr: "field unknown not found",
		},
		{
			name:    "empty import path",
			content: "instrumentations: [\"  \"]\n",
			wantErr: "must not contain empty import paths",
		},
		{
			name:    "second populated document",
			content: "instrumentations: []\n---\ninstrumentations: []\n",
			wantErr: "multiple YAML documents",
		},
		{
			name:    "second null document",
			content: "instrumentations: []\n---\nnull\n",
			wantErr: "multiple YAML documents",
		},
		{
			name:    "second empty mapping",
			content: "instrumentations: []\n---\n{}\n",
			wantErr: "multiple YAML documents",
		},
		{
			name:    "second quoted empty string",
			content: "instrumentations: []\n---\n\"\"\n",
			wantErr: "multiple YAML documents",
		},
		{
			name:    "second explicitly tagged empty null",
			content: "instrumentations: []\n---\n!!null \"\"\n",
			wantErr: "multiple YAML documents",
		},
		{
			name:    "malformed trailing document",
			content: "instrumentations: []\n---\ninstrumentations: [\n",
			wantErr: "parsing",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(test.content), 0o644))
			imports, err := loadOtelYAMLImports(path)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			if test.want == nil {
				require.Empty(t, imports)
			} else {
				require.Equal(t, test.want, imports)
			}
		})
	}
}

func TestWriteOtelYAMLImportsPreservesNoOpAndPrunedDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), instrumentationYAMLCanonical)
	original := []byte(`# selection comment
instrumentations:
  # keep z comment
  - "example.com/z" # inline z
  - example.com/stale # remove stale
  - 'example.com/a' # inline a
---
# first trailing empty document comment
---
# second trailing empty document comment
`)
	require.NoError(t, os.WriteFile(path, original, 0o640))

	allImports := map[string]bool{
		"example.com/a":     true,
		"example.com/stale": true,
		"example.com/z":     true,
	}
	require.NoError(t, writeOtelYAMLImports(path, allImports))
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(original, unchanged), "no-op pruning must not rewrite the YAML")

	require.NoError(t, writeOtelYAMLImports(path, map[string]bool{
		"example.com/a": true,
		"example.com/z": true,
	}))
	pruned, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(pruned), "# selection comment")
	assert.Contains(t, string(pruned), "# keep z comment")
	assert.Contains(t, string(pruned), "# first trailing empty document comment")
	assert.Contains(t, string(pruned), "# second trailing empty document comment")
	assert.Contains(t, string(pruned), `- "example.com/z" # inline z`)
	assert.Contains(t, string(pruned), "- 'example.com/a' # inline a")
	assert.NotContains(t, string(pruned), "example.com/stale")
	assert.Less(t,
		strings.Index(string(pruned), "example.com/z"),
		strings.Index(string(pruned), "example.com/a"),
		"pruning must preserve author order",
	)
	imports, err := loadOtelYAMLImports(path)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"example.com/a": true, "example.com/z": true}, imports)
	documents, err := readOtelYAMLDocuments(path)
	require.NoError(t, err)
	require.Len(t, documents, 3)
	assert.True(t, isEmptyOtelYAMLDocument(&documents[1]))
	assert.True(t, isEmptyOtelYAMLDocument(&documents[2]))
}

func TestWriteOtelYAMLImportsPreservesTrailingCommentsInUTF16(t *testing.T) {
	const source = "instrumentations: [example.com/stale]\r\n---\r\n# trailing document comment\r\n"
	for _, test := range []struct {
		name  string
		order binary.ByteOrder
		bom   []byte
	}{
		{name: "little endian", order: binary.LittleEndian, bom: []byte{0xff, 0xfe}},
		{name: "big endian", order: binary.BigEndian, bom: []byte{0xfe, 0xff}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), instrumentationYAMLCanonical)
			data := append([]byte(nil), test.bom...)
			for _, unit := range utf16.Encode([]rune(source)) {
				var encoded [2]byte
				test.order.PutUint16(encoded[:], unit)
				data = append(data, encoded[:]...)
			}
			require.NoError(t, os.WriteFile(path, data, 0o640))

			require.NoError(t, writeOtelYAMLImports(path, map[string]bool{}))

			pruned, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(pruned), "# trailing document comment")
			imports, err := loadOtelYAMLImports(path)
			require.NoError(t, err)
			assert.Empty(t, imports)
		})
	}
}

func TestWriteOtelYAMLImportsRejectsPopulatedAdditionalDocuments(t *testing.T) {
	tests := []struct {
		name     string
		trailing string
		wantErr  string
	}{
		{name: "null", trailing: "null", wantErr: "multiple YAML documents"},
		{name: "empty mapping", trailing: "{}", wantErr: "multiple YAML documents"},
		{name: "quoted empty string", trailing: `""`, wantErr: "multiple YAML documents"},
		{name: "explicitly tagged empty null", trailing: `!!null ""`, wantErr: "multiple YAML documents"},
		{
			name:     "populated document after empty document",
			trailing: "# empty\n---\ninstrumentations: []",
			wantErr:  "multiple YAML documents",
		},
		{name: "malformed document", trailing: "instrumentations: [", wantErr: "parsing"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), instrumentationYAMLCanonical)
			original := []byte("instrumentations: []\n---\n" + test.trailing + "\n")
			require.NoError(t, os.WriteFile(path, original, 0o644))

			err := writeOtelYAMLImports(path, map[string]bool{"example.com/invalid": true})

			require.ErrorContains(t, err, test.wantErr)
			unchanged, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			assert.Equal(t, original, unchanged)
		})
	}
}

func TestDiscoverPinConfigsCombinesSelectionsAcrossModules(t *testing.T) {
	toolModule := t.TempDir()
	yamlModule := t.TempDir()
	unconfigured := t.TempDir()
	toolFile := filepath.Join(toolModule, toolFileCanonical)
	require.NoError(t, os.WriteFile(toolFile, []byte("//go:build tools\n\npackage tools\n"), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(yamlModule, instrumentationYAMLCanonical),
		[]byte("instrumentations: [example.com/yaml]"), 0o644,
	))

	configs, err := discoverPinConfigs([]string{unconfigured, yamlModule, toolModule})
	require.NoError(t, err)
	require.Len(t, configs, 2)
	byModule := make(map[string]modulePinConfig, len(configs))
	for _, config := range configs {
		byModule[config.moduleDir] = config
	}
	assert.Equal(t, modulePinConfig{moduleDir: toolModule, toolFile: toolFile}, byModule[toolModule])
	assert.Equal(t, modulePinConfig{
		moduleDir: yamlModule,
		yamlFile:  filepath.Join(yamlModule, instrumentationYAMLCanonical),
	}, byModule[yamlModule])
	assert.NotContains(t, byModule, unconfigured)
}

func TestDiscoverPinConfigsCombinesToolAndYAMLSelections(t *testing.T) {
	dir := t.TempDir()
	toolFile := filepath.Join(dir, toolFileCanonical)
	require.NoError(t, os.WriteFile(toolFile, []byte("//go:build tools\n\npackage tools\n"), 0o644))
	yamlFile := filepath.Join(dir, instrumentationYAMLCanonical)
	require.NoError(t, os.WriteFile(
		yamlFile,
		[]byte("instrumentations:\n  - example.com/yaml\n"),
		0o644,
	))

	configs, err := discoverPinConfigs([]string{dir})
	require.NoError(t, err)
	require.Equal(t, []modulePinConfig{{moduleDir: dir, toolFile: toolFile, yamlFile: yamlFile}}, configs)
}

func TestPinLockedYAMLOnlyPrunesAndRestoresModuleState(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	root := filepath.Join(tmp, "root")
	invalid := filepath.Join(tmp, "invalid")
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.MkdirAll(invalid, 0o755))
	goMod := fmt.Sprintf(`module example.com/root

go 1.25

require example.com/invalid v0.0.0

replace example.com/invalid => %s
`, invalid)
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte(goMod), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(invalid, "go.mod"), []byte("module example.com/invalid\n\ngo 1.25\n"), 0o644,
	))
	require.NoError(t, os.WriteFile(filepath.Join(invalid, "invalid.go"), []byte("package invalid\n"), 0o644))
	yamlFile := filepath.Join(root, instrumentationYAMLCanonical)
	require.NoError(t, os.WriteFile(
		yamlFile, []byte("instrumentations:\n  - example.com/invalid\n"), 0o644,
	))

	beforeMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	require.NoError(t, err)
	_, err = pinLocked(t.Context(), PinOptions{Prune: true, ModuleDirs: []string{root}})
	require.NoError(t, err)

	afterMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	require.NoError(t, err)
	require.Equal(t, beforeMod, afterMod)
	require.NoFileExists(t, filepath.Join(root, toolFileCanonical))
	imports, err := loadOtelYAMLImports(yamlFile)
	require.NoError(t, err)
	require.Empty(t, imports)
}

func TestPinLockedPrunesDuplicateImportFromToolAndYAMLSelections(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	root := filepath.Join(tmp, "root")
	invalid := filepath.Join(tmp, "invalid")
	require.NoError(t, os.MkdirAll(root, 0o755))
	writeInstrumentationModule(t, invalid, "example.com/invalid", false, nil)
	goMod := fmt.Appendf(nil, `module example.com/root

go 1.25

require example.com/invalid v0.0.0

replace example.com/invalid => %s
`, invalid)
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), goMod, 0o644))
	toolFile := filepath.Join(root, toolFileCanonical)
	writeToolFile(t, toolFile, "example.com/invalid")
	yamlFile := filepath.Join(root, instrumentationYAMLCanonical)
	require.NoError(t, os.WriteFile(
		yamlFile,
		[]byte("instrumentations:\n  - example.com/invalid\n"),
		0o644,
	))

	_, err := pinLocked(t.Context(), PinOptions{Prune: true, ModuleDirs: []string{root}})
	require.NoError(t, err)

	toolData, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	assert.NotContains(t, string(toolData), "example.com/invalid")
	imports, err := loadOtelYAMLImports(yamlFile)
	require.NoError(t, err)
	assert.Empty(t, imports)
}

func TestPinLockedPrunesDuplicateInvalidYAMLSelectionsPerRoot(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	invalidDir := filepath.Join(tmp, "invalid")
	writeInstrumentationModule(t, invalidDir, "example.com/invalid", false, nil)
	rootA := filepath.Join(tmp, "root-a")
	rootB := filepath.Join(tmp, "root-b")
	yamlA := writeYAMLSelectionModule(t, rootA, "example.com/roota", invalidDir)
	yamlB := writeYAMLSelectionModule(t, rootB, "example.com/rootb", invalidDir)
	beforeA, err := os.ReadFile(filepath.Join(rootA, "go.mod"))
	require.NoError(t, err)
	beforeB, err := os.ReadFile(filepath.Join(rootB, "go.mod"))
	require.NoError(t, err)

	_, err = pinLocked(t.Context(), PinOptions{
		Prune:      true,
		ModuleDirs: []string{rootA, rootB},
	})
	require.NoError(t, err)

	for _, yamlPath := range []string{yamlA, yamlB} {
		imports, readErr := loadOtelYAMLImports(yamlPath)
		require.NoError(t, readErr)
		assert.Empty(t, imports, "each YAML root must prune its own copy of the invalid import")
	}
	afterA, err := os.ReadFile(filepath.Join(rootA, "go.mod"))
	require.NoError(t, err)
	afterB, err := os.ReadFile(filepath.Join(rootB, "go.mod"))
	require.NoError(t, err)
	assert.Equal(t, beforeA, afterA)
	assert.Equal(t, beforeB, afterB)
	assert.NoFileExists(t, filepath.Join(rootA, toolFileCanonical))
	assert.NoFileExists(t, filepath.Join(rootB, toolFileCanonical))
}

func TestPinLockedYAMLValidationPrunesInvalidRuleFile(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	invalidDir := t.TempDir()
	writeInstrumentationModule(t, invalidDir, "example.com/invalid", true, nil)
	require.NoError(t, os.WriteFile(
		filepath.Join(invalidDir, "invalid.otelc.yml"),
		[]byte("broken: [\n"),
		0o644,
	))
	root := filepath.Join(tmp, "root")
	yamlPath := writeYAMLSelectionModule(t, root, "example.com/root", invalidDir)

	_, err := pinLocked(t.Context(), PinOptions{
		Prune:      true,
		Validate:   true,
		ModuleDirs: []string{root},
	})
	require.NoError(t, err)
	imports, err := loadOtelYAMLImports(yamlPath)
	require.NoError(t, err)
	assert.Empty(t, imports)
}

func TestPinLockedYAMLWithoutPruneLeavesInvalidSelectionUntouched(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	invalidDir := filepath.Join(tmp, "invalid")
	writeInstrumentationModule(t, invalidDir, "example.com/invalid", false, nil)
	root := filepath.Join(tmp, "root")
	yamlPath := writeYAMLSelectionModule(t, root, "example.com/root", invalidDir)
	originalYAML, err := os.ReadFile(yamlPath)
	require.NoError(t, err)
	originalMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	require.NoError(t, err)

	_, err = pinLocked(t.Context(), PinOptions{ModuleDirs: []string{root}})
	require.NoError(t, err)
	afterYAML, err := os.ReadFile(yamlPath)
	require.NoError(t, err)
	afterMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	require.NoError(t, err)
	assert.True(t, bytes.Equal(originalYAML, afterYAML), "pin without pruning must leave YAML unchanged")
	assert.Equal(t, originalMod, afterMod)
	assert.NoFileExists(t, filepath.Join(root, toolFileCanonical))
}

func TestPinLockedExplicitYAMLSelectionSuppressesManifestDefaults(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	unconfigured := filepath.Join(tmp, "unconfigured")
	writeInstrumentationModule(t, unconfigured, "example.com/unconfigured", false, nil)
	require.NoError(t, os.WriteFile(
		filepath.Join(unconfigured, "dummy.go"),
		[]byte("package dummy\n\nimport _ \"net/http\"\n"),
		0o644,
	))
	configured := filepath.Join(tmp, "configured")
	require.NoError(t, os.MkdirAll(configured, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(configured, "go.mod"),
		[]byte("module example.com/configured\n\ngo 1.26.0\n"),
		0o644,
	))
	yamlPath := filepath.Join(configured, instrumentationYAMLCanonical)
	require.NoError(t, os.WriteFile(yamlPath, []byte("instrumentations: []\n"), 0o644))

	_, err := pinLocked(t.Context(), PinOptions{
		Args:       []string{"-C", unconfigured, "."},
		Prune:      true,
		ModuleDirs: []string{unconfigured, configured},
	})
	require.NoError(t, err)
	assert.NoFileExists(t, filepath.Join(unconfigured, toolFileCanonical))
	assert.NoFileExists(t, filepath.Join(configured, toolFileCanonical))
	assert.FileExists(t, yamlPath)
}

func writeYAMLSelectionModule(t *testing.T, root, modulePath, invalidDir string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(root, 0o755))
	goMod := fmt.Sprintf(`module %s

go 1.26.0

require example.com/invalid v0.0.0

replace example.com/invalid => %s
`, modulePath, invalidDir)
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte(goMod), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644))
	yamlPath := filepath.Join(root, instrumentationYAMLCanonical)
	require.NoError(t, os.WriteFile(
		yamlPath,
		[]byte("instrumentations:\n  - example.com/invalid\n"),
		0o644,
	))
	return yamlPath
}

func TestPinLockedEmptyYAMLLeavesNoTemporaryState(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmp, "go.mod"), []byte("module example.com/root\n\ngo 1.25\n"), 0o644,
	))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, instrumentationYAMLCanonical), nil, 0o644))

	beforeMod, err := os.ReadFile(filepath.Join(tmp, "go.mod"))
	require.NoError(t, err)
	_, err = pinLocked(t.Context(), PinOptions{Prune: true, ModuleDirs: []string{tmp}})
	require.NoError(t, err)
	afterMod, err := os.ReadFile(filepath.Join(tmp, "go.mod"))
	require.NoError(t, err)
	require.Equal(t, beforeMod, afterMod)
	require.NoFileExists(t, filepath.Join(tmp, toolFileCanonical))
	require.NoFileExists(t, util.GetBuildTemp(stateFileName))
}

func TestPinRestoresInterruptedStateBeforeProcessingYAML(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	moduleDir := filepath.Join(tmp, "module")
	require.NoError(t, os.MkdirAll(moduleDir, 0o755))
	goModPath := filepath.Join(moduleDir, "go.mod")
	original := []byte("module example.com/module\n\ngo 1.26.0\n")
	require.NoError(t, os.WriteFile(goModPath, original, 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(moduleDir, instrumentationYAMLCanonical),
		[]byte("instrumentations: []\n"),
		0o644,
	))
	state := newStateManager()
	require.NoError(t, state.Track(goModPath))
	require.NoError(t, os.WriteFile(goModPath, append(original, []byte("// interrupted mutation\n")...), 0o644))

	_, err := Pin(t.Context(), PinOptions{Prune: true, ModuleDirs: []string{moduleDir}})
	require.NoError(t, err)
	after, err := os.ReadFile(goModPath)
	require.NoError(t, err)
	assert.Equal(t, original, after)
	assert.NoFileExists(t, filepath.Join(moduleDir, toolFileCanonical))
	assert.NoFileExists(t, util.GetBuildTemp(stateFileName))
}

func TestAutoPinYAMLDoesNotModifyYAML(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	invalid := filepath.Join(tmp, "invalid")
	require.NoError(t, os.MkdirAll(invalid, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(tmp, "go.mod"),
		fmt.Appendf(nil, `module example.com/root

go 1.25

require example.com/invalid v0.0.0

replace example.com/invalid => %s
`, invalid),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(invalid, "go.mod"), []byte("module example.com/invalid\n\ngo 1.25\n"), 0o644,
	))
	require.NoError(t, os.WriteFile(filepath.Join(invalid, "invalid.go"), []byte("package invalid\n"), 0o644))
	yamlFile := filepath.Join(tmp, instrumentationYAMLCanonical)
	yaml := []byte("instrumentations:\n  - example.com/invalid\n")
	require.NoError(t, os.WriteFile(yamlFile, yaml, 0o644))

	sm := newStateManager()
	ctx := contextWithStateManager(t.Context(), sm)
	_, err := autoPin(ctx, []string{tmp}, subcmdBuild, nil)
	require.NoError(t, err)
	afterYAML, err := os.ReadFile(yamlFile)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(yaml, afterYAML), "AutoPin must leave the YAML file unchanged")
	toolData, err := os.ReadFile(filepath.Join(tmp, toolFileCanonical))
	require.NoError(t, err)
	require.NotContains(t, string(toolData), "example.com/invalid")
}

func TestFinalizeAutoPinYAMLOnlyTidiesAfterPruning(t *testing.T) {
	moduleDir := t.TempDir()
	toolFile := filepath.Join(moduleDir, toolFileCanonical)
	originalTool := []byte("generated tool file\n")
	require.NoError(t, os.WriteFile(toolFile, originalTool, 0o644))
	var tidied []string
	syncModule := func(_ context.Context, dir string) error {
		tidied = append(tidied, dir)
		return nil
	}

	unchanged := yamlPinState{
		config:          modulePinConfig{moduleDir: moduleDir},
		imports:         map[string]bool{"example.com/keep": true},
		originalImports: map[string]bool{"example.com/keep": true},
		toolFile:        toolFile,
	}
	require.NoError(t, finalizeAutoPinYAML(
		t.Context(), []yamlPinState{unchanged}, PinOptions{}, newStateManager(), syncModule,
	))
	assert.Empty(t, tidied)
	unchangedTool, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	assert.Equal(t, originalTool, unchangedTool, "an unchanged selection must not rewrite or tidy")

	pruned := yamlPinState{
		config:          modulePinConfig{moduleDir: moduleDir},
		imports:         map[string]bool{"example.com/keep": true},
		originalImports: map[string]bool{"example.com/keep": true, "example.com/stale": true},
		toolFile:        toolFile,
	}
	require.NoError(t, finalizeAutoPinYAML(
		t.Context(), []yamlPinState{pruned}, PinOptions{}, newStateManager(), syncModule,
	))
	assert.Equal(t, []string{moduleDir}, tidied)
	prunedTool, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	assert.Contains(t, string(prunedTool), "example.com/keep")
	assert.NotContains(t, string(prunedTool), "example.com/stale")
}

func TestAutoPinYAMLFailureRestoresEarlierModuleChanges(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	moduleA := filepath.Join(tmp, "module-a")
	require.NoError(t, os.MkdirAll(moduleA, 0o755))
	modA := []byte("module example.com/a\n\ngo 1.26.0\n")
	require.NoError(t, os.WriteFile(filepath.Join(moduleA, "go.mod"), modA, 0o644))
	yamlA := filepath.Join(moduleA, instrumentationYAMLCanonical)
	require.NoError(t, os.WriteFile(yamlA, []byte("instrumentations: []\n"), 0o644))

	moduleB := filepath.Join(tmp, "module-b")
	require.NoError(t, os.MkdirAll(moduleB, 0o755))
	modB := []byte("module example.com/b\nthis is invalid go.mod\n")
	require.NoError(t, os.WriteFile(filepath.Join(moduleB, "go.mod"), modB, 0o644))
	yamlB := filepath.Join(moduleB, instrumentationYAMLCanonical)
	require.NoError(t, os.WriteFile(yamlB, []byte("instrumentations: []\n"), 0o644))

	manager := newStateManager()
	ctx := contextWithStateManager(t.Context(), manager)
	_, err := autoPin(ctx, []string{moduleA, moduleB}, subcmdBuild, nil)
	require.Error(t, err)

	afterA, err := os.ReadFile(filepath.Join(moduleA, "go.mod"))
	require.NoError(t, err)
	assert.Equal(t, modA, afterA)
	afterB, err := os.ReadFile(filepath.Join(moduleB, "go.mod"))
	require.NoError(t, err)
	assert.Equal(t, modB, afterB)
	assert.NoFileExists(t, filepath.Join(moduleA, toolFileCanonical))
	assert.NoFileExists(t, filepath.Join(moduleB, toolFileCanonical))
	assert.FileExists(t, yamlA)
	assert.FileExists(t, yamlB)
}

func TestEnsureOtelcRequire(t *testing.T) {
	const testVersion = "v1.2.3"

	for _, tt := range []struct {
		name         string
		initial      string
		wantModified bool
		wantVersion  string
		wantErr      bool
	}{
		{
			name: "adds missing require",
			initial: `module example.com/test

go 1.25
`,
			wantModified: true,
			wantVersion:  testVersion,
		},
		{
			name: "adds missing tool",
			initial: fmt.Sprintf(`module example.com/test

go 1.25

require %s %s
`, "go.opentelemetry.io/otelc", testVersion),
			wantModified: true,
			wantVersion:  testVersion,
		},
		{
			name: "keeps existing version",
			initial: fmt.Sprintf(`module example.com/test

go 1.25

tool %s

require %s %s
`, "go.opentelemetry.io/otelc/tool/cmd/otelc", "go.opentelemetry.io/otelc", testVersion),
			wantModified: false,
			wantVersion:  testVersion,
		},
		{
			name: "keeps newer version",
			initial: fmt.Sprintf(`module example.com/test

go 1.25

tool %s

require %s v1.99.0
`, "go.opentelemetry.io/otelc/tool/cmd/otelc", "go.opentelemetry.io/otelc"),
			wantModified: false,
			wantVersion:  "v1.99.0",
		},
		{
			name: "upgrades older version",
			initial: fmt.Sprintf(`module example.com/test

go 1.25

tool %s

require %s v1.0.0
`, "go.opentelemetry.io/otelc/tool/cmd/otelc", "go.opentelemetry.io/otelc"),
			wantModified: true,
			wantVersion:  testVersion,
		},
		{
			name:    "invalid go.mod",
			initial: "invalid",
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			goModPath := filepath.Join(dir, "go.mod")

			require.NoError(t, os.WriteFile(
				goModPath,
				[]byte(tt.initial),
				0o644,
			))

			modified, err := ensureOtelcRequire(dir, testVersion)
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.wantModified, modified)

			content, err := os.ReadFile(goModPath)
			require.NoError(t, err)

			f, err := modfile.Parse(goModPath, content, nil)
			require.NoError(t, err)

			var foundTool bool
			for _, tool := range f.Tool {
				if tool.Path != "go.opentelemetry.io/otelc/tool/cmd/otelc" {
					continue
				}

				foundTool = true
				break
			}

			var foundRequire bool
			for _, req := range f.Require {
				if req.Mod.Path != "go.opentelemetry.io/otelc" {
					continue
				}

				foundRequire = true
				require.Equal(t, tt.wantVersion, req.Mod.Version)
				break
			}

			require.True(t, foundRequire, "expected otelc require to exist")
			require.True(t, foundTool, "expected otelc tool to exist")
		})
	}
}

func TestEnsureInstrumentationRequires(t *testing.T) {
	for _, tt := range []struct {
		name     string
		initial  string
		imports  map[string]bool
		versions map[string]string
		wantReqs map[string]string
		wantErr  bool
	}{
		{
			name: "adds missing require",
			initial: `module example.com/test

go 1.25
`,
			imports: map[string]bool{
				"example.com/mod": true,
			},
			versions: map[string]string{
				"example.com/mod": "v0.1.0",
			},
			wantReqs: map[string]string{
				"example.com/mod": "v0.1.0",
			},
		},
		{
			name: "keeps existing require",
			initial: `module example.com/test

go 1.25

require example.com/mod v0.2.0
`,
			imports: map[string]bool{
				"example.com/mod": true,
			},
			versions: map[string]string{
				"example.com/mod": "v0.1.0",
			},
			wantReqs: map[string]string{
				"example.com/mod": "v0.2.0",
			},
		},
		{
			name: "bumps older existing require",
			initial: `module example.com/test

go 1.25

require example.com/mod v0.0.5
`,
			imports: map[string]bool{
				"example.com/mod": true,
			},
			versions: map[string]string{
				"example.com/mod": "v0.1.0",
			},
			wantReqs: map[string]string{
				"example.com/mod": "v0.1.0",
			},
		},
		{
			name: "bumps older indirect require",
			initial: `module example.com/test

go 1.25

require example.com/mod v0.0.5 // indirect
`,
			imports: map[string]bool{
				"example.com/mod": true,
			},
			versions: map[string]string{
				"example.com/mod": "v0.1.0",
			},
			wantReqs: map[string]string{
				"example.com/mod": "v0.1.0",
			},
		},
		{
			name: "empty imports does nothing",
			initial: `module example.com/test

go 1.25
`,
			imports:  map[string]bool{},
			versions: map[string]string{"example.com/mod": "v0.1.0"},
			wantReqs: map[string]string{},
		},
		{
			name:     "invalid go.mod",
			initial:  "invalid",
			imports:  map[string]bool{"example.com/mod": true},
			versions: map[string]string{"example.com/mod": "v0.1.0"},
			wantErr:  true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			goModPath := filepath.Join(dir, "go.mod")
			require.NoError(t, os.WriteFile(goModPath, []byte(tt.initial), 0o644))

			err := ensureInstrumentationRequires(dir, tt.imports, tt.versions)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			content, err := os.ReadFile(goModPath)
			require.NoError(t, err)
			f, err := modfile.Parse(goModPath, content, nil)
			require.NoError(t, err)

			for mod, wantVer := range tt.wantReqs {
				var found bool
				for _, req := range f.Require {
					if req.Mod.Path == mod {
						found = true
						require.Equal(t, wantVer, req.Mod.Version)
						break
					}
				}
				require.True(t, found, "expected require %s to exist", mod)
			}
		})
	}
}

func TestMatchInstrumentationImports(t *testing.T) {
	for _, tt := range []struct {
		name    string
		deps    []*Dependency
		entries []manifest.Entry
		want    map[string]bool
	}{
		{
			name: "single match",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo",
					Version:    "v1.2.3",
				},
			},
			entries: []manifest.Entry{
				{
					ModulePath:   "example.com/instrumentation/foo",
					Target:       "example.com/foo",
					VersionRange: "v1.2.3",
				},
			},
			want: map[string]bool{
				"example.com/instrumentation/foo": true,
			},
		},
		{
			name: "target mismatch",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo",
					Version:    "v1.2.3",
				},
			},
			entries: []manifest.Entry{
				{
					ModulePath:   "example.com/instrumentation/bar",
					Target:       "example.com/bar",
					VersionRange: "v1.2.3",
				},
			},
			want: map[string]bool{},
		},
		{
			name: "version mismatch",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo",
					Version:    "v1.2.3",
				},
			},
			entries: []manifest.Entry{
				{
					ModulePath:   "example.com/instrumentation/foo",
					Target:       "example.com/foo",
					VersionRange: "v1.2.4",
				},
			},
			want: map[string]bool{},
		},
		{
			name: "empty dependency version skips version-gated rule",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo",
					Version:    "", // replace/local path: findModVersion returns empty
				},
			},
			entries: []manifest.Entry{
				{
					ModulePath:   "example.com/instrumentation/foo",
					Target:       "example.com/foo",
					VersionRange: "v1.0.0",
				},
			},
			want: map[string]bool{},
		},
		{
			name: "empty dependency version still matches when rule has no version range",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo",
					Version:    "",
				},
			},
			entries: []manifest.Entry{
				{
					ModulePath:   "example.com/instrumentation/foo",
					Target:       "example.com/foo",
					VersionRange: "",
				},
			},
			want: map[string]bool{
				"example.com/instrumentation/foo": true,
			},
		},
		{
			name: "glob target",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo",
					Version:    "v1.2.3",
				},
			},
			entries: []manifest.Entry{
				{
					ModulePath:   "example.com/instrumentation/foo",
					Target:       "example.com/*",
					VersionRange: "v1.2.3",
				},
			},
			want: map[string]bool{
				"example.com/instrumentation/foo": true,
			},
		},
		{
			name: "glob target mismatch",
			deps: []*Dependency{
				{
					ImportPath: "other.com/foo",
					Version:    "v1.2.3",
				},
			},
			entries: []manifest.Entry{
				{
					ModulePath:   "example.com/instrumentation/foo",
					Target:       "example.com/*",
					VersionRange: "v1.2.3",
				},
			},
			want: map[string]bool{},
		},
		{
			name: "root target",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo",
				},
			},
			entries: []manifest.Entry{
				{
					ModulePath: "example.com/instrumentation/foo",
					Target:     rule.TargetRoot,
				},
			},
			want: map[string]bool{
				"example.com/instrumentation/foo": true,
			},
		},
		{
			name: "root target with no dependencies",
			deps: nil,
			entries: []manifest.Entry{
				{
					ModulePath: "example.com/instrumentation/foo",
					Target:     rule.TargetRoot,
				},
			},
			want: map[string]bool{
				"example.com/instrumentation/foo": true,
			},
		},
		{
			name: "target list including root",
			deps: []*Dependency{{ImportPath: "example.com/foo"}},
			entries: []manifest.Entry{
				{ModulePath: "example.com/instrumentation/foo", Target: rule.TargetRoot},
				{ModulePath: "example.com/instrumentation/foo", Target: "main"},
			},
			want: map[string]bool{"example.com/instrumentation/foo": true},
		},
		{
			name: "multiple target entries",
			deps: []*Dependency{{ImportPath: "example.com/bar"}},
			entries: []manifest.Entry{
				{ModulePath: "example.com/instrumentation/foo", Target: "example.com/foo"},
				{ModulePath: "example.com/instrumentation/foo", Target: "example.com/bar"},
			},
			want: map[string]bool{"example.com/instrumentation/foo": true},
		},
		{
			name: "multiple matches",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo",
					Version:    "v1.0.0",
				},
				{
					ImportPath: "example.com/bar",
					Version:    "v2.0.0",
				},
			},
			entries: []manifest.Entry{
				{
					ModulePath:   "example.com/instrumentation/foo",
					Target:       "example.com/foo",
					VersionRange: "v1.0.0",
				},
				{
					ModulePath:   "example.com/instrumentation/bar",
					Target:       "example.com/bar",
					VersionRange: "v2.0.0",
				},
			},
			want: map[string]bool{
				"example.com/instrumentation/foo": true,
				"example.com/instrumentation/bar": true,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := matchInstrumentationImports(tt.deps, tt.entries, nil)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestMatchInstrumentationImports_WarnsOnUnresolvedVersion(t *testing.T) {
	t.Run("warns when instrumentation is fully skipped", func(t *testing.T) {
		deps := []*Dependency{{
			ImportPath: "example.com/foo",
			Version:    "",
		}}
		entries := []manifest.Entry{
			{
				ModulePath:   "example.com/instrumentation/foo",
				Target:       "example.com/foo",
				VersionRange: "v1.0.0",
			},
		}

		var warned bool
		var warnedMsg string
		got := matchInstrumentationImports(deps, entries, func(msg string, args ...any) {
			warned = true
			warnedMsg = msg
			_ = args
		})

		require.Empty(t, got)
		require.True(t, warned)
		require.Contains(t, warnedMsg, "unresolved")
	})

	t.Run("no warn when another rule still imports the module", func(t *testing.T) {
		// One dep fails version gate (empty version); another dep under the
		// same instrumentation module matches an unversioned rule. The module
		// must be imported and must not emit a skip warning.
		deps := []*Dependency{
			{ImportPath: "example.com/foo/v1", Version: ""},
			{ImportPath: "example.com/foo/v1/sub", Version: "v1.0.0"},
		}
		entries := []manifest.Entry{
			{
				ModulePath:   "example.com/instrumentation/foo",
				Target:       "example.com/foo/v1",
				VersionRange: "v1.0.0",
			},
			{
				ModulePath:   "example.com/instrumentation/foo",
				Target:       "example.com/foo/v1/sub",
				VersionRange: "",
			},
		}

		var warned bool
		got := matchInstrumentationImports(deps, entries, func(msg string, args ...any) {
			warned = true
			_ = msg
			_ = args
		})

		require.Equal(t, map[string]bool{"example.com/instrumentation/foo": true}, got)
		require.False(t, warned)
	})

	t.Run("warns once per instrumentation module", func(t *testing.T) {
		deps := []*Dependency{{
			ImportPath: "example.com/foo",
			Version:    "",
		}}
		entries := []manifest.Entry{
			{
				ModulePath:   "example.com/instrumentation/foo",
				Target:       "example.com/foo",
				VersionRange: "v1.0.0",
			},
			{
				ModulePath:   "example.com/instrumentation/foo",
				Target:       "example.com/foo",
				VersionRange: "v2.0.0",
			},
		}

		warnCount := 0
		got := matchInstrumentationImports(deps, entries, func(msg string, args ...any) {
			warnCount++
			_ = msg
			_ = args
		})

		require.Empty(t, got)
		require.Equal(t, 1, warnCount)
	})
}

func TestValidateRuleFiles(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "otelc.yaml")
		require.NoError(t, os.WriteFile(path, []byte(`version: "v1.0.0"
rule:
  target: main
  func: Example
  raw: "_ = 1"
`), 0o644))

		require.NoError(t, validateRuleFiles(t.Context(), []string{path}))
	})

	t.Run("read error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing.otelc.yaml")
		err := validateRuleFiles(t.Context(), []string{path})
		require.ErrorContains(t, err, "reading")
		require.ErrorContains(t, err, path)
	})

	t.Run("invalid metadata", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "otelc.yaml")
		require.NoError(t, os.WriteFile(path, []byte(`version: 1`), 0o644))

		err := validateRuleFiles(t.Context(), []string{path})
		require.ErrorContains(t, err, "minimum otelc version must be a string")
	})

	t.Run("invalid rule", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "otelc.yaml")
		require.NoError(t, os.WriteFile(path, []byte(`version: "v1.0.0"
rule: value
`), 0o644))

		err := validateRuleFiles(t.Context(), []string{path})
		require.Error(t, err)
	})
}

func TestUpdateToolFile(t *testing.T) {
	trueValue := true

	dir := t.TempDir()

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte(`module example.com/test

go 1.25
`),
		0o644,
	))

	toolFile := filepath.Join(dir, toolFileCanonical)

	writeToolFile(t, toolFile,
		"fmt",
		"example.com/remove",
	)

	err := updateToolFile(t.Context(), toolFile,
		map[string]bool{
			"example.com/remove": true,
		},
		PinOptions{
			Prune:    true,
			Generate: &trueValue,
		},
	)
	require.NoError(t, err)

	data, err := os.ReadFile(toolFile)
	require.NoError(t, err)

	contents := string(data)

	require.Contains(t, contents, `"fmt"`)
	require.NotContains(t, contents, `"example.com/remove"`)

	require.Contains(t, contents, generateDirective(PinOptions{
		Prune:    true,
		Generate: &trueValue,
	}))

	goMod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	require.NoError(t, err)

	require.Contains(t, string(goMod), "go.opentelemetry.io/otelc")
	require.Contains(t, string(goMod), "go.opentelemetry.io/otelc/tool/cmd/otelc")
}

func TestUpdateToolFile_SteadyStateSkipsModTidy(t *testing.T) {
	trueValue := true

	dir := t.TempDir()

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte(`module example.com/test

go 1.25
`),
		0o644,
	))

	toolFile := filepath.Join(dir, toolFileCanonical)
	writeToolFile(t, toolFile, "fmt")

	opts := PinOptions{
		Prune:    true,
		Generate: &trueValue,
	}

	// First run canonicalizes the tool file and adds the otelc require.
	require.NoError(t, updateToolFile(t.Context(), toolFile, nil, opts))

	toolFileAfterFirst, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	goModAfterFirst, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	require.NoError(t, err)

	// Second run changes nothing, so go mod tidy must be skipped.
	var logs bytes.Buffer
	debugLogger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := util.ContextWithLogger(t.Context(), debugLogger)

	require.NoError(t, updateToolFile(ctx, toolFile, nil, opts))
	require.Contains(t, logs.String(), skipTidyMessage)

	toolFileAfterSecond, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	require.Equal(t, string(toolFileAfterFirst), string(toolFileAfterSecond))

	goModAfterSecond, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	require.NoError(t, err)
	require.Equal(t, string(goModAfterFirst), string(goModAfterSecond))
}

func TestUpdateToolFile_MissingGoSumRunsTidy(t *testing.T) {
	trueValue := true

	dir := t.TempDir()

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte(`module example.com/test

go 1.25
`),
		0o644,
	))

	toolFile := filepath.Join(dir, toolFileCanonical)
	writeToolFile(t, toolFile, "fmt")

	opts := PinOptions{
		Prune:    true,
		Generate: &trueValue,
	}

	require.NoError(t, updateToolFile(t.Context(), toolFile, nil, opts))

	// A hand-deleted go.sum must force a tidy even when nothing else changed.
	goSumPath := filepath.Join(dir, "go.sum")
	require.NoError(t, os.Remove(goSumPath))

	var logs bytes.Buffer
	debugLogger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := util.ContextWithLogger(t.Context(), debugLogger)

	require.NoError(t, updateToolFile(ctx, toolFile, nil, opts))
	require.NotContains(t, logs.String(), skipTidyMessage)
	require.FileExists(t, goSumPath, "go mod tidy should have restored go.sum")
}

func TestUpdateToolFile_SkippedTidyKeepsManualRequire(t *testing.T) {
	trueValue := true

	dir := t.TempDir()

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte(`module example.com/test

go 1.25
`),
		0o644,
	))

	toolFile := filepath.Join(dir, toolFileCanonical)
	writeToolFile(t, toolFile, "fmt")

	opts := PinOptions{
		Prune:    true,
		Generate: &trueValue,
	}

	// First run reaches the steady state.
	require.NoError(t, updateToolFile(t.Context(), toolFile, nil, opts))

	goModPath := filepath.Join(dir, "go.mod")
	goModAfterFirst, err := os.ReadFile(goModPath)
	require.NoError(t, err)

	// The user adds a manual require. otelc owns only the lines it
	// writes, so the manual require must survive the skipped tidy.
	goModManual := string(goModAfterFirst) + "\nrequire example.com/manual v1.2.3\n"
	require.NoError(t, os.WriteFile(goModPath, []byte(goModManual), 0o644))

	var logs bytes.Buffer
	debugLogger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := util.ContextWithLogger(t.Context(), debugLogger)

	require.NoError(t, updateToolFile(ctx, toolFile, nil, opts))
	require.Contains(t, logs.String(), skipTidyMessage)

	goModAfterSecond, err := os.ReadFile(goModPath)
	require.NoError(t, err)
	require.Equal(t, goModManual, string(goModAfterSecond))
}

func TestUpdateToolFile_PruneAfterSteadyStateRunsTidy(t *testing.T) {
	trueValue := true

	dir := t.TempDir()

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte(`module example.com/test

go 1.25
`),
		0o644,
	))

	toolFile := filepath.Join(dir, toolFileCanonical)
	writeToolFile(t, toolFile, "fmt")

	opts := PinOptions{
		Prune:    true,
		Generate: &trueValue,
	}

	// First run reaches the steady state.
	require.NoError(t, updateToolFile(t.Context(), toolFile, nil, opts))

	var logs bytes.Buffer
	debugLogger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := util.ContextWithLogger(t.Context(), debugLogger)

	// A prune must flip toolFileChanged and force the tidy.
	require.NoError(t, updateToolFile(ctx, toolFile, map[string]bool{"fmt": true}, opts))
	require.NotContains(t, logs.String(), skipTidyMessage)

	toolFileAfter, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	require.NotContains(t, string(toolFileAfter), `"fmt"`)
}

func TestEnsureOtelcRequire_DevVersionReportsMissingRequire(t *testing.T) {
	dir := t.TempDir()

	// Tool directive present, require line absent: the state a dev build
	// leaves behind, since ensureOtelcRequireVersion will not pin v0.0.0 or a
	// pseudo-version and so cannot add the require itself.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, goModFileName),
		[]byte(`module example.com/test

go 1.25

tool go.opentelemetry.io/otelc/tool/cmd/otelc
`),
		0o644,
	))

	for _, version := range []string{"v0.0.0", "v0.0.0-20260101000000-000000000000", "(devel)"} {
		t.Run(version, func(t *testing.T) {
			modified, err := ensureOtelcRequire(dir, version)
			require.NoError(t, err)
			require.True(t, modified, "a missing require must be reported so the caller still tidies")
		})
	}
}

func TestUpdateToolFile_ReadError(t *testing.T) {
	err := updateToolFile(t.Context(),
		filepath.Join(t.TempDir(), "does-not-exist.go"),
		nil,
		PinOptions{},
	)

	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestUpdateToolFile_ParseError(t *testing.T) {
	toolFile := filepath.Join(t.TempDir(), toolFileCanonical)
	require.NoError(t, os.WriteFile(toolFile, []byte("this is not go"), 0o644))

	err := updateToolFile(t.Context(), toolFile, nil, PinOptions{})

	require.ErrorContains(t, err, "failed to parse file")
}

func TestUpdateToolFile_WriteError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod permissions are not enforced consistently on Windows")
	}

	dir := t.TempDir()
	toolFile := filepath.Join(dir, toolFileCanonical)
	writeToolFile(t, toolFile, "fmt")

	original, err := os.ReadFile(toolFile)
	require.NoError(t, err)

	// A read-only directory still lets updateToolFile read the tool file, but
	// not replace it, since the atomic write needs a temp file next to it.
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o755)
	})

	// Pruning "fmt" changes the tool file, so updateToolFile has to write it.
	err = updateToolFile(t.Context(), toolFile, map[string]bool{"fmt": true}, PinOptions{Prune: true})
	require.ErrorContains(t, err, "failed to create temporary file")

	after, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	require.Equal(t, string(original), string(after))
}

func TestUpdateToolFile_EnsureRequireError(t *testing.T) {
	dir := t.TempDir()

	// valid tool file
	writeToolFile(t, filepath.Join(dir, toolFileCanonical), "fmt")

	// intentionally invalid go.mod
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("not a go mod"),
		0o644,
	))

	err := updateToolFile(t.Context(),
		filepath.Join(dir, toolFileCanonical),
		nil,
		PinOptions{},
	)

	require.Error(t, err)
}

func TestUpdatePinnedProjects_NoInstrumentation(t *testing.T) {
	tmp := t.TempDir()

	toolFile := writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
		"example.com/notinstrumentation": filepath.Join(tmp, "notinstrumentation"),
	})

	writeInstrumentationModule(
		t,
		filepath.Join(tmp, "notinstrumentation"),
		"example.com/notinstrumentation",
		false,
		nil,
	)

	_, err := updatePinnedProjects(t.Context(), []string{toolFile}, PinOptions{
		Prune: true,
	})

	require.NoError(t, err)

	data, err := os.ReadFile(toolFile)
	require.NoError(t, err)

	require.NotContains(t, string(data), "example.com/notinstrumentation")
}

func TestUpdatePinnedProjects_ResolveError(t *testing.T) {
	tmp := t.TempDir()

	root := filepath.Join(tmp, "root")
	require.NoError(t, os.Mkdir(root, 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(root, "go.mod"),
		fmt.Appendf(nil, `module example.com/root

go 1.25

require example.com/foo v0.0.0-00010101000000-000000000000

replace example.com/foo => %s
`, filepath.Join(tmp, "does-not-exist")),
		0o644,
	))

	writeToolFile(t,
		filepath.Join(root, toolFileCanonical),
		"example.com/foo",
	)

	_, err := updatePinnedProjects(
		t.Context(),
		[]string{filepath.Join(root, toolFileCanonical)},
		PinOptions{},
	)

	require.Error(t, err)
}

func TestUpdatePinnedProjects_InvalidRule(t *testing.T) {
	tmp := t.TempDir()

	toolFile := writeInstrumentationModule(
		t,
		tmp,
		"example.com/root",
		false,
		map[string]string{
			"example.com/foo": filepath.Join(tmp, "foo"),
		},
	)

	foo := filepath.Join(tmp, "foo")
	require.NoError(t, os.MkdirAll(foo, 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(foo, "go.mod"),
		[]byte("module example.com/foo\n\ngo 1.25\n"),
		0o644,
	))

	require.NoError(t, os.WriteFile(
		filepath.Join(foo, "dummy.go"),
		[]byte("package foo\n"),
		0o644,
	))

	require.NoError(t, os.WriteFile(
		filepath.Join(foo, "invalid.otelc.yaml"),
		[]byte("invalid: yaml: {"),
		0o644,
	))

	_, err := updatePinnedProjects(
		t.Context(),
		[]string{toolFile},
		PinOptions{
			Prune:    true,
			Validate: true,
		},
	)

	require.NoError(t, err)

	data, err := os.ReadFile(toolFile)
	require.NoError(t, err)

	require.NotContains(t, string(data), "example.com/foo")
}

func TestGeneratePinnedProjects(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, dir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755)) // ensure .otelc-build exists

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte(`module example.com/test

go 1.25

require github.com/anthropics/anthropic-sdk-go v0.0.0-00010101000000-000000000000
replace github.com/anthropics/anthropic-sdk-go => ./anthropic
`),
		0o644,
	))

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "anthropic"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "anthropic", "go.mod"),
		[]byte(`module github.com/anthropics/anthropic-sdk-go

go 1.25
`),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "anthropic", "main.go"),
		[]byte(`package anthropic`),
		0o644,
	))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "main.go"),
		[]byte(`package main

import "fmt"

func main() {
	fmt.Println("Hello, World")
}
`),
		0o644,
	))

	result, err := generatePinnedProjects(
		t.Context(),
		[]string{dir},
		PinOptions{},
	)
	require.NoError(t, err)

	// syncDeps should have run, so PinResult should be empty.
	require.NotNil(t, result)
	require.Nil(t, result.AllDeps)

	toolFile := filepath.Join(dir, toolFileCanonical)

	require.FileExists(t, toolFile)

	data, err := os.ReadFile(toolFile)
	require.NoError(t, err)

	contents := string(data)

	// Just verify an import decl exists
	require.Contains(t, contents, "import (")
	require.Contains(t, contents, "_ ")

	goMod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	require.NoError(t, err)

	// Verify tool is pinned in go.mod
	require.Contains(t, string(goMod), "go.opentelemetry.io/otelc/tool/cmd/otelc")
	require.Contains(t, string(goMod), "go.opentelemetry.io/otelc")
}

func TestPrepareVendoredBuild_NotVendored(t *testing.T) {
	// A plain module with no vendor/ directory must be left untouched: the
	// args come back verbatim and GOFLAGS is not forced to module mode.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("module example.com/test\n\ngo 1.25\n"),
		0o644,
	))
	t.Chdir(dir)
	t.Setenv(util.EnvOtelcWorkDir, dir)
	t.Setenv("GOFLAGS", "")

	args := []string{"build", "-mod=vendor", "./..."}
	got, err := prepareVendoredBuild(t.Context(), discardLogger(), subcmdBuild, args)
	require.NoError(t, err)

	// Unchanged: not a vendored project, so no rewriting happens.
	assert.Equal(t, args, got)
	assert.Empty(t, os.Getenv("GOFLAGS"))
}

func TestPrepareVendoredBuild_Vendored(t *testing.T) {
	// A module that vendors its dependencies must be switched to module mode:
	// GOFLAGS gains -mod=mod and an explicit -mod=vendor on the command line
	// is rewritten so it cannot re-select vendoring.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("module example.com/test\n\ngo 1.25\n"),
		0o644,
	))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "vendor"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "vendor", "modules.txt"),
		[]byte(""),
		0o644,
	))
	t.Chdir(dir)
	t.Setenv(util.EnvOtelcWorkDir, dir)
	t.Setenv("GOFLAGS", "")
	// Force non-workspace mode; -mod=mod is forbidden in a workspace, so a
	// stray ambient go.work would otherwise suppress vendoring detection.
	t.Setenv("GOWORK", "off")

	args := []string{"build", "-mod=vendor", "./..."}
	got, err := prepareVendoredBuild(t.Context(), discardLogger(), subcmdBuild, args)
	require.NoError(t, err)

	assert.Equal(t, []string{"build", "-mod=mod", "./..."}, got)
	assert.Contains(t, os.Getenv("GOFLAGS"), "-mod=mod")
}

func TestPinLocked_UpdatesExistingToolFile(t *testing.T) {
	// With ModuleDirs supplied, pinLocked skips dependency discovery and goes
	// straight to updating the existing tool file. A dependency that turns out
	// not to be an instrumentation package must be pruned from it.
	tmp := t.TempDir()

	toolFile := writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
		"example.com/notinstrumentation": filepath.Join(tmp, "notinstrumentation"),
	})
	writeInstrumentationModule(
		t,
		filepath.Join(tmp, "notinstrumentation"),
		"example.com/notinstrumentation",
		false,
		nil,
	)

	_, err := pinLocked(t.Context(), PinOptions{
		Prune:      true,
		ModuleDirs: []string{tmp},
	})
	require.NoError(t, err)

	data, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "example.com/notinstrumentation")
}

func TestPinLocked_UnsortedDuplicateModuleDirs(t *testing.T) {
	// Assert that unsorted, duplicate PinOptions.ModuleDirs are normalized
	// so each module is processed exactly once, and the caller's slice is not mutated.
	tmp := t.TempDir()

	notInstDirA := filepath.Join(tmp, "notiA")
	writeInstrumentationModule(
		t,
		notInstDirA,
		"example.com/notiA",
		false,
		nil,
	)

	notInstDirB := filepath.Join(tmp, "notiB")
	writeInstrumentationModule(
		t,
		notInstDirB,
		"example.com/notiB",
		false,
		nil,
	)

	modA := filepath.Join(tmp, "modA")
	modB := filepath.Join(tmp, "modB")

	toolFileA := writeInstrumentationModule(t, modA, "example.com/modA", false, map[string]string{
		"example.com/notiA": notInstDirA,
	})
	toolFileB := writeInstrumentationModule(t, modB, "example.com/modB", false, map[string]string{
		"example.com/notiB": notInstDirB,
	})

	var logOutput strings.Builder
	logger := slog.New(slog.NewTextHandler(&logOutput, nil))
	ctx := util.ContextWithLogger(t.Context(), logger)

	callerDirs := []string{modB, modA, modB, modA}
	callerOrig := append([]string(nil), callerDirs...)

	result, err := pinLocked(ctx, PinOptions{
		Prune:      true,
		ModuleDirs: callerDirs,
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	// Caller slice must remain unchanged
	assert.Equal(t, callerOrig, callerDirs, "caller slice must not be mutated")

	// Both tool files must be updated and uninstrumented imports pruned
	dataA, err := os.ReadFile(toolFileA)
	require.NoError(t, err)
	assert.NotContains(t, string(dataA), "example.com/notiA")

	dataB, err := os.ReadFile(toolFileB)
	require.NoError(t, err)
	assert.NotContains(t, string(dataB), "example.com/notiB")

	// Each module should have been processed exactly once
	assert.Equal(t, 1, strings.Count(logOutput.String(), toolFileA), "modA should be processed exactly once")
	assert.Equal(t, 1, strings.Count(logOutput.String(), toolFileB), "modB should be processed exactly once")
}

func TestPinLocked_DiscoversModuleDirs(t *testing.T) {
	// With no ModuleDirs supplied, pinLocked must discover them from the build
	// packages in the working directory. With no existing tool file, it falls
	// through to generating one from the dependency graph.
	dir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, dir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755)) // ensure .otelc-build exists
	t.Chdir(dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("module example.com/test\n\ngo 1.25\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "main.go"),
		[]byte("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hi\") }\n"),
		0o644,
	))

	_, err := pinLocked(t.Context(), PinOptions{})
	require.NoError(t, err)

	// A tool file is generated for the discovered module.
	require.FileExists(t, filepath.Join(dir, toolFileCanonical))
}

// newPinRoot is newBuildRoot for a standalone pin, which keeps its work files
// in the build root.
func newPinRoot(t *testing.T, files map[string]string) string {
	t.Helper()
	root := newBuildRoot(t, files)
	t.Setenv(util.EnvOtelcWorkDir, root)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	return root
}

func TestPinLocked_StandaloneToolFile(t *testing.T) {
	// The golden path is relative to the working directory, which the
	// subtests change, so make it absolute first.
	goldenFile, absErr := filepath.Abs(filepath.Join("testdata", "standalone.otel.instrumentation.go.golden"))
	require.NoError(t, absErr)

	tests := []struct {
		name  string
		files map[string]string
		args  []string
		want  []string // dirs with a tool file, relative to the build root
	}{
		{
			name:  "-C flag",
			files: changeDirFiles(),
			args:  []string{"-C", "app", "."},
			want:  []string{"app"},
		},
		{
			name:  "go.work with two modules",
			files: workspaceFiles(),
			args:  []string{"./a", "./b"},
			want:  []string{"a", "b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newPinRoot(t, tt.files)

			_, err := pinLocked(t.Context(), PinOptions{Prune: true, Args: tt.args})
			require.NoError(t, err)

			for _, dir := range tt.want {
				actual, readErr := os.ReadFile(filepath.Join(root, dir, toolFileCanonical))
				require.NoError(t, readErr)

				actualNorm := strings.ReplaceAll(string(actual), "\r\n", "\n")
				golden.Assert(t, actualNorm, goldenFile)
			}
		})
	}
}

func TestPinLocked_ImportCycleRoot(t *testing.T) {
	// Finding the module dirs does not resolve imports, so a root package in
	// an import cycle is not skipped there. A fresh pin fails later, with the
	// error of the go command; an already pinned module is updated as usual.
	tests := []struct {
		name        string
		pinnedFirst bool
		wantErr     string
	}{
		{name: "fresh pin", wantErr: "import cycle not allowed"},
		{name: "already pinned", pinnedFirst: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newPinRoot(t, plainModuleFiles())
			toolFile := filepath.Join(root, toolFileCanonical)

			var pinned []byte
			if tt.pinnedFirst {
				_, err := pinLocked(t.Context(), PinOptions{Prune: true})
				require.NoError(t, err)
				pinned, err = os.ReadFile(toolFile)
				require.NoError(t, err)
			}

			mustWriteFile(t, filepath.Join(root, "a", "a.go"), "package a\n\nimport _ \"example.com/app/b\"\n")
			mustWriteFile(t, filepath.Join(root, "b", "b.go"), "package b\n\nimport _ \"example.com/app/a\"\n")

			_, err := pinLocked(t.Context(), PinOptions{Prune: true, Args: []string{"./a"}})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.NoFileExists(t, toolFile)
				return
			}
			require.NoError(t, err)
			actual, err := os.ReadFile(toolFile)
			require.NoError(t, err)
			assert.Equal(t, string(pinned), string(actual), "tool file must not change")
		})
	}
}

func TestPin_UpdatesExistingToolFile(t *testing.T) {
	// Pin wraps pinLocked under the build lock. Point the work dir at the
	// module so the lock is taken in the sandbox rather than an ambient path.
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)

	toolFile := writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
		"example.com/notinstrumentation": filepath.Join(tmp, "notinstrumentation"),
	})
	writeInstrumentationModule(
		t,
		filepath.Join(tmp, "notinstrumentation"),
		"example.com/notinstrumentation",
		false,
		nil,
	)

	result, err := Pin(t.Context(), PinOptions{
		Prune:      true,
		ModuleDirs: []string{tmp},
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	data, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "example.com/notinstrumentation")
}

func TestAutoPin_NoStateManager(t *testing.T) {
	// autoPin cannot track files to restore without a stateManager in context.
	_, err := autoPin(t.Context(), []string{t.TempDir()}, subcmdBuild, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "state manager not found")
}

func TestAutoPin_TracksAndPins(t *testing.T) {
	// With a stateManager present, autoPin backs up the mutable files, tracks
	// them, then pins — pruning the non-instrumentation dependency along the way.
	tmp := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, tmp)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755)) // ensure .otelc-build exists for state snapshots

	toolFile := writeInstrumentationModule(t, tmp, "example.com/root", false, map[string]string{
		"example.com/notinstrumentation": filepath.Join(tmp, "notinstrumentation"),
	})
	writeInstrumentationModule(
		t,
		filepath.Join(tmp, "notinstrumentation"),
		"example.com/notinstrumentation",
		false,
		nil,
	)

	sm := newStateManager()
	ctx := contextWithStateManager(t.Context(), sm)

	_, err := autoPin(ctx, []string{tmp}, subcmdBuild, nil)
	require.NoError(t, err)

	// getBackupFiles tracks go.mod, go.sum, and the tool file together for
	// every module directory; assert all three, not just go.mod, so a
	// regression that drops one of them from the backup set is caught.
	for _, name := range []string{"go.mod", "go.sum", toolFileCanonical} {
		abs, absErr := filepath.Abs(filepath.Join(tmp, name))
		require.NoError(t, absErr)
		assert.Contains(t, sm.files, filepath.Clean(abs),
			"expected %s to be tracked by the state manager", name)
	}

	data, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "example.com/notinstrumentation")
}

// newModuleDir creates a minimal Go module in a fresh temp directory and
// returns its path.
func newModuleDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte("module example.com/vend\n\ngo 1.25\n"),
		0o644,
	))
	return dir
}

func TestPrepareVendoredBuild(t *testing.T) {
	// With no vendored module active, prepareVendoredBuild returns the args
	// unchanged and does not force module mode.
	dir := newModuleDir(t)
	t.Chdir(dir)
	t.Setenv(util.EnvOtelcWorkDir, dir)

	args := []string{"build", "./..."}
	got, err := prepareVendoredBuild(
		context.Background(),
		util.LoggerFromContext(context.Background()),
		subcmdBuild,
		args,
	)
	require.NoError(t, err)
	assert.Equal(t, args, got)
}

func TestPinLocked_GetBuildPackagesError(t *testing.T) {
	_, err := Pin(t.Context(), PinOptions{
		Args: []string{"-o"}, // missing required flag value
	})
	require.Error(t, err)
}

func TestAutoPin_TrackAllError(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	modDir := filepath.Join(tmp, "mod")
	require.NoError(t, os.MkdirAll(modDir, 0o755))
	mustWriteFile(t, filepath.Join(modDir, "go.mod"), "module example.com")

	// Snapshot destination dir as file so TrackAll fails on all platforms (including Windows)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	snapshotDir := util.GetBuildTemp(stateDir)
	_ = os.RemoveAll(snapshotDir)
	require.NoError(t, os.WriteFile(snapshotDir, []byte("file"), 0o644))

	sm := newStateManager()
	ctx := contextWithStateManager(t.Context(), sm)

	_, err := autoPin(ctx, []string{modDir}, "build", []string{"."})
	require.Error(t, err)
}

func TestRemoveImports_UnquoteError(t *testing.T) {
	f := &dst.File{
		Decls: []dst.Decl{
			&dst.GenDecl{
				Tok: token.IMPORT,
				Specs: []dst.Spec{
					&dst.ImportSpec{
						Path: &dst.BasicLit{
							Kind:  token.STRING,
							Value: `unquoted"invalid`,
						},
					},
				},
			},
		},
	}
	err := removeImports(f, map[string]bool{"foo": true})
	require.Error(t, err)
}

func TestAutoPin_GetBackupFilesError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // canceled context causes getBackupFiles to fail

	sm := newStateManager()
	ctx = contextWithStateManager(ctx, sm)

	_, err := autoPin(ctx, []string{"/some/dir"}, "build", []string{"."})
	require.Error(t, err)
}

func TestGeneratePinnedProjects_FindDepsError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // canceled context causes findDeps to fail

	_, err := generatePinnedProjects(ctx, []string{"/some/dir"}, PinOptions{})
	require.Error(t, err)
}

func TestPinLocked_FindModuleDirsError(t *testing.T) {
	// A standalone .go file outside any Go module causes FindModuleDirs in pinLocked to fail on line 651
	tmp := t.TempDir()
	t.Chdir(tmp)
	t.Setenv(util.EnvOtelcWorkDir, tmp)

	mainFile := filepath.Join(tmp, "main.go")
	mustWriteFile(t, mainFile, "package main\nfunc main() {}\n")

	_, err := Pin(t.Context(), PinOptions{Args: []string{mainFile}})
	require.Error(t, err)
}

func TestGeneratePinnedProjects_SyncDepsError(t *testing.T) {
	tempDir := t.TempDir()
	goMod := `module example.com/test

go 1.21

require (
	go.opentelemetry.io/otelc v0.0.0
	nonexistent.invalid/pkg v1.0.0
)
`
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "go.mod"), []byte(goMod), 0o644))
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(tempDir, "main.go"),
			[]byte("package main\nimport _ \"net/http\"\nfunc main() {}\n"),
			0o644,
		),
	)

	_, err := generatePinnedProjects(t.Context(), []string{tempDir}, PinOptions{
		Args: []string{"."},
	})
	require.Error(t, err)
}

func TestGeneratePinnedProjects_EnsureOtelcRequireError(t *testing.T) {
	tempDir := t.TempDir()
	goMod := `module example.com/test

go 1.21
`
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "go.mod"), []byte(goMod), 0o644))
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(tempDir, "main.go"),
			[]byte("package main\nimport _ \"net/http\"\nfunc main() {}\n"),
			0o644,
		),
	)

	// Corrupt go.mod so ensureOtelcRequire fails in generatePinnedProjects
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "go.mod"), []byte("invalid go.mod {"), 0o644))

	_, err := generatePinnedProjects(t.Context(), []string{tempDir}, PinOptions{})
	require.Error(t, err)
}

func TestUpdateToolFile_RemoveImportsError(t *testing.T) {
	tempDir := t.TempDir()
	toolFile := filepath.Join(tempDir, "otel.instrumentation.go")
	content := "package main\n\nimport _ `pkg\nnewline`\n"
	require.NoError(t, os.WriteFile(toolFile, []byte(content), 0o644))

	err := updateToolFile(t.Context(), toolFile, map[string]bool{"foo": true}, PinOptions{})
	require.Error(t, err)
}
