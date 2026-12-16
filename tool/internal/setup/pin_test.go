// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"context"
	"fmt"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dave/dst"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/modfile"
	"golang.org/x/tools/go/packages"
	"gotest.tools/v3/golden"

	"go.opentelemetry.io/otelc/tool/data"
	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/registry"
	"go.opentelemetry.io/otelc/tool/util"
)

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

			modified, err := ensureOtelcRequire(filepath.Join(dir, goModFileName), testVersion)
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

			err := ensureInstrumentationRequires(filepath.Join(dir, goModFileName), tt.imports, tt.versions)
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
		entries []registry.Instrumentation
		want    map[string]bool
	}{
		{
			name: "single match by import path",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo",
					Version:    "v1.2.3",
				},
			},
			entries: []registry.Instrumentation{
				{
					TargetModule: "example.com/foo",
					Module:       registry.Module{Path: "example.com/instrumentation/foo", Version: "v0.1.0"},
				},
			},
			want: map[string]bool{
				"example.com/instrumentation/foo": true,
			},
		},
		{
			name: "match by logical ModulePath",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo/subpkg",
					ModulePath: "example.com/foo",
					Version:    "v1.2.3",
				},
			},
			entries: []registry.Instrumentation{
				{
					TargetModule: "example.com/foo",
					Module:       registry.Module{Path: "example.com/instrumentation/foo", Version: "v0.1.0"},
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
			entries: []registry.Instrumentation{
				{
					TargetModule: "example.com/bar",
					Module:       registry.Module{Path: "example.com/instrumentation/bar", Version: "v0.1.0"},
				},
			},
			want: map[string]bool{},
		},
		{
			name: "empty target_module applies to every build",
			deps: nil,
			entries: []registry.Instrumentation{
				{
					TargetModule: "",
					Module:       registry.Module{Path: "example.com/instrumentation/global", Version: "v0.1.0"},
				},
			},
			want: map[string]bool{
				"example.com/instrumentation/global": true,
			},
		},
		{
			name: "multiple matches",
			deps: []*Dependency{
				{
					ImportPath: "example.com/foo",
					Version:    "v1.0.0",
				},
				{
					ImportPath: "example.com/bar/sub",
					ModulePath: "example.com/bar",
					Version:    "v2.0.0",
				},
			},
			entries: []registry.Instrumentation{
				{
					TargetModule: "example.com/foo",
					Module:       registry.Module{Path: "example.com/instrumentation/foo", Version: "v0.1.0"},
				},
				{
					TargetModule: "example.com/bar",
					Module:       registry.Module{Path: "example.com/instrumentation/bar", Version: "v0.1.0"},
				},
			},
			want: map[string]bool{
				"example.com/instrumentation/foo": true,
				"example.com/instrumentation/bar": true,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := matchInstrumentationImports(tt.deps, tt.entries)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestDepsFromPackages_LogicalModulePathWithReplace(t *testing.T) {
	pkgs := []*packages.Package{
		{
			PkgPath: "github.com/gin-gonic/gin/binding",
			Module: &packages.Module{
				Path:    "github.com/gin-gonic/gin",
				Version: "v1.9.0",
				Replace: &packages.Module{
					Path:    "./local-gin",
					Version: "v0.0.0",
				},
			},
		},
	}
	deps := depsFromPackages(pkgs)
	require.Len(t, deps, 1)
	assert.Equal(t, "github.com/gin-gonic/gin/binding", deps[0].ImportPath)
	assert.Equal(t, "github.com/gin-gonic/gin", deps[0].ModulePath)
	assert.Equal(t, "v0.0.0", deps[0].Version)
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

	t.Run("unknown field names the file, line and rule", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "otelc.yaml")
		require.NoError(t, os.WriteFile(path, []byte(`version: v1.0.0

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
`), 0o644))

		err := validateRuleFiles(t.Context(), []string{path})
		require.ErrorContains(t, err, path+`:18:9: rule "second_rule": field xbefore not found`)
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

	updated, err := updateToolFile(t.Context(), toolFile,
		map[string]bool{
			"example.com/remove": true,
		},
		PinOptions{
			Prune:    true,
			Generate: &trueValue,
		},
	)
	require.NoError(t, err)
	require.True(t, updated)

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
	updated, err := updateToolFile(t.Context(), toolFile, nil, opts)
	require.NoError(t, err)
	require.True(t, updated)

	toolFileAfterFirst, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	goModAfterFirst, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	require.NoError(t, err)

	// Second run changes nothing, so go mod tidy must be skipped.
	var logs bytes.Buffer
	debugLogger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := util.ContextWithLogger(t.Context(), debugLogger)

	updated, err = updateToolFile(ctx, toolFile, nil, opts)
	require.NoError(t, err)
	require.False(t, updated)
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

	updated, err := updateToolFile(t.Context(), toolFile, nil, opts)
	require.NoError(t, err)
	require.True(t, updated)

	// A hand-deleted go.sum must force a tidy even when nothing else changed.
	goSumPath := filepath.Join(dir, "go.sum")
	require.NoError(t, os.Remove(goSumPath))

	var logs bytes.Buffer
	debugLogger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := util.ContextWithLogger(t.Context(), debugLogger)

	updated, err = updateToolFile(ctx, toolFile, nil, opts)
	require.NoError(t, err)
	require.True(t, updated)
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
	updated, err := updateToolFile(t.Context(), toolFile, nil, opts)
	require.NoError(t, err)
	require.True(t, updated)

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

	updated, err = updateToolFile(ctx, toolFile, nil, opts)
	require.NoError(t, err)
	require.False(t, updated)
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
	updated, err := updateToolFile(t.Context(), toolFile, nil, opts)
	require.NoError(t, err)
	require.True(t, updated)

	var logs bytes.Buffer
	debugLogger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := util.ContextWithLogger(t.Context(), debugLogger)

	// A prune must flip toolFileChanged and force the tidy.
	updated, err = updateToolFile(ctx, toolFile, map[string]bool{"fmt": true}, opts)
	require.NoError(t, err)
	require.True(t, updated)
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
			modified, err := ensureOtelcRequire(filepath.Join(dir, goModFileName), version)
			require.NoError(t, err)
			require.True(t, modified, "a missing require must be reported so the caller still tidies")
		})
	}
}

