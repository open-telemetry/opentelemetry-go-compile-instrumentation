// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	goast "go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/rule"
)

func TestApplyVarRules_SuccessAndDeduplication(t *testing.T) {
	workDir := t.TempDir()
	ip := &instrumentPhase{
		logger:  slog.New(slog.DiscardHandler),
		workDir: workDir,
	}

	r1 := &rule.InstVarRule{
		InstBaseRule: rule.InstBaseRule{Name: "expose_first"},
		Names:        []string{"defaultClient", "mu"},
		ResolvedVars: []rule.ResolvedVar{
			{Name: "defaultClient", Type: "*Client"},
			{Name: "mu", Type: "otelcVarImp0.Mutex", Imports: map[string]string{"otelcVarImp0": "sync"}},
		},
	}
	r2 := &rule.InstVarRule{
		InstBaseRule: rule.InstBaseRule{Name: "expose_second"},
		Names:        []string{"mu", "timeout"},
		ResolvedVars: []rule.ResolvedVar{
			{Name: "mu", Type: "otelcVarImp0.Mutex", Imports: map[string]string{"otelcVarImp0": "sync"}},
			{Name: "timeout", Type: "otelcVarImp0.Duration", Imports: map[string]string{"otelcVarImp0": "time"}},
		},
	}

	err := ip.applyVarRules(t.Context(), []*rule.InstVarRule{r1, r2}, "http")
	require.NoError(t, err)

	outPath := filepath.Join(workDir, "otelc.vars.go")
	require.FileExists(t, outPath)
	assert.Contains(t, ip.compileArgs, outPath)

	got, err := os.ReadFile(outPath)
	require.NoError(t, err)
	src := string(got)

	assert.Contains(t, src, "package http")
	assert.Contains(t, src, `otelcVarImp0 "sync"`)
	assert.Contains(t, src, `otelcVarImp1 "time"`)
	assert.Contains(t, src, `_ "unsafe"`)
	assert.Contains(
		t,
		src,
		"//go:linkname otelcVar_defaultClient\nfunc otelcVar_defaultClient() **Client { return &defaultClient }",
	)
	assert.Contains(
		t,
		src,
		"//go:linkname otelcVar_mu\nfunc otelcVar_mu() *otelcVarImp0.Mutex { return &mu }",
	)
	assert.Contains(
		t,
		src,
		"//go:linkname otelcVar_timeout\nfunc otelcVar_timeout() *otelcVarImp1.Duration { return &timeout }",
	)
	assert.Equal(t, 1, strings.Count(src, "func otelcVar_mu()"))
}

func TestApplyVarRules_UnsafePointerNoDuplicateImport(t *testing.T) {
	workDir := t.TempDir()
	ip := &instrumentPhase{
		logger:  slog.New(slog.DiscardHandler),
		workDir: workDir,
	}

	r := &rule.InstVarRule{
		InstBaseRule: rule.InstBaseRule{Name: "expose_ptr"},
		Names:        []string{"ptr"},
		ResolvedVars: []rule.ResolvedVar{
			{Name: "ptr", Type: "otelcVarImp0.Pointer", Imports: map[string]string{"otelcVarImp0": "unsafe"}},
		},
	}

	err := ip.applyVarRules(t.Context(), []*rule.InstVarRule{r}, "target")
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(workDir, "otelc.vars.go"))
	require.NoError(t, err)
	src := string(got)

	assert.Contains(t, src, `otelcVarImp0 "unsafe"`)
	assert.NotContains(t, src, `_ "unsafe"`)
	assert.Contains(t, src, "func otelcVar_ptr() *otelcVarImp0.Pointer")
}

