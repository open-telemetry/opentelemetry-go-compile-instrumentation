// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
)

func TestParseLinknameComment(t *testing.T) {
	tests := []struct {
		name string
		line string
		want *linknameDirective
	}{
		{
			name: "standard two-arg directive",
			line: "//go:linkname localFn example.com/pkg.Target",
			want: &linknameDirective{
				localName: "localFn",
				target:    linknameTarget{pkg: "example.com/pkg", sym: "Target"},
			},
		},
		{
			name: "tab separator and escaped dotted path element",
			line: "//go:linkname\tlocalFn\texample.com/nats%2ego.Target",
			want: &linknameDirective{
				localName: "localFn",
				target:    linknameTarget{pkg: "example.com/nats.go", sym: "Target"},
			},
		},
		{
			name: "one-arg export skipped",
			line: "//go:linkname exportedOnly",
		},
		{
			name: "raw linker symbol without package skipped",
			line: "//go:linkname glsGet __otelc_test_gls_get",
		},
		{
			name: "pointer method linkname skipped",
			line: "//go:linkname callDo example.com/pkg.(*Client).Do",
		},
		{
			name: "value method linkname skipped",
			line: "//go:linkname callDo example.com/pkg.Client.Do",
		},
		{
			name: "generic instantiation skipped",
			line: "//go:linkname callGen example.com/pkg.Generic[int]",
		},
		{
			name: "comment with leading space is prose",
			line: "// go:linkname localFn example.com/pkg.Target",
		},
		{
			name: "init target skipped",
			line: "//go:linkname initAlias example.com/pkg.init",
		},
		{
			name: "unsafe target skipped",
			line: "//go:linkname sizeOf unsafe.Sizeof",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseLinknameComment(tt.line)
			if tt.want == nil {
				assert.False(t, ok)
				return
			}
			require.True(t, ok)
			assert.Equal(t, *tt.want, got)
		})
	}
}

type linknameFixture struct {
	modDir   string
	rulesDir string
}

func setupLinknameFixture(t *testing.T) linknameFixture {
	t.Helper()

	modDir := t.TempDir()
	writeFile(t, filepath.Join(modDir, "go.mod"), "module example.com/linktest\n\ngo 1.25.0\n")

	writeFile(t, filepath.Join(modDir, "app", "app.go"), `package app

type LocalState struct {
	ID int
}

func Use() {}

func unexportedTarget(s *LocalState) int {
	return s.ID
}
`)

	writeFile(t, filepath.Join(modDir, "app", "app_test.go"), `package app

import "testing"

type internalTestHelper struct {
	Code int
}

func TestDummy(t *testing.T) {}
`)

	writeFile(t, filepath.Join(modDir, "app", "app_ext_test.go"), `package app_test

import "testing"

func TestExtDummy(t *testing.T) {}
`)

	writeFile(t, filepath.Join(modDir, "cmd", "main.go"), `package main

type mainHelper struct {
	Label string
}

func mainTarget(m mainHelper) string {
	return m.Label
}

func main() {}
`)

	writeFile(t, filepath.Join(modDir, "hooks", "hooks.go"), `package hooks

import (
	"context"
	"io"
	"net/http"
)

const ConstVal = 1

type GenericBox[T any] struct {
	V T
}

type Config struct {
	Name string
}

var SharedVar int

var HookVarFunc = func(int) {}

func HookBasic(ctx context.Context, r *http.Request) error {
	return nil
}

func HookConfig(c Config) {}

func HookVariadic(args ...any) {}

func HookReader(r io.Reader) {}

func HookFunc() {}

func HookWithBody(p *int) {
	*p = 42
}

//go:noescape
func AsmSafe(p *int)

func AsmUnmarked(p *int)
`)
	// Declare an assembly companion file so go/packages treats bodyless stubs as valid assembly declarations.
	writeFile(t, filepath.Join(modDir, "hooks", "asm.s"), "// assembly stubs for test\n")

	writeFile(t, filepath.Join(modDir, "hooks.v2", "hooks.go"), `package hooksv2

func DottedHook(v int) int {
	return v + 1
}
`)

	rulesDir := filepath.Join(modDir, "rules")
	require.NoError(t, os.MkdirAll(rulesDir, 0o755))

	return linknameFixture{modDir: modDir, rulesDir: rulesDir}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func runLinknameCheck(t *testing.T, f linknameFixture, fileNames []string, buildTags ...string) error {
	t.Helper()

	rs := rule.NewInstRuleSet("example.com/linktest/app")
	rs.PackageName = "app"
	for _, name := range fileNames {
		rs.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "rule_" + name, Target: rule.NewTarget("**")},
			File:         name,
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
	}

	flags := []string{"-C", f.modDir}
	if len(buildTags) > 0 {
		flags = append(flags, "-tags", buildTags[0])
	}
	sp := &setupPhase{
		logger:     slog.New(slog.DiscardHandler),
		buildFlags: flags,
	}
	return sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{rs}, nil)
}