func TestUpdateToolFile_ReadError(t *testing.T) {
	_, err := updateToolFile(t.Context(),
		filepath.Join(t.TempDir(), "does-not-exist.go"),
		nil,
		PinOptions{},
	)

	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestUpdateToolFile_ParseError(t *testing.T) {
	toolFile := filepath.Join(t.TempDir(), toolFileCanonical)
	require.NoError(t, os.WriteFile(toolFile, []byte("this is not go"), 0o644))

	_, err := updateToolFile(t.Context(), toolFile, nil, PinOptions{})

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
	_, err = updateToolFile(t.Context(), toolFile, map[string]bool{"fmt": true}, PinOptions{Prune: true})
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

	_, err := updateToolFile(t.Context(),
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

func TestMain(m *testing.M) {
	var cleanup func()
	if os.Getenv(util.EnvOtelcRegistryJSON) == "" {
		if f, err := os.CreateTemp("", "otelc-bundled-registry-*.json"); err == nil {
			_, wErr := f.Write(data.GetBundledRegistryJSON())
			cErr := f.Close()
			if wErr == nil && cErr == nil {
				_ = os.Setenv(util.EnvOtelcRegistryJSON, f.Name())
				cleanup = func() { _ = os.Remove(f.Name()) }
			} else {
				_ = os.Remove(f.Name())
			}
		}
	}
	code := m.Run()
	if cleanup != nil {
		cleanup()
	}
	os.Exit(code)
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
	require.True(t, result.DepsUpdated)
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

func TestGeneratePinnedProjects_HTTPRegistry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/registry.json" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		_, _ = w.Write([]byte(`{
  "schema_version": 1,
  "instrumentations": [
    {
      "name": "otel-dep",
      "target_module": "example.com/dep",
      "module": {
        "path": "example.com/otel/dep",
        "version": "v0.2.0"
      }
    }
  ]
}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	t.Setenv(util.EnvOtelcWorkDir, dir)
	t.Setenv(util.EnvOtelcRegistryJSON, srv.URL+"/registry.json")
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte(`module example.com/app

go 1.25

require example.com/dep v1.0.0
replace example.com/dep => ./dep
replace example.com/otel/dep => ./inst
`),
		0o644,
	))

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "dep"), 0o755))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "dep", "go.mod"), []byte("module example.com/dep\n\ngo 1.25\n"), 0o644),
	)
	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "dep", "dep.go"), []byte("package dep\n\nfunc Hello() {}\n"), 0o644),
	)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "inst"), 0o755))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "inst", "go.mod"), []byte("module example.com/otel/dep\n\ngo 1.25\n"), 0o644),
	)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "inst", "inst.go"), []byte("package dep\n"), 0o644))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "main.go"),
		[]byte("package main\n\nimport \"example.com/dep\"\n\nfunc main() { dep.Hello() }\n"),
		0o644,
	))

	_, err := generatePinnedProjects(t.Context(), []string{dir}, PinOptions{Args: []string{"-C", dir, "."}})
	require.NoError(t, err)
	assert.Equal(t, int32(1), hits.Load())

	toolData, err := os.ReadFile(filepath.Join(dir, toolFileCanonical))
	require.NoError(t, err)
	assert.Contains(t, string(toolData), `"example.com/otel/dep"`)

	goModData, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	require.NoError(t, err)
	parsedMod, err := modfile.Parse("go.mod", goModData, nil)
	require.NoError(t, err)
	var foundReq bool
	for _, req := range parsedMod.Require {
		if req.Mod.Path == "example.com/otel/dep" && req.Mod.Version == "v0.2.0" {
			foundReq = true
			break
		}
	}
	assert.True(t, foundReq, "expected require example.com/otel/dep v0.2.0 in go.mod:\n%s", string(goModData))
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
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "main.go"),
		[]byte("package test\n"),
		0o644,
	))
	t.Chdir(dir)
	t.Setenv(util.EnvOtelcWorkDir, dir)
	t.Setenv("GOFLAGS", "")

	opts := PinOptions{Args: []string{"-mod=vendor", "."}}
	_, _, err := resolvePinModuleDirs(t.Context(), &opts)
	require.NoError(t, err)

	// Unchanged: not a vendored project, so no rewriting happens.
	assert.Equal(t, []string{"-mod=vendor", "."}, opts.Args)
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
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "main.go"),
		[]byte("package test\n"),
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

	opts := PinOptions{Args: []string{"-mod=vendor", "."}}
	_, _, err := resolvePinModuleDirs(t.Context(), &opts)
	require.NoError(t, err)

	assert.Equal(t, []string{"-mod=mod", "."}, opts.Args)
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

	_, err := pinLocked(ctx, PinOptions{
		Prune:      true,
		ModuleDirs: callerDirs,
	})
	require.NoError(t, err)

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

