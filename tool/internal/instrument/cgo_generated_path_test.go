// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package instrument

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/internal/rule"
)

func TestGeneratedSourcePath(t *testing.T) {
	workDir := t.TempDir()
	cgoDir := t.TempDir()
	ip := newTestPhase()
	ip.workDir = workDir

	tests := []struct {
		name string
		args []string
		base string
		want string
	}{
		{
			name: "cgo source in a separate objdir",
			args: []string{
				"compile", "-o", filepath.Join(workDir, "b002.a"),
				"-trimpath", workDir + ">;" + cgoDir + ">",
				filepath.Join(cgoDir, "_cgo_gotypes.go"),
				filepath.Join(cgoDir, "native.cgo1.go"),
				filepath.Join(workDir, "_cgo_import.go"),
			},
			base: "native.cgo1.go",
			want: filepath.Join("..", filepath.Base(cgoDir), "native.cgo1.go"),
		},
		{
			name: "cgo source in the compile output directory (Go 1.27)",
			args: []string{
				"compile", "-o", filepath.Join(workDir, "_pkg_.a"),
				filepath.Join(workDir, "native.cgo1.go"),
			},
			base: "native.cgo1.go",
			want: "native.cgo1.go",
		},
		{
			name: "generated source missing from the command keeps its base name",
			args: []string{"compile", "-o", filepath.Join(workDir, "b002.a"), filepath.Join(cgoDir, "other.cgo1.go")},
			base: "native.cgo1.go",
			want: "native.cgo1.go",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ip.generatedSourcePath(tt.base, tt.args))
		})
	}
}

func TestResolveGeneratedSourcesPointsAtCompileArgument(t *testing.T) {
	workDir := t.TempDir()
	cgoDir := t.TempDir()
	source := filepath.Join(t.TempDir(), "native.go")
	rset := rule.NewInstRuleSet("example.com/cgoapp/native")
	rset.AddFuncRule(source, &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "trace_add"},
		Func:         "Add",
	})
	rset.CgoFileMap = map[string]string{source: "native.cgo1.go"}
	args := []string{
		"compile", "-p", "example.com/cgoapp/native",
		"-o", filepath.Join(workDir, "b002.a"),
		filepath.Join(cgoDir, "native.cgo1.go"),
	}
	ip := newTestPhase()
	ip.workDir = workDir

	resolved := ip.resolveGeneratedSources(rset, args)

	// The original set is not changed, and the resolved path is the file the
	// compiler is given.
	assert.Equal(t, "native.cgo1.go", rset.CgoFileMap[source])
	grouped, files := groupRules(ip.workDir, resolved)
	want := filepath.Join(cgoDir, "native.cgo1.go")
	assert.Equal(t, []string{want}, files)
	require.Len(t, grouped[want], 1)
	assert.Equal(t, "trace_add", grouped[want][0].GetName())
}

func TestMatchResolvesCgoSourceFromCompileArgs(t *testing.T) {
	workDir := t.TempDir()
	cgoDir := t.TempDir()
	source := filepath.Join(t.TempDir(), "native.go")
	rset := rule.NewInstRuleSet("example.com/cgoapp/native")
	rset.AddFuncRule(source, &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "trace_add"},
		Func:         "Add",
	})
	rset.CgoFileMap = map[string]string{source: "native.cgo1.go"}
	args := []string{
		"compile", "-p", "example.com/cgoapp/native",
		"-o", filepath.Join(workDir, "b002.a"),
		filepath.Join(cgoDir, "native.cgo1.go"),
	}
	ip := newTestPhase()
	ip.workDir = workDir

	matched := ip.match([]*rule.InstRuleSet{rset}, args)

	require.NotNil(t, matched)
	assert.Equal(t, filepath.Join("..", filepath.Base(cgoDir), "native.cgo1.go"), matched.CgoFileMap[source])
}
