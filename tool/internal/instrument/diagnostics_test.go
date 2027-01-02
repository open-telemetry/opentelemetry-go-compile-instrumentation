// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otelc/tool/internal/ast"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/util"
)

func TestInstrumentMatchDiagnostics(t *testing.T) {
	for _, code := range []string{
		"ignored", "no_joinpoint", "signature_mismatch", "receiver_mismatch", "function_not_found",
	} {
		t.Run(code, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcDebug, "true")
			source := "package p; func F(x int) {}"
			base := rule.InstBaseRule{Name: "candidate"}
			fr := &rule.InstFuncRule{InstBaseRule: base, Func: "F"}
			var r rule.InstRule = fr
			switch code {
			case "ignored":
				source = "//otelc:ignore\npackage p; func F(x int) {}"
			case "no_joinpoint":
				r = &rule.InstCallRule{InstBaseRule: base, FunctionCall: "missing.F"}
			case "signature_mismatch":
				fr.Signature = &rule.FuncSignature{Args: []string{"string"}}
			case "receiver_mismatch":
				fr.Recv = "*T"
			case "function_not_found":
				fr.Func = "Missing"
			}
			root, err := ast.NewAstParser().ParseSource(source)
			require.NoError(t, err)
			ip := newTestPhase()
			ip.compileArgs = []string{"-p", "example.com/p"}
			ip.diagnosticSource = "source.go"
			_, _, applyErr := ip.applyRulesCapturingDiffs(t.Context(), []rule.InstRule{r}, root)
			if code == "ignored" || code == "no_joinpoint" {
				require.NoError(t, applyErr)
			} else {
				require.Error(t, applyErr)
			}
			data, err := os.ReadFile(filepath.Join(ip.debugArtifactDir(), "source.go.matches.jsonl"))
			require.NoError(t, err)
			var row struct {
				Reason  string `json:"reason"`
				Phase   string `json:"phase"`
				Source  string `json:"source"`
				Matched bool   `json:"matched"`
			}
			require.NoError(t, json.Unmarshal(data, &row))
			require.Equal(t, code, row.Reason)
			require.False(t, row.Matched)
			require.Equal(t, "instrument", row.Phase)
			require.Equal(t, "source.go", row.Source)
		})
	}
}

func TestInstrumentMatchDiagnosticsImplements(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "true")
	ip, root := setupImplementsPhase(t, implementsSource)
	ip.diagnosticSource = "source.go"
	r := &rule.InstFuncRule{
		InstBaseRule:    rule.InstBaseRule{Name: "candidate"},
		Func:            "noMatch",
		ParamImplements: "context.Context",
	}
	result, _, err := ip.applyRulesCapturingDiffs(t.Context(), []rule.InstRule{r}, root)
	require.NoError(t, err)
	require.False(t, result.modified)

	data, err := os.ReadFile(filepath.Join(ip.debugArtifactDir(), "source.go.matches.jsonl"))
	require.NoError(t, err)
	var row struct {
		Rule    string `json:"rule"`
		Reason  string `json:"reason"`
		Matched bool   `json:"matched"`
	}
	require.NoError(t, json.Unmarshal(data, &row))
	require.Equal(t, "candidate", row.Rule)
	require.Equal(t, "signature_mismatch", row.Reason)
	require.False(t, row.Matched)
}