func TestPinLocked_StandaloneRestoresOnFailure(t *testing.T) {
	// net/http matches an instrumentation, so pin writes the tool file and
	// the requirements, and then go mod tidy fails because GOPROXY=off
	// disables module lookups.
	const goMod = "module example.com/app\n\ngo 1.25\n"
	root := newPinRoot(t, map[string]string{
		"go.mod":  goMod,
		"main.go": "package main\n\nimport _ \"net/http\"\n\nfunc main() {}\n",
	})
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOTOOLCHAIN", "local")

	_, err := pinLocked(t.Context(), PinOptions{Prune: true, Args: []string{"."}})
	require.Error(t, err)

	after, readErr := os.ReadFile(filepath.Join(root, "go.mod"))
	require.NoError(t, readErr)
	assert.Equal(t, goMod, string(after))
	assert.NoFileExists(t, filepath.Join(root, toolFileCanonical))
	assert.NoFileExists(t, filepath.Join(root, "go.sum"))
}

func TestPinBackupRestore(t *testing.T) {
	dir := t.TempDir()
	changed := filepath.Join(dir, "go.mod")
	unchanged := filepath.Join(dir, "go.sum")
	created := filepath.Join(dir, toolFileCanonical)
	require.NoError(t, os.WriteFile(changed, []byte("module a\n"), 0o600))
	require.NoError(t, os.WriteFile(unchanged, []byte("sum\n"), 0o644))

	backup := pinBackup{
		{path: changed, existed: true, data: []byte("module a\n"), mode: 0o600},
		{path: unchanged, existed: true, data: []byte("sum\n"), mode: 0o644},
		{path: created},
	}
	require.NoError(t, os.WriteFile(changed, []byte("module a\n\nrequire b v1.0.0\n"), 0o600))
	require.NoError(t, os.WriteFile(created, []byte("package tools\n"), 0o644))
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(unchanged, past, past))

	restored, err := backup.restore()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{changed, created}, restored, "only changed files are restored")

	got, err := os.ReadFile(changed)
	require.NoError(t, err)
	assert.Equal(t, "module a\n", string(got))
	assert.NoFileExists(t, created)
	info, err := os.Stat(unchanged)
	require.NoError(t, err)
	assert.Equal(t, past, info.ModTime(), "an unchanged file is not written")

	missing := pinBackup{{path: filepath.Join(dir, "missing", "go.mod"), existed: true, data: []byte("module a\n")}}
	restored, err = missing.restore()
	require.ErrorContains(t, err, "restoring the files otelc pin changed")
	assert.Empty(t, restored)
}

