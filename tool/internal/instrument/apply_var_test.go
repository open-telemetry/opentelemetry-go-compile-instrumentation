// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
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
		Names:        []string{"x", "mu"},
		ResolvedVars: []rule.ResolvedVar{
			{Name: "x", Type: "otelcVarImp0"},
			{Name: "mu", Type: "otelcVarImp1.Mutex", Imports: map[string]string{"otelcVarImp1": "sync"}},
		},
	}

	err := ip.applyVarRules(t.Context(), []*rule.InstVarRule{r}, "pkg")
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(workDir, "otelc.vars.go"))
	require.NoError(t, err)
	src := string(got)

	assert.NotContains(t, src, `otelcVarImp0 "sync"`)
	assert.Contains(t, src, `otelcVarImp1 "sync"`)
	assert.Contains(t, src, "func otelcVar_x() *otelcVarImp0 { return &x }")
	assert.Contains(t, src, "func otelcVar_mu() *otelcVarImp1.Mutex { return &mu }")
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