func TestValidateAddFileLinknames(t *testing.T) {
	tests := []struct {
		name     string
		files    map[string]string
		order    []string
		buildTag string
		wantErr  string
	}{
		{
			name: "matching signatures vars aliases dotted paths and ignored helpers",
			files: map[string]string{
				"types.go": `//go:build ignore

package ignored

import "example.com/linktest/hooks"

type CfgAlias = hooks.Config
`,
				"bridge.go": `//go:build ignore

package ignored

import (
	"context"
	"fmt"
	stdhttp "net/http"
	"time"
	_ "unsafe"
)

func helperReferencingInjectedField(s *LocalState) {
	fmt.Println(s.__otelc_injected_only)
}

func (s *LocalState) helperMethodOnHostType() int {
	return s.__otelc_injected_only
}

var helperInferred = helperReferencingInjectedField

//go:linkname stdlibNow time.Now
func stdlibNow() time.Time

//go:linkname oneArgExport
//go:linkname rawSymbolFn __otelc_raw_sym
func oneArgExport()
func rawSymbolFn()

//go:linkname pushStub example.com/linktest/hooks.Placeholder
func pushStub() {}

//go:linkname callBasic example.com/linktest/hooks.HookBasic
func callBasic(c context.Context, request *stdhttp.Request) error

//go:linkname callDotted example.com/linktest/hooks%2ev2.DottedHook
func callDotted(n int) int

//go:linkname linkVar example.com/linktest/hooks.SharedVar
var linkVar int

//go:linkname callAsm example.com/linktest/hooks.AsmSafe
//go:noescape
func callAsm(ptr *int)

//go:linkname useSharedCfg example.com/linktest/hooks.HookConfig
func useSharedCfg(c CfgAlias)

//go:linkname callSamePkg example.com/linktest/app.unexportedTarget
func callSamePkg(s *LocalState) int
`,
			},
			order: []string{"types.go", "bridge.go"},
		},
		{
			name: "unresolved type in signature surfaces type error",
			files: map[string]string{
				"unresolved.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname badType example.com/linktest/hooks.HookConfig
func badType(c struct{ Bad UndefinedCfg })
`,
			},
			wantErr: "type-checking //go:linkname declaration badType",
		},
		{
			name: "mismatching parameter type",
			files: map[string]string{
				"bad_param.go": `//go:build ignore

package ignored

import (
	"context"
	_ "unsafe"
)

//go:linkname badBasic example.com/linktest/hooks.HookBasic
func badBasic(ctx context.Context, r string) error
`,
			},
			wantErr: "signature mismatch",
		},
		{
			name: "mismatching return list",
			files: map[string]string{
				"bad_ret.go": `//go:build ignore

package ignored

import (
	"context"
	"net/http"
	_ "unsafe"
)

//go:linkname badBasic example.com/linktest/hooks.HookBasic
func badBasic(ctx context.Context, r *http.Request)
`,
			},
			wantErr: "signature mismatch",
		},
		{
			name: "variadic vs slice ABI mismatch",
			files: map[string]string{
				"bad_variadic.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname badVar example.com/linktest/hooks.HookVariadic
func badVar(args []any)
`,
			},
			wantErr: "signature mismatch",
		},
		{
			name: "empty vs non-empty interface mismatch",
			files: map[string]string{
				"bad_iface.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname badReader example.com/linktest/hooks.HookReader
func badReader(r any)
`,
			},
			wantErr: "signature mismatch",
		},
		{
			name: "func declaration targeting var",
			files: map[string]string{
				"func_vs_var.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callVar example.com/linktest/hooks.HookVarFunc
func callVar(v int)
`,
			},
			wantErr: "declares a func, but example.com/linktest/hooks.HookVarFunc is a var",
		},
		{
			name: "var declaration targeting func",
			files: map[string]string{
				"var_vs_func.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname hookFn example.com/linktest/hooks.HookFunc
var hookFn func()
`,
			},
			wantErr: "declares a var, but example.com/linktest/hooks.HookFunc is a func",
		},
		{
			name: "missing target symbol",
			files: map[string]string{
				"missing_sym.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname missingFn example.com/linktest/hooks.DoesNotExist
func missingFn()
`,
			},
			wantErr: `target symbol "DoesNotExist" not found`,
		},
		{
			name: "missing target package",
			files: map[string]string{
				"missing_pkg.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname missingPkgFn example.com/linktest/nonexistent.Fn
func missingPkgFn()
`,
			},
			wantErr: `loading //go:linkname missingPkgFn target package "example.com/linktest/nonexistent"`,
		},
		{
			name: "go:noescape targeting Go-bodied function fails",
			files: map[string]string{
				"noescape_body.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname withBody example.com/linktest/hooks.HookWithBody
//go:noescape
func withBody(p *int)
`,
			},
			wantErr: "which has a body",
		},
		{
			name: "go:noescape targeting unmarked asm decl fails",
			files: map[string]string{
				"noescape_unmarked.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname unmarked example.com/linktest/hooks.AsmUnmarked
//go:noescape
func unmarked(p *int)
`,
			},
			wantErr: "requires matching //go:noescape",
		},
		{
			name: "build-tag-excluded add_file is skipped",
			files: map[string]string{
				"tagged.go": `//go:build ignore && custom_linkname_tag

package ignored

import _ "unsafe"

//go:linkname badTagged example.com/linktest/hooks.HookBasic
func badTagged(wrong int)
`,
			},
		},
		{
			name: "build-tag-enabled add_file is validated",
			files: map[string]string{
				"tagged_active.go": `//go:build ignore && custom_linkname_tag

package ignored

import _ "unsafe"

//go:linkname badTagged example.com/linktest/hooks.HookBasic
func badTagged(wrong int)
`,
			},
			buildTag: "custom_linkname_tag",
			wantErr:  "signature mismatch",
		},
		{
			name: "func declaration inside function body comment is ignored and empty file skips",
			files: map[string]string{
				"body_comment.go": `//go:build ignore

package ignored

func unrelated() {
	//go:linkname hidden example.com/linktest/hooks.DoesNotExist
	_ = 1
}
`,
			},
		},
		{
			name: "const target rejected with target kind description",
			files: map[string]string{
				"const_target.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname c example.com/linktest/hooks.ConstVal
var c int
`,
			},
			wantErr: "is a const",
		},
		{
			name: "type target rejected with target kind description",
			files: map[string]string{
				"type_target.go": `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname fn example.com/linktest/hooks.Config
func fn()
`,
			},
			wantErr: "is a type",
		},
		{
			name: "deferred excluded sibling file and invalid composite types",
			files: map[string]string{
				"excluded_sibling.go": `//go:build ignore && never_enabled_tag

package ignored

type ShouldNotLoad UndefinedSibling
`,
				"const_and_composite.go": `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

const localConst = 1

//go:linkname badComposite example.com/linktest/hooks.HookConfig
func badComposite(
	p *[localConst]chan map[string]interface {
		M([]hooks.GenericBox[MissingGenericArg])
		MissingEmbeddedIface
	},
)
`,
			},
			order:   []string{"excluded_sibling.go", "const_and_composite.go"},
			wantErr: "type-checking //go:linkname declaration badComposite",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := setupLinknameFixture(t)
			names := tt.order
			if len(names) == 0 {
				for name := range tt.files {
					names = append(names, name)
				}
			}
			for name, content := range tt.files {
				writeFile(t, filepath.Join(f.rulesDir, name), content)
			}

			var tags []string
			if tt.buildTag != "" {
				tags = []string{tt.buildTag}
			}
			err := runLinknameCheck(t, f, names, tags...)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidateAddFileLinknames_HostVariants(t *testing.T) {
	t.Run("main package host and target", func(t *testing.T) {
		f := setupLinknameFixture(t)
		writeFile(t, filepath.Join(f.rulesDir, "main_bridge.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callMainFn main.mainTarget
func callMainFn(m mainHelper) string
`)
		rs := rule.NewInstRuleSet(mainPackagePath)
		rs.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "main_rule", Target: rule.NewTarget("main")},
			File:         "main_bridge.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		allPkgs := []*packages.Package{{Name: mainPackagePath, PkgPath: "example.com/linktest/cmd"}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{rs}, allPkgs))
	})

	t.Run("command-line-arguments file target", func(t *testing.T) {
		f := setupLinknameFixture(t)
		singleFile := filepath.Join(f.modDir, "standalone.go")
		writeFile(t, singleFile, `package main

type soloHelper struct {
	N int
}

func soloTarget(h soloHelper) int { return h.N }
func main() {}
`)
		writeFile(t, filepath.Join(f.rulesDir, "solo_bridge.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callSolo main.soloTarget
func callSolo(h soloHelper) int
`)
		rs := rule.NewInstRuleSet(pkgload.CommandLineArgumentsPackage)
		rs.PackageName = mainPackagePath
		rs.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "solo_rule", Target: rule.NewTarget("main")},
			File:         "solo_bridge.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		allPkgs := []*packages.Package{{
			Name:    mainPackagePath,
			PkgPath: pkgload.CommandLineArgumentsPackage,
			GoFiles: []string{singleFile},
		}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{rs}, allPkgs))
	})

	t.Run("internal and external test hosts with duplicate rules", func(t *testing.T) {
		f := setupLinknameFixture(t)
		writeFile(t, filepath.Join(f.rulesDir, "internal_test_bridge.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callCfg example.com/linktest/hooks.HookConfig
func callCfg(c struct{ _ internalTestHelper })
`)
		writeFile(t, filepath.Join(f.rulesDir, "ext_test_bridge.go"), `//go:build ignore

package ignored

import (
	"example.com/linktest/hooks"
	_ "unsafe"
)

//go:linkname callExt example.com/linktest/hooks.HookConfig
func callExt(c hooks.Config)
`)
		intRS := rule.NewInstRuleSet("example.com/linktest/app")
		intRS.IsTest = true
		frInt := &rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "internal_test_bridge.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		}
		intRS.AddFileRule(frInt)
		intRS.AddFileRule(frInt)

		extRS := rule.NewInstRuleSet("example.com/linktest/app_test")
		extRS.IsTest = true
		extRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "ext_test_rule", Target: rule.NewTarget("**")},
			File:         "ext_test_bridge.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{intRS, extRS}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "signature mismatch")
	})

	t.Run("importer Import delegates and errors cleanly on missing pkg", func(t *testing.T) {
		imp := linknameImporterFunc(map[string]*packages.Package{})
		pkg, err := imp.Import("unsafe")
		require.NoError(t, err)
		assert.NotNil(t, pkg)
		_, err = imp.Import("example.com/not/loaded")
		require.Error(t, err)
	})
}