func TestPinBackupRestoreAfter(t *testing.T) {
	dir := t.TempDir()
	pinErr := ex.New("go mod tidy failed")

	var out, logs bytes.Buffer
	ctx := util.ContextWithLogger(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)))
	created := filepath.Join(dir, toolFileCanonical)
	require.NoError(t, os.WriteFile(created, []byte("package tools\n"), 0o644))
	err := pinBackup{{path: created}}.restoreAfter(ctx, &out, pinErr)
	require.ErrorIs(t, err, pinErr)
	assert.NoFileExists(t, created)
	assert.Equal(t, "Warning: otelc pin failed; restored "+created+"\n", out.String())
	assert.Contains(t, logs.String(), `level=WARN msg="restored the files a failed pin changed" files=`)

	out.Reset()
	missing := pinBackup{{path: filepath.Join(dir, "missing", "go.mod"), existed: true, data: []byte("module a\n")}}
	err = missing.restoreAfter(t.Context(), &out, pinErr)
	require.ErrorIs(t, err, pinErr)
	require.ErrorContains(t, err, "restoring the files otelc pin changed")
	assert.Empty(t, out.String(), "nothing was restored")
}

func TestBackupPinFiles(t *testing.T) {
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module a\n"), 0o600))

	backup, err := backupPinFiles(t.Context(), dir, []string{dir})
	require.NoError(t, err)
	byName := make(map[string]pinFile, len(backup))
	for _, file := range backup {
		byName[filepath.Base(file.path)] = file
	}
	require.Len(t, byName, 3)
	assert.True(t, byName["go.mod"].existed)
	assert.Equal(t, "module a\n", string(byName["go.mod"].data))
	assert.False(t, byName["go.sum"].existed)
	assert.False(t, byName[toolFileCanonical].existed)

	// go.sum is a directory, so it cannot be read.
	require.NoError(t, os.Mkdir(filepath.Join(dir, "go.sum"), 0o755))
	_, err = backupPinFiles(t.Context(), dir, []string{dir})
	require.ErrorContains(t, err, "backing up")

	_, err = backupPinFiles(t.Context(), filepath.Join(dir, "missing"), []string{dir})
	require.Error(t, err, "go env GOWORK cannot run in a missing directory")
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

	_, err := Pin(t.Context(), PinOptions{
		Prune:      true,
		ModuleDirs: []string{tmp},
	})
	require.NoError(t, err)

	data, err := os.ReadFile(toolFile)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "example.com/notinstrumentation")
}

func TestAutoPin_NoStateManager(t *testing.T) {
	// autoPin cannot track files to restore without a stateManager in context.
	_, err := autoPin(t.Context(), []string{t.TempDir()}, subcmdBuild, nil, nil)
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

	_, err := autoPin(ctx, []string{tmp}, subcmdBuild, nil, nil)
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
	// With no vendored module active, resolvePinModuleDirs returns the args
	// unchanged and does not force module mode.
	dir := newModuleDir(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "main.go"),
		[]byte("package vend\n"),
		0o644,
	))
	t.Chdir(dir)
	t.Setenv(util.EnvOtelcWorkDir, dir)

	opts := PinOptions{Args: []string{"."}}
	_, _, err := resolvePinModuleDirs(context.Background(), &opts)
	require.NoError(t, err)
	assert.Equal(t, []string{"."}, opts.Args)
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

	_, err := autoPin(ctx, []string{modDir}, "build", []string{"."}, nil)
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

	_, err := autoPin(ctx, []string{"/some/dir"}, "build", []string{"."}, nil)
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

	_, err := updateToolFile(t.Context(), toolFile, map[string]bool{"foo": true}, PinOptions{})
	require.Error(t, err)
}