func TestInstrumentMatchDiagnosticsApplicationOutcome(t *testing.T) {
	directive := &rule.InstDirectiveRule{
		InstBaseRule: rule.InstBaseRule{Name: "candidate"},
		Directive:    "otelc:test",
		Template:     `println("{{ .FuncName }}")`,
	}
	call := httpGetRule("traced({{ . }})")
	call.Name = "candidate"
	tests := []struct {
		name    string
		source  string
		r       rule.InstRule
		matched bool
		reason  string
	}{
		{
			"every call site ignored",
			"package p\n\nimport \"net/http\"\n\nfunc Run() {\n\t//otelc:ignore\n\thttp.Get(\"x\")\n}\n",
			call, false, "ignored",
		},
		{
			"one call site ignored, one instrumented",
			"package p\n\nimport \"net/http\"\n\nfunc Run() {\n\t//otelc:ignore\n\thttp.Get(\"x\")\n\thttp.Get(\"y\")\n}\n",
			call,
			true,
			"",
		},
		{
			"directive above a variable",
			"package p\n\n//otelc:test\nvar x = 1\n",
			directive, false, "no_joinpoint",
		},
		{
			"directive above a function",
			"package p\n\n//otelc:test\nfunc F() {}\n",
			directive, true, "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcDebug, "true")
			ip := newTestPhase()
			ip.parser = ast.NewAstParser()
			root, err := ip.parser.ParseSource(tt.source)
			require.NoError(t, err)
			ip.compileArgs = []string{"-p", "example.com/p"}
			ip.diagnosticSource = "source.go"
			_, _, err = ip.applyRulesCapturingDiffs(t.Context(), []rule.InstRule{tt.r}, root)
			require.NoError(t, err)

			data, err := os.ReadFile(filepath.Join(ip.debugArtifactDir(), "source.go.matches.jsonl"))
			require.NoError(t, err)
			var row struct {
				Reason  string `json:"reason"`
				Matched bool   `json:"matched"`
			}
			require.NoError(t, json.Unmarshal(data, &row))
			require.Equal(t, tt.reason, row.Reason)
			require.Equal(t, tt.matched, row.Matched)
		})
	}
}

func TestInstrumentMatchDiagnosticsFunctionIgnoreAndRawRules(t *testing.T) {
	base := rule.InstBaseRule{Name: "candidate"}
	tests := []struct {
		name    string
		source  string
		r       rule.InstRule
		wantErr bool
		reason  string
	}{
		{
			"function-level ignore",
			"package p\n\n//otelc:ignore\nfunc F(x int) {}\n",
			&rule.InstFuncRule{InstBaseRule: base, Func: "F"}, false, "ignored",
		},
		{
			"raw rule function not found",
			"package p\n\nfunc F(x int) {}\n",
			&rule.InstRawRule{InstBaseRule: base, Func: "Missing", Raw: "println()"}, true, "function_not_found",
		},
		{
			"raw rule signature mismatch",
			"package p\n\nfunc F(x int) {}\n",
			&rule.InstRawRule{
				InstBaseRule: base, Func: "F", Raw: "println()",
				Signature: &rule.FuncSignature{Args: []string{"string"}},
			},
			true, "signature_mismatch",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcDebug, "true")
			ip := newTestPhase()
			ip.parser = ast.NewAstParser()
			root, err := ip.parser.ParseSource(tt.source)
			require.NoError(t, err)
			ip.compileArgs = []string{"-p", "example.com/p"}
			ip.diagnosticSource = "source.go"
			result, _, err := ip.applyRulesCapturingDiffs(t.Context(), []rule.InstRule{tt.r}, root)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.False(t, result.modified)
			}

			data, err := os.ReadFile(filepath.Join(ip.debugArtifactDir(), "source.go.matches.jsonl"))
			require.NoError(t, err)
			// One record per rule: the ignored func rule is not reported again
			// as applied.
			require.Equal(t, 1, strings.Count(string(data), "\n"))
			var row struct {
				Reason  string `json:"reason"`
				Matched bool   `json:"matched"`
			}
			require.NoError(t, json.Unmarshal(data, &row))
			require.Equal(t, tt.reason, row.Reason)
			require.False(t, row.Matched)
		})
	}
}

