// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestMatchDiagnostics(t *testing.T) {
	for _, code := range []string{
		"", "version_mismatch", "no_source_files", "where_mismatch",
		"function_not_found", "receiver_mismatch", "signature_mismatch", "struct_not_found",
		"directive_not_found", "declaration_not_found", "import_not_found",
		"call_not_found", "literal_not_found",
	} {
		t.Run("reason="+code, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcDebug, "1")
			source := writeGoSource(t, "source.go", "package p; func F(x int) {}")
			dep := &Dependency{ImportPath: "example.com/p", Version: "v1.0.0", Sources: []string{source}}
			base := rule.InstBaseRule{Name: "candidate", Target: rule.NewTarget(dep.ImportPath)}
			fr := &rule.InstFuncRule{InstBaseRule: base, Func: "F"}
			var r rule.InstRule = fr
			switch code {
			case "version_mismatch":
				fr.Version = "v2.0.0,v3.0.0"
			case "no_source_files":
				dep.Sources = nil
			case "where_mismatch":
				fr.Where = &rule.WhereDef{File: &rule.FilterDef{HasFunc: "Missing"}}
			case "function_not_found":
				fr.Func = "Missing"
			case "receiver_mismatch":
				fr.Recv = "*T"
			case "signature_mismatch":
				fr.Signature = &rule.FuncSignature{Args: []string{"string"}}
			case "struct_not_found":
				r = &rule.InstStructRule{InstBaseRule: base, Struct: rule.NewStructSelector("Missing")}
			case "directive_not_found":
				r = &rule.InstDirectiveRule{InstBaseRule: base, Directive: "otelc:missing"}
			case "declaration_not_found":
				r = &rule.InstDeclRule{InstBaseRule: base, Identifier: "Missing", Kind: "var"}
			case "import_not_found":
				r = &rule.InstCallRule{
					InstBaseRule: base, FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
				}
			case "call_not_found":
				dep.Sources = []string{
					writeGoSource(t, "http.go", "package p\nimport \"net/http\"\nconst C = http.StatusOK\n"),
				}
				r = &rule.InstCallRule{
					InstBaseRule: base, FunctionCall: "net/http.Get", ImportPath: "net/http", FuncName: "Get",
				}
			case "literal_not_found":
				dep.Sources = []string{
					writeGoSource(t, "http.go", "package p\nimport \"net/http\"\nconst C = http.StatusOK\n"),
				}
				r = &rule.InstLitRule{
					InstBaseRule: base, StructLiteral: "net/http.Transport",
					ImportPath: "net/http", TypeName: "Transport",
				}
			}
			exact := map[string][]rule.InstRule{dep.ImportPath: {r}}
			set, err := newTestSetupPhase().runMatch(t.Context(), dep, exact, nil)
			require.NoError(t, err)
			require.Equal(t, code != "", set.IsEmpty())
			data, err := os.ReadFile(filepath.Join(setupDebugDir(dep.ImportPath), "setup.matches.jsonl"))
			require.NoError(t, err)
			var row struct {
				Package string `json:"package"`
				Rule    string `json:"rule"`
				Source  string `json:"source"`
				Reason  string `json:"reason"`
				Phase   string `json:"phase"`
				Matched bool   `json:"matched"`
			}
			require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(string(data))), &row))
			require.Equal(t, code, row.Reason)
			require.Equal(t, code == "", row.Matched)
			require.Equal(t, dep.ImportPath, row.Package)
			require.Equal(t, "candidate", row.Rule)
			require.Equal(t, "setup", row.Phase)
		})
	}
}

// A glob target that misses a dependency must not write a record for it,
// or every glob rule would add a row for every package in the build.
func TestMatchDiagnosticsOmitTargetMisses(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")
	source := writeGoSource(t, "source.go", "package p; func F(x int) {}")
	dep := &Dependency{ImportPath: "example.com/p", Version: "v1.0.0", Sources: []string{source}}
	target := rule.NewTarget("other/*")
	r := &rule.InstFuncRule{InstBaseRule: rule.InstBaseRule{Name: "candidate", Target: target}, Func: "F"}
	set, err := newTestSetupPhase().runMatch(t.Context(), dep, nil, []targetRule{{target: &target, rule: r}})
	require.NoError(t, err)
	require.True(t, set.IsEmpty())
	require.NoFileExists(t, filepath.Join(setupDebugDir(dep.ImportPath), "setup.matches.jsonl"))
}

func TestMatchDiagnosticsDisabled(t *testing.T) {
	for _, value := range []string{"", "0", "false", "invalid"} {
		t.Run("debug="+value, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcDebug, value)
			dep := &Dependency{ImportPath: "example.com/p"}
			r := &rule.InstFuncRule{InstBaseRule: rule.InstBaseRule{Name: "candidate"}, Func: "F"}
			_, err := newTestSetupPhase().runMatch(t.Context(), dep, map[string][]rule.InstRule{dep.ImportPath: {r}}, nil)
			require.NoError(t, err)
			require.NoDirExists(t, setupDebugDir(dep.ImportPath))
		})
	}
}