func TestUpdateToolFile_AutoVendorsStaleVendorDir(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")

	root := t.TempDir()
	depDir := filepath.Join(root, "dep")
	otelcDir := filepath.Join(root, "otelc")
	appDir := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(depDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(otelcDir, "tool", "cmd", "otelc"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(appDir, "vendor"), 0o755))

	require.NoError(
		t,
		os.WriteFile(filepath.Join(depDir, "go.mod"), []byte("module example.com/dep\n\ngo 1.25.0\n"), 0o644),
	)
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "dep.go"), []byte("package dep\n"), 0o644))

	require.NoError(t, os.WriteFile(
		filepath.Join(otelcDir, "go.mod"),
		[]byte("module go.opentelemetry.io/otelc\n\ngo 1.25.0\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(otelcDir, "tool", "cmd", "otelc", "main.go"),
		[]byte("package main\n\nfunc main() {}\n"),
		0o644,
	))

	goModContent := `module example.com/app

go 1.25.0

tool go.opentelemetry.io/otelc/tool/cmd/otelc

require (
	example.com/dep v1.0.0
	go.opentelemetry.io/otelc v0.0.0
)

replace (
	example.com/dep v1.0.0 => ../dep
	go.opentelemetry.io/otelc => ../otelc
)
`
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(goModContent), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "go.sum"), []byte(""), 0o644))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(appDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644),
	)

	toolFile := filepath.Join(appDir, toolFileCanonical)
	require.NoError(t, os.WriteFile(
		toolFile,
		[]byte("//go:build tools\n\npackage tools\n\nimport _ \"example.com/dep\"\n"),
		0o644,
	))
	// Stale vendor/modules.txt missing example.com/dep.
	modulesTxt := filepath.Join(appDir, "vendor", "modules.txt")
	require.NoError(t, os.WriteFile(modulesTxt, []byte(""), 0o644))

	// Without Vendor: true (autoPin), vendor/modules.txt stays untouched.
	updated, err := updateToolFile(t.Context(), toolFile, nil, PinOptions{Vendor: false})
	require.NoError(t, err)
	require.False(t, updated)
	before, err := os.ReadFile(modulesTxt)
	require.NoError(t, err)
	assert.Empty(t, string(before))

	// With Vendor: true (otelc pin), warning is emitted and go mod vendor runs.
	readStderr := captureStderr(t)
	updated, err = updateToolFile(t.Context(), toolFile, nil, PinOptions{Vendor: true})
	require.NoError(t, err)
	require.True(t, updated)
	assert.Contains(t, readStderr(), "manual edits in vendor/ will be overwritten")

	after, err := os.ReadFile(modulesTxt)
	require.NoError(t, err)
	assert.Contains(t, string(after), "example.com/dep")

	// When tool file is rewritten (runModTidy path), Vendor: true also runs syncVendor.
	require.NoError(t, os.WriteFile(
		toolFile,
		[]byte(
			"//go:build tools\n\npackage tools\n\nimport (\n\t_ \"example.com/dep\"\n\t_ \"example.com/prune\"\n)\n",
		),
		0o644,
	))
	require.NoError(t, os.WriteFile(modulesTxt, []byte(""), 0o644))
	pruned := map[string]bool{"example.com/prune": true}
	updated, err = updateToolFile(t.Context(), toolFile, pruned, PinOptions{Vendor: true})
	require.NoError(t, err)
	require.True(t, updated)
	afterTidy, err := os.ReadFile(modulesTxt)
	require.NoError(t, err)
	assert.Contains(t, string(afterTidy), "example.com/dep")

	// syncVendor surfaces an error when go mod vendor fails.
	require.ErrorContains(t, syncVendor(t.Context(), t.TempDir()), "running go mod vendor")
}