// A rule that finds only targets in a function with //otelc:ignore above it
// is reported as ignored, leaves the file as it was, and needs no globals file.
func TestInstrumentMatchDiagnosticsEveryRuleSkipsIgnoredFunction(t *testing.T) {
	const source = "package p\n\nimport \"net/http\"\n\n//otelc:ignore\n//otelc:test\n" +
		"func F() *http.Transport {\n\thttp.Get(\"x\")\n\treturn &http.Transport{}\n}\n"
	base := rule.InstBaseRule{Name: "candidate", Imports: map[string]string{"fmt": "fmt"}}
	call := httpGetRule("fmt.Sprint({{ . }})")
	call.InstBaseRule = base
	lit := transportRule(&rule.InstLitField{Name: "Proxy", Value: "fmt.Sprint"})
	lit.InstBaseRule = base
	tests := []struct {
		name string
		r    rule.InstRule
	}{
		{"inject_hooks", &rule.InstFuncRule{InstBaseRule: base, Func: "F"}},
		{"inject_code", &rule.InstRawRule{InstBaseRule: base, Func: "F", Raw: `fmt.Println()`}},
		{"expand_directive", &rule.InstDirectiveRule{
			InstBaseRule: base, Directive: "otelc:test", Template: `fmt.Println()`,
		}},
		{"wrap_call", call},
		{"set_fields", lit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcDebug, "true")
			ip := newTestPhase()
			ip.parser = ast.NewAstParser()
			root, err := ip.parser.ParseSource(source)
			require.NoError(t, err)
			ip.compileArgs = []string{"-p", "example.com/p"}
			ip.diagnosticSource = "source.go"

			result, changes, err := ip.applyRulesCapturingDiffs(t.Context(), []rule.InstRule{tt.r}, root)

			require.NoError(t, err)
			require.False(t, result.needsGlobals)
			require.Empty(t, changes)
			require.Empty(t, ip.globalsContributors)
			want, err := ast.NewAstParser().ParseSource(source)
			require.NoError(t, err)
			require.Equal(t, renderFile(t, want), renderFile(t, root))

			data, err := os.ReadFile(filepath.Join(ip.debugArtifactDir(), "source.go.matches.jsonl"))
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(string(data), "\n"))
			var row struct {
				Reason  string `json:"reason"`
				Matched bool   `json:"matched"`
			}
			require.NoError(t, json.Unmarshal(data, &row))
			require.Equal(t, "ignored", row.Reason)
			require.False(t, row.Matched)
		})
	}
}

// A diagnostics write failure is a warning: debug output must never fail the
// build.
func TestInstrumentMatchDiagnosticsWriteFailure(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "true")
	var logs bytes.Buffer
	ip := &instrumentPhase{
		logger:           slog.New(slog.NewTextHandler(&logs, nil)),
		compileArgs:      []string{"-p", "example.com/p"},
		diagnosticSource: "source.go",
	}
	dir := ip.debugArtifactDir()
	require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o755))
	require.NoError(t, os.WriteFile(dir, nil, 0o600))

	ip.reportDecision(&rule.InstFuncRule{InstBaseRule: rule.InstBaseRule{Name: "candidate"}}, "ignored")
	require.Contains(t, logs.String(), "failed to write rule diagnostics")
}