// A diagnostics write failure is a warning: debug output must never fail the
// build.
func TestMatchDiagnosticsWriteFailure(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "1")
	source := writeGoSource(t, "source.go", "package p; func F(x int) {}")
	dep := &Dependency{ImportPath: "example.com/p", Version: "v1.0.0", Sources: []string{source}}
	dir := setupDebugDir(dep.ImportPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o755))
	require.NoError(t, os.WriteFile(dir, nil, 0o600))

	var logs bytes.Buffer
	sp := &setupPhase{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	r := &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "candidate", Target: rule.NewTarget(dep.ImportPath)},
		Func:         "Missing",
	}
	set, err := sp.runMatch(t.Context(), dep, map[string][]rule.InstRule{dep.ImportPath: {r}}, nil)
	require.NoError(t, err)
	require.True(t, set.IsEmpty())
	require.Contains(t, logs.String(), "failed to write rule diagnostics")
}

func TestMatchStructPatternSetupAndDiagnostics(t *testing.T) {
	tests := []struct {
		name            string
		selector        rule.StructSelector
		sources         map[string]string
		wantMatchedFile string
		wantStructs     []string
		wantLogContains string
	}{
		{
			name:     "exported true matches only exported non-generic struct files",
			selector: rule.StructSelector{Exported: new(true)},
			sources: map[string]string{
				"exported.go":     "package p\n\ntype Conn struct{}\ntype Pool struct{}\ntype Box[T any] struct{ V T }\ntype internal struct{}\n",
				"generic_only.go": "package p\n\ntype GenericOnly[T any] struct{ V T }\n",
				"unexported.go":   "package p\n\ntype hidden struct{}\n",
				"nostruct.go":     "package p\n\nfunc Helper() {}\n",
			},
			wantMatchedFile: "exported.go",
			wantStructs:     []string{"Conn", "Pool"},
			wantLogContains: `structs="[Conn Pool]"`,
		},
		{
			name:     "exported false matches only unexported struct files",
			selector: rule.StructSelector{Exported: new(false)},
			sources: map[string]string{
				"exported.go":   "package p\n\ntype Conn struct{}\n",
				"unexported.go": "package p\n\ntype hidden struct{}\ntype other struct{}\n",
			},
			wantMatchedFile: "unexported.go",
			wantStructs:     []string{"hidden", "other"},
			wantLogContains: `structs="[hidden other]"`,
		},
		{
			name:     "implements without exported matches any struct declaration file",
			selector: rule.StructSelector{Implements: "io.Closer"},
			sources: map[string]string{
				"mixed.go":    "package p\n\ntype Conn struct{}\ntype hidden struct{}\n",
				"nostruct.go": "package p\n\nfunc Close() error { return nil }\n",
			},
			wantMatchedFile: "mixed.go",
			wantStructs:     []string{"Conn", "hidden"},
			wantLogContains: `structs="[Conn hidden]"`,
		},
		{
			name:     "combined exported true and implements filters candidates by export at setup",
			selector: rule.StructSelector{Exported: new(true), Implements: "io.Closer"},
			sources: map[string]string{
				"mixed.go":      "package p\n\ntype Conn struct{}\ntype hidden struct{}\n",
				"unexported.go": "package p\n\ntype secret struct{}\n",
			},
			wantMatchedFile: "mixed.go",
			wantStructs:     []string{"Conn"},
			wantLogContains: "structs=[Conn]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcDebug, "1")

			var sourcePaths []string
			var wantFullPath string
			for filename, content := range tt.sources {
				p := writeGoSource(t, filename, content)
				sourcePaths = append(sourcePaths, p)
				if filename == tt.wantMatchedFile {
					wantFullPath = p
				}
			}

			dep := &Dependency{
				ImportPath: "example.com/lib",
				Version:    "v1.0.0",
				Sources:    sourcePaths,
			}
			r := &rule.InstStructRule{
				InstBaseRule: rule.InstBaseRule{Name: "tag_structs", Target: rule.NewTarget(dep.ImportPath)},
				Struct:       tt.selector,
				NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
			}

			var logs bytes.Buffer
			sp := &setupPhase{
				logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
			}
			set, err := sp.runMatch(t.Context(), dep, map[string][]rule.InstRule{dep.ImportPath: {r}}, nil)
			require.NoError(t, err)
			require.Len(t, set.StructRules, 1)
			require.Len(t, set.StructRules[wantFullPath], 1)
			require.Contains(t, logs.String(), tt.wantLogContains)

			data, err := os.ReadFile(filepath.Join(setupDebugDir(dep.ImportPath), "setup.matches.jsonl"))
			require.NoError(t, err)
			foundMatched := false
			for line := range strings.Lines(strings.TrimSpace(string(data))) {
				var row struct {
					Source  string   `json:"source"`
					Matched bool     `json:"matched"`
					Reason  string   `json:"reason"`
					Structs []string `json:"structs"`
				}
				require.NoError(t, json.Unmarshal([]byte(line), &row))
				if row.Source == wantFullPath {
					require.True(t, row.Matched)
					require.Empty(t, row.Reason)
					require.Equal(t, tt.wantStructs, row.Structs)
					foundMatched = true
				} else {
					require.False(t, row.Matched)
					require.Equal(t, "struct_not_found", row.Reason)
					require.Empty(t, row.Structs)
				}
			}
			require.True(t, foundMatched)
		})
	}
}