func TestPin_GeneratesToolFileAndAutoVendors(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")

	root := t.TempDir()
	depDir := filepath.Join(root, "dep")
	instDir := filepath.Join(root, "inst")
	initDir := filepath.Join(root, "otelinit")
	otelcDir := filepath.Join(root, "otelc")
	appDir := filepath.Join(root, "app")
	for _, d := range []string{depDir, instDir, initDir, filepath.Join(otelcDir, "tool", "cmd", "otelc"), appDir} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}

	const (
		depMod  = "github.com/gin-gonic/gin"
		instMod = "go.opentelemetry.io/otelc-contrib/instrumentation/github.com/gin-gonic/gin/otelcgin"
		initMod = "go.opentelemetry.io/otelc-contrib/instrumentation/go.opentelemetry.io/otel/init"
	)
	require.NoError(t, os.WriteFile(
		filepath.Join(depDir, "go.mod"),
		[]byte("module "+depMod+"\n\ngo 1.25.0\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "dep.go"), []byte("package gin\n"), 0o644))

	ruleYAML := []byte(
		"version: \"v1.0.0\"\n\nr:\n  target: main\n  do:\n    - inject_code:\n        before: \"_ = 1\"\n",
	)
	for _, mod := range []struct {
		dir, path, pkg string
	}{
		{instDir, instMod, "otelcgin"},
		{initDir, initMod, "otelinit"},
	} {
		require.NoError(t, os.WriteFile(
			filepath.Join(mod.dir, "go.mod"),
			[]byte("module "+mod.path+"\n\ngo 1.25.0\n"),
			0o644,
		))
		require.NoError(t, os.WriteFile(filepath.Join(mod.dir, "inst.go"), []byte("package "+mod.pkg+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(mod.dir, "otelc.yml"), ruleYAML, 0o644))
	}

	require.NoError(t, os.WriteFile(
		filepath.Join(otelcDir, "go.mod"),
		[]byte("module go.opentelemetry.io/otelc\n\ngo 1.25.0\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(otelcDir, "tool", "cmd", "otelc", "main.go"),
		[]byte("package main\n\nfunc main() {}\n"),
		0o644,
	))

	appGoMod := `module example.com/app

go 1.25.0

tool go.opentelemetry.io/otelc/tool/cmd/otelc

require (
	` + depMod + ` v1.10.0
	go.opentelemetry.io/otelc v0.0.0
)

replace (
	` + depMod + ` v1.10.0 => ../dep
	` + instMod + ` => ../inst
	` + initMod + ` => ../otelinit
	go.opentelemetry.io/otelc => ../otelc
)
`
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(appGoMod), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(appDir, "main.go"),
		[]byte("package main\n\nimport _ \""+depMod+"\"\n\nfunc main() {}\n"),
		0o644,
	))

	vendorCmd := exec.CommandContext(t.Context(), "go", "mod", "vendor")
	vendorCmd.Dir = appDir
	out, err := vendorCmd.CombinedOutput()
	require.NoError(t, err, string(out))

	t.Setenv(util.EnvOtelcWorkDir, appDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	readStderr := captureStderr(t)
	_, err = Pin(t.Context(), PinOptions{Args: []string{"-C", appDir, "."}, Vendor: true})
	require.NoError(t, err)
	assert.Contains(t, readStderr(), "manual edits in vendor/ will be overwritten")

	toolBytes, err := os.ReadFile(filepath.Join(appDir, toolFileCanonical))
	require.NoError(t, err)
	assert.Contains(t, string(toolBytes), instMod)

	modulesTxt, err := os.ReadFile(filepath.Join(appDir, "vendor", "modules.txt"))
	require.NoError(t, err)
	assert.Contains(t, string(modulesTxt), instMod)
}

func TestUpdateToolFile_TidyError(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")

	dir := t.TempDir()
	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n\ngo 1.25.0\n"), 0o644),
	)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))
	toolFile := filepath.Join(dir, toolFileCanonical)
	require.NoError(t, os.WriteFile(
		toolFile,
		[]byte("//go:build tools\n\npackage tools\n\nimport _ \"example.com/missing/pkg\"\n"),
		0o644,
	))

	_, err := updateToolFile(t.Context(), toolFile, nil, PinOptions{Vendor: true})
	require.Error(t, err)
}

