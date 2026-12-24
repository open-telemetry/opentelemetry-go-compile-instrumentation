// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"context"
	goast "go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"go.opentelemetry.io/otelc/tool/ex"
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

import "time"

type soloHelper struct {
	N int
}

func soloTarget(h soloHelper) int { return h.N }
func soloTimeTarget(t time.Time) int { return t.Second() }
func main() { _ = time.Now() }
`)
		writeFile(t, filepath.Join(f.rulesDir, "solo_bridge.go"), `//go:build ignore

package ignored

import (
	"time"
	_ "unsafe"
)

//go:linkname callSolo main.soloTarget
func callSolo(h soloHelper) int

//go:linkname callSoloTime main.soloTimeTarget
func callSoloTime(t time.Time) int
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

		// Verify a real mismatch on an imported named type still fails cleanly.
		writeFile(t, filepath.Join(f.rulesDir, "solo_bridge.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callSoloTime main.soloTimeTarget
func callSoloTime(t string) int
`)
		err := sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{rs}, allPkgs)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "signature mismatch")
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

	t.Run("internal and external test hosts share type universe with target packages", func(t *testing.T) {
		f := setupLinknameFixture(t)
		writeFile(t, filepath.Join(f.modDir, "app", "app_ext_test.go"), `package app_test

import (
	"testing"

	"example.com/linktest/hooks"
)

type extConfig = hooks.Config

func TestExtDummy(t *testing.T) {}
`)
		writeFile(t, filepath.Join(f.rulesDir, "internal_same_pkg_bridge.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callLocal example.com/linktest/app.unexportedTarget
func callLocal(s *LocalState) int
`)
		writeFile(t, filepath.Join(f.rulesDir, "ext_alias_bridge.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callExtAlias example.com/linktest/hooks.HookConfig
func callExtAlias(c extConfig)
`)
		intRS := rule.NewInstRuleSet("example.com/linktest/app")
		intRS.IsTest = true
		intRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "int_same_pkg", Target: rule.NewTarget("**")},
			File:         "internal_same_pkg_bridge.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		extRS := rule.NewInstRuleSet("example.com/linktest/app_test")
		extRS.IsTest = true
		extRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "ext_alias_rule", Target: rule.NewTarget("**")},
			File:         "ext_alias_bridge.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{intRS, extRS}, nil))
	})

	t.Run("external test host sees export_test declarations and test vars", func(t *testing.T) {
		f := setupLinknameFixture(t)
		writeFile(t, filepath.Join(f.modDir, "hooks", "bytes_hook.go"), `package hooks

func HookBytes(b [4]byte) {}
`)
		writeFile(t, filepath.Join(f.modDir, "app", "export_test.go"), `package app

import "example.com/linktest/hooks"

type TestConfig = hooks.Config

var testData = [4]byte{}

type TestArg = [len(testData)]byte

func (*LocalState) testOnlyMethod() {}
`)
		writeFile(t, filepath.Join(f.modDir, "app", "app_ext_test.go"), `package app_test

import (
	"testing"

	"example.com/linktest/app"
)

type extConfig = app.TestConfig

var extData = [4]byte{}

type extArg = [len(extData)]byte

func TestExtDummy(t *testing.T) {}
`)
		writeFile(t, filepath.Join(f.rulesDir, "ext_export_bridge.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callExtExport example.com/linktest/hooks.HookConfig
func callExtExport(c extConfig)

//go:linkname callExtBytes example.com/linktest/hooks.HookBytes
func callExtBytes(b extArg)
`)
		extRS := rule.NewInstRuleSet("example.com/linktest/app_test")
		extRS.IsTest = true
		extRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "ext_export_rule", Target: rule.NewTarget("**")},
			File:         "ext_export_bridge.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})

		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{extRS}, nil))

		// Also verify internal test host using inferred-type var dependency (TestArg).
		writeFile(t, filepath.Join(f.rulesDir, "int_bytes_bridge.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callIntBytes example.com/linktest/hooks.HookBytes
func callIntBytes(b TestArg)
`)
		intRS := rule.NewInstRuleSet("example.com/linktest/app")
		intRS.IsTest = true
		intRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Name: "int_bytes_rule", Target: rule.NewTarget("**")},
			File:         "int_bytes_bridge.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		require.NoError(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{intRS}, nil))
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

func TestValidateAddFileLinknames_EdgeAndErrorPaths(t *testing.T) {
	t.Run("collection filters, deferred siblings, and build/parse errors", func(t *testing.T) {
		f := setupLinknameFixture(t)
		sp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}

		// Non-matching candidate host + missing rules + blank identifier declarations.
		writeFile(t, filepath.Join(f.rulesDir, "ignored_sibling.go"), `//go:build windows

package ignored

var siblingIgnored int
`)
		writeFile(t, filepath.Join(f.rulesDir, "blank_decl.go"), `//go:build ignore

package ignored

import _ "unsafe"

type Box[T any] struct{ V T }

const ignoredConst = 1

var (
	typedWithVal int = 1
	_            int
)

//go:linkname _ example.com/linktest/hooks.HookTarget
func _() {
	//go:linkname insideBody example.com/linktest/hooks.HookTarget
}

//go:linkname validBlankSibling example.com/linktest/hooks.HookTarget
func validBlankSibling(x int) string
`)
		// 1. Candidate missing source file.
		missingRS := rule.NewInstRuleSet("example.com/linktest/app")
		missingRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "does_not_exist.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		require.Error(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{nil, missingRS}, nil))

		// 2. Linkname file with invalid //go:build constraint.
		writeFile(t, filepath.Join(f.rulesDir, "bad_constraint.go"), `//go:build (broken

package ignored

//go:linkname callBad example.com/linktest/hooks.HookTarget
func callBad(x int) string
`)
		badConstrRS := rule.NewInstRuleSet("example.com/linktest/app")
		badConstrRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "bad_constraint.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		require.Error(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{badConstrRS}, nil))

		// 3. Linkname file with Go syntax error.
		writeFile(t, filepath.Join(f.rulesDir, "bad_syntax.go"), `package ignored

//go:linkname callSyntax example.com/linktest/hooks.HookTarget
func callSyntax(
`)
		badSyntaxRS := rule.NewInstRuleSet("example.com/linktest/app")
		badSyntaxRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "bad_syntax.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		require.Error(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{badSyntaxRS}, nil))

		// 4. Deferred sibling with bad build constraint & bad syntax on a host that has linknames.
		writeFile(t, filepath.Join(f.rulesDir, "bad_sibling_constr.go"), "//go:build (broken\n\npackage ignored\n")
		writeFile(t, filepath.Join(f.rulesDir, "bad_sibling_syntax.go"), "package ignored\nfunc broken(\n")
		hostRS := rule.NewInstRuleSet("example.com/linktest/app")
		hostRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "blank_decl.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		hostRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "bad_sibling_constr.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		require.Error(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hostRS}, nil))

		hostRS2 := rule.NewInstRuleSet("example.com/linktest/app")
		hostRS2.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "blank_decl.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		hostRS2.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "bad_sibling_syntax.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		require.Error(t, sp.validateAddFileLinknames(t.Context(), []*rule.InstRuleSet{hostRS2}, nil))

		// 5. Valid bundle with empty first PackageName, non-empty second, ignored sibling, and non-linkname second host.
		otherHostRS := rule.NewInstRuleSet("example.com/linktest/hooks")
		otherHostRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "ignored_sibling.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		validRS := rule.NewInstRuleSet("example.com/linktest/app")
		validRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "ignored_sibling.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		validRS.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "blank_decl.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		validRS2 := rule.NewInstRuleSet("example.com/linktest/app")
		validRS2.PackageName = "app"
		validRS2.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "valid_extra.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		writeFile(t, filepath.Join(f.rulesDir, "valid_extra.go"), "package ignored\nvar typedWithInit = 42\n")
		bundles, err := sp.collectLinknameBundles([]*rule.InstRuleSet{otherHostRS, validRS, validRS2})
		require.NoError(t, err)
		require.Len(t, bundles, 1)
		assert.Equal(t, "app", bundles[0].pkgName)
	})

	t.Run("containsInvalidType embedded interface, named type arg, and helpers", func(t *testing.T) {
		fset := token.NewFileSet()
		src := `package p
type BadIface interface { UnknownEmbedded }
type Box[T any] struct{ V T }
var badGeneric Box[UnknownArg]
func okFunc()
`
		parsed, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
		require.NoError(t, err)
		bundle := &linknameHostBundle{
			host:   linknameHostKey{importPath: "example.com/p"},
			fset:   fset,
			files:  []*goast.File{parsed},
			checks: []*linknameCheck{{ruleName: "r", sourceFile: "p.go", line: 4}},
		}
		assert.Equal(t, mainPackagePath, resolveBundlePkgName(bundle, nil))
		bundle.pkgName = "custompkg"
		assert.Equal(t, "custompkg", resolveBundlePkgName(bundle, nil))

		// Populate scope helper covers non-nil pkg scope.
		hostPkgType := types.NewPackage("example.com/p", "p")
		hostPkgType.Scope().Insert(types.NewVar(token.NoPos, hostPkgType, "HostExport", types.Typ[types.Int]))
		synth := types.NewPackage("example.com/p", "p")
		populateScopeFromHostPkg(synth, &packages.Package{Types: hostPkgType})
		assert.NotNil(t, synth.Scope().Lookup("HostExport"))
		populateScopeFromHostPkg(synth, nil)

		// Verify containsInvalidType covers embedded interfaces & generic type args.
		badEmbedded := types.NewInterfaceType(nil, []types.Type{types.Typ[types.Invalid]})
		badEmbedded.Complete()
		assert.True(t, containsInvalidType(badEmbedded, make(map[types.Type]bool)))
		genericParam := types.NewTypeParam(
			types.NewTypeName(token.NoPos, nil, "T", nil),
			types.Universe.Lookup("any").Type(),
		)
		genericNamed := types.NewNamed(
			types.NewTypeName(token.NoPos, synth, "GenericBox", nil),
			types.Typ[types.Int],
			nil,
		)
		genericNamed.SetTypeParams([]*types.TypeParam{genericParam})
		inst, err := types.Instantiate(nil, genericNamed, []types.Type{types.Typ[types.Invalid]}, false)
		require.NoError(t, err)
		assert.True(t, containsInvalidType(inst, make(map[types.Type]bool)))

		// Verify pickCheckError fallback paths and checkNoescapeCompatibility / missing target package.
		require.NoError(t, pickCheckError(fset, nil, &linknameCheck{sourceFile: "p.go", line: 1}))
		otherErr := pickCheckError(fset, []error{
			types.Error{Fset: fset, Pos: parsed.Pos(), Msg: "same file different line"},
		}, &linknameCheck{sourceFile: "p.go", line: 999})
		require.Error(t, otherErr)
		fallbackErr := pickCheckError(
			fset,
			[]error{ex.New("plain error")},
			&linknameCheck{sourceFile: "other.go", line: 1},
		)
		require.Error(t, fallbackErr)

		// validateBundleLinknames hits unresolved-type error when checker produces an error.
		var declIdent *goast.Ident
		for _, d := range parsed.Decls {
			if gd, ok := d.(*goast.GenDecl); ok && gd.Tok == token.VAR {
				declIdent = gd.Specs[0].(*goast.ValueSpec).Names[0]
			}
		}
		bundle.checks = []*linknameCheck{{
			ruleName:   "bad_rule",
			localName:  "badGeneric",
			sourceFile: "p.go",
			line:       1,
			declIdent:  declIdent,
		}}
		err = validateBundleLinknames(bundle, &linknameLoadedPackages{
			byPath:   map[string]*packages.Package{},
			hostPkgs: map[linknameHostKey]*packages.Package{},
		}, types.NewContext(), nil)
		require.Error(t, err)

		// checkTargetMatch when target pkg is missing in byPath.
		err = checkTargetMatch(
			&linknameCheck{
				ruleName:   "r",
				localName:  "fn",
				sourceFile: "p.go",
				line:       1,
				target:     linknameTarget{pkg: "example.com/missing", sym: "Fn"},
			},
			nil,
			map[string]*packages.Package{},
			nil,
			linknameConsumerScope{},
		)
		require.ErrorContains(t, err, "could not be loaded")

		// checkNoescapeCompatibility when extPkg has no matching top-level FuncDecl.
		require.NoError(t, checkNoescapeCompatibility(
			&linknameCheck{
				ruleName:   "r",
				localName:  "fn",
				sourceFile: "p.go",
				line:       1,
				target:     linknameTarget{pkg: "example.com/p", sym: "MissingFunc"},
			},
			&packages.Package{Syntax: []*goast.File{parsed}},
		))
		assert.Equal(t, "symbol", describeTargetKind(nil))
	})

	t.Run("package load failure, test fallback, and cmdline resolution paths", func(t *testing.T) {
		f := setupLinknameFixture(t)
		cancelledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		spBadFlag := &setupPhase{
			logger:     slog.New(slog.DiscardHandler),
			buildFlags: []string{"-not-a-valid-go-build-flag"},
		}
		writeFile(t, filepath.Join(f.rulesDir, "load_err.go"), `//go:build ignore

package ignored

import _ "unsafe"

//go:linkname callTarget example.com/linktest/hooks.HookTarget
func callTarget(x int) string
`)
		rs := rule.NewInstRuleSet("example.com/linktest/app")
		rs.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{Target: rule.NewTarget("**")},
			File:         "load_err.go",
			Path:         "example.com/linktest/rules",
			ResolvedPath: f.rulesDir,
		})
		_, err := spBadFlag.collectLinknameBundles([]*rule.InstRuleSet{rs})
		require.NoError(t, err)
		err = spBadFlag.validateAddFileLinknames(cancelledCtx, []*rule.InstRuleSet{rs}, nil)
		require.Error(t, err)

		// Cover loadCmdLineHostSyntax, typeCheckCmdLineHostPackage, and resolveMainPackageTargets fallback branches.
		spGood := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		byPath := make(map[string]*packages.Package)
		allPkgs := []*packages.Package{
			nil,
			{Name: mainPackagePath, PkgPath: ""},
			{Name: mainPackagePath, PkgPath: pkgload.CommandLineArgumentsPackage},
		}
		_ = resolveMainPackageTargets(allPkgs)
		cmdPkg, found, err := spGood.loadCmdLineHostSyntax(t.Context(), nil, allPkgs)
		require.NoError(t, err)
		require.False(t, found)
		require.Nil(t, cmdPkg)
		badCmdLineSp := &setupPhase{logger: slog.New(slog.DiscardHandler), buildFlags: []string{"-C", f.modDir}}
		_, _, err = badCmdLineSp.loadCmdLineHostSyntax(cancelledCtx, []string{"nonexistent.go"}, nil)
		require.Error(t, err)

		// Cover mergeCmdLineImports, import aliases, and typeCheckCmdLineHostPackage error recording.
		badFile := token.NewFileSet()
		badSrc := "package p\nimport \"missing/alias\"\nvar _ = broken\n"
		parsedBad, parseErr := parser.ParseFile(badFile, "bad.go", badSrc, 0)
		require.NoError(t, parseErr)
		syntheticCmd := &packages.Package{
			PkgPath: pkgload.CommandLineArgumentsPackage,
			Fset:    badFile,
			Syntax:  []*goast.File{parsedBad},
			Module:  &packages.Module{GoVersion: "1.25.0"},
			Imports: map[string]*packages.Package{
				"missing/alias": {PkgPath: "example.com/real"},
				"unsafe":        {PkgPath: "unsafe"},
			},
		}
		merged := mergeCmdLineImports([]string{"time"}, syntheticCmd)
		assert.Equal(t, []string{"example.com/real", "time"}, merged)
		assert.Equal(t, []string{"time"}, mergeCmdLineImports([]string{"time"}, nil))
		aliasedPkg, aliasErr := linknameImporterFuncWithAliases(
			map[string]*packages.Package{"example.com/real": {Types: types.NewPackage("example.com/real", "real")}},
			map[string]string{"missing/alias": "example.com/real"},
		).Import("missing/alias")
		require.NoError(t, aliasErr)
		assert.Equal(t, "real", aliasedPkg.Name())
		typeCheckCmdLineHostPackage(syntheticCmd, byPath, types.NewContext())
		require.NotEmpty(t, syntheticCmd.Errors)

		// Cover loadTestHostSyntax cancellation, mergeTestHostPatterns, and resolveTestHostPackages fallback.
		hostKey := linknameHostKey{importPath: "example.com/linktest/hooks", isTest: true}
		_, err = badCmdLineSp.loadTestHostSyntax(cancelledCtx, []linknameHostKey{hostKey}, mainPackageTargets{})
		require.Error(t, err)

		missingKey := linknameHostKey{importPath: "example.com/linktest/missing_test", isTest: true}
		assert.Equal(
			t,
			[]string{"time"},
			mergeTestHostPatterns([]string{"time"}, []linknameHostKey{missingKey}, nil),
		)

		fallbackPkg := &packages.Package{PkgPath: "example.com/linktest/missing_test"}
		testHosts := make(map[linknameHostKey]*packages.Package)
		resolveTestHostPackages(
			[]linknameHostKey{missingKey},
			&testHostSyntaxSet{},
			map[string]*packages.Package{
				"example.com/linktest/missing_test": fallbackPkg,
			},
			testHosts,
			types.NewContext(),
		)
		assert.Equal(t, fallbackPkg, testHosts[missingKey])

		// Cover typeCheckTestHostPackage nil/empty syntax, fallback name, import alias, and error recording.
		typeCheckTestHostPackage(nil, nil, byPath, types.NewContext())
		assert.False(t, hasNonTestGoFile(&packages.Package{GoFiles: []string{"only_test.go"}}))
		badTestFset := token.NewFileSet()
		parsedBadTest, parseTestErr := parser.ParseFile(
			badTestFset,
			"bad_test.go",
			"package p\nimport \"missing/alias\"\nvar _ undefinedType\n",
			0,
		)
		require.NoError(t, parseTestErr)
		syntheticTestPkg := &packages.Package{
			PkgPath: "example.com/linktest/app_test",
			Fset:    badTestFset,
			Syntax:  []*goast.File{parsedBadTest},
			Module:  &packages.Module{GoVersion: "1.25.0"},
			Imports: map[string]*packages.Package{
				"missing/alias": {PkgPath: "example.com/real"},
			},
		}
		typeCheckTestHostPackage(
			syntheticTestPkg,
			&packages.Package{Name: "app_test"},
			byPath,
			types.NewContext(),
		)
		require.NotNil(t, syntheticTestPkg.Types)
		require.NotEmpty(t, syntheticTestPkg.Errors)
	})
}