func TestApplyVarRules_AvoidsTypeNameImportAliasShadowing(t *testing.T) {
	workDir := t.TempDir()
	ip := &instrumentPhase{
		logger:  slog.New(slog.DiscardHandler),
		workDir: workDir,
	}

	r := &rule.InstVarRule{
		InstBaseRule: rule.InstBaseRule{Name: "expose_shadow"},
		Names:        []string{"x", "mu", "d"},
		ResolvedVars: []rule.ResolvedVar{
			{Name: "x", Type: "PublicAlias"},
			{Name: "mu", Type: "otelcVarImp1.Mutex", Imports: map[string]string{"otelcVarImp1": "sync"}},
			{Name: "d", Type: "otelcVarImp2.Duration", Imports: map[string]string{"otelcVarImp2": "time"}},
		},
	}

	err := ip.applyVarRules(t.Context(), []*rule.InstVarRule{r}, "pkg")
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(workDir, "otelc.vars.go"))
	require.NoError(t, err)
	src := string(got)

	assert.NotContains(t, src, `otelcVarImp0`)
	assert.Contains(t, src, `otelcVarImp1 "sync"`)
	assert.Contains(t, src, `otelcVarImp2 "time"`)
	assert.Contains(t, src, "func otelcVar_x() *PublicAlias { return &x }")
	assert.Contains(t, src, "func otelcVar_mu() *otelcVarImp1.Mutex { return &mu }")
	assert.Contains(t, src, "func otelcVar_d() *otelcVarImp2.Duration { return &d }")

	pkgSrc := `package pkg

import (
	"sync"
	"time"
)

type otelcVarImp0 int
type PublicAlias = otelcVarImp0

var (
	x  PublicAlias
	mu sync.Mutex
	d  time.Duration
)
`
	fset := token.NewFileSet()
	f1, err := parser.ParseFile(fset, "pkg.go", pkgSrc, 0)
	require.NoError(t, err)
	f2, err := parser.ParseFile(fset, "otelc.vars.go", src, 0)
	require.NoError(t, err)
	conf := types.Config{Importer: importer.Default()}
	_, err = conf.Check("example.com/pkg", fset, []*goast.File{f1, f2}, nil)
	require.NoError(t, err)
}

func TestApplyVarRules_FuncParamNameNotTreatedAsAvoidedType(t *testing.T) {
	t.Run("collectTypeAvoidNames ignores func parameter names", func(t *testing.T) {
		typeExpr, err := parseGoTypeExpression("func(otelcVarImp0 otelcVarImp0.Mutex)")
		require.NoError(t, err)

		avoid := make(map[string]bool)
		collectTypeAvoidNames(typeExpr, map[string]string{"otelcVarImp0": "sync"}, avoid)
		assert.False(t, avoid["otelcVarImp0"])
	})

	t.Run("applyVarRules keeps otelcVarImp0 alias for var f func(otelcVarImp0 sync.Mutex)", func(t *testing.T) {
		workDir := t.TempDir()
		ip := &instrumentPhase{
			logger:  slog.New(slog.DiscardHandler),
			workDir: workDir,
		}
		r := &rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_fn"},
			Names:        []string{"f"},
			ResolvedVars: []rule.ResolvedVar{
				{
					Name:    "f",
					Type:    "func(otelcVarImp0 otelcVarImp0.Mutex)",
					Imports: map[string]string{"otelcVarImp0": "sync"},
				},
			},
		}

		require.NoError(t, ip.applyVarRules(t.Context(), []*rule.InstVarRule{r}, "pkg"))

		got, err := os.ReadFile(filepath.Join(workDir, "otelc.vars.go"))
		require.NoError(t, err)
		src := string(got)
		assert.Contains(t, src, `otelcVarImp0 "sync"`)
		assert.Contains(t, src, "func otelcVar_f() *func(otelcVarImp0 otelcVarImp0.Mutex) { return &f }")
	})
}

func TestApplyVarRules_Errors(t *testing.T) {
	t.Run("missing package name", func(t *testing.T) {
		ip := &instrumentPhase{logger: slog.New(slog.DiscardHandler), workDir: t.TempDir()}
		r := &rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_x"},
			Names:        []string{"x"},
			ResolvedVars: []rule.ResolvedVar{{Name: "x", Type: "int"}},
		}
		err := ip.applyVarRules(t.Context(), []*rule.InstVarRule{r}, "")
		require.ErrorContains(t, err, "cannot resolve the package name")
	})

	t.Run("missing resolved vars", func(t *testing.T) {
		ip := &instrumentPhase{logger: slog.New(slog.DiscardHandler), workDir: t.TempDir()}
		r := &rule.InstVarRule{
			InstBaseRule: rule.InstBaseRule{Name: "expose_x"},
			Names:        []string{"x"},
		}
		err := ip.applyVarRules(t.Context(), []*rule.InstVarRule{r}, "target")
		require.ErrorContains(t, err, "has no resolved variables")
	})
}