func TestPin_RefreshesStaleVendorAfterGoModBump(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")

	root := t.TempDir()
	depV1 := filepath.Join(root, "dep-v1")
	depV2 := filepath.Join(root, "dep-v2")
	otelcDir := filepath.Join(root, "otelc")
	appDir := filepath.Join(root, "app")
	for _, d := range []string{depV1, depV2, filepath.Join(otelcDir, "tool", "cmd", "otelc"), appDir} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}

	for _, d := range []string{depV1, depV2} {
		require.NoError(
			t,
			os.WriteFile(filepath.Join(d, "go.mod"), []byte("module example.com/dep\n\ngo 1.25.0\n"), 0o644),
		)
		require.NoError(t, os.WriteFile(filepath.Join(d, "dep.go"), []byte("package dep\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(d, "otelc.yml"), []byte("version: \"v1.0.0\"\n"), 0o644))
	}
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(otelcDir, "go.mod"),
			[]byte("module go.opentelemetry.io/otelc\n\ngo 1.25.0\n"),
			0o644,
		),
	)
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(otelcDir, "tool", "cmd", "otelc", "main.go"),
			[]byte("package main\n\nfunc main() {}\n"),
			0o644,
		),
	)

	writeGoMod := func(ver, replaceDir string) {
		t.Helper()
		content := "module example.com/app\n\ngo 1.25.0\n\ntool go.opentelemetry.io/otelc/tool/cmd/otelc\n\n" +
			"require (\n\texample.com/dep " + ver + "\n\tgo.opentelemetry.io/otelc v0.0.0\n)\n\n" +
			"replace (\n\texample.com/dep " + ver + " => " + replaceDir + "\n\tgo.opentelemetry.io/otelc => ../otelc\n)\n"
		require.NoError(t, os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(content), 0o644))
	}

	writeGoMod("v1.0.0", "../dep-v1")
	require.NoError(
		t,
		os.WriteFile(filepath.Join(appDir, "go.sum"), []byte(""), 0o644),
	)
	require.NoError(
		t,
		os.WriteFile(filepath.Join(appDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644),
	)
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(appDir, toolFileCanonical),
			[]byte("//go:build tools\n\npackage tools\n\nimport _ \"example.com/dep\"\n"),
			0o644,
		),
	)

	vendorCmd := exec.CommandContext(t.Context(), "go", "mod", "vendor")
	vendorCmd.Dir = appDir
	out, err := vendorCmd.CombinedOutput()
	require.NoError(t, err, string(out))

	t.Setenv(util.EnvOtelcWorkDir, appDir)
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

	// Steady-state with go.sum and matching vendor/modules.txt skips syncVendor.
	readStderr := captureStderr(t)
	_, err = Pin(t.Context(), PinOptions{Args: []string{"-C", appDir, "."}, Vendor: true})
	require.NoError(t, err)
	assert.NotContains(t, readStderr(), "manual edits in vendor/ will be overwritten")

	// Bump require version in go.mod without re-vendoring (vendor/modules.txt is now stale).
	writeGoMod("v1.1.0", "../dep-v2")

	_, err = Pin(t.Context(), PinOptions{Args: []string{"-C", appDir, "."}, Vendor: true})
	require.NoError(t, err)

	modulesTxt, err := os.ReadFile(filepath.Join(appDir, "vendor", "modules.txt"))
	require.NoError(t, err)
	assert.Contains(t, string(modulesTxt), "v1.1.0")
}

func TestGeneratePinnedProjects_SkipsBuildPlanDryRunWhenPackagesProvided(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOWORK", "off")
	t.Setenv(util.EnvOtelcWorkDir, dir)
	t.Setenv("GOSUMDB", "off")
	require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
	t.Chdir(dir)

	fakeOtelcDir := filepath.Join(dir, "fakeotelc")
	require.NoError(t, os.MkdirAll(filepath.Join(fakeOtelcDir, "tool", "cmd", "otelc"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(fakeOtelcDir, "go.mod"),
		[]byte("module go.opentelemetry.io/otelc\n\ngo 1.25\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(fakeOtelcDir, "tool", "cmd", "otelc", "main.go"),
		[]byte("package main\nfunc main() {}\n"),
		0o644,
	))

	const initMod = "go.opentelemetry.io/otelc-contrib/instrumentation/go.opentelemetry.io/otel/init"
	fakeInitDir := filepath.Join(dir, "fakeinit")
	require.NoError(t, os.MkdirAll(fakeInitDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(fakeInitDir, "go.mod"),
		[]byte("module "+initMod+"\n\ngo 1.25\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(fakeInitDir, "init.go"),
		[]byte("package init\n"),
		0o644,
	))
	goModContent := "module example.com/test\n\ngo 1.25\n\nreplace (\n" +
		"\tgo.opentelemetry.io/otelc => ./fakeotelc\n" +
		"\t" + initMod + " => ./fakeinit\n" +
		")\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "go.mod"),
		[]byte(goModContent),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "main.go"),
		[]byte("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hi\") }\n"),
		0o644,
	))

	_, allPkgs, err := getBuildPackages(t.Context(), subcmdBuild, []string{"."})
	require.NoError(t, err)
	require.NotEmpty(t, allPkgs)

	origExec := execCommandContext
	t.Cleanup(func() { execCommandContext = origExec })
	dryRunCalls := 0
	dryRunPrefix := []string{subcmdBuild, "-a", "-x"}
	execCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if len(args) >= len(dryRunPrefix) && slices.Equal(args[:len(dryRunPrefix)], dryRunPrefix) {
			dryRunCalls++
		}
		return origExec(ctx, name, args...)
	}

	generate := false
	_, err = pinLocked(t.Context(), PinOptions{
		Prune:      true,
		Generate:   &generate,
		Subcommand: subcmdBuild,
		Args:       []string{"."},
		ModuleDirs: []string{dir},
		Packages:   allPkgs,
	})
	require.NoError(t, err)
	assert.Zero(t, dryRunCalls, "expected no build-plan dry run when packages are provided")
	require.FileExists(t, filepath.Join(dir, toolFileCanonical))
}