// TestInstrumentMatchDiagnosticsOnlyInjectedBodies checks that an inject_code
// rule without func reports no_joinpoint when the only matching function body
// was injected by another rule.
func TestInstrumentMatchDiagnosticsOnlyInjectedBodies(t *testing.T) {
	t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
	t.Setenv(util.EnvOtelcDebug, "true")
	ip := newTestPhase()
	ip.parser = ast.NewAstParser()
	root, err := ip.parser.ParseSource("package p; func F() {}")
	require.NoError(t, err)
	injected, err := ast.NewAstParser().ParseSnippet("_ = func() error { return nil }")
	require.NoError(t, err)
	fn := root.Decls[0].(*dst.FuncDecl)
	fn.Body.List = append(fn.Body.List, injected...)

	ip.compileArgs = []string{"-p", "example.com/p"}
	ip.diagnosticSource = "source.go"
	r := &rule.InstRawRule{
		InstBaseRule: rule.InstBaseRule{Name: "candidate"},
		Kind:         rule.FuncKindLiteral,
		LastResult:   "error",
		Raw:          `println("injected")`,
	}
	_, _, applyErr := ip.applyRulesCapturingDiffs(t.Context(), []rule.InstRule{r}, root)
	require.NoError(t, applyErr)

	data, err := os.ReadFile(filepath.Join(ip.debugArtifactDir(), "source.go.matches.jsonl"))
	require.NoError(t, err)
	var row struct {
		Reason  string `json:"reason"`
		Matched bool   `json:"matched"`
	}
	require.NoError(t, json.Unmarshal(data, &row), "want exactly one decision, got:\n%s", data)
	require.Equal(t, "no_joinpoint", row.Reason)
	require.False(t, row.Matched)
}

func TestInstrumentMatchDiagnosticsStructPattern(t *testing.T) {
	t.Run("matched structs are recorded in instrument decisions", func(t *testing.T) {
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
		t.Setenv(util.EnvOtelcDebug, "true")
		ip, root := setupStructImplementsPhase(t, map[string]string{
			"types.go": `package lib

import "io"

var _ io.Closer = (*Conn)(nil)

type Conn struct{}
func (*Conn) Close() error { return nil }
type Plain struct{}
`,
		}, "types.go")
		ip.diagnosticSource = "types.go"
		r := &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{Name: "tag_closers"},
			Struct:       rule.StructSelector{Exported: new(true), Implements: "io.Closer"},
			NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
		}

		res, _, err := ip.applyRulesCapturingDiffs(t.Context(), []rule.InstRule{r}, root)
		require.NoError(t, err)
		require.True(t, res.modified)

		data, err := os.ReadFile(filepath.Join(ip.debugArtifactDir(), "types.go.matches.jsonl"))
		require.NoError(t, err)
		var row struct {
			Rule    string   `json:"rule"`
			Matched bool     `json:"matched"`
			Reason  string   `json:"reason"`
			Structs []string `json:"structs"`
		}
		require.NoError(t, json.Unmarshal(data, &row))
		require.Equal(t, "tag_closers", row.Rule)
		require.True(t, row.Matched)
		require.Empty(t, row.Reason)
		require.Equal(t, []string{"Conn"}, row.Structs)
	})

	t.Run("zero matching structs reports no_joinpoint without modifying file", func(t *testing.T) {
		t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
		t.Setenv(util.EnvOtelcDebug, "true")
		ip, root := setupStructImplementsPhase(t, map[string]string{
			"plain.go": `package lib

import "io"

var _ io.Closer
type Plain struct{}
`,
		}, "plain.go")
		ip.diagnosticSource = "plain.go"
		r := &rule.InstStructRule{
			InstBaseRule: rule.InstBaseRule{Name: "tag_closers"},
			Struct:       rule.StructSelector{Exported: new(true), Implements: "io.Closer"},
			NewField:     []*rule.InstStructField{{Name: "otelState", Type: "any", Accessors: true}},
		}

		res, _, err := ip.applyRulesCapturingDiffs(t.Context(), []rule.InstRule{r}, root)
		require.NoError(t, err)
		require.False(t, res.modified)

		data, err := os.ReadFile(filepath.Join(ip.debugArtifactDir(), "plain.go.matches.jsonl"))
		require.NoError(t, err)
		var row struct {
			Rule    string   `json:"rule"`
			Matched bool     `json:"matched"`
			Reason  string   `json:"reason"`
			Structs []string `json:"structs"`
		}
		require.NoError(t, json.Unmarshal(data, &row))
		require.Equal(t, "tag_closers", row.Rule)
		require.False(t, row.Matched)
		require.Equal(t, "no_joinpoint", row.Reason)
		require.Empty(t, row.Structs)
	})
}