func TestDepsFromPackages(t *testing.T) {
	shared := &packages.Package{
		PkgPath: "example.com/shared",
		Module:  &packages.Module{Version: "v1.2.3"},
	}
	replaced := &packages.Package{
		PkgPath: "example.com/replaced",
		Module: &packages.Module{
			Version: "v1.0.0",
			Replace: &packages.Module{Version: "v1.9.0"},
		},
	}
	root := &packages.Package{
		PkgPath: "example.com/root",
		Module:  &packages.Module{Main: true},
		Imports: map[string]*packages.Package{
			"example.com/shared":   shared,
			"example.com/replaced": replaced,
		},
	}
	// Duplicate PkgPath (e.g. test variant) should be deduplicated.
	dup := &packages.Package{
		PkgPath: "example.com/shared",
		Module:  &packages.Module{Version: "v1.2.3"},
	}

	deps := depsFromPackages([]*packages.Package{root, dup})
	got := make(map[string]string, len(deps))
	for _, d := range deps {
		got[d.ImportPath] = d.Version
	}
	want := map[string]string{
		"example.com/root":     "",
		"example.com/shared":   "v1.2.3",
		"example.com/replaced": "v1.9.0",
	}
	assert.Len(t, deps, len(want))
	assert.Equal(t, want, got)
}

func TestDetectMinProjectGoVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script")
	}

	root := t.TempDir()
	dir126 := filepath.Join(root, "m1")
	require.NoError(t, os.MkdirAll(dir126, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir126, goModFileName),
		[]byte("module example.com/m1\n\ngo 1.26.1\n"),
		0o644,
	))
	dir124 := filepath.Join(root, "m2")
	require.NoError(t, os.MkdirAll(dir124, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir124, goModFileName),
		[]byte("module example.com/m2\n\ngo 1.24.0\n"),
		0o644,
	))

	fakeBin := t.TempDir()
	fakeScript := "#!/bin/sh\ncase \"$(pwd)\" in\n  */m1) echo go1.26.1 ;;\n" +
		"  */m2) echo go1.24.0 ;;\n  *) exit 1 ;;\nesac\n"
	require.NoError(t, os.WriteFile(filepath.Join(fakeBin, "go"), []byte(fakeScript), 0o755))
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	assert.Equal(t, "1.24.0", detectMinProjectGoVersion(t.Context(), []string{dir126, dir124}, ""))
}

func TestDetectMinProjectGoVersion_SkipsInvalidVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script")
	}

	root := t.TempDir()
	dirInvalid := filepath.Join(root, "invalid")
	require.NoError(t, os.MkdirAll(dirInvalid, 0o755))
	dirValid := filepath.Join(root, "valid")
	require.NoError(t, os.MkdirAll(dirValid, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dirValid, goModFileName),
		[]byte("module example.com/m2\n\ngo 1.24.0\n"),
		0o644,
	))

	fakeBin := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(fakeBin, "go"),
		[]byte("#!/bin/sh\ncase \"$(pwd)\" in\n  */invalid) echo invalid-go-version ;;\n  *) exit 1 ;;\nesac\n"),
		0o755,
	))
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	assert.Equal(t, "1.24.0", detectMinProjectGoVersion(t.Context(), []string{dirInvalid, dirValid}, ""))
}
